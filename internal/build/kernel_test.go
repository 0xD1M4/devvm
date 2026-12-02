package build

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// bundleSpecs are the specs of each bundle's build alone the fake ran.
func bundleSpecs(f *backendtest.Fake) []backend.ImageSpec {
	var specs []backend.ImageSpec
	for _, c := range f.Calls() {
		if c.Method != "BuildImage" || len(c.Args) == 0 {
			continue
		}
		if s, ok := c.Args[0].(backend.ImageSpec); ok && s.Bundle {
			specs = append(specs, s)
		}
	}
	return specs
}

// A kernel bundle builds on its own from the snapshot it's asked for: a
// slim base's build VM, which makes no image, runs files, apt.sh begin,
// sources, tools, bundle and lists, then apt.sh end; its bundle is kept
// read-only under its key, its packages recorded under the build's key,
// and nothing else. The full set's build of the same bundle has the same
// key, so it replays those packages, and adds the full set's image to
// the bundle it keeps.
func TestKernelBuild(t *testing.T) {
	st := newSlimTest(t)
	files, err := st.s.Bundle(false)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(files)
	want, err := image.NewBundle(st.b.Assets, buildtest.PackageVersion, runtime.GOARCH, st.s.At, buildtest.Busybox)
	if err != nil {
		t.Fatal(err)
	}
	key, err := Builds{st.b}.Kernel(t.Context(), st.s.At, false)
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if key != want.Key() {
		t.Errorf("built %s, want %s", key, want.Key())
	}
	specs := bundleSpecs(st.f)
	if len(specs) != 1 {
		t.Fatalf("bundle builds: %+v", specs)
	}
	spec := specs[0]
	var steps []string
	for _, s := range spec.Recipe.Steps {
		steps = append(steps, s.Name+" "+strings.Join(s.Args, " "))
	}
	url := ubuntu.SnapshotURL + "/" + st.s.At
	if want := []string{
		"slim/files.sh ", "apt.sh begin", "slim/build.sh sources " + url, "slim/build.sh tools", "slim/build.sh bundle " + st.s.At,
		"slim/build.sh lists " + url, "apt.sh end",
	}; !slices.Equal(steps, want) || spec.Image != "kernel" || spec.Layout != state.SlimLayout || spec.Net != backend.NetInternet {
		t.Errorf("its spec: %s %q %v, steps %q, want %q", spec.Image, spec.Layout, spec.Net, steps, want)
	}
	for _, name := range bundleFiles(false) {
		if fi, err := os.Lstat(st.b.Dirs.KernelFile(key, name)); err != nil || fi.Mode().Perm() != 0o444 {
			t.Errorf("%s: %v, %v", name, fi, err)
		}
	}
	if _, err := os.Stat(st.b.Dirs.KernelFile(key, paths.KernelFullFile)); err == nil {
		t.Error("kept a full set nobody asked for")
	}
	// Its packages, recorded as the bundle's, which gc keeps them with.
	if set, err := state.ReadPackageSet(st.b.Dirs, spec.Key); err != nil || len(set.Packages) == 0 || set.Kernel != key {
		t.Errorf("its packages: %+v, %v", set, err)
	}
	if _, err := state.ReadImage(st.b.Dirs, spec.Key); err == nil {
		t.Error("a bundle's build wrote an image's record")
	}

	// The full set: the same build's key, its packages replayed.
	full, err := st.s.Bundle(true)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(full)
	again, err := Builds{st.b}.Kernel(t.Context(), st.s.At, true)
	if err != nil || again != key {
		t.Fatalf("the full set: %s, %v", again, msg.NamesOf(err))
	}
	specs = bundleSpecs(st.f)
	if len(specs) != 2 || specs[1].Key != spec.Key || !slices.Equal(specs[1].Recipe.Steps[4].Args, []string{"bundle", st.s.At, "full"}) {
		t.Errorf("the full set's build: %+v", specs[1:])
	}
	if len(st.f.PackagesSent) == 0 {
		t.Error("the full set's build didn't replay its packages")
	}
	if fi, err := os.Lstat(st.b.Dirs.KernelFile(key, paths.KernelFullFile)); err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("the full set: %v, %v", fi, err)
	}
}

