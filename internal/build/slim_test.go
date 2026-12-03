package build

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// fakeSnapshots is a snapshot service that pins the slim build's
// snapshot, counting its pins, and serves its package lists, counting
// each list it serves; err is every pin's failure, listErr every list's.
type fakeSnapshots struct {
	mu   sync.Mutex
	s    buildtest.Slim
	pin  state.SnapshotPin
	err  error
	pins []string // each pin's time
	// lists is each list it served, by suite and path, and the archives
	// it was asked to try first.
	lists    []string
	archives []string
	listErr  error
	// showing is the status line shown, when set, which each pin records
	// in shown.
	showing func() (msg.M, bool)
	shown   []string
}

func (f *fakeSnapshots) Snapshot(_ context.Context, at string) (state.SnapshotPin, map[string][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins = append(f.pins, at)
	if f.showing != nil {
		m, _ := f.showing()
		f.shown = append(f.shown, m.Names())
	}
	if f.err != nil {
		return state.SnapshotPin{}, nil, f.err
	}
	files := f.s.InReleases()
	p := state.SnapshotPin{Time: at, InRelease: map[string]string{}, Pinned: f.pin.Pinned}
	for suite, b := range files {
		p.InRelease[suite] = sha256Of(b)
	}
	return p, files, nil
}

func (f *fakeSnapshots) SnapshotList(_ context.Context, _ string, r ubuntu.Release, l ubuntu.List, archives []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists, f.archives = append(f.lists, r.Suite+"/"+l.Path), archives
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.s.ListGz(r.Suite), nil
}

// slimTest is testEnv in the slim layout: devvm's own slim/ files, its
// archive key a test key, a snapshot service that pins buildtest's
// snapshot, and a fake backend that gives back buildtest's packages and
// files (out, which a test may change before it builds).
type slimTest struct {
	b     *Env
	f     *backendtest.Fake
	s     buildtest.Slim
	snaps *fakeSnapshots
	out   map[string][]byte
	said  *msg.Recorder // every message it said
}

// testTemplate is the slim tests' template's size.
const testTemplate = 1 << 20

func newSlimTest(t *testing.T) *slimTest {
	t.Helper()
	b, f := testEnv(t)
	root := assetsDir(b)
	repo := filepath.Join("..", "..", "assets", "slim")
	entries, err := os.ReadDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(repo, e.Name())) //nolint:gosec // the repo's own files
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(root, "slim", e.Name()), string(data))
	}
	k := ubuntutest.NewKey()
	write(t, filepath.Join(root, ubuntu.ArchiveKeyring), string(k.Keyring))
	b.Layout, b.templateSize = state.SlimLayout, testTemplate
	s := buildtest.Slim{Key: k, Arch: runtime.GOARCH, At: "20261128T000000Z", Assets: b.Assets, TemplateSize: testTemplate}
	pin, err := s.Snapshot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	snaps := &fakeSnapshots{s: s, pin: pin}
	b.Snapshots, b.SnapshotAt = snaps, s.At
	out, err := s.Files()
	if err != nil {
		t.Fatal(err)
	}
	f.PackagesOut = s.Packages()
	said := &msg.Recorder{}
	fake(b).OnAny = said.Add
	return &slimTest{b: b, f: f, s: s, snaps: snaps, out: out, said: said}
}

// at moves st's snapshot service and the files its builds give back to
// the snapshot of time at, which its next pin pins.
func (st *slimTest) at(t *testing.T, at string) {
	t.Helper()
	st.s.At, st.b.SnapshotAt = at, at
	pin, err := st.s.Snapshot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st.snaps.pin, st.snaps.s = pin, st.s
	if st.out, err = st.s.Files(); err != nil {
		t.Fatal(err)
	}
	st.f.PackagesOut, st.f.SlimOut = st.s.Packages(), st.s.Out(st.out)
}

// build builds base with the files as out has them.
func (st *slimTest) build(t *testing.T) error {
	t.Helper()
	st.f.SlimOut = st.s.Out(st.out)
	return (Builds{st.b}).Build(t.Context(), image.Base)
}

// lastSpec is the spec of the fake's last build.
func lastSpec(t *testing.T, f *backendtest.Fake) backend.ImageSpec {
	t.Helper()
	var spec backend.ImageSpec
	for _, c := range f.Calls() {
		if c.Method == "BuildImage" {
			spec = c.Args[0].(backend.ImageSpec)
		}
	}
	if spec.Key == "" {
		t.Fatal("nothing built")
	}
	return spec
}

