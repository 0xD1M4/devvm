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
// snapshot, counting its pins.
type fakeSnapshots struct {
	mu   sync.Mutex
	pin  state.SnapshotPin
	err  error
	pins []string // each pin's time
	// showing is the status line shown, when set, which each pin records
	// in shown.
	showing func() (msg.M, bool)
	shown   []string
}

func (f *fakeSnapshots) Snapshot(_ context.Context, at string) (state.SnapshotPin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins = append(f.pins, at)
	if f.showing != nil {
		m, _ := f.showing()
		f.shown = append(f.shown, m.Names())
	}
	p := f.pin
	p.Time = at
	return p, f.err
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
	snaps := &fakeSnapshots{pin: pin}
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
	if rec.Layout != state.SlimLayout || rec.Kernel != bundle.Key() {
		t.Errorf("record: %+v", rec)
	}
	kd := st.b.Dirs.Kernel(bundle.Key())
	want := backend.SlimFiles{
		Template: st.b.Dirs.SlimTemplate(key), Kernel: filepath.Join(kd, "kernel"), Initrd: filepath.Join(kd, "initrd"), Key: key,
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

// devvm rebuild base pins a new snapshot; a pin that can't be read, a
// snapshot service that fails and one that isn't there (the default's,
// at a folder that holds none) stop the build before anything is built.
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
	if len(st.snaps.pins) != 2 || !slices.Equal(st.snaps.shown, []string{"checking_image image=base"}) {
		t.Errorf("pinned %v under %v", st.snaps.pins, st.snaps.shown)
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
		{"one the pin names, dated before the snapshot", func(g map[string]string) { g["./2.InRelease"] = string(stale) }, stale, "packages_refused why=resolute-updates's InRelease isn't the snapshot's"},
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
