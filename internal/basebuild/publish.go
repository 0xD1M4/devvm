package basebuild

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
)

// maxPublished is the most of a file build.sh pack makes that's taken,
// and maxPack the most of all of one pack's.
const (
	maxPublished = 2 << 30
	maxPack      = 4 << 30
)

// maxInner is the most files a published file may hold, which contents
// reads no further than: the record's InRelease files, lists and set
// with room to spare, as a build's own files are checked by name.
const maxInner = 64

// packed packs what the container's build made (build.sh pack, the root's
// key, root, exported for its name, "" for a bundle's build alone) and
// takes each of want, the names the host works out, into out: a file out
// holds already, as the bundle the root's build made, must be the same
// bytes, as each build of a recipe gives the same.
func packed(ctx context.Context, c *Container, root, out string, want []string) error {
	argv := []string{"bash", path.Join(backend.SlimDir, "files", "build.sh"), "pack"}
	if root != "" {
		argv = append([]string{"env", "DEVVM_ROOT_KEY=" + root}, argv...)
	}
	if err := c.Exec(ctx, argv, backend.ExecOpts{}); err != nil {
		return fmt.Errorf("packing: %w", err)
	}
	return backend.TakeOut(ctx, c, []string{"tar", "-C", path.Join(backend.SlimDir, "publish"), "-cf", "-", "."},
		func(r io.Reader) error { return takePublished(r, out, want) }, failed(c))
}

// takePublished writes each file of r, a tar stream of build.sh pack's
// files, into out: want's names alone, each once, regular and within
// its cap, all of them within maxPack, and every one there; one out holds
// already must have the same bytes.
func takePublished(r io.Reader, out string, want []string) error {
	tr := tar.NewReader(r)
	var got []string
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		switch {
		case name == "." && h.Typeflag == tar.TypeDir:
			continue
		case !slices.Contains(want, name) || slices.Contains(got, name) || h.Typeflag != tar.TypeReg:
			return fmt.Errorf("pack made %q, which isn't one of %q", h.Name, want)
		case h.Size > maxPublished:
			return fmt.Errorf("%s is over %d GiB", name, maxPublished>>30)
		}
		if total += h.Size; total > maxPack {
			return fmt.Errorf("pack made more than %d GiB", maxPack>>30)
		}
		got = append(got, name)
		if err := keep(tr, filepath.Join(out, name)); err != nil {
			return err
		}
	}
	if len(got) != len(want) {
		return fmt.Errorf("pack made %q, not %q", got, want)
	}
	return nil
}