// A slim base's recipe: the backend's own steps, then files.sh, apt.sh
// begin, build.sh's sources (the snapshot's address), tools, root (its
// time) and enter, base.sh and the features in the root, build.sh's
// bundle, finish and leave, apt.sh end, then the seal and the image (the
// template's size), every one but those in the root as root.
func TestSlimPlan(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(assetsDir(st.b), "features", "fzf.sh"), "#!/bin/bash\necho fzf\n")
	write(t, st.b.Dirs.Settings(), `{"features": ["fzf", "gone"]}`)
	legacyKey := func() string {
		st.b.Layout = state.LegacyLayout
		defer func() { st.b.Layout = state.SlimLayout }()
		key, err := st.b.Key(image.Base)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	before := legacyKey()
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	spec := lastSpec(t, st.f)
	if key := legacyKey(); key != before {
		t.Errorf("legacy base's key changed with the snapshot: %s, %s", key, before)
	}
	url := ubuntu.SnapshotURL + "/" + st.s.At
	var got []string
	for _, s := range spec.Recipe.Steps {
		got = append(got, strings.Join(append([]string{s.Name}, s.Args...), " ")+map[bool]string{true: " (root)"}[s.Root]+
			map[bool]string{true: " in " + s.Chroot}[s.Chroot != ""])
	}
	want := []string{
		"slim/files.sh (root)", "apt.sh begin (root)", "slim/build.sh sources " + url + " (root)", "slim/build.sh tools (root)",
		"slim/build.sh root " + st.s.At + " (root)", "slim/build.sh enter (root)",
		"base.sh in " + backend.SlimRoot, "fzf.sh in " + backend.SlimRoot,
		"slim/build.sh bundle " + st.s.At + " (root)", "slim/build.sh finish (root)", "slim/build.sh leave " + url + " (root)",
		"apt.sh end (root)", "slim/build.sh seal (root)", "slim/build.sh image 4 (root)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !slices.Contains(st.said.Names(), "unknown_feature feature=gone") {
		t.Errorf("no warning of the feature without a script: %s", st.said.Names())
	}
	// files.sh carries every file of slim/ but itself, and the archive key.
	files := string(spec.Recipe.Steps[0].Data)
	if !strings.Contains(files, "base64 -d | tar -x") || len(files) < 10000 {
		t.Errorf("files.sh's step is %d bytes", len(files))
	}
}

// A slim base's plan, or a slim layer's, missing a file of devvm's that
// its steps carry fails, rather than leaving the step out.
func TestSlimPlanMissingFile(t *testing.T) {
	for _, c := range []struct {
		file string
		img  image.Name
	}{
		{"slim/files.sh", image.Base},
		{ubuntu.ArchiveKeyring, image.Base},
		{backend.SlimBuildScript, image.Base},
		{"layers/base.sh", image.Base},
		{backend.SlimLayerCheck, "wg"},
	} {
		t.Run(c.file, func(t *testing.T) {
			st := newSlimTest(t)
			write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
			if _, err := st.b.Key(c.img); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(assetsDir(st.b), c.file)); err != nil {
				t.Fatal(err)
			}
			if key, err := st.b.Key(c.img); err == nil {
				t.Errorf("%s without %s: %s", c.img, c.file, key)
			}
		})
	}
}

// build.sh and files.sh work in backend.SlimDir, whose root the chroot
// steps run in, and build.sh's snapshot source names the suites the pin
// holds.
func TestSlimScriptsAgree(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "assets", "slim", name)) //nolint:gosec // the repo's own files
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	build, files := read("build.sh"), read("files.sh")
	for _, c := range []struct{ script, want string }{
		{build, "S=${DEVVM_SLIM_TEST:-" + backend.SlimDir + "}\n"},
		{build, "F=$S/files ROOT=$S/root OUT=$S/out\n"},
		{build, `suites="` + strings.Join(ubuntu.SnapshotSuites(), " ") + `"` + "\n"},
		{files, "s=${DEVVM_SLIM_TEST:-" + backend.SlimDir + "}\n"},
	} {
		if !strings.Contains(c.script, c.want) {
			t.Errorf("a script lacks %q", c.want)
		}
	}
	if backend.SlimRoot != backend.SlimDir+"/root" {
		t.Errorf("SlimRoot is %s", backend.SlimRoot)
	}
}

// A slim base's key moves with the snapshot and with each of the slim
// build's files, and the legacy base's doesn't.
func TestSlimKey(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	first, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	p := st.snaps.pin
	p.Time = "20261129T000000Z"
	if err := state.WriteSnapshotPin(st.b.Dirs, p); err != nil {
		t.Fatal(err)
	}
	moved, err := st.b.Key(image.Base)
	if err != nil || moved == first {
		t.Errorf("another snapshot: %s, %v", moved, err)
	}
	write(t, filepath.Join(assetsDir(st.b), "slim", "devvm-init"), "#!/bin/bash\n# changed\n")
	if again, err := st.b.Key(image.Base); err != nil || again == moved {
		t.Errorf("a changed guest file: %s, %v", again, err)
	}
}

