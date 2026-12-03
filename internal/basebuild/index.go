package basebuild

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/safefile"
)

// The workflow hands each build over as two artifacts: the fragment,
// index-ARCH.json, of both copies (fragment-ARCH-TAG-COPY), which compare
// reads, and copy a's files with its fragment (build-ARCH-TAG), which
// index publishes. download-artifact unpacks each into a folder of its
// name.

// artifactName is the name of kind's artifact (build, fragment) of the
// build of tag on arch: side's copy's (a, b) for a fragment, none for a
// build's files, which are copy a's.
func artifactName(kind, arch, tag, side string) string {
	if side == "" {
		return kind + "-" + arch + "-" + tag
	}
	return kind + "-" + arch + "-" + tag + "-" + side
}

// fragmentName is the file of a build's index entries for arch, which
// devvm-basebuild build writes beside its files.
func fragmentName(arch string) string { return "index-" + arch + ".json" }

// expiresAfter is how long an index is signed for: devvm refuses it from
// the day after.
const expiresAfter = 30 * 24 * time.Hour

// serialLayout is a serial's time, YYYYMMDDHHMMSS in UTC.
const serialLayout = "20060102150405"

// readFragment reads the fragment at name, its fields as
// devvm-basebuild writes them and no others.
func readFragment(name string) (baseindex.Fragment, error) {
	data, err := safefile.Read(name, baseindex.MaxSize, safefile.Opts{})
	if err != nil {
		return baseindex.Fragment{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var fr baseindex.Fragment
	if err := dec.Decode(&fr); err != nil {
		return baseindex.Fragment{}, fmt.Errorf("%s: %w", name, err)
	}
	return fr, nil
}

// makeIndex writes the index the plan in o.planDir publishes into o.out
// (writeIndex), from the builds in o.builds, at this machine's clock: a
// plan whose SHA-256 is o.planSum, and its published index checked with
// the base keys again (readPublished).
func (o opts) makeIndex() error {
	p, err := readPlanFile(o.planDir, o.planSum)
	if err != nil {
		return err
	}
	keys := o.keys
	if keys == nil {
		keys = baseKeys()
	}
	pub, err := readPublished(o.planDir, p, keys)
	if err != nil {
		return err
	}
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	i, err := writeIndex(p, pub, o.builds, o.out, now())
	if err == nil {
		o.logf("%s: %s, %d roots and %d kernels at %s", baseindex.Tag(i.Serial), p.Decision, len(i.Roots), len(i.Kernels), i.Snapshot)
	}
	return err
}

// writeIndex writes the index p publishes into out, a new folder, with
// every file of a build that no published base holds yet, copied from
// builds and checked against its entry. Its serial is now's time, or the
// second after pub's when that's later, so it always goes up, and it
// expires 30 days on. A re-sign's roots, kernels and files are pub's, so
// its shape is too; a build's are its builds' (built). The index must be
// one baseindex reads and the co-signer's clock takes. On a failure, out
// is deleted.
func writeIndex(p planFile, pub *baseindex.Index, builds, out string, now time.Time) (baseindex.Index, error) {
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		return baseindex.Index{}, fmt.Errorf("--out %s is there already", out)
	}
	at := now.UTC().Truncate(time.Second)
	if pub != nil {
		if was, _ := baseindex.SerialTime(pub.Serial); !at.After(was) {
			at = was.Add(time.Second)
		}
	}
	serial, err := strconv.ParseUint(at.Format(serialLayout), 10, 64)
	if err != nil {
		return baseindex.Index{}, err
	}
	var i baseindex.Index
	var copies map[string]string
	switch p.Decision {
	case decideResign:
		if pub == nil {
			return baseindex.Index{}, errors.New("the plan re-signs, but no base is published")
		}
		i = *pub
	case decideWithdraw:
		if pub == nil {
			return baseindex.Index{}, errors.New("the plan withdraws a root, but no base is published")
		}
		i = withdrawn(*pub, p.Withdraw)
	case decideBuild:
		if i, copies, err = built(p, pub, builds, baseindex.Tag(serial)); err != nil {
			return baseindex.Index{}, err
		}
	default:
		return baseindex.Index{}, fmt.Errorf("the plan decided %q: nothing to index", p.Decision)
	}
	i.Format, i.Serial, i.Expires = baseindex.Format, serial, at.Add(expiresAfter).Format(time.DateOnly)
	data, _ := json.MarshalIndent(i, "", "  ") // strings, numbers and slices of them: it can't fail
	data = append(data, '\n')
	read, err := baseindex.Parse(data)
	if err == nil {
		err = read.Check(now, build.MaxSnapshotAge, 0)
	}
	if err != nil {
		return baseindex.Index{}, fmt.Errorf("the index written: %w", err)
	}
	if err := writeOut(out, data, copies, read); err != nil {
		_ = os.RemoveAll(out)
		return baseindex.Index{}, err
	}
	return read, nil
}

// withdrawn is pub without its roots of key, on every architecture, and
// the kernels only they booted: every other entry as it is, its files'
// releases too, so the co-signer signs it as the published base's subset
// once a maintainer asked it to.
func withdrawn(pub baseindex.Index, key string) baseindex.Index {
	out := pub
	out.Roots = slices.DeleteFunc(slices.Clone(pub.Roots), func(r baseindex.Root) bool { return r.Key == key })
	out.Kernels = slices.DeleteFunc(slices.Clone(pub.Kernels), func(k baseindex.Kernel) bool {
		return !slices.ContainsFunc(out.Roots, func(r baseindex.Root) bool { return r.Kernel == k.Key && r.Arch == k.Arch })
	})
	return out
}

// writeOut writes the index data into out, a new folder, and copies each
// of copies (a new file's name: where it is) beside it, checked against
// i's entry for it.
func writeOut(out string, data []byte, copies map[string]string, i baseindex.Index) error {
	if err := os.MkdirAll(out, 0o755); err != nil { //nolint:gosec // G301: what's published is public
		return err
	}
	if err := writeNew(filepath.Join(out, baseindex.Name), data); err != nil {
		return err
	}
	for _, f := range i.Files() {
		if from, ok := copies[f.Name]; ok {
			if err := copyChecked(from, filepath.Join(out, f.Name), f); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyChecked copies the file at from to a new file at to, which must be
// f's bytes: its SHA-256 and size.
func copyChecked(from, to string, f baseindex.File) error {
	in, err := safefile.Open(from, safefile.Opts{})
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	o, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G302, G304: a new file of what's published, in --out
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(o, h), io.LimitReader(in, baseindex.MaxFileSize+1))
	if cerr := o.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return err
	case hex.EncodeToString(h.Sum(nil)) != f.SHA256 || n != f.Size:
		return fmt.Errorf("%s isn't the file its build's fragment names: its SHA-256 or size differs", from)
	}
	return nil
}

// built is the index of p's build, but for its serial and expiry: each
// recipe's root on each architecture, newest first, with its release's
// tag and commit, and the bundles they boot, each once, from copy a's
// fragment of each build in builds, which must be of p's snapshot and
// name the root's planned key. Every bundle is a root's, and with its
// full set (entryOf), as devvm takes a bundle alone with the record of a
// root that boots it, and its full set only while an index lists it; its
// key is the one devvm works out from its versions and its own files, as
// the build's take step refuses any other. Each file is in tag's release,
// unless pub names a file of the same name and SHA-256, whose release it
// keeps; copies are the files in tag's, and where they are. A bundle two
// builds give two ways, and a published name with other bytes, are
// refused.
func built(p planFile, pub *baseindex.Index, builds, tag string) (baseindex.Index, map[string]string, error) {
	i := baseindex.Index{Snapshot: p.Snapshot}
	copies := map[string]string{}
	for _, r := range p.Recipes {
		for _, arch := range baseindex.Arches() {
			dir := filepath.Join(builds, artifactName("build", arch, r.Tag, ""))
			root, k, err := entryOf(p, r, arch, dir)
			if err != nil {
				return baseindex.Index{}, nil, err
			}
			for _, fs := range [][]baseindex.File{root.Files, k.Files} {
				for n := range fs {
					if fs[n], err = tagged(fs[n], pub, tag, dir, copies); err != nil {
						return baseindex.Index{}, nil, err
					}
				}
			}
			i.Roots = append(i.Roots, root)
			at := slices.IndexFunc(i.Kernels, func(o baseindex.Kernel) bool { return o.Key == k.Key && o.Arch == k.Arch })
			switch {
			case at < 0:
				i.Kernels = append(i.Kernels, k)
			case !reflect.DeepEqual(i.Kernels[at], k):
				return baseindex.Index{}, nil, fmt.Errorf("the bundle %s on %s is two bundles: %s's build gave it another way", k.Key, arch, r.Tag)
			}
		}
	}
	return i, copies, nil
}

// entryOf is the root and the bundle that r's build on arch, in dir,
// gave: its fragment's one root, of r's planned key on arch, with r's tag
// and commit, and its one bundle, the one the root boots, at p's
// snapshot.
func entryOf(p planFile, r recipe, arch, dir string) (baseindex.Root, baseindex.Kernel, error) {
	fr, err := readFragment(filepath.Join(dir, fragmentName(arch)))
	if err != nil {
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("%s's build on %s (%s): %w", r.Tag, arch, filepath.Base(dir), err)
	}
	switch {
	case fr.Snapshot != p.Snapshot:
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("%s's build on %s is of the snapshot %s, not %s", r.Tag, arch, fr.Snapshot, p.Snapshot)
	case len(fr.Roots) != 1 || len(fr.Kernels) != 1:
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("%s's build on %s gave %d roots and %d bundles, not one each", r.Tag, arch, len(fr.Roots), len(fr.Kernels))
	}
	root, k := fr.Roots[0], fr.Kernels[0]
	switch {
	case root.Key != r.Keys[arch] || root.Arch != arch || k.Arch != arch || root.Kernel != k.Key:
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("%s's build on %s gave the root %s on %s, booting %s, not the planned %s booting its bundle %s",
			r.Tag, arch, root.Key, root.Arch, root.Kernel, r.Keys[arch], k.Key)
	case baseindex.FileOf(k.Files, baseindex.RoleModulesFull).Name == "":
		// devvm downloads a bundle's full set only while an index lists it.
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("%s's build on %s gave the bundle %s without its full set of modules", r.Tag, arch, k.Key)
	}
	root.Tag, root.Commit = r.Tag, r.Commit
	return root, k, nil
}

// tagged is f with its release: pub's for a file pub names with the same
// SHA-256, which is published already, and tag's otherwise, with where it
// is in dir recorded in copies. A file pub names with other bytes is
// refused, as one name is one file.
func tagged(f baseindex.File, pub *baseindex.Index, tag, dir string, copies map[string]string) (baseindex.File, error) {
	if pub != nil {
		for _, o := range pub.Files() {
			switch {
			case o.Name != f.Name:
			case o.SHA256 != f.SHA256:
				return baseindex.File{}, fmt.Errorf("%s is published already, in %s, with other bytes", f.Name, o.Tag)
			default:
				f.Tag = o.Tag
				return f, nil
			}
		}
	}
	f.Tag = tag
	copies[f.Name] = filepath.Join(dir, f.Name)
	return f, nil
}

// compare checks that the two copies of each build p plans, the
// fragments in builds, are the same, and logs each file that differs,
// with each copy's SHA-256 and size of it and of each file inside it
// that differs, so a recipe that doesn't build the same bytes twice
// stops before anything's signed.
func compare(p planFile, builds string, log io.Writer) error {
	if p.Decision != decideBuild {
		return fmt.Errorf("the plan decided %q: nothing to compare", p.Decision)
	}
	var differ []string
	for _, r := range p.Recipes {
		for _, arch := range baseindex.Arches() {
			var copies [2]baseindex.Fragment
			for n, c := range []string{"a", "b"} {
				dir := artifactName("fragment", arch, r.Tag, c)
				fr, err := readFragment(filepath.Join(builds, dir, fragmentName(arch)))
				if err != nil {
					return fmt.Errorf("%s: %w", dir, err)
				}
				copies[n] = fr
			}
			if !reflect.DeepEqual(copies[0], copies[1]) {
				differ = append(differ, r.Tag+" on "+arch)
				logDiff(log, r.Tag, arch, copies[0], copies[1])
			}
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("the two copies of %s differ: the recipe didn't build the same bytes twice", strings.Join(differ, ", "))
	}
	return nil
}

// logDiff logs each file of a and b, two copies' fragments of tag's
// build on arch, that differs: each copy's SHA-256 and size, and the
// same of each file inside it that differs.
func logDiff(log io.Writer, tag, arch string, a, b baseindex.Fragment) {
	files := func(fr baseindex.Fragment) map[string]baseindex.File {
		m := map[string]baseindex.File{}
		for _, r := range fr.Roots {
			for _, f := range r.Files {
				m[f.Name] = f
			}
		}
		for _, k := range fr.Kernels {
			for _, f := range k.Files {
				m[f.Name] = f
			}
		}
		return m
	}
	fa, fb := files(a), files(b)
	names := maps.Clone(fa)
	maps.Copy(names, fb)
	_, _ = fmt.Fprintf(log, "devvm-basebuild: %s on %s: copy a's and copy b's builds differ\n", tag, arch)
	for _, n := range slices.Sorted(maps.Keys(names)) {
		x, y := fa[n], fb[n]
		if reflect.DeepEqual(x, y) {
			continue
		}
		_, _ = fmt.Fprintf(log, "  %s: a %s %d, b %s %d\n", n, x.SHA256, x.Size, y.SHA256, y.Size)
		inner := map[string][2]baseindex.Inner{}
		for side, f := range []baseindex.File{x, y} {
			for _, c := range f.Contents {
				e := inner[c.Name]
				e[side] = c
				inner[c.Name] = e
			}
		}
		for _, in := range slices.Sorted(maps.Keys(inner)) {
			if e := inner[in]; e[0] != e[1] {
				_, _ = fmt.Fprintf(log, "    %s: a %s %d, b %s %d\n", in, e[0].SHA256, e[0].Size, e[1].SHA256, e[1].Size)
			}
		}
	}
}