// FullSet builds a kept bundle's full set from the bundle's own snapshot
// when it lacks one, and only then: a full set kept already is checked,
// not built again, and one whose disk head isn't zeroes is refused. A
// bundle with no record has nothing to build it from.
func TestFullSet(t *testing.T) {
	st := newSlimTest(t)
	files, err := st.s.Bundle(false)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(files)
	key, err := Builds{st.b}.Kernel(t.Context(), st.s.At, false)
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if err := (Builds{st.b}).FullSet(t.Context(), "0123456789ab"); err == nil {
		t.Error("a bundle with no record")
	}
	full, err := st.s.Bundle(true)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(full)
	if err := (Builds{st.b}).FullSet(t.Context(), key); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if n := len(bundleSpecs(st.f)); n != 2 {
		t.Errorf("%d bundle builds, want 2", n)
	}
	if err := (Builds{st.b}).FullSet(t.Context(), key); err != nil || len(bundleSpecs(st.f)) != 2 {
		t.Errorf("a kept full set: %v, %d builds", msg.NamesOf(err), len(bundleSpecs(st.f)))
	}
	path := st.b.Dirs.KernelFile(key, paths.KernelFullFile)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // G304: the test's own data folder
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("not zero"), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// Damaged: named, for the user to delete, and devvm update's check
	// finds it too. Deleted: built again.
	if err := (Builds{st.b}).FullSet(t.Context(), key); msg.IDOf(err) != "kernel_full_set_damaged" || !strings.Contains(msg.NamesOf(err), "file="+path+" ") {
		t.Errorf("a full set whose head isn't zeroes: %v", msg.NamesOf(err))
	}
	if err := kernel.Sound(st.b.Dirs, key, runtime.GOARCH); err == nil {
		t.Error("Sound passed a damaged full set")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := (Builds{st.b}).FullSet(t.Context(), key); err != nil || len(bundleSpecs(st.f)) != 3 {
		t.Errorf("a deleted full set: %v, %d builds", msg.NamesOf(err), len(bundleSpecs(st.f)))
	}
	if err := kernel.Sound(st.b.Dirs, key, runtime.GOARCH); err != nil {
		t.Errorf("the full set built again isn't sound: %v", err)
	}
}

// A bundle whose key this devvm's recipe no longer gives, as an upgrade
// changed a bundle file, gets no full set: its build would give another
// bundle, so FullSet says so before it builds anything.
func TestFullSetUnbuildable(t *testing.T) {
	st := newSlimTest(t)
	files, err := st.s.Bundle(false)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(files)
	key, err := Builds{st.b}.Kernel(t.Context(), st.s.At, false)
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	// The bundle as an older devvm kept it: under another key.
	const old = "0123456789ab"
	if err := os.Rename(st.b.Dirs.Kernel(key), st.b.Dirs.Kernel(old)); err != nil {
		t.Fatal(err)
	}
	rec := st.b.Dirs.KernelFile(old, paths.KernelRecordFile)
	data, err := os.ReadFile(rec) //nolint:gosec // G304: the test's own data folder
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec, []byte(strings.Replace(string(data), "key "+key, "key "+old, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	n := len(bundleSpecs(st.f))
	if ok, err := (Builds{st.b}).FullSetBuildable(old); ok || err != nil {
		t.Errorf("FullSetBuildable: %v, %v", ok, err)
	}
	if ok, err := (Builds{st.b}).FullSetBuildable(key + "x"); ok || err == nil {
		t.Errorf("FullSetBuildable of a bundle with no record: %v, %v", ok, err)
	}
	err = (Builds{st.b}).FullSet(t.Context(), old)
	if msg.IDOf(err) != "kernel_full_set_unbuildable" {
		t.Errorf("got %v", msg.NamesOf(err))
	}
	if got := len(bundleSpecs(st.f)); got != n {
		t.Errorf("built %d bundles", got-n)
	}
}

// A bundle's build alone stops before anything is built when the
// snapshot doesn't pin, or the build fails, keeping no bundle and no
// packages; one whose build VM a build that didn't finish left is
// deleted first.
func TestKernelBuildFails(t *testing.T) {
	st := newSlimTest(t)
	st.snaps.err = errors.New("no snapshot")
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); err == nil || slices.Contains(st.f.Methods(), "BuildImage") {
		t.Errorf("no snapshot: %v, %q", err, st.f.Methods())
	}
	st.snaps.err = nil
	files, err := st.s.Bundle(false)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(files)
	st.f.Errs = map[string]error{"BuildImage": errors.New("the build failed")}
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); err == nil {
		t.Error("a failed build")
	}
	if entries, _ := os.ReadDir(st.b.Dirs.Kernels()); len(entries) != 0 {
		t.Errorf("kept %v", entries)
	}
	st.f.Errs = nil
	// A build VM a build that didn't finish left, as an image without a
	// record: deleted before the build.
	spec := bundleSpecs(st.f)
	key := spec[len(spec)-1].Key
	st.f.ImageKeys = append(st.f.ImageKeys, key)
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !slices.Contains(st.f.Methods(), "DeleteImage") {
		t.Errorf("the leftover wasn't deleted: %q", st.f.Methods())
	}
}

// A bundle's build alone stops before its build VM starts when your CA
// folder is refused, and when the build VM a build that didn't finish
// left can't be deleted. The full set's build that fails keeps no full
// set, and a slim layer that needs it isn't built, nor one whose bundle's
// features can't be read.
func TestKernelBuildStops(t *testing.T) {
	st := newSlimTest(t)
	files, err := st.s.Bundle(false)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(files)
	built := func() int { return len(bundleSpecs(st.f)) }
	if err := os.MkdirAll(st.b.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), st.b.Dirs.TrustedCAs()); err != nil {
		t.Fatal(err)
	}
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); msg.IDOf(err) != "ca_folder_link" || built() != 0 {
		t.Errorf("a CA folder that's a link: %v, %d builds", msg.NamesOf(err), built())
	}
	if err := os.Remove(st.b.Dirs.TrustedCAs()); err != nil {
		t.Fatal(err)
	}
	key, err := Builds{st.b}.Kernel(t.Context(), st.s.At, false)
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	spec := bundleSpecs(st.f)[0]
	st.f.ImageKeys = append(st.f.ImageKeys, spec.Key)
	st.f.Errs = map[string]error{"DeleteImage": errors.New("in use")}
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); err == nil || built() != 1 {
		t.Errorf("a leftover that can't be deleted: %v, %d builds", err, built())
	}
	st.f.ImageKeys, st.f.Errs = nil, map[string]error{"BuildImage": errors.New("the build failed")}
	if err := (Builds{st.b}).FullSet(t.Context(), key); err == nil {
		t.Error("a full set whose build failed")
	}
	if _, err := os.Stat(st.b.Dirs.KernelFile(key, paths.KernelFullFile)); err == nil {
		t.Error("kept the full set of a build that failed")
	}
	st.f.Errs = nil
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	rec, ok := kernel.Current(st.b.Dirs)
	if !ok {
		t.Fatal("no current bundle")
	}
	write(t, filepath.Join(st.b.Dirs.Layers(), "sound.sh"), "#!/bin/bash\n# devvm-kernel: CONFIG_SND_DUMMY\n")
	st.f.Errs = map[string]error{"BuildImage": errors.New("the build failed")}
	n := len(st.f.Calls())
	if err := (Builds{st.b}).Build(t.Context(), "sound"); err == nil || kernel.HasFullSet(st.b.Dirs, rec.Key) {
		t.Errorf("a layer whose full set's build failed: %v", err)
	}
	for _, c := range st.f.Calls()[n:] {
		if c.Method != "BuildImage" || len(c.Args) == 0 {
			continue
		}
		if s, ok := c.Args[0].(backend.ImageSpec); ok && !s.Bundle {
			t.Errorf("built the layer %s", s.Image)
		}
	}
	// A bundle whose features can't be read: no layer that declares an
	// option is built on it.
	st.f.Errs = nil
	if err := os.Remove(st.b.Dirs.KernelFile(rec.Key, paths.KernelConfigFile)); err != nil {
		t.Fatal(err)
	}
	n = len(bundleSpecs(st.f))
	if err := (Builds{st.b}).Build(t.Context(), "sound"); err == nil || len(bundleSpecs(st.f)) != n {
		t.Errorf("a bundle whose features can't be read: %v", err)
	}
}