// rootAndKey is a slim base's root's key and image key as st's Env works
// them out now.
func rootAndKey(t *testing.T, st *slimTest) (root, key string) {
	t.Helper()
	in, err := st.b.inputs()
	if err != nil {
		t.Fatal(err)
	}
	plans, err := st.b.plan(in, image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if !image.IsKey(plans[0].Root) {
		t.Fatalf("a slim base's root's key: %q", plans[0].Root)
	}
	return plans[0].Root, plans[0].Key()
}

// A slim base's root's key moves with what decides the root's bytes: the
// snapshot, the architecture, a slim file, a feature, the features' order
// and the build's scripts; not with the backend, its build VM's origin
// (the cloud image's pin, base.yaml), the rebuild counter, your CAs or the
// snapshot service's address. Its image key moves with the root's key,
// the backend and the origin's settings for the image (slim.yaml), and
// not with the build VM's.
func TestSlimRootKey(t *testing.T) {
	type moves struct{ root, key bool }
	origin := func() []image.Step {
		return []image.Step{
			{Name: "ubuntu-image", Args: []string{"pin"}, BuildVM: true},
			{Name: "base.yaml", Data: []byte("cpus: 4\n"), BuildVM: true},
			{Name: "slim.yaml", Data: []byte("vmType: vz\n")},
		}
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, st *slimTest)
		want   moves
	}{
		"the snapshot": {func(t *testing.T, st *slimTest) {
			p := st.snaps.pin
			p.Time = "20261129T000000Z"
			if err := state.WriteSnapshotPin(st.b.Dirs, p); err != nil {
				t.Fatal(err)
			}
		}, moves{true, true}},
		"the architecture": {func(_ *testing.T, st *slimTest) {
			st.b.Arch = map[string]string{"arm64": "amd64", "amd64": "arm64"}[runtime.GOARCH]
		}, moves{true, true}},
		"a slim file":         {func(t *testing.T, st *slimTest) { edit(t, filepath.Join(assetsDir(st.b), "slim", "devvm-init")) }, moves{true, true}},
		"the build script":    {func(t *testing.T, st *slimTest) { edit(t, filepath.Join(assetsDir(st.b), "slim", "build.sh")) }, moves{true, true}},
		"base.sh":             {func(t *testing.T, st *slimTest) { edit(t, filepath.Join(assetsDir(st.b), "layers", "base.sh")) }, moves{true, true}},
		"a feature":           {func(t *testing.T, st *slimTest) { saveFeatures(t, st.b.Dirs, []string{"fzf"}) }, moves{true, true}},
		"the features' order": {func(t *testing.T, st *slimTest) { saveFeatures(t, st.b.Dirs, []string{"tools", "fzf"}) }, moves{true, true}},
		"the backend": {func(_ *testing.T, st *slimTest) {
			b := backendtest.New("other", st.f.Caps())
			b.OriginSteps = origin()
			st.b.Backend = b
		}, moves{false, true}},
		"slim.yaml":                        {func(_ *testing.T, st *slimTest) { st.f.OriginSteps[2].Data = []byte("vmType: qemu\n") }, moves{false, true}},
		"the cloud image":                  {func(_ *testing.T, st *slimTest) { st.f.OriginSteps[0].Args = []string{"newer"} }, moves{false, false}},
		"base.yaml":                        {func(_ *testing.T, st *slimTest) { st.f.OriginSteps[1].Data = []byte("cpus: 2\n") }, moves{false, false}},
		"base's counter":                   {func(t *testing.T, st *slimTest) { bump(t, st.b, "fake", "", "base") }, moves{false, false}},
		"a mirror of the snapshot service": {func(_ *testing.T, st *slimTest) { st.b.SnapshotURL = "https://mirror.example/ubuntu" }, moves{false, false}},
		"config.toml's ubuntu-mirror": {func(t *testing.T, st *slimTest) {
			write(t, st.b.Dirs.ConfigFile(), "ubuntu-mirror = \"https://mirror.example/ubuntu\"\n")
		}, moves{false, false}},
		"your CAs": {func(t *testing.T, st *slimTest) {
			write(t, filepath.Join(st.b.Dirs.TrustedCAs(), "corp.pem"), "-----BEGIN CERTIFICATE-----\nx\n-----END CERTIFICATE-----\n")
		}, moves{false, false}},
	} {
		t.Run(name, func(t *testing.T) {
			st := newSlimTest(t)
			for _, f := range []string{"fzf", "tools"} {
				write(t, filepath.Join(assetsDir(st.b), "features", f+".sh"), "#!/bin/bash\necho "+f+"\n")
			}
			saveFeatures(t, st.b.Dirs, []string{"fzf", "tools"})
			st.f.OriginSteps = origin()
			if err := state.WriteSnapshotPin(st.b.Dirs, st.snaps.pin); err != nil {
				t.Fatal(err)
			}
			root, key := rootAndKey(t, st)
			c.change(t, st)
			root2, key2 := rootAndKey(t, st)
			if got := (moves{root2 != root, key2 != key}); got != c.want {
				t.Errorf("moved %+v, want %+v", got, c.want)
			}
		})
	}
}