// keep writes r into the file at to, or, when to is there already,
// checks that r has its bytes.
func keep(r io.Reader, to string) error {
	if _, err := os.Lstat(to); err == nil {
		have, _, err := hashOf(to)
		if err != nil {
			return err
		}
		got, _, err := image.SHA256Of(r)
		if err != nil {
			return err
		}
		if got != have {
			return fmt.Errorf("%s differs between the root's build and its full set's", filepath.Base(to))
		}
		return nil
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G302, G304: a new file of what's published, in --out
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// publish is what's written of a build to out, for arch at the snapshot,
// from what the build kept in dirs.
type publish struct {
	dirs                paths.Dirs
	out, arch, snapshot string
}

// The index's entries for one architecture (index-ARCH.json): its root,
// with the files that hold it, and its kernel bundle, with its own. A
// file's contents are each inner file's SHA-256 and size. Tags, the
// serial and the expiry are the index's, which CI writes.
type (
	fragment struct {
		Snapshot string        `json:"snapshot"`
		Roots    []rootEntry   `json:"roots"`
		Kernels  []kernelEntry `json:"kernels"`
	}
	rootEntry struct {
		Key    string `json:"key"`
		Arch   string `json:"arch"`
		Kernel string `json:"kernel"`
		Files  []file `json:"files"`
	}
	kernelEntry struct {
		Key            string `json:"key"`
		Arch           string `json:"arch"`
		PackageVersion string `json:"package_version"`
		Release        string `json:"release"`
		Busybox        string `json:"busybox"`
		Files          []file `json:"files"`
	}
	file struct {
		Role     string  `json:"role"`
		Name     string  `json:"name"`
		SHA256   string  `json:"sha256"`
		Size     int64   `json:"size"`
		Contents []inner `json:"contents"`
	}
	inner struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
)

// write writes the root's record into out, then the index's entries for
// the root's files and its bundle's, each file's contents read back from
// it and checked against what the build kept: what's published is what
// the take step checked.
func (p publish) write(root build.Root) error {
	recName := "record-" + root.Key + "-" + p.arch + ".tar.gz"
	if err := writeNew(filepath.Join(p.out, recName), root.Record); err != nil {
		return err
	}
	rec, err := kernel.ReadRecord(p.dirs, root.Bundle)
	if err != nil {
		return err
	}
	kept := map[string]string{
		"root.erofs": p.dirs.SlimRoot(root.Key), "template.raw": p.dirs.SlimTemplate(root.Key),
	}
	for _, name := range []string{paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelModulesFile, paths.KernelConfigFile, paths.KernelMapFile, paths.KernelRecordFile, paths.KernelFullFile} {
		kept[name] = p.dirs.KernelFile(root.Bundle, name)
	}
	files := map[string]string{
		"base":         "base-" + root.Key + "-" + p.arch + ".tar.gz",
		"record":       recName,
		"kernel":       "kernel-" + root.Bundle + "-" + p.arch + ".tar.gz",
		"modules-full": "modules-full-" + root.Bundle + "-" + p.arch + ".erofs.gz",
	}
	entries := map[string]file{}
	for role, name := range files {
		f, err := p.entry(role, name, kept)
		if err != nil {
			return err
		}
		entries[role] = f
	}
	fr := fragment{
		Snapshot: p.snapshot,
		Roots:    []rootEntry{{Key: root.Key, Arch: p.arch, Kernel: root.Bundle, Files: []file{entries["base"], entries["record"]}}},
		Kernels: []kernelEntry{{
			Key: root.Bundle, Arch: p.arch, PackageVersion: rec.PackageVersion, Release: rec.Release, Busybox: rec.Busybox,
			Files: []file{entries["kernel"], entries["modules-full"]},
		}},
	}
	data, _ := json.MarshalIndent(fr, "", "  ") // strings, numbers and slices of them: it can't fail
	return writeNew(filepath.Join(p.out, "index-"+p.arch+".json"), append(data, '\n'))
}

// writeNew writes data to a new file at name, readable by all as what's
// published is: never through a file or a link already there.
func writeNew(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G302, G304: a new file of what's published, in --out
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// entry is the index's entry for the published file name of role: its
// SHA-256 and size, and its contents, each checked against the file the
// build kept by its name (kept) when it kept one.
func (p publish) entry(role, name string, kept map[string]string) (file, error) {
	at := filepath.Join(p.out, name)
	sum, size, err := hashOf(at)
	if err != nil {
		return file{}, err
	}
	f := file{Role: role, Name: name, SHA256: sum, Size: size}
	if f.Contents, err = contents(at, paths.KernelFullFile); err != nil {
		return file{}, fmt.Errorf("%s: %w", name, err)
	}
	// A build's own file holds exactly what pack puts in it, in order;
	// the record, which this program writes, what the build gave back.
	if want, ok := inners()[role]; ok {
		var names []string
		for _, c := range f.Contents {
			names = append(names, c.Name)
		}
		if !slices.Equal(names, want) {
			return file{}, fmt.Errorf("%s holds %q, not %q", name, names, want)
		}
	}
	for _, c := range f.Contents {
		from, ok := kept[c.Name]
		if !ok {
			continue
		}
		have, n, err := hashOf(from)
		if err != nil {
			return file{}, err
		}
		if have != c.SHA256 || n != c.Size {
			return file{}, fmt.Errorf("%s's %s isn't what the build gave back", name, c.Name)
		}
	}
	return f, nil
}

// inners are the files that each role's published file holds, in the
// order build.sh pack puts them in: every role's but the record's.
func inners() map[string][]string {
	return map[string][]string{
		"base": {"root.erofs", "template.raw"},
		"kernel": {
			paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelModulesFile, paths.KernelConfigFile,
			paths.KernelMapFile, paths.KernelRecordFile,
		},
		"modules-full": {paths.KernelFullFile},
	}
}

// contents is each inner file of the published file at name, in its
// order, at most maxInner of them, each a regular file: a tar in gzip's,
// or a gzip's one file, named one.
func contents(name, one string) ([]inner, error) {
	f, err := safefile.Open(name, safefile.Opts{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(name, ".tar.gz") {
		sum, n, err := image.SHA256Of(zr)
		return []inner{{Name: one, SHA256: sum, Size: n}}, err
	}
	var out []inner
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(out) == maxInner {
			return nil, fmt.Errorf("more than %d files", maxInner)
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse {
			return nil, fmt.Errorf("%q isn't a file", h.Name)
		}
		sum, n, err := image.SHA256Of(tr)
		if err != nil {
			return nil, err
		}
		out = append(out, inner{Name: h.Name, SHA256: sum, Size: n})
	}
}

// hashOf is the SHA-256 and size of the file at name.
func hashOf(name string) (string, int64, error) {
	f, err := safefile.Open(name, safefile.Opts{})
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	return image.SHA256Of(f)
}

// failed is the message for a container's tar that fails.
func failed(c *Container) msg.M { return msg.SlimTakeFailed(c.VM()) }