// The daily check reads the archive a test build names, else the mirror
// config.toml sets, else Ubuntu's own for this machine.
func TestKernelChecker(t *testing.T) {
	b, _ := testEnv(t)
	c, err := Archive{b}.KernelChecker()
	if err != nil || c.Archive != "" || c.Finder == nil {
		t.Errorf("Ubuntu's: %+v, %v", c, err)
	}
	write(t, b.Dirs.ConfigFile(), "ubuntu-mirror = \"https://mirror.example/ubuntu\"\n")
	if c, err := (Archive{b}).KernelChecker(); err != nil || c.Archive != "https://mirror.example/ubuntu" {
		t.Errorf("the mirror: %+v, %v", c, err)
	}
	b.ArchiveURL = "file:///archive"
	if c, err := (Archive{b}).KernelChecker(); err != nil || c.Archive != "file:///archive" {
		t.Errorf("a test build's: %+v, %v", c, err)
	}
	write(t, b.Dirs.ConfigFile(), "ubuntu-mirror = 3\n")
	if _, err := (Archive{b}).KernelChecker(); err == nil {
		t.Error("a config.toml devvm can't read")
	}
}

// Ubuntu's archive, as the kernel's check and the snapshots reach it,
// trusts your CAs, as a company's TLS proxy needs, and a CA folder devvm
// refuses stops the check.
func TestArchiveTrustsYourCAs(t *testing.T) {
	b, _ := testEnv(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	write(t, filepath.Join(b.Dirs.TrustedCAs(), "company.pem"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	f, err := Archive{b}.finder()
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		t.Fatalf("a server your CA signed: %v", err)
	}
	_ = resp.Body.Close()
	if err := os.RemoveAll(b.Dirs.TrustedCAs()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), b.Dirs.TrustedCAs()); err != nil {
		t.Fatal(err)
	}
	if _, err := (Archive{b}).KernelChecker(); msg.IDOf(err) != "ca_folder_link" {
		t.Errorf("a CA folder that's a link: %v", msg.NamesOf(err))
	}
}

// A slim layer's devvm-kernel lines are checked against the current
// bundle before it builds: an option the subset has, or that's built in,
// needs nothing more; one only the full set has gets the full set built
// first, from the bundle's own snapshot; one the kernel doesn't build,
// and a line that isn't a declaration, are refused before anything of the
// layer's is built. Its recipe ends with the check that it left nothing
// of the kernel's in the image, which a legacy layer's doesn't.
func TestBuildSlimLayerKernel(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	rec, ok := kernel.Current(st.b.Dirs)
	if !ok {
		t.Fatal("no current bundle")
	}
	full, err := st.s.Bundle(true)
	if err != nil {
		t.Fatal(err)
	}
	st.f.SlimOut = buildtest.BundleOut(full)
	layers := st.b.Dirs.Layers()
	// In order: the second layer that needs the full set finds it built,
	// and a layer on one that needs it boots it too.
	for _, c := range []struct {
		name, script string
		id           string // the refusal's, or "" for none
		fullSet      bool   // built first
		boots        bool   // the build VM boots the full set
	}{
		{"wg", "#!/bin/bash\n# devvm-kernel: CONFIG_WIREGUARD CONFIG_TUN\necho wg\n", "", false, false},
		{"plain", "#!/bin/bash\necho plain\n", "", false, false},
		{"bad", "#!/bin/bash\n# devvm-kernel: wireguard\n", "layer_kernel_declaration_bad", false, false},
		{"btrfs", "#!/bin/bash\n# devvm-kernel: CONFIG_BTRFS_FS\n", "layer_kernel_feature_missing", false, false},
		{"sound", "#!/bin/bash\n# devvm-kernel: CONFIG_SND_DUMMY\n", "", true, true},
		{"sound2", "#!/bin/bash\n# devvm-kernel: CONFIG_SND_DUMMY\necho again\n", "", false, true},
		{"sound+plain", "", "", false, true},
	} {
		name := c.name
		if c.script != "" {
			write(t, filepath.Join(layers, name+".sh"), c.script)
		}
		n := len(st.f.Calls())
		err := (Builds{st.b}).Build(t.Context(), image.Name(name))
		if msg.IDOf(err) != c.id || c.id == "" && err != nil {
			t.Errorf("%s: %v, want %q", name, msg.NamesOf(err), c.id)
		}
		var built []backend.ImageSpec
		for _, call := range st.f.Calls()[n:] {
			if call.Method != "BuildImage" || len(call.Args) == 0 {
				continue
			}
			if s, ok := call.Args[0].(backend.ImageSpec); ok {
				built = append(built, s)
			}
		}
		if c.id != "" {
			if len(built) != 0 {
				t.Errorf("%s: built %d images", name, len(built))
			}
			continue
		}
		if got := len(built) == 2 && built[0].Bundle; got != c.fullSet {
			t.Errorf("%s: built the full set %v, want %v (%d images)", name, got, c.fullSet, len(built))
		}
		layer := built[len(built)-1]
		steps := layer.Recipe.Steps
		if check := steps[len(steps)-2]; check.Name != backend.SlimLayerCheck || !check.Root {
			t.Errorf("%s: its step before the seal %s", name, check.Name)
		}
		if last := steps[len(steps)-1]; !backend.LayerSeal(last) || !last.Root {
			t.Errorf("%s: its last step %s %q, not the seal", name, last.Name, last.Args)
		}
		if want := (backend.Kernel{Bundle: rec.Key, Full: c.boots}); layer.Kernel != want {
			t.Errorf("%s: its build VM boots %+v, want %+v", name, layer.Kernel, want)
		}
	}
	if _, err := os.Stat(st.b.Dirs.KernelFile(rec.Key, paths.KernelFullFile)); err != nil {
		t.Errorf("the full set: %v", err)
	}
	// A legacy layer: no check of its own.
	b, _ := testEnv(t)
	write(t, filepath.Join(b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\n# devvm-kernel: CONFIG_WIREGUARD\n")
	plans, err := b.plan(inputs{}, "wg")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range plans[1].Recipe.Steps {
		if s.Name == backend.SlimLayerCheck || backend.LayerSeal(s) {
			t.Errorf("a legacy layer's recipe has the slim step %s", s.Name)
		}
	}
}

// FullFor asks for the full set when any layer of an image declares an
// option only it builds, and asks nothing of base, of a layer that isn't
// there or whose lines don't read, or of a bundle whose features don't.
// A slim layer's build with no current kernel is refused before anything
// builds.
func TestFullFor(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	rec, ok := kernel.Current(st.b.Dirs)
	if !ok {
		t.Fatal("no current bundle")
	}
	layers := st.b.Dirs.Layers()
	write(t, filepath.Join(layers, "sound.sh"), "#!/bin/bash\n# devvm-kernel: CONFIG_SND_DUMMY\n")
	write(t, filepath.Join(layers, "wg.sh"), "#!/bin/bash\n# devvm-kernel: CONFIG_WIREGUARD\n")
	write(t, filepath.Join(layers, "bad.sh"), "#!/bin/bash\n# devvm-kernel: wireguard\n")
	for _, c := range []struct {
		name, bundle string
		want         bool
	}{
		{"base", rec.Key, false},
		{"wg", rec.Key, false},
		{"sound", rec.Key, true},
		{"wg+sound", rec.Key, true},
		{"bad+wg", rec.Key, false},
		{"gone+wg", rec.Key, false},
		{"sound", "ffffffffffff", false},
	} {
		if got := FullFor(st.b, image.Name(c.name), c.bundle); got != c.want {
			t.Errorf("%s on %s: %v, want %v", c.name, c.bundle, got, c.want)
		}
	}
	// A current bundle that's gone names its folder, which devvm update
	// builds again, as a rebuild of base leaves the pin as it is.
	if err := os.Rename(st.b.Dirs.Kernel(rec.Key), st.b.Dirs.Kernel(rec.Key)+".x"); err != nil {
		t.Fatal(err)
	}
	if err := (Builds{st.b}).Build(t.Context(), "wg"); msg.IDOf(err) != "kernel_bundle_damaged" || !strings.Contains(msg.NamesOf(err), "folder="+st.b.Dirs.Kernel(rec.Key)+" ") {
		t.Errorf("a current bundle that's gone: %v", msg.NamesOf(err))
	}
	if err := os.Rename(st.b.Dirs.Kernel(rec.Key)+".x", st.b.Dirs.Kernel(rec.Key)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(st.b.Dirs.KernelPin()); err != nil {
		t.Fatal(err)
	}
	if err := (Builds{st.b}).Build(t.Context(), "wg"); msg.NamesOf(err) != "kernel_none image=base" {
		t.Errorf("no current kernel: %v", msg.NamesOf(err))
	}
}

// A bundle's build alone that gives back a base's root, or no full set
// when it was asked for one, is refused, and nothing is kept.
func TestKernelBuildRefused(t *testing.T) {
	for name, c := range map[string]struct {
		full  bool
		files func(map[string][]byte)
	}{
		"a root":     {false, func(f map[string][]byte) { f["root.erofs"] = buildtest.Erofs("devvm-root", 4) }},
		"no full":    {true, func(f map[string][]byte) { delete(f, "modules-full.erofs") }},
		"a template": {false, func(f map[string][]byte) { f["template.raw"] = buildtest.Erofs("devvm-disk", 1) }},
	} {
		t.Run(name, func(t *testing.T) {
			st := newSlimTest(t)
			files, err := st.s.Bundle(c.full)
			if err != nil {
				t.Fatal(err)
			}
			c.files(files)
			st.f.SlimOut = buildtest.BundleOut(files)
			if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, c.full); msg.IDOf(err) != "slim_refused" {
				t.Errorf("got %v", err)
			}
			if entries, _ := os.ReadDir(st.b.Dirs.Kernels()); len(entries) != 0 {
				t.Errorf("kept %v", entries)
			}
		})
	}
}

// DeleteKernels deletes the bundles and full sets gc found unused, with
// a whole bundle's lock file, but never the current bundle, read again
// under its lock, the one it replaced in the last hour, one made in the
// last hour, nor one whose own lock another devvm holds.
func TestDeleteKernels(t *testing.T) {
	b, _ := testEnv(t)
	const cur, old, held, full, replaced, young, unlocked = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd", "eeeeeeeeeeee", "ffffffffffff", "abababababab"
	then := time.Now().Add(-2 * time.Hour)
	for _, k := range []string{cur, old, held, full, replaced, young, unlocked} {
		write(t, b.Dirs.KernelFile(k, paths.KernelRecordFile), "x")
		write(t, b.Dirs.KernelFile(k, paths.KernelFullFile), "x")
		if k != young {
			for _, p := range []string{b.Dirs.Kernel(k), b.Dirs.KernelFile(k, paths.KernelFullFile)} {
				if err := os.Chtimes(p, then, then); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// replaced was current until a moment ago.
	if err := state.WriteKernelPin(b.Dirs, state.KernelPin{Current: cur, Made: time.Now(), Replaced: replaced}); err != nil {
		t.Fatal(err)
	}
	lock, err := state.ImageLock(b.Dirs, held)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := platform.LockFile(t.Context(), lock, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	oldLock, _ := state.ImageLock(b.Dirs, old)
	write(t, oldLock, "")
	// unlocked's lock file was never made: its bundle goes all the same.
	bundles, fullSets, err := Images{b}.DeleteKernels(t.Context(), kernel.Unused{Bundles: []string{cur, old, held, replaced, young, unlocked}, FullSets: []string{full, cur}})
	if err != nil || bundles != 2 || fullSets != 1 {
		t.Fatalf("DeleteKernels = %d, %d, %v", bundles, fullSets, err)
	}
	switch {
	case !kernel.Gone(b.Dirs, old) || exists(oldLock) || !kernel.Gone(b.Dirs, unlocked):
		t.Error("an unused bundle, or its lock file, stayed")
	case kernel.Gone(b.Dirs, cur) || !kernel.HasFullSet(b.Dirs, cur):
		t.Error("the current bundle, or its full set, went")
	case kernel.Gone(b.Dirs, held):
		t.Error("a bundle whose lock is held went")
	case kernel.Gone(b.Dirs, replaced) || kernel.Gone(b.Dirs, young):
		t.Error("the bundle the current one just replaced, or one made in the last hour, went")
	case kernel.HasFullSet(b.Dirs, full) || kernel.Gone(b.Dirs, full):
		t.Error("the full set stayed, or its bundle went")
	}
}

// DeleteKernels deletes nothing when it can't read the pin under its
// lock, as it can't tell which bundle is current; and a bundle or full
// set it can't delete stops it there, saying how many it deleted.
func TestDeleteKernelsFails(t *testing.T) {
	b, _ := testEnv(t)
	const cur, old, other = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc"
	then := time.Now().Add(-2 * time.Hour)
	for _, k := range []string{cur, old, other} {
		write(t, b.Dirs.KernelFile(k, paths.KernelRecordFile), "x")
		write(t, b.Dirs.KernelFile(k, paths.KernelFullFile), "x")
		for _, p := range []string{b.Dirs.Kernel(k), b.Dirs.KernelFile(k, paths.KernelFullFile)} {
			if err := os.Chtimes(p, then, then); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(t, b.Dirs.KernelPin(), "not a pin")
	u := kernel.Unused{Bundles: []string{old}, FullSets: []string{other}}
	if n, m, err := (Images{b}).DeleteKernels(t.Context(), u); err == nil || n+m != 0 || kernel.Gone(b.Dirs, old) || !kernel.HasFullSet(b.Dirs, other) {
		t.Errorf("a pin it can't read: %d, %d, %v", n, m, err)
	}
	if err := state.WriteKernelPin(b.Dirs, state.KernelPin{Current: cur, Made: then}); err != nil {
		t.Fatal(err)
	}
	// other's folder read-only: its full set can't go, after old went.
	if err := os.Chmod(b.Dirs.Kernel(other), 0o500); err != nil { //nolint:gosec // G302: a folder, read-only to its owner
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(b.Dirs.Kernel(other), 0o700) }) //nolint:gosec // G302: a folder, writable again for its cleanup
	if n, m, err := (Images{b}).DeleteKernels(t.Context(), u); err == nil || n != 1 || m != 0 || !kernel.HasFullSet(b.Dirs, other) {
		t.Errorf("a full set it can't delete: %d, %d, %v", n, m, err)
	}
	// The kernels' folder read-only: no bundle can go.
	if err := os.Chmod(b.Dirs.Kernels(), 0o500); err != nil { //nolint:gosec // G302: a folder, read-only to its owner
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(b.Dirs.Kernels(), 0o700) }) //nolint:gosec // G302: a folder, writable again for its cleanup
	if n, m, err := (Images{b}).DeleteKernels(t.Context(), kernel.Unused{Bundles: []string{other}}); err == nil || n+m != 0 || kernel.Gone(b.Dirs, other) {
		t.Errorf("a bundle it can't delete: %d, %d, %v", n, m, err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