// A slim base's build pins the snapshot once, says so, keeps its root and
// template in its folder and its kernel bundle in the bundle's, each
// read-only, gives the backend the template, kernel and initrd, and
// records the bundle's key and the slim layout.
func TestBuildSlim(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.snaps.pins, []string{st.s.At}) || !slices.Contains(st.said.Names(), "snapshot_pinned time="+st.s.At) {
		t.Errorf("pinned %v: %s", st.snaps.pins, st.said.Names())
	}
	key, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	rec := record(t, st.b, key)
	bundle, err := image.NewBundle(st.b.Assets, buildtest.PackageVersion, runtime.GOARCH, st.s.At, buildtest.Busybox)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := rootAndKey(t, st)
	rootSum, _, err := hashFile(st.b.Dirs.SlimRoot(key))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Layout != state.SlimLayout || rec.Kernel != bundle.Key() || rec.Root != root || rec.RootSHA256 != rootSum ||
		rec.Source == nil || rec.Source.Build == nil || rec.Source.Build.CloudImage != st.f.Built.Origin {
		t.Errorf("record: %+v, its source %+v", rec, rec.Source)
	}
	if spec := lastSpec(t, st.f); spec.Root != root {
		t.Errorf("the spec's root key %q, want %q", spec.Root, root)
	}
	kd := st.b.Dirs.Kernel(bundle.Key())
	want := backend.SlimFiles{
		Template: st.b.Dirs.SlimTemplate(key), Kernel: filepath.Join(kd, "kernel"), Initrd: filepath.Join(kd, "initrd"), Key: key, Root: root,
	}
	if st.f.SlimFiles != want {
		t.Errorf("gave the backend %+v, want %+v", st.f.SlimFiles, want)
	}
	for _, p := range []string{
		st.b.Dirs.SlimRoot(key), want.Template, want.Kernel, want.Initrd, filepath.Join(kd, "modules.erofs"),
		filepath.Join(kd, "config"), filepath.Join(kd, "modules.map"), filepath.Join(kd, "bundle.txt"),
	} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o444 {
			t.Errorf("%s: %v, %v", p, fi, err)
		}
	}
	if fi, err := os.Stat(want.Template); err != nil || fi.Size() != testTemplate {
		t.Errorf("the template: %v, %v", fi, err)
	}
	if set, err := state.ReadPackageSet(st.b.Dirs, key); err != nil || len(set.Packages) != 7 {
		t.Errorf("the package set: %+v, %v", set, err)
	}
	// The first slim base's bundle is current.
	if pin, err := state.ReadKernelPin(st.b.Dirs); err != nil || pin.Current != bundle.Key() || pin.Snapshot != st.s.At || pin.Made.IsZero() {
		t.Errorf("the current kernel: %+v, %v", pin, err)
	}
	// Built: nothing more is pinned or built.
	n := len(st.f.Calls())
	if err := st.build(t); err != nil || len(st.snaps.pins) != 1 || slices.ContainsFunc(st.f.Calls()[n:], func(c backendtest.Call) bool {
		return c.Method == "BuildImage"
	}) {
		t.Errorf("built again: %v, pinned %v", err, st.snaps.pins)
	}
}

// A slim base's build makes its bundle current only when none is: a
// newer kernel is devvm update's to make current, and a base built since
// doesn't take its VMs back to its own. A pin it can't read fails the
// build and is left as it is, as it can't tell whether one is current.
func TestBuildSlimKeepsCurrentKernel(t *testing.T) {
	st := newSlimTest(t)
	write(t, st.b.Dirs.KernelPin(), "not a pin")
	if err := st.build(t); err == nil {
		t.Error("a pin it can't read")
	}
	if data, err := os.ReadFile(st.b.Dirs.KernelPin()); err != nil || string(data) != "not a pin" {
		t.Errorf("the pin it can't read: %q, %v", data, err)
	}
	if err := state.WriteKernelPin(st.b.Dirs, state.KernelPin{Current: "cccccccccccc"}); err != nil {
		t.Fatal(err)
	}
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	if pin, err := state.ReadKernelPin(st.b.Dirs); err != nil || pin.Current != "cccccccccccc" {
		t.Errorf("the current kernel: %+v, %v", pin, err)
	}
}

