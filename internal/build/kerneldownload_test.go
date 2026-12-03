package build

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
)

// publishFull publishes a base of d's root as publish does, with its
// bundle's full set, img in its place unless nil.
func (d *dlTest) publishFull(t *testing.T, img []byte) buildtest.Publication {
	t.Helper()
	tag := baseindex.Tag(dlSerial)
	p, err := d.s.Publish(d.root, tag, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, err = p.WithFullSet(tag, img); err != nil {
		t.Fatal(err)
	}
	d.srv.Publish(tag, d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p}))
	return p
}

// dropBundle deletes the kernel bundle with key, as a user may.
func (d *dlTest) dropBundle(t *testing.T, key string) {
	t.Helper()
	dir := d.b.Dirs.Kernel(key)
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a folder, writable for its removal
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}

// The newest published base's kernel bundle for this machine is found,
// and downloaded alone: the record of the root that boots it, then the
// bundle's files, kept as a base's bundle is, and the downloads go. One
// kept already isn't downloaded again.
func TestDownloadKernel(t *testing.T) {
	d := newDLTest(t)
	p := d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	d.dropBundle(t, p.Kernel.Key)
	pk := PublishedKernels{Builds{d.b}}
	k, wanted, err := pk.Newest(t.Context())
	if err != nil || !wanted || !k.OK || k.Kernel.Key != p.Kernel.Key || !pk.On() {
		t.Fatalf("Newest = %+v, %v, %v", k.Kernel, wanted, err)
	}
	// The daily check's look, which shows nothing.
	said := len(d.said.Names())
	if v, err := pk.version(t.Context()); err != nil || v != buildtest.PackageVersion || len(d.said.Names()) != said {
		t.Errorf("version = %q, %v; said %q", v, err, d.said.Names()[said:])
	}
	asked := d.srv.Requests()
	key, err := pk.Download(t.Context(), k)
	if err != nil || key != p.Kernel.Key {
		t.Fatalf("Download = %s, %v", key, err)
	}
	if rec, err := kernel.ReadRecord(d.b.Dirs, key); err != nil || rec.PackageVersion != buildtest.PackageVersion {
		t.Errorf("the bundle: %+v, %v", rec, err)
	}
	if left, _ := os.ReadDir(d.b.Dirs.Downloads()); len(left) != 0 {
		t.Errorf("downloads left: %v", left)
	}
	n := d.srv.Requests()
	if n == asked {
		t.Error("nothing downloaded")
	}
	if _, err := pk.Download(t.Context(), k); err != nil || d.srv.Requests() != n {
		t.Errorf("kept, downloaded again: %v, %d requests", err, d.srv.Requests()-n)
	}
}

