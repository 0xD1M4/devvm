package build

import (
	"archive/tar"
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// A slim base (design.md's "The slim base") is built in a build VM of
// Ubuntu's pinned cloud image, as a legacy base is, but its steps make a
// root of their own (backend.SlimRoot) with mmdebstrap, run base.sh and
// the features in a chroot of it, and give back its files: the root as an
// EROFS image, the template and the kernel bundle (slim.go), from the
// snapshot of Ubuntu's archive pinned on this machine (state.SnapshotPin).

// slimBuild is assets/slim/build.sh, which runs each of the build's
// steps but apt.sh's and the ones in the root, under the name the
// backend knows it by.
const slimBuild = backend.SlimBuildScript

// slimRecipe is a slim base's recipe on b.
type slimRecipe struct{ b *Env }

// plan is a slim base's steps, after the backend's own (Origin), each as
// root in the build VM but base.sh and the features, which run in its
// root: files.sh with devvm's files after it, apt.sh begin, build.sh
// sources (the snapshot at in's, its time; none before it's pinned),
// tools, root and enter, base.sh, the features, build.sh bundle, finish
// and leave, apt.sh end, then build.sh seal and image (the template's
// size).
func (r slimRecipe) plan(p planned, in inputs) (planned, error) {
	b := r.b
	files, err := r.files()
	if err != nil {
		return planned{}, err
	}
	build, err := image.OwnScript(b.Assets, slimBuild)
	if err != nil {
		return planned{}, err
	}
	apt, err := image.OwnScript(b.Assets, "layers/apt.sh")
	if err != nil {
		return planned{}, err
	}
	base, err := image.OwnScript(b.Assets, "layers/base.sh")
	if err != nil {
		return planned{}, err
	}
	step := func(args ...string) image.Step {
		return image.Step{Name: slimBuild, Data: build, Args: args, Root: true}
	}
	url := ""
	if in.snapshot != "" {
		url = cmp.Or(b.SnapshotURL, ubuntu.SnapshotURL) + "/" + in.snapshot
	}
	steps := []image.Step{
		files,
		{Name: "apt.sh", Data: apt, Args: []string{"begin"}, Root: true},
		step("sources", url), step("tools"), step("root", in.snapshot), step("enter"),
		{Name: "base.sh", Data: base, Chroot: backend.SlimRoot},
	}
	for _, f := range in.features {
		s, err := b.featureStep(f)
		if errors.Is(err, fs.ErrNotExist) {
			p.unknown = append(p.unknown, f)
			continue
		}
		if err != nil {
			return planned{}, err
		}
		s.Chroot = backend.SlimRoot
		steps = append(steps, s)
	}
	steps = append(steps,
		step("bundle", in.snapshot), step("finish"), step("leave", url),
		image.Step{Name: "apt.sh", Data: apt, Args: []string{"end"}, Root: true},
		step("seal"), step("image", strconv.Itoa(backend.SlimTemplateGiB)))
	p.Recipe.Steps = steps
	p.Root = rootKey(archOf(b.Arch), steps, url, in.snapshot)
	return p, nil
}

// rootKey is the key of the root that steps build for arch
// (image.RootInput): every step as it is, but each argument that's the
// snapshot service's address (url) as the snapshot's time (at), so any
// mirror of the service builds a root of the same key.
func rootKey(arch string, steps []image.Step, url, at string) string {
	in := image.RootInput{Arch: arch, Steps: make([]image.Step, len(steps))}
	for i, s := range steps {
		if url != "" && slices.Contains(s.Args, url) {
			s.Args = slices.Clone(s.Args)
			for j, a := range s.Args {
				if a == url {
					s.Args[j] = at
				}
			}
		}
		in.Steps[i] = s
	}
	return in.Key()
}

// files is the slim build's first step: slim/files.sh, with a base64 tar
// stream after it of every file in devvm's slim/ but files.sh, and of
// devvm's copy of Ubuntu's archive key, which it unpacks for the other
// steps. The stream is the same for the same files, so the key that
// hashes it changes only with them.
func (r slimRecipe) files() (image.Step, error) {
	b := r.b
	script, err := image.OwnScript(b.Assets, "slim/files.sh")
	if err != nil {
		return image.Step{}, err
	}
	entries, err := fs.ReadDir(b.Assets, "slim")
	if err != nil {
		return image.Step{}, err
	}
	names := map[string]string{"ubuntu-archive.gpg": ubuntu.ArchiveKeyring}
	for _, e := range entries {
		if e.Type().IsRegular() && e.Name() != "files.sh" {
			names[e.Name()] = path.Join("slim", e.Name())
		}
	}
	var stream bytes.Buffer
	tw := tar.NewWriter(&stream)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		data, err := fs.ReadFile(b.Assets, names[name])
		if err != nil {
			return image.Step{}, err
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
			return image.Step{}, err
		}
		if _, err := tw.Write(data); err != nil {
			return image.Step{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return image.Step{}, err
	}
	data := slices.Concat(script, base64Lines(stream.Bytes()))
	return image.Step{Name: "slim/files.sh", Data: data, Root: true}, nil
}

// base64Lines is b in base64, 76 characters a line, as base64 -d reads it.
func base64Lines(b []byte) []byte {
	s := base64.StdEncoding.EncodeToString(b)
	var out bytes.Buffer
	for len(s) > 76 {
		out.WriteString(s[:76] + "\n")
		s = s[76:]
	}
	out.WriteString(s + "\n")
	return out.Bytes()
}