// Another build of a slim base's key replays its packages, which the
// bundle's .deb files must be among, and keeps the bundle it has.
func TestBuildSlimReplays(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	key, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if err := (Images{st.b}).DeleteKey(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	st.f.PackagesOut = nil
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	if sent := untar(t, st.f.PackagesSent); !strings.Contains(sent["in/Packages"], "linux-image-unsigned-") {
		t.Errorf("not replayed: %v", slices.Collect(maps.Keys(sent)))
	}
	if rec := record(t, st.b, key); rec.Kernel == "" {
		t.Errorf("record: %+v", rec)
	}
	// Another bundle under the kept one's key is refused, naming the kept
	// one's folder, not booted in its place, and the kept one stays as it
	// was.
	kd := st.b.Dirs.Kernel(record(t, st.b, key).Kernel)
	kept, err := os.ReadFile(filepath.Join(kd, "initrd")) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if err := (Images{st.b}).DeleteKey(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("another initrd"))
	_ = zw.Close()
	initrd := st.out["initrd"]
	st.out["initrd"] = gz.Bytes()
	if err := st.build(t); msg.NamesOf(err) != "slim_bundle_differs dir="+kd+" file=initrd" {
		t.Errorf("another bundle under the same key: %v", msg.NamesOf(err))
	}
	if b, err := os.ReadFile(filepath.Join(kd, "initrd")); err != nil || !bytes.Equal(b, kept) { //nolint:gosec // G304: the test's own folder
		t.Errorf("the kept initrd changed: %v", err)
	}
	// A kept folder without its record is refused the same way, never
	// with the rename's own error.
	st.out["initrd"] = initrd
	if err := os.Remove(filepath.Join(kd, "bundle.txt")); err != nil {
		t.Fatal(err)
	}
	if err := st.build(t); msg.NamesOf(err) != "slim_bundle_differs dir="+kd+" file=bundle.txt" {
		t.Errorf("a kept bundle without its record: %v", msg.NamesOf(err))
	}
	// A file where the folder goes is the rename's own failure, not
	// another bundle.
	if err := os.RemoveAll(kd); err != nil {
		t.Fatal(err)
	}
	write(t, kd, "not a bundle")
	if err := st.build(t); err == nil || msg.IDOf(err) == "slim_bundle_differs" {
		t.Errorf("a file in the bundle's place: %v", msg.NamesOf(err))
	}
}

// devvm rebuild base pins a new snapshot, from the snapshot service under
// its status line, and a snapshot it has checked already from its store,
// asking the service nothing; a pin that can't be read, a snapshot
// service that fails and one that isn't there (the default's, at a
// folder that holds none) stop the build before anything is built.
func TestSlimSnapshotPins(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	st.b.Force = true
	st.snaps.showing = fake(st.b).Showing
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	if len(st.snaps.pins) != 1 || len(st.snaps.shown) != 0 {
		t.Errorf("the same snapshot: pinned %v under %v", st.snaps.pins, st.snaps.shown)
	}
	st.at(t, "20261129T000000Z")
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	if len(st.snaps.pins) != 2 || !slices.Equal(st.snaps.shown, []string{"checking_image image=base"}) {
		t.Errorf("a newer snapshot: pinned %v under %v", st.snaps.pins, st.snaps.shown)
	}
	for name, setUp := range map[string]func(*slimTest){
		"a corrupt pin": func(st *slimTest) { write(t, st.b.Dirs.SnapshotPin(), "{}") },
		"a failure":     func(st *slimTest) { st.snaps.err = msg.SnapshotUnreachable("x") },
		"none there": func(st *slimTest) {
			st.b.Snapshots, st.b.SnapshotURL = nil, "file://"+t.TempDir()
		},
	} {
		st := newSlimTest(t)
		setUp(st)
		if err := st.build(t); err == nil {
			t.Errorf("%s: built", name)
		}
		if slices.ContainsFunc(st.f.Calls(), func(c backendtest.Call) bool { return c.Method == "BuildImage" }) {
			t.Errorf("%s: built anyway", name)
		}
	}
}

// devvm rebuild on the slim layout deletes what it leaves stale children
// first: a build that didn't finish, as a refused slim layer's is, before
// the old base it may be built on.
func TestSlimRebuildChildrenFirst(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	old, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	st.f.ImageKeys = append(st.f.ImageKeys, "000000000000")
	st.b.Force = true
	st.at(t, "20261129T000000Z")
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	for _, c := range st.f.Calls() {
		if c.Method == "DeleteImage" {
			deleted = append(deleted, c.Args[0].(string))
		}
	}
	if want := []string{"000000000000", old}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %q, want %q", deleted, want)
	}
}