// A kernel's download is refused like a base's, its downloads gone, and
// the refusal is said as a fallback to a build; so is downloading turned
// off. A devvm with nothing to download from looks for nothing.
func TestDownloadKernelRefused(t *testing.T) {
	d := newDLTest(t)
	p := d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	d.dropBundle(t, p.Kernel.Key)
	// A later release, as the same serial with another index is refused.
	tag := baseindex.Tag(dlSerial + 1)
	bad, err := d.s.Publish(d.root, tag, func(role string, in map[string][]byte) {
		if role == baseindex.RoleKernel {
			in["initrd"] = []byte("not gzip")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	d.srv.Publish(tag, d.keys.Release(d.s.Index(dlSerial+1, dlExpires, bad), []buildtest.Publication{bad}))
	pk := PublishedKernels{Builds{d.b}}
	k, _, err := pk.Newest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = pk.Download(t.Context(), k)
	var pe *PublishedError
	if !errors.As(err, &pe) || pe.Reason != PublishedRefused {
		t.Fatalf("Download = %v", err)
	}
	if left, _ := os.ReadDir(d.b.Dirs.Downloads()); len(left) != 0 {
		t.Errorf("downloads left: %v", left)
	}
	if err := pk.SayFallback(t.Context(), err); err != nil {
		t.Errorf("SayFallback = %v", err)
	}
	if !slices.ContainsFunc(d.said.Names(), func(s string) bool { return strings.HasPrefix(s, "kernel_download_fallback why=") }) {
		t.Errorf("said %q", d.said.Names())
	}
	write(t, d.b.Dirs.ConfigFile(), "base-download = false\n")
	if _, wanted, err := pk.Newest(t.Context()); !wanted || !errors.As(err, &pe) || pe.Reason != PublishedOff || pk.On() {
		t.Errorf("turned off: %v, %v", wanted, err)
	}
	d.b.BaseURL = ""
	if _, wanted, err := pk.Newest(t.Context()); wanted || err != nil {
		t.Errorf("no BaseURL: %v, %v", wanted, err)
	}
}

// Of the index's kernels, the newest one for this architecture that a
// root on it boots and whose key devvm works out is taken; none is no
// kernel.
func TestPublishedKernelChosen(t *testing.T) {
	d := newDLTest(t)
	pub, err := d.s.Publish(d.root, baseindex.Tag(dlSerial), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		edit func(i *baseindex.Index)
		ok   bool
	}{
		"its own":                     {func(*baseindex.Index) {}, true},
		"another architecture's":      {func(i *baseindex.Index) { i.Kernels[0].Arch = otherArch(i.Kernels[0].Arch) }, false},
		"a key that isn't its fields": {func(i *baseindex.Index) { i.Kernels[0].PackageVersion = "7.0.0-99.99" }, false},
		"no root boots it":            {func(i *baseindex.Index) { i.Roots[0].Kernel = "ffffffffffff" }, false},
	} {
		i := d.s.Index(dlSerial, dlExpires, pub)
		tc.edit(&i)
		k, rec, ok := PublishedBases{d.b}.Kernel(Published{Index: i})
		if ok != tc.ok || ok && (k.Key != pub.Kernel.Key || rec.Role != baseindex.RoleRecord) {
			t.Errorf("%s: %+v, %+v, %v", name, k, rec, ok)
		}
	}
}

// withReporter copies every setting of an Env, its Reporter replaced: a
// field added to Env fails here until withReporter copies it, or this
// test says it's a run's own state.
func TestWithReporter(t *testing.T) {
	runState := map[string]bool{"lookMu": true, "looked": true, "mu": true, "fresh": true, "fellBack": true}
	e := &Env{}
	v := reflect.ValueOf(e).Elem()
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if runState[f.Name] {
			continue
		}
		// A value of its own of each field, not its zero value.
		reflect.NewAt(f.Type, v.Field(i).Addr().UnsafePointer()).Elem().Set(nonZero(t, f.Type))
	}
	r := &msg.Fake{}
	c := reflect.ValueOf(withReporter(e, r)).Elem()
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if runState[f.Name] || f.Name == "Reporter" {
			continue
		}
		got := reflect.NewAt(f.Type, c.Field(i).Addr().UnsafePointer()).Elem()
		if got.IsZero() {
			t.Errorf("withReporter doesn't copy %s", f.Name)
		}
	}
	if withReporter(e, r).Reporter != r {
		t.Error("the Reporter isn't r")
	}
}

// nonZero is a value of type t that isn't its zero value.
func nonZero(t *testing.T, typ reflect.Type) reflect.Value {
	t.Helper()
	v := reflect.New(typ).Elem()
	set := map[reflect.Kind]func(){
		reflect.String:  func() { v.SetString("x") },
		reflect.Bool:    func() { v.SetBool(true) },
		reflect.Int64:   func() { v.SetInt(1) },
		reflect.Map:     func() { v.Set(reflect.MakeMap(typ)) },
		reflect.Func:    func() { v.Set(reflect.MakeFunc(typ, func([]reflect.Value) []reflect.Value { return nil })) },
		reflect.Pointer: func() { v.Set(reflect.New(typ.Elem())) },
		reflect.Struct:  func() { v.Field(0).Set(nonZero(t, typ.Field(0).Type)) },
		reflect.Interface: func() {
			for _, impl := range []any{&msg.Fake{}, fstest.MapFS{}, backendtest.New("fake", nil), &fakeSnapshots{}} {
				if reflect.TypeOf(impl).Implements(typ) {
					v.Set(reflect.ValueOf(impl))
					return
				}
			}
			t.Fatalf("no value for a field of %s", typ)
		},
	}[typ.Kind()]
	if set == nil {
		t.Fatalf("no value for a field of %s", typ)
	}
	set()
	return v
}

// otherArch is the architecture that isn't arch.
func otherArch(arch string) string {
	if arch == "arm64" {
		return "amd64"
	}
	return "arm64"
}

// A bundle's full set comes from the newest published base that lists
// the bundle with one, kept read-only in its folder, with no build; one
// whose image isn't the bundle's full set is refused, said, and built.
func TestFullSetDownloaded(t *testing.T) {
	d := newDLTest(t)
	p := d.publishFull(t, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	n := len(d.f.Calls())
	if err := (Builds{d.b}).FullSet(t.Context(), p.Kernel.Key); err != nil {
		t.Fatal(err)
	}
	full := d.b.Dirs.KernelFile(p.Kernel.Key, paths.KernelFullFile)
	if fi, err := os.Stat(full); err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("the full set: %v, %v", fi, err)
	}
	if slices.ContainsFunc(d.f.Calls()[n:], func(c backendtest.Call) bool { return c.Method == "BuildImage" }) {
		t.Errorf("built: %q", d.f.Methods())
	}
	if left, _ := os.ReadDir(d.b.Dirs.Downloads()); len(left) != 0 {
		t.Errorf("downloads left: %v", left)
	}

	d = newDLTest(t)
	p = d.publishFull(t, buildtest.ErofsUUID(buildtest.Erofs("devvm-mods", 8), image.ModulesUUID("ffffffffffff", "full")))
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	_ = (Builds{d.b}).FullSet(t.Context(), p.Kernel.Key) // the fake's build of it may fail: it's asked for
	if !slices.ContainsFunc(d.said.Names(), func(s string) bool {
		return strings.HasPrefix(s, "kernel_download_fallback why=modules-full.erofs: its UUID")
	}) {
		t.Errorf("said %q", d.said.Names())
	}
	if _, err := os.Stat(d.b.Dirs.KernelFile(p.Kernel.Key, paths.KernelFullFile)); err == nil {
		t.Error("a refused full set was kept")
	}

	// One that two keys say is past a build's cap is refused unread.
	d = newDLTest(t)
	tag := baseindex.Tag(dlSerial)
	p, err := d.s.Publish(d.root, tag, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, err = p.WithFullSet(tag, nil); err != nil {
		t.Fatal(err)
	}
	p.Kernel.Files[len(p.Kernel.Files)-1].Contents[0].Size = 3 << 30
	d.srv.Publish(tag, d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p}))
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	_ = (Builds{d.b}).FullSet(t.Context(), p.Kernel.Key)
	if !slices.ContainsFunc(d.said.Names(), func(s string) bool {
		return strings.HasPrefix(s, "kernel_download_fallback why=modules-full.erofs is over 2048 MiB")
	}) {
		t.Errorf("said %q", d.said.Names())
	}
}
