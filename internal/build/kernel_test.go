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

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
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
	if set, err := state.ReadPackageSet(st.b.Dirs, spec.Key); err != nil || len(set.Packages) == 0 {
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
// left can't be deleted.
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
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	spec := bundleSpecs(st.f)[0]
	st.f.ImageKeys = append(st.f.ImageKeys, spec.Key)
	st.f.Errs = map[string]error{"DeleteImage": errors.New("in use")}
	if _, err := (Builds{st.b}).Kernel(t.Context(), st.s.At, false); err == nil || built() != 1 {
		t.Errorf("a leftover that can't be deleted: %v, %d builds", err, built())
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