// devvm rebuild base on the slim layout pins a newer snapshot, which moves
// its root's key, and bumps no rebuild counter, as a slim base has none;
// at the snapshot it has, it builds nothing new.
func TestSlimRebuildPinsOnly(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	old, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	st.b.Force = true
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	if now, err := st.b.Key(image.Base); err != nil || now != old {
		t.Errorf("the same snapshot: %s, then %s, %v", old, now, err)
	}
	if !slices.Contains(st.said.Names(), "rebuild_base_current") {
		t.Errorf("a rebuild that builds nothing new said %q", st.said.Names())
	}
	// At the same snapshot it still mends what it can: a kernel that isn't
	// current any more is made current again, and a base that isn't built
	// is built.
	if err := os.Remove(st.b.Dirs.KernelPin()); err != nil {
		t.Fatal(err)
	}
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	if pin, err := state.ReadKernelPin(st.b.Dirs); err != nil || pin.Current == "" {
		t.Errorf("the current kernel after a same-snapshot rebuild: %+v, %v", pin, err)
	}
	if err := (Images{st.b}).DeleteKey(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	n := len(st.f.Calls())
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(st.f.Calls()[n:], func(c backendtest.Call) bool { return c.Method == "BuildImage" }) {
		t.Error("a base that isn't built wasn't built")
	}
	st.at(t, "20261129T000000Z")
	if err := (Builds{st.b}).Rebuild(t.Context(), image.Base); err != nil {
		t.Fatal(err)
	}
	if now, err := st.b.Key(image.Base); err != nil || now == old {
		t.Errorf("a newer snapshot: %s, then %s, %v", old, now, err)
	}
	if r, err := state.ReadRebuilds(st.b.Dirs); err != nil || r.Counter("fake", "", "base") != "" {
		t.Errorf("base's counter: %q, %v", r.Counter("fake", "", "base"), err)
	}
}

// A slim base's rebuild with a layer built on it, without --force: within
// the hour its key doesn't move, so it says nothing of the layer and asks
// nothing; at a newer snapshot it says what it replaces and asks, and a
// refusal pins nothing, so base's key stays as it was.
func TestSlimRebuildAsksOnlyForANewBase(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	st.f.SlimOut = st.s.Out(st.out)
	builds := Builds{st.b}
	if err := builds.Build(t.Context(), "wg"); err != nil {
		t.Fatal(err)
	}
	old, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	ui := fake(st.b)
	ui.Terminal = false
	// It looks for the image and pins under a status line.
	var off []string
	st.f.OnCall = func(method string) {
		if _, on := ui.Showing(); !on {
			off = append(off, method)
		}
	}
	n := len(st.said.Names())
	if err := builds.Rebuild(t.Context(), image.Base); err != nil {
		t.Fatalf("the same snapshot: %v", msg.NamesOf(err))
	}
	if len(off) > 0 {
		t.Errorf("the same snapshot called %q off a status line", off)
	}
	st.f.OnCall = nil
	// Whether names, said since n, has one named name.
	has := func(names []string, name string) bool {
		return slices.ContainsFunc(names, func(s string) bool { return strings.Fields(s)[0] == name })
	}
	said := st.said.Names()[n:]
	if has(said, "rebuild_replaces") || has(said, "continue") || !has(said, "rebuild_base_current") {
		t.Errorf("the same snapshot said %q", said)
	}
	st.at(t, "20261129T000000Z")
	n = len(st.said.Names())
	err = builds.Rebuild(t.Context(), image.Base)
	if !strings.HasPrefix(msg.NamesOf(err), "no_input") {
		t.Errorf("a newer snapshot without a terminal: %q", msg.NamesOf(err))
	}
	if said := st.said.Names()[n:]; !has(said, "rebuild_replaces") || has(said, "snapshot_pinned") {
		t.Errorf("a newer snapshot said %q", said)
	}
	if now, err := st.b.Key(image.Base); err != nil || now != old {
		t.Errorf("base's key after a refusal: %s, then %s, %v", old, now, err)
	}
}

// A slim layer records its base's root's SHA-256, and is refused, naming
// it, once base of the same key has a root of other bytes: its disk was
// made over the first.
func TestSlimLayerOnItsRoot(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	st.f.SlimOut = st.s.Out(st.out)
	builds := Builds{st.b}
	if err := builds.Build(t.Context(), "wg"); err != nil {
		t.Fatal(err)
	}
	c, err := st.b.Chain("wg")
	if err != nil {
		t.Fatal(err)
	}
	base, layer := record(t, st.b, c[0].Key), record(t, st.b, c.Key())
	if base.RootSHA256 == "" || layer.RootSHA256 != base.RootSHA256 || layer.Root != "" {
		t.Fatalf("base's %q, the layer's %q (root %q)", base.RootSHA256, layer.RootSHA256, layer.Root)
	}
	if err := builds.Build(t.Context(), "wg"); err != nil {
		t.Errorf("built on its root: %v", err)
	}
	base.RootSHA256 = strings.Repeat("0", 64)
	if err := state.WriteImage(st.b.Dirs, c[0].Key, base); err != nil {
		t.Fatal(err)
	}
	if err := builds.Build(t.Context(), "wg"); msg.NamesOf(err) != "slim_root_changed image=wg key="+c.Key() {
		t.Errorf("on other bytes: %v", msg.NamesOf(err))
	}
}

// A built slim layer whose base's record is missing or damaged isn't
// checked against base's root, as building base again in its place is
// refused while the layer's image boots it: the layer goes on as it was,
// with nothing built, rather than failing on the record's error.
func TestSlimLayerBaseRecordLost(t *testing.T) {
	for name, lose := range map[string]func(t *testing.T, path string){
		"missing": func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
		"damaged": func(t *testing.T, path string) { write(t, path, "{") },
	} {
		t.Run(name, func(t *testing.T) {
			st := newSlimTest(t)
			write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
			st.f.SlimOut = st.s.Out(st.out)
			builds := Builds{st.b}
			if err := builds.Build(t.Context(), "wg"); err != nil {
				t.Fatal(err)
			}
			chain, err := st.b.Chain("wg")
			if err != nil {
				t.Fatal(err)
			}
			lose(t, st.b.Dirs.ImageRecord(chain[0].Key))
			n := len(st.f.Calls())
			if err := builds.Build(t.Context(), "wg"); err != nil {
				t.Fatalf("Build: %v", msg.NamesOf(err))
			}
			if slices.ContainsFunc(st.f.Calls()[n:], func(c backendtest.Call) bool { return c.Method == "BuildImage" || c.Method == "DeleteImage" }) {
				t.Errorf("built or deleted: %v", st.f.Calls()[n:])
			}
		})
	}
}

// What a slim base's build gives back is refused, and nothing of it kept,
// when a file is missing, twice, another kind or over its cap; when a
// disk has a header in its first 1024 bytes, another label, no room for its
// superblock or doesn't fit its file; when the kernel is compressed or not one; when the initrd
// isn't gzip; and when the bundle's record names another key (one that
// isn't a key, or one devvm's recipe doesn't give), snapshot or
// architecture, or a .deb that base's packages don't hold.
func TestSlimRefused(t *testing.T) {
	qcow2 := func(b []byte) []byte { b = slices.Clone(b); copy(b, "QFI\xfb\x00\x00\x00\x03"); return b }
	vhd := func(b []byte) []byte { b = slices.Clone(b); copy(b, "conectix"); return b }
	rec := func(from, to string) func(map[string][]byte) {
		return func(o map[string][]byte) {
			o["bundle.txt"] = []byte(strings.Replace(string(o["bundle.txt"]), from, to, 1))
		}
	}
	other := "amd64"
	if runtime.GOARCH == "amd64" {
		other = "arm64"
	}
	for _, c := range []struct {
		name   string
		change func(o map[string][]byte)
		want   string // in the refusal
	}{
		{"no root", func(o map[string][]byte) { delete(o, "root.erofs") }, "no root.erofs"},
		{"another file", func(o map[string][]byte) { o["passwd"] = []byte("x") }, "not a file a build gives back"},
		{"a qcow2 root", func(o map[string][]byte) { o["root.erofs"] = qcow2(o["root.erofs"]) }, "first 1024 bytes"},
		{"a VHD modules image", func(o map[string][]byte) { o["modules.erofs"] = vhd(o["modules.erofs"]) }, "first 1024 bytes"},
		{"a root labelled otherwise", func(o map[string][]byte) { o["root.erofs"] = buildtest.Erofs("devvm-mods", 4) }, "label"},
		{"a short root", func(o map[string][]byte) { o["root.erofs"] = buildtest.Erofs("devvm-root", 4)[:4096] }, "doesn't fit"},
		{"a root that isn't EROFS", func(o map[string][]byte) { o["root.erofs"] = make([]byte, 8192) }, "not an EROFS"},
		{"a root shorter than a superblock", func(o map[string][]byte) { o["root.erofs"] = make([]byte, 1100) }, "shorter than an EROFS superblock"},
		{"a qcow2 template", func(o map[string][]byte) { o["template.raw"] = qcow2(template(testTemplate)) }, "first 1024 bytes"},
		{"a template of another size", func(o map[string][]byte) { o["template.raw"] = template(testTemplate / 2) }, "bytes, not"},
		{"a template that isn't ext4", func(o map[string][]byte) { o["template.raw"] = make([]byte, testTemplate) }, "not an ext4"},
		{"a gzip kernel", func(o map[string][]byte) { o["kernel"] = append([]byte{0x1f, 0x8b}, o["kernel"]...) }, "compressed"},
		{"another architecture's kernel", func(o map[string][]byte) { o["kernel"] = buildtest.Kernel(other) }, "not a kernel"},
		{"an initrd that isn't gzip", func(o map[string][]byte) { o["initrd"] = []byte("cpio") }, "gzip"},
		{"an oversized config", func(o map[string][]byte) { o["config"] = make([]byte, 4<<20+1) }, "over"},
		{"another key", rec("key ", "key 0"), "key"},
		{"a key the recipe doesn't give", func(o map[string][]byte) {
			o["bundle.txt"] = regexp.MustCompile(`(?m)^key [0-9a-f]{12}$`).ReplaceAll(o["bundle.txt"], []byte("key 0123456789ab"))
		}, "the bundle's key is 0123456789ab, not "},
		{"another snapshot", rec("snapshot "+"20261128T000000Z", "snapshot 20261129T000000Z"), "snapshot"},
		{"another architecture", rec("arch "+runtime.GOARCH, "arch "+other), "for " + other},
		{"a .deb base doesn't hold", rec("deb busybox-static "+buildtest.Busybox+" ", "deb busybox-static "+buildtest.Busybox+" 0"), "isn't one of base's packages"},
		{"a line it doesn't know", rec("arch ", "kernel x\narch "), "bundle.txt"},
		{"no headers of the kernel's ABI", func(o map[string][]byte) {
			var kept []string
			for _, l := range strings.Split(string(o["bundle.txt"]), "\n") {
				if !strings.HasPrefix(l, "deb linux-headers-7.0.0-44 ") {
					kept = append(kept, l)
				}
			}
			o["bundle.txt"] = []byte(strings.Join(kept, "\n"))
		}, "wasn't made of linux-headers-7.0.0-44"},
		{"another release's package version", rec("release "+buildtest.Release, "release 7.0.0-45-generic"), "isn't release"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newSlimTest(t)
			c.change(st.out)
			err := st.build(t)
			if msg.IDOf(err) != "slim_refused" || !strings.Contains(msg.NamesOf(err), c.want) {
				t.Fatalf("got %v", err)
			}
			key, kerr := st.b.Key(image.Base)
			if kerr != nil {
				t.Fatal(kerr)
			}
			for _, p := range []string{st.b.Dirs.SlimRoot(key), st.b.Dirs.SlimTemplate(key), st.b.Dirs.ImageRecord(key)} {
				if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("kept %s", p)
				}
			}
			if entries, _ := os.ReadDir(st.b.Dirs.Kernels()); len(entries) != 0 {
				t.Errorf("kept a bundle: %v", entries)
			}
			if entries, _ := os.ReadDir(st.b.Dirs.Images()); slices.ContainsFunc(entries, func(e os.DirEntry) bool {
				return strings.HasPrefix(e.Name(), ".slim-")
			}) {
				t.Error("left its folder")
			}
		})
	}
}

