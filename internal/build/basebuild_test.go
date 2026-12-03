package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// fakeBuilder is a builder outside devvm (backend.Steps) that runs no
// step, records each, and gives back what st's builds give: its packages,
// its files, and dpkg's list of the root's packages.
type fakeBuilder struct {
	st     *slimTest
	steps  []image.Step
	envs   []string
	dpkg   string
	failOn string // a step of this name fails
}

func (f *fakeBuilder) Step(_ context.Context, s image.Step, env []byte) error {
	f.steps, f.envs = append(f.steps, s), append(f.envs, string(env))
	if s.Name == f.failOn {
		return errors.New("failed")
	}
	return nil
}

func (f *fakeBuilder) Script(context.Context, backend.Script, bool) error { return nil }
func (f *fakeBuilder) In(context.Context, backend.Script, string) error   { return nil }
func (f *fakeBuilder) Log() io.Writer                                     { return io.Discard }
func (f *fakeBuilder) VM() vmname.VM                                      { return "devvm-img-0123456789ab" }

func (f *fakeBuilder) Exec(_ context.Context, argv []string, o backend.ExecOpts) error {
	line := strings.Join(argv, " ")
	var out []byte
	switch {
	case strings.Contains(line, "tar -c -C"):
		out = f.st.f.PackagesOut
	case strings.HasSuffix(line, "build.sh out"):
		out = f.st.f.SlimOut
	case strings.Contains(line, "dpkg-query"):
		out = []byte(f.dpkg)
	}
	if o.Stdin != nil {
		_, _ = io.Copy(io.Discard, o.Stdin)
	}
	if o.Stdout != nil {
		_, err := o.Stdout.Write(out)
		return err
	}
	return nil
}

// baseBuild is st's Env as devvm-basebuild has it: every feature, for
// this machine's architecture.
func baseBuild(t *testing.T) (*slimTest, BaseBuild, *fakeBuilder) {
	t.Helper()
	st := newSlimTest(t)
	st.f.SlimOut = st.s.Out(st.out)
	return st, BaseBuild{st.b}, &fakeBuilder{st: st, dpkg: "git 1:2.51.0-1ubuntu1 " + runtime.GOARCH + "\nlibc6 2.42-0ubuntu1 " + runtime.GOARCH + "\n"}
}

// A published base's root is built with a builder of its own from the
// same recipe as devvm's own build, with every feature, its root key
// exported to each step; what it gives back is checked and kept as a
// local build's, and its record holds the snapshot's InRelease files and
// lists, and the packages of its root and bundle, the same bytes each
// time.
func TestBaseBuildRoot(t *testing.T) {
	st, bb, f := baseBuild(t)
	root, err := bb.Root(t.Context(), f, st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	key, err := bb.RootKey(st.s.At)
	if err != nil || root.Key != key || !image.IsKey(key) {
		t.Fatalf("the root's key %q, RootKey's %q, %v", root.Key, key, err)
	}
	// The recipe is devvm's own, with every feature.
	st.b.Layout = state.SlimLayout
	saveFeatures(t, st.b.Dirs, st.b.Features())
	if err := state.WriteSnapshotPin(st.b.Dirs, st.snaps.pin); err != nil {
		t.Fatal(err)
	}
	if local, _ := rootAndKey(t, st); local != root.Key {
		t.Errorf("a local build's root key %s, the published one's %s", local, root.Key)
	}
	if n := len(f.steps); n == 0 || f.steps[n-1].Name != slimBuild || !slices.Equal(f.steps[n-1].Args, []string{"image", "4"}) ||
		!strings.Contains(f.envs[n-1], "export DEVVM_ROOT_KEY="+root.Key+"; ") {
		t.Errorf("the last step: %+v, %q", f.steps[len(f.steps)-1], f.envs[len(f.envs)-1])
	}
	for _, p := range []string{st.b.Dirs.SlimRoot(root.Key), st.b.Dirs.SlimTemplate(root.Key), st.b.Dirs.KernelFile(root.Bundle, "kernel")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("not kept: %v", err)
		}
	}
	files := untarGz(t, root.Record)
	var names []string
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	if want := []string{"1.InRelease", "11.Packages", "12.Packages", "13.Packages", "2.InRelease", "3.InRelease", "packages.json"}; !slices.Equal(names, want) {
		t.Errorf("the record holds %q", names)
	}
	var set state.PackageSet
	if err := json.Unmarshal([]byte(files["packages.json"]), &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Packages) != 7 || set.Recorded.UTC().Format(time.RFC3339) != "2026-11-28T00:00:00Z" {
		t.Errorf("the record's packages: %d, recorded %s", len(set.Packages), set.Recorded)
	}
	// The same build again gives the same record, and records no set of
	// packages to replay.
	again, err := bb.Root(t.Context(), f, st.s.At)
	if err != nil || !bytes.Equal(again.Record, root.Record) {
		t.Errorf("another build's record differs: %v", err)
	}
	if _, err := state.ReadPackageSet(st.b.Dirs, root.Key); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a set recorded to replay: %v", err)
	}
}