// template is a template of size bytes, as the build makes it.
func template(size int) []byte {
	b := make([]byte, size)
	copy(b[1024:], buildtest.Ext4Super("devvm-disk", int64(size)))
	return b
}

// A slim base's recording must give back exactly the InRelease files of
// its snapshot: one of the live archive's, which the same key signs, is
// refused, and so is one twice or one left out; and one the pin names
// that isn't dated as the snapshot's is refused too.
func TestSlimPackagesFromSnapshot(t *testing.T) {
	st := newSlimTest(t)
	given := untar(t, st.f.PackagesOut)
	// The live archive's -updates, listing the same packages, dated an
	// hour later: only its SHA-256 tells it apart.
	lists := map[string][]byte{"main/binary-" + runtime.GOARCH + "/Packages": []byte(given["./12.Packages"])}
	live := st.s.Key.InRelease(ubuntu.Series+"-updates", mustTime(t, "20261127T230000Z"), lists)
	stale := st.s.Key.InRelease(ubuntu.Series+"-updates", mustTime(t, "20261125T000000Z"), lists)
	for _, c := range []struct {
		name   string
		change func(map[string]string)
		pinned []byte // what the pin names for -updates in place of the snapshot's
		want   string // the refusal and its reason
	}{
		{"the live archive's", func(g map[string]string) { g["./2.InRelease"] = string(live) }, nil, "packages_refused why=an InRelease that isn't one of the snapshot"},
		{"one left out", func(g map[string]string) { delete(g, "./1.InRelease"); delete(g, "./11.Packages") }, nil, "packages_lists_missing suite=resolute"},
		{"one twice", func(g map[string]string) { g["./9.InRelease"] = g["./3.InRelease"] }, nil, "packages_refused why=twice"},
		// Refused before the build: the snapshot's files the build VM gets
		// are the pin's, checked as when it was pinned.
		{"one the pin names, dated before the snapshot", func(g map[string]string) { g["./2.InRelease"] = string(stale) }, stale, "snapshot_refused suite=resolute-updates"},
	} {
		pin := st.snaps.pin
		pin.InRelease = maps.Clone(pin.InRelease)
		if c.pinned != nil {
			pin.InRelease[ubuntu.Series+"-updates"] = sumOf(string(c.pinned))
		}
		pin.Time = st.s.At
		if err := state.WriteSnapshotPin(st.b.Dirs, pin); err != nil {
			t.Fatal(err)
		}
		g := maps.Clone(given)
		c.change(g)
		var entries []tarEntry
		for _, name := range slices.Sorted(maps.Keys(g)) {
			entries = append(entries, tarEntry{name: name, data: g[name]})
		}
		st.f.PackagesOut = tarOf(t, entries...)
		if err := st.build(t); !strings.HasPrefix(msg.NamesOf(err), c.want) {
			t.Errorf("%s: %v, want %s", c.name, msg.NamesOf(err), c.want)
		}
	}
}

// The kernel's packages come from Ubuntu's archive where it has them, so
// a package with the snapshot's name and version but other bytes, given
// back with the archive's own entry for it, is refused, and nothing of
// the build is kept: only the snapshot's signed lists say what the bytes
// must be, whichever server gave them.
func TestSlimKernelPackageNotTheSnapshots(t *testing.T) {
	st := newSlimTest(t)
	given := untar(t, st.f.PackagesOut)
	name := "linux-modules-" + buildtest.Release
	was := "a made-up package: " + name + " " + buildtest.PackageVersion + "\n"
	other := "another archive's bytes: " + name + " " + buildtest.PackageVersion + "\n"
	if given["./"+sumOf(was)+".deb"] != was {
		t.Fatalf("no %s in the recording", name)
	}
	delete(given, "./"+sumOf(was)+".deb")
	given["./"+sumOf(other)+".deb"] = other
	entry := regexp.MustCompile(`(?m)^Size: [0-9]+\nSHA256: ` + sumOf(was) + `$`)
	given["./Packages"] = entry.ReplaceAllString(given["./Packages"], "Size: "+strconv.Itoa(len(other))+"\nSHA256: "+sumOf(other))
	st.out["bundle.txt"] = []byte(strings.Replace(string(st.out["bundle.txt"]), sumOf(was), sumOf(other), 1))
	var entries []tarEntry
	for _, n := range slices.Sorted(maps.Keys(given)) {
		entries = append(entries, tarEntry{name: n, data: given[n]})
	}
	st.f.PackagesOut = tarOf(t, entries...)
	err := st.build(t)
	if want := name + " " + buildtest.PackageVersion + "'s SHA-256 isn't in the archive's signed package lists"; msg.IDOf(err) != "packages_refused" ||
		!strings.Contains(msg.NamesOf(err), want) {
		t.Fatalf("got %v, want packages_refused: %s", msg.NamesOf(err), want)
	}
	if entries, _ := os.ReadDir(st.b.Dirs.Kernels()); len(entries) != 0 {
		t.Errorf("kept a bundle: %v", entries)
	}
	key, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(st.b.Dirs.ImageRecord(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("kept base's record: %v", err)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := ubuntu.ParseSnapshotTime(s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