// A published base's bundle with its full set of modules is built as
// devvm builds one alone, and is the root's bundle, kept with its full
// set's image.
func TestBaseBuildBundle(t *testing.T) {
	st, bb, f := baseBuild(t)
	root, err := bb.Root(t.Context(), f, st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	files, err := st.s.Bundle(true)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(files)
	f.steps = nil
	key, err := bb.Bundle(t.Context(), f, st.s.At)
	if err != nil || key != root.Bundle {
		t.Fatalf("the bundle %q, the root's %q, %v", key, root.Bundle, err)
	}
	if !slices.ContainsFunc(f.steps, func(s image.Step) bool { return slices.Equal(s.Args, []string{"bundle", st.s.At, "full"}) }) {
		t.Errorf("no full set built: %+v", f.steps)
	}
	if _, err := os.Stat(st.b.Dirs.KernelFile(key, "modules-full.erofs")); err != nil {
		t.Errorf("the full set: %v", err)
	}
}

// CI's plan reads a snapshot as a build would: Pin pins it as devvm does,
// and Kernel is the newest kernel its updates and security pockets have
// for the build's architecture, dated against the snapshot's own time,
// not this machine's; an archive the snapshot doesn't have fails.
func TestBaseBuildSnapshot(t *testing.T) {
	st, bb, _ := baseBuild(t)
	pin, err := bb.Pin(t.Context(), st.s.At)
	if err != nil || pin.Time != st.s.At || !slices.Equal(st.snaps.pins, []string{st.s.At}) {
		t.Errorf("Pin: %+v, %v, pinned %q", pin, err, st.snaps.pins)
	}
	const at = "20251210T230000Z"
	dir := t.TempDir()
	st.b.SnapshotURL = "file://" + dir
	// A year before this test was written, so any clock that runs it would
	// find these pockets over a week stale; dated against the snapshot's
	// own time, they're a day old.
	if err := st.s.Live(filepath.Join(dir, at), "7.0.0-45", "7.0.0-45.45", time.Date(2025, 12, 9, 23, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if v, err := bb.Kernel(t.Context(), at); err != nil || v != "7.0.0-45.45" {
		t.Errorf("Kernel: %q, %v", v, err)
	}
	if v, err := bb.Kernel(t.Context(), "20251209T230000Z"); err == nil {
		t.Errorf("a snapshot that isn't there: %q", v)
	}
}

// A published base's root is built afresh: a set its folders recorded
// already is refused rather than replayed, and a step that fails fails
// the build.
func TestBaseBuildRootRefuses(t *testing.T) {
	st, bb, f := baseBuild(t)
	key, err := bb.RootKey(st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.WritePackageSet(st.b.Dirs, key, state.PackageSet{}); err != nil {
		t.Fatal(err)
	}
	if _, err := bb.Root(t.Context(), f, st.s.At); err == nil || !strings.Contains(err.Error(), "never replayed") {
		t.Errorf("a recorded set: %v", err)
	}
	st, bb, f = baseBuild(t)
	f.failOn = "base.sh"
	if _, err := bb.Root(t.Context(), f, st.s.At); err == nil {
		t.Error("a failed step built")
	}
}

// What a published base was made of is what its root has installed, by
// name, version and architecture, and its bundle's .deb files, by
// SHA-256, sorted: not the builder's own tools, which it downloaded too.
func TestPublishedPackages(t *testing.T) {
	set := state.PackageSet{Packages: []state.Package{
		{Name: "tar", Version: "1.35", Arch: "arm64", SHA256: "a"},
		{Name: "git", Version: "2", Arch: "arm64", SHA256: "b"},
		{Name: "linux-modules-7.0.0-44-generic", Version: "7.0.0-44.44", Arch: "arm64", SHA256: "c"},
		{Name: "bash", Version: "5", Arch: "arm64", SHA256: "d"},
		{Name: "git", Version: "1", Arch: "arm64", SHA256: "e"},
	}}
	got := published(set, map[string]bool{"git 2 arm64": true, "bash 5 arm64": true}, kernel.Record{Debs: []kernel.Deb{{Sum: "c"}}})
	var names []string
	for _, p := range got.Packages {
		names = append(names, p.Name+" "+p.Version)
	}
	if want := []string{"bash 5", "git 2", "linux-modules-7.0.0-44-generic 7.0.0-44.44"}; !slices.Equal(names, want) {
		t.Errorf("published %q, want %q", names, want)
	}
}

// untarGz is each file of a tar in gzip, by name.
func untarGz(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode != 0o444 || h.Uid != 0 || h.ModTime.UTC().Format(time.RFC3339) != "2026-11-28T00:00:00Z" {
			t.Errorf("%s: mode %o, owner %d, time %s", h.Name, h.Mode, h.Uid, h.ModTime)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = string(b)
	}
}
