package cosign

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// fakeBaseBuilder stands in for BaseBuild: each build writes files into
// its job's folder and returns built, and counts its builds; RootKeys
// answers keys, or keysErr, and counts its calls in asked.
type fakeBaseBuilder struct {
	files   map[string][]byte
	built   BaseBuilt
	err     error
	builds  int
	jobs    []BaseJob
	keys    map[string]string
	keysErr error
	asked   int
	// during, when set, runs as each build does.
	during func()
}

func (b *fakeBaseBuilder) Build(_ context.Context, job BaseJob) (BaseBuilt, error) {
	b.builds++
	b.jobs = append(b.jobs, job)
	if b.during != nil {
		b.during()
	}
	if b.err != nil {
		return BaseBuilt{}, b.err
	}
	for name, data := range b.files {
		if err := os.WriteFile(filepath.Join(job.Out, name), data, 0o600); err != nil {
			return BaseBuilt{}, err
		}
	}
	return b.built, nil
}

func (b *fakeBaseBuilder) RootKeys(context.Context, string, string) (map[string]string, error) {
	b.asked++
	return b.keys, b.keysErr
}

// testBuilt is what a build of the test base works out of itself: its
// root's key and its kernel bundle's (indexOf's).
func testBuilt() BaseBuilt {
	return BaseBuilt{Root: testRoot, Kernel: baseindex.Kernel{
		Key: testBundle, Arch: "arm64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
	}}
}

// tgz is a tar in gzip of files, each a name and its text, in order, as
// a published file is.
func tgz(files ...[2]string) []byte {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, f := range files {
		_ = tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o444, Size: int64(len(f[1])), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(f[1]))
	}
	_ = tw.Close()
	_ = zw.Close()
	return b.Bytes()
}

// baseSetup is a setup with base keys, and a base draft's files.
type baseSetup struct {
	*setup
	base    keys
	builder *fakeBaseBuilder
}

// newBaseSetup is a setup whose state's last base is base n of the
// setup's day (serialOf).
func newBaseSetup(t *testing.T, n uint64) *baseSetup {
	t.Helper()
	b := &baseSetup{setup: newSetup(t, "0.2.0"), base: newKeys(t, minisign.Base, "base.yml"), builder: &fakeBaseBuilder{built: testBuilt()}}
	b.base.kind.Repo = fakeBase
	b.c.Base, b.c.BaseBuilder = &b.base.kind, b.builder
	st := b.state(t)
	st.Base.Last = b.serial(n)
	if err := b.c.State.Save(st); err != nil {
		t.Fatal(err)
	}
	return b
}

// serial is base n's serial at the setup's time, tag its release's tag,
// and key its key in the state.
func (b *baseSetup) serial(n uint64) uint64 { return serialOf(b.c.now(), n) }
func (b *baseSetup) tag(n uint64) string    { return baseindex.Tag(b.serial(n)) }
func (b *baseSetup) key(n uint64) string    { return strconv.FormatUint(b.serial(n), 10) }

// at sets the setup's clock.
func (b *baseSetup) at(y int, m time.Month, d int) {
	b.c.Now = func() time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }
}

// baseFiles is a base's three files, published files as devvm-basebuild
// makes them, by what's in its root and its kernel.
func baseFiles(image, kernel string) map[string][]byte {
	return map[string][]byte{
		baseName:   tgz([2]string{"root.erofs", image}, [2]string{"template.raw", "template"}),
		recordName: tgz([2]string{"packages.json", "record of " + image}),
		kernelName: tgz([2]string{"kernel", kernel}, [2]string{"bundle.txt", "key " + testBundle + "\n"}),
	}
}

// baseIndex is base n's index of files, at the setup's time.
func (b *baseSetup) baseIndex(n uint64, files map[string][]byte) baseindex.Index {
	return indexOf(b.c.now(), n, files)
}

// ci hands base i over with files, as CI's base workflow does: a
// scheduled run on main with the index, CI's signature and the files new
// in its release as its artifact. The builder builds files.
func (b *baseSetup) ci(t *testing.T, i baseindex.Index, files map[string][]byte) *fakeRun {
	t.Helper()
	data, _ := json.Marshal(i)
	a := map[string][]byte{indexName: data, minisign.SigName(indexName, minisign.CI): b.base.ci.Sign(data, minisign.Base.Comment(i.Subject()))}
	for _, f := range i.Files() {
		if f.Tag == baseindex.Tag(i.Serial) {
			a[f.Name] = files[f.Name]
		}
	}
	b.builder.files = files
	return b.gh.addRun("base.yml", "main", testCommit, "schedule", "base", a)
}

// draft hands base n over with files.
func (b *baseSetup) draft(t *testing.T, n uint64, files map[string][]byte) {
	t.Helper()
	b.ci(t, b.baseIndex(n, files), files)
}

// published is whether base n is published in the base repository, as
// its latest release, at its default branch, with a co-signer signature
// that checks out.
func (b *baseSetup) published(t *testing.T, n uint64) bool {
	t.Helper()
	tag := b.tag(n)
	r := b.gh.release(tag)
	if r == nil || r.Draft {
		return false
	}
	sig := r.file(minisign.SigName(indexName, minisign.Cosign))
	var i baseindex.Index
	if err := json.Unmarshal(r.file(indexName), &i); err != nil {
		t.Fatal(err)
	}
	if err := b.base.kind.Keys.CheckRole(minisign.Cosign, r.file(indexName), sig, i.Subject()); err != nil {
		t.Errorf("%s's co-signer signature: %v", tag, err)
	}
	if r.Repo != fakeBase || r.Latest != "true" || r.Prerelease || r.Target != "" || r.Name != "devvm's base "+strconv.FormatUint(i.Serial, 10) {
		t.Errorf("%s: %+v", tag, r)
	}
	return true
}

// run runs the co-signer, failing the test on an error.
func (b *baseSetup) run(t *testing.T) {
	t.Helper()
	if err := b.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v\n%s", err, b.log)
	}
}

// A base with new files is rebuilt, signed and published as the base
// repository's latest release, and each file's fragment recorded; the
// next base with the same files in base-41's release, a new serial and
// expiry, is signed without a rebuild, and its release holds its index
// and signatures alone; a newly built base after it is built again; and
// base-41's files again under another index, which no build of the
// co-signer's needs, are refused, as CI can't reshape a signed base.
func TestBaseRebuiltThenResigned(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	first := b.baseIndex(41, files)
	b.ci(t, first, files)
	b.run(t)
	if !b.published(t, 41) || b.builder.builds != 1 {
		t.Fatalf("base-41: %d builds\n%s", b.builder.builds, b.log)
	}
	if j := b.builder.jobs[0]; j.Tag != "v0.2.1" || j.Commit != strings.Repeat("c", 40) || j.Arch != "arm64" || j.Snapshot != first.Snapshot {
		t.Errorf("the build: %+v", j)
	}
	st := b.state(t)
	k := st.Base.Fragments[sha256Hex(files[kernelName])]
	r := st.Base.Fragments[sha256Hex(files[baseName])]
	if st.Base.Last != b.serial(41) || st.Base.Checked[sha256Hex(files[kernelName])] != b.serial(41) || !st.Base.Published[b.key(41)] ||
		st.Base.Snapshot != first.Snapshot || k.Key != testBundle || k.PackageVersion != "7.0.0-44.44" || r.Key != testRoot || r.Kernel != testBundle ||
		!slices.Equal(r.Builds, []Recipe{{Tag: "v0.2.1", Commit: strings.Repeat("c", 40)}}) || len(r.Contents) != 2 {
		t.Errorf("state: %+v", st.Base)
	}
	kept := (baser{b.c}).keptIndex(b.serial(41))
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the index signed isn't kept: %v", err)
	}
	// A kept index that isn't the one signed is refused, and one gone, or
	// a serial never signed, is none.
	data, err := os.ReadFile(kept) //nolint:gosec // the test's own state folder
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, append(data, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (baser{b.c}).signedIndex(&st, b.serial(41)); err == nil || !strings.Contains(err.Error(), "isn't the index") {
		t.Errorf("a changed kept index: %v", err)
	}
	if err := os.Remove(kept); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := (baser{b.c}).signedIndex(&st, b.serial(41)); ok || err != nil {
		t.Errorf("a kept index gone: %v %v", ok, err)
	}
	if _, ok, err := (baser{b.c}).signedIndex(&st, b.serial(39)); ok || err != nil {
		t.Errorf("a serial never signed: %v %v", ok, err)
	}
	if err := os.WriteFile(kept, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.c.Run(t.Context()); err != nil || b.builder.builds != 1 || len(b.gh.releases) != 1 {
		t.Errorf("a run with nothing new: %v, %d builds", err, b.builder.builds)
	}
	// A re-sign: the same index but for its serial and expiry, its
	// snapshot and every file's release kept, as CI writes one, and its
	// artifact holds only the index and CI's signature.
	b.at(2026, 12, 8)
	resign := first
	resign.Serial, resign.Expires = b.serial(42), "2027-01-07"
	b.ci(t, resign, files)
	b.run(t)
	if !b.published(t, 42) || b.builder.builds != 1 || !strings.Contains(b.log.String(), "without a rebuild") || len(b.gh.release(b.tag(42)).Assets) != 3 {
		t.Errorf("base-42: %d builds, %d assets\n%s", b.builder.builds, len(b.gh.release(b.tag(42)).Assets), b.log)
	}
	b.draft(t, 43, baseFiles("image 2", "kernel 2"))
	b.run(t)
	if !b.published(t, 43) || b.builder.builds != 2 {
		t.Fatalf("base-43: %d builds\n%s", b.builder.builds, b.log)
	}
	b.draft(t, 44, files)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "retry "+b.tag(44)) || b.published(t, 44) || b.builder.builds != 2 {
		t.Errorf("base-41's files again: %v, %d builds", err, b.builder.builds)
	}
}

// While a newer base the co-signer signed was never published, as when
// GitHub refused its publish until CI's next run, a re-sign of the newest
// base published, which is what CI's next run re-signs, is signed without
// a build and published, and the newer one is passed over, and pruning
// deletes its draft; the newer one re-signed after that is refused, as its
// files were never published. GitHub failing to say whether the newer one
// was published fails the run, to be tried again, and refuses nothing.
func TestBaseResignWhileUnpublished(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	first := b.baseIndex(41, files)
	b.ci(t, first, files)
	b.run(t)
	second := b.baseIndex(42, baseFiles("image 2", "kernel 2"))
	b.ci(t, second, baseFiles("image 2", "kernel 2"))
	b.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := b.c.Run(t.Context()); err == nil || b.published(t, 42) || b.state(t).Base.Signed[b.key(42)] == "" {
		t.Fatalf("base-42 signed, its publish failing: %v\n%s", err, b.log)
	}
	b.gh.fail = nil
	// Passed over only with no alert on it, ever: one alerted on may have
	// been published, then deleted.
	st := b.state(t)
	if got, err := (baser{b.c}).publishedShape(t.Context(), &st); got == "" || err != nil {
		t.Errorf("base-42, never published: the shape %q, %v", got, err)
	}
	st.Base.alert(b.key(42), "published, then its check failed")
	if got, err := (baser{b.c}).publishedShape(t.Context(), &st); got != "" || err != nil {
		t.Errorf("base-42 alerted on: the shape %q, %v", got, err)
	}
	resign := first
	resign.Serial = b.serial(43)
	b.ci(t, resign, files)
	// GitHub failing to say whether base-42 is published fails the run,
	// to be tried again, and refuses nothing.
	b.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/releases/tags/"+b.tag(42)) {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), b.tag(42)) || b.published(t, 43) {
		t.Errorf("base-42's lookup failing: %v\n%s", err, b.log)
	}
	if st := b.state(t); len(st.Base.Refused) != 0 || st.Base.Signed[b.key(43)] != "" {
		t.Errorf("base-42's lookup failing: refused %v, signed %q", st.Base.Refused, st.Base.Signed[b.key(43)])
	}
	b.gh.fail = nil
	b.run(t)
	if !b.published(t, 43) || b.builder.builds != 2 || !strings.Contains(b.log.String(), "was never published and is passed over") {
		t.Errorf("base-41 re-signed: %d builds\n%s", b.builder.builds, b.log)
	}
	// Pruning deletes base-42's draft, passed over, which holds a valid
	// co-signature.
	if r := b.gh.release(b.tag(42)); r == nil || !r.Draft {
		t.Fatalf("base-42's draft: %+v", r)
	}
	now := b.c.now()
	b.c.Now = func() time.Time { return now.Add(pruneEvery) }
	b.run(t)
	b.c.Now = func() time.Time { return now }
	if r := b.gh.release(b.tag(42)); r != nil || !b.published(t, 43) {
		t.Errorf("base-42's draft, passed over, kept: %+v\n%s", r, b.log)
	}
	again := second
	again.Serial = b.serial(44)
	b.ci(t, again, baseFiles("image 2", "kernel 2"))
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "hasn't published") || b.published(t, 44) {
		t.Errorf("base-42 re-signed after: %v", err)
	}

	// But a newer base that devvms may have, published with its answer
	// lost, is never passed over: not when its check raised an alert, nor
	// when GitHub has it published, whatever the state says.
	b = newBaseSetup(t, 40)
	b.ci(t, first, files)
	b.run(t)
	b.ci(t, second, baseFiles("image 2", "kernel 2"))
	b.gh.publishAnswer = http.StatusBadGateway
	b.gh.onPublish = func(r *fakeRelease) { b.gh.put(r, kernelName, []byte("swapped")) }
	if err := b.c.Run(t.Context()); err == nil {
		t.Fatal("Run with the publish's answer lost")
	}
	b.gh.publishAnswer, b.gh.onPublish = 0, nil
	st = b.state(t)
	if got, err := (baser{b.c}).publishedShape(t.Context(), &st); got != "" || err != nil {
		t.Errorf("base-42 published, unrecorded: the shape %q, %v", got, err)
	}
	b.ci(t, resign, files)
	if err := b.c.Run(t.Context()); err == nil || b.published(t, 43) {
		t.Errorf("base-41 re-signed after base-42 was published: %v", err)
	}
	if st := b.state(t); st.Base.Signed[b.key(43)] != "" {
		t.Errorf("base-41's shape signed again as 43 after base-42 was published")
	}
}

// A passed-over draft that a run alerted on stays, for the maintainer to
// look into, when pruning deletes drafts.
func TestPruneKeepsAlertedDraft(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	first := b.baseIndex(41, files)
	b.ci(t, first, files)
	b.run(t)
	b.ci(t, b.baseIndex(42, baseFiles("image 2", "kernel 2")), baseFiles("image 2", "kernel 2"))
	b.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := b.c.Run(t.Context()); err == nil {
		t.Fatal("base-42 published, its publish failing")
	}
	b.gh.fail = nil
	resign := first
	resign.Serial = b.serial(43)
	b.ci(t, resign, files)
	b.run(t)
	st := b.state(t)
	st.Base.alert(b.key(42), "looked at by hand")
	if err := b.c.State.Save(st); err != nil {
		t.Fatal(err)
	}
	now, tag := b.c.now(), b.tag(42)
	b.c.Now = func() time.Time { return now.Add(pruneEvery) }
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "looked at by hand") {
		t.Errorf("a run with the alert: %v", err)
	}
	if r := b.gh.release(tag); r == nil || !r.Draft {
		t.Errorf("base-42's draft, alerted on, deleted: %+v\n%s", r, b.log)
	}
}

// A passed-over draft that pruning can't delete is an alert, and stays.
func TestPruneDraftDeleteFails(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	first := b.baseIndex(41, files)
	b.ci(t, first, files)
	b.run(t)
	b.ci(t, b.baseIndex(42, baseFiles("image 2", "kernel 2")), baseFiles("image 2", "kernel 2"))
	b.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := b.c.Run(t.Context()); err == nil {
		t.Fatal("base-42 published, its publish failing")
	}
	resign := first
	resign.Serial = b.serial(43)
	b.ci(t, resign, files)
	b.gh.fail = nil
	b.run(t)
	now, tag := b.c.now(), b.tag(42)
	b.c.Now = func() time.Time { return now.Add(pruneEvery) }
	b.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodDelete {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: prune:"+tag) {
		t.Errorf("a draft's delete failing: %v\n%s", err, b.log)
	}
	if r := b.gh.release(tag); r == nil || !r.Draft {
		t.Errorf("base-42's draft: %+v", r)
	}
}

// A base the co-signer can't build, with no build VM, isn't signed; one
// whose rebuild differs is refused with a report, and every run says so;
// an older serial is refused; one whose build keeps failing is refused
// at its third failure, and devvm-cosign retry builds it again.
func TestBaseRefused(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.c.BaseBuilder = NoBaseBuild{}
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Run(t.Context()); !errors.Is(err, errNoBaseBuild) || b.published(t, 41) {
		t.Errorf("no base build: %v", err)
	}

	b = newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.builder.files = baseFiles("image 1", "kernel 2")
	for range 2 {
		if err := b.c.Run(t.Context()); !errors.Is(err, errMismatch) || !strings.Contains(err.Error(), "retry "+b.tag(41)) || b.published(t, 41) {
			t.Errorf("a mismatch: %v", err)
		}
	}
	if st := b.state(t); len(st.Base.Refused) != 1 || len(st.Base.Checked) != 0 || len(st.Base.Fragments) != 0 || b.builder.builds != 1 {
		t.Errorf("state: %+v, %d builds", st.Base, b.builder.builds)
	}

	b = newBaseSetup(t, 41)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "replayed") || b.builder.builds != 0 {
		t.Errorf("an older serial: %v", err)
	}

	b = newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.builder.err = errors.New("qemu-aarch64: not found")
	for n := 1; n < maxBuildFailures; n++ {
		if err := b.c.Run(t.Context()); err == nil || errors.Is(err, errBuildFailed) {
			t.Fatalf("failure %d: %v", n, err)
		}
	}
	for range 2 {
		if err := b.c.Run(t.Context()); !errors.Is(err, errBuildFailed) || !strings.Contains(err.Error(), "retry "+b.tag(41)) || b.builder.builds != maxBuildFailures {
			t.Fatalf("refused: %v, %d builds", err, b.builder.builds)
		}
	}
	if err := b.c.Clear(b.tag(41), true); err != nil {
		t.Fatal(err)
	}
	b.builder.err = nil
	if err := b.c.Run(t.Context()); err != nil || !b.published(t, 41) {
		t.Errorf("after retry: %v\n%s", err, b.log)
	}
}

// A build whose identity, worked out outside the VM, isn't what the
// index says is refused: another root key, another kernel, other
// versions.
func TestBaseBuildIdentity(t *testing.T) {
	for name, change := range map[string]func(*BaseBuilt){
		"another root":     func(x *BaseBuilt) { x.Root = "0000000000aa" },
		"another kernel":   func(x *BaseBuilt) { x.Kernel.Key = "0000000000bb" },
		"another version":  func(x *BaseBuilt) { x.Kernel.PackageVersion = "7.0.0-45.45" },
		"another busybox":  func(x *BaseBuilt) { x.Kernel.Busybox = "1:1.36.0" },
		"another release:": func(x *BaseBuilt) { x.Kernel.Release = "7.0.0-45-generic" },
	} {
		b := newBaseSetup(t, 40)
		change(&b.builder.built)
		b.draft(t, 41, baseFiles("image 1", "kernel 1"))
		if err := b.c.Run(t.Context()); !errors.Is(err, errMismatch) || b.published(t, 41) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Every entry must be what the co-signer's own build made of its files:
// a checked file relabelled as another root's, another architecture's,
// another role's, another release's, or with another kernel, versions,
// size or contents, is refused.
func TestCheckEntries(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	files := baseFiles("image 1", "kernel 1")
	good := indexOf(now, 41, files)
	frags := map[string]Fragment{}
	recipe := Recipe{Tag: "v0.2.1", Commit: strings.Repeat("c", 40)}
	for _, r := range good.Roots {
		for _, f := range r.Files {
			frags[f.SHA256] = Fragment{Role: f.Role, Name: f.Name, Key: r.Key, Arch: r.Arch, Kernel: r.Kernel, Size: f.Size, Contents: f.Contents, Builds: []Recipe{recipe}}
		}
	}
	for _, k := range good.Kernels {
		for _, f := range k.Files {
			frags[f.SHA256] = Fragment{Role: f.Role, Name: f.Name, Key: k.Key, Arch: k.Arch, PackageVersion: k.PackageVersion, Release: k.Release, Busybox: k.Busybox, Size: f.Size, Contents: f.Contents}
		}
	}
	if err := checkEntries(frags, good); err != nil {
		t.Fatalf("the index as built: %v", err)
	}
	rename := func(i *baseindex.Index, key, arch string) {
		i.Roots[0].Key, i.Roots[0].Arch = key, arch
		for n := range i.Roots[0].Files {
			f := &i.Roots[0].Files[n]
			f.Name = baseindex.FileName(f.Role, key, arch)
		}
	}
	for name, change := range map[string]func(*baseindex.Index){
		"another root's":         func(i *baseindex.Index) { rename(i, "0000000000aa", "arm64") },
		"another architecture's": func(i *baseindex.Index) { rename(i, testRoot, "amd64") },
		"another role's": func(i *baseindex.Index) {
			f := &i.Roots[0].Files
			(*f)[0].SHA256, (*f)[1].SHA256 = (*f)[1].SHA256, (*f)[0].SHA256
		},
		"another release's":  func(i *baseindex.Index) { i.Roots[0].Tag = "v0.2.2" },
		"another commit":     func(i *baseindex.Index) { i.Roots[0].Commit = strings.Repeat("d", 40) },
		"another kernel":     func(i *baseindex.Index) { i.Roots[0].Kernel = "0000000000bb" },
		"another version":    func(i *baseindex.Index) { i.Kernels[0].PackageVersion = "7.0.0-45.45" },
		"another size":       func(i *baseindex.Index) { i.Roots[0].Files[0].Size++ },
		"another contents":   func(i *baseindex.Index) { i.Roots[0].Files[0].Contents[0].SHA256 = strings.Repeat("e", 64) },
		"a file never built": func(i *baseindex.Index) { i.Kernels[0].Files[0].SHA256 = strings.Repeat("f", 64) },
	} {
		i := indexOf(now, 41, files)
		change(&i)
		if err := checkEntries(frags, i); err == nil {
			t.Errorf("%s: checked out", name)
		}
	}
}

// A checked root relabelled under another key, beside a root that's
// new, is refused once the new root's built, with no build of the
// relabelled one.
func TestBaseRelabelRefused(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	b.draft(t, 41, files)
	b.run(t)
	b.at(2026, 12, 2)
	i := b.baseIndex(42, files)
	// base-41's root, under another key, its files the same bytes in this
	// release under the new key's names.
	relabelled := map[string][]byte{}
	i.Roots[0].Key = "0000000000aa"
	for n := range i.Roots[0].Files {
		f := &i.Roots[0].Files[n]
		f.Name = baseindex.FileName(f.Role, "0000000000aa", "arm64")
		relabelled[f.Name] = files[strings.Replace(f.Name, "0000000000aa", testRoot, 1)]
	}
	relabelled[kernelName] = files[kernelName]
	// and a new root, v0.2.2's, which needs a build.
	newer := baseFiles("image 2", "kernel 1")
	add := indexOf(b.c.now(), 42, newer)
	add.Roots[0].Tag = "v0.2.2"
	i.Roots = append(i.Roots, add.Roots[0])
	relabelled[baseName], relabelled[recordName] = newer[baseName], newer[recordName]
	b.ci(t, i, relabelled)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "retry "+b.tag(42)) || b.published(t, 42) {
		t.Errorf("a relabelled root: %v\n%s", err, b.log)
	}
	if len(b.builder.jobs) != 2 || b.builder.jobs[1].Tag != "v0.2.2" {
		t.Errorf("builds: %+v", b.builder.jobs)
	}
}

// A newly built base's snapshot is no older than the last the co-signer
// signed, and at most two days old; a re-sign keeps its own.
func TestBaseSnapshotRules(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.run(t)
	b.at(2026, 12, 2)
	older := b.baseIndex(42, baseFiles("image 2", "kernel 2"))
	older.Snapshot = "20261130T000000Z"
	b.ci(t, older, baseFiles("image 2", "kernel 2"))
	if err := b.c.Run(t.Context()); err == nil || b.published(t, 42) || b.builder.builds != 1 {
		t.Errorf("an older snapshot: %v, %d builds", err, b.builder.builds)
	}
	b.at(2026, 12, 5)
	stale := b.baseIndex(43, baseFiles("image 3", "kernel 3"))
	stale.Snapshot = "20261202T100000Z"
	b.ci(t, stale, baseFiles("image 3", "kernel 3"))
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "retry "+b.tag(43)) || b.published(t, 43) || b.builder.builds != 1 {
		t.Errorf("a snapshot three days old: %v, %d builds", err, b.builder.builds)
	}
	if !strings.Contains(b.log.String(), "more than two days old") || !strings.Contains(b.log.String(), "never goes back") {
		t.Errorf("the log doesn't say why:\n%s", b.log)
	}
}

// Only a successful run of the base workflow on main, scheduled or
// dispatched, with a base artifact counts: a run that decided nothing
// has none, and the run before it is taken; a run from a push or another
// branch is passed over.
func TestBaseRunWithArtifact(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.gh.addRun("base.yml", "main", testCommit, "schedule", "plan", map[string][]byte{"plan.json": []byte("{}")})
	b.gh.addRun("base.yml", "main", testCommit, "workflow_dispatch", "plan", map[string][]byte{"plan.json": []byte("{}")})
	b.run(t)
	if !b.published(t, 41) {
		t.Fatalf("the run before a nothing run's:\n%s", b.log)
	}
	data, _ := json.Marshal(b.baseIndex(42, baseFiles("image 2", "kernel 2")))
	for _, r := range []struct{ branch, event string }{{"main", "push"}, {"other", "schedule"}} {
		b.gh.addRun("base.yml", r.branch, testCommit, r.event, "base", map[string][]byte{indexName: data})
	}
	if err := b.c.Run(t.Context()); err != nil || b.builder.builds != 1 {
		t.Errorf("a push's run, another branch's: %v, %d builds", err, b.builder.builds)
	}
}

// A serial more than an hour after CI's run was made is refused before
// anything's built.
func TestBaseSerialAfterRun(t *testing.T) {
	b := newBaseSetup(t, 40)
	run := b.ci(t, b.baseIndex(41, baseFiles("image 1", "kernel 1")), baseFiles("image 1", "kernel 1"))
	run.CreatedAt = time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "after CI's run") || b.builder.builds != 0 {
		t.Errorf("a serial after its run: %v", err)
	}
}

// A file the index names in an earlier release that the release doesn't
// hold, or holds with other bytes, is refused before anything's built.
func TestBaseEarlierFiles(t *testing.T) {
	for name, change := range map[string]func(b *baseSetup, r *fakeRelease){
		"swapped": func(b *baseSetup, r *fakeRelease) { b.gh.put(r, kernelName, []byte("swapped")) },
		"gone": func(_ *baseSetup, r *fakeRelease) {
			r.Assets = slices.DeleteFunc(r.Assets, func(a *fakeAsset) bool { return a.Name == kernelName })
		},
		"a draft again": func(_ *baseSetup, r *fakeRelease) { r.Draft = true },
	} {
		b := newBaseSetup(t, 40)
		files := baseFiles("image 1", "kernel 1")
		first := b.baseIndex(41, files)
		b.ci(t, first, files)
		b.run(t)
		change(b, b.gh.release(b.tag(41)))
		resign := first
		resign.Serial = b.serial(42)
		b.ci(t, resign, files)
		if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "refused: ") || b.published(t, 42) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// twoRoots is base n's index at the setup's time with a second root, on
// amd64 with a kernel of its own, and every file.
func (b *baseSetup) twoRoots(n uint64) (baseindex.Index, map[string][]byte) {
	files := baseFiles("image 1", "kernel 1")
	i := b.baseIndex(n, files)
	const root2, bundle2 = "2b3c4d5e6f70", "8e7d6c5b4a39"
	more := map[string][]byte{
		baseindex.FileName(baseindex.RoleBase, root2, "amd64"):     tgz([2]string{"root.erofs", "amd64 image"}),
		baseindex.FileName(baseindex.RoleRecord, root2, "amd64"):   tgz([2]string{"packages.json", "amd64 record"}),
		baseindex.FileName(baseindex.RoleKernel, bundle2, "amd64"): tgz([2]string{"kernel", "amd64 kernel"}),
	}
	other := indexOf(b.c.now(), n, more)
	r, k := other.Roots[0], other.Kernels[0]
	r.Key, r.Arch, r.Kernel, k.Key, k.Arch = root2, "amd64", bundle2, bundle2, "amd64"
	r.Files = []baseindex.File{fileOf(other, more, baseindex.RoleBase, root2), fileOf(other, more, baseindex.RoleRecord, root2)}
	k.Files = []baseindex.File{fileOf(other, more, baseindex.RoleKernel, bundle2)}
	i.Roots, i.Kernels = append(i.Roots, r), append(i.Kernels, k)
	for name, data := range more {
		files[name] = data
	}
	return i, files
}

// fileOf is the index entry of role's file of key on amd64 in files.
func fileOf(i baseindex.Index, files map[string][]byte, role, key string) baseindex.File {
	name := baseindex.FileName(role, key, "amd64")
	inner, _ := baseindex.ReadContents(bytes.NewReader(files[name]), name, modulesFull)
	return baseindex.File{Role: role, Name: name, Tag: baseindex.Tag(i.Serial), SHA256: sha256Hex(files[name]), Size: int64(len(files[name])), Contents: inner}
}

// A withdrawal is signed with no rebuild once a maintainer asked for it:
// the last index the co-signer signed without the root, at its snapshot,
// every other entry as it was. Before they ask, it's refused, as is one
// that adds an entry or changes one.
func TestBaseWithdraw(t *testing.T) {
	b := newBaseSetup(t, 40)
	i, files := b.twoRoots(41)
	b.ci(t, i, files)
	// Each root is built, the amd64 one with its own identity.
	b.builder.during = func() {
		if len(b.builder.jobs) == 2 {
			b.builder.built = BaseBuilt{Root: "2b3c4d5e6f70", Kernel: baseindex.Kernel{Key: "8e7d6c5b4a39", Arch: "amd64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1"}}
		}
	}
	b.run(t)
	if !b.published(t, 41) || b.builder.builds != 2 {
		t.Fatalf("base-41: %d builds\n%s", b.builder.builds, b.log)
	}
	withdraw := func(n uint64) baseindex.Index {
		w := i
		w.Serial, w.Roots, w.Kernels = b.serial(n), slices.Clone(i.Roots[:1]), slices.Clone(i.Kernels[:1])
		return w
	}
	b.ci(t, withdraw(42), files)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "retry "+b.tag(42)) || b.published(t, 42) {
		t.Errorf("a withdrawal no one asked for: %v", err)
	}
	if err := b.c.Withdraw("2b3c4d5e6f70"); err != nil {
		t.Fatal(err)
	}
	if err := b.c.Withdraw("2b3c4d5e6f70"); err == nil {
		t.Error("asked twice")
	}
	if err := b.c.Withdraw("root"); err == nil {
		t.Error("a withdrawal of no key")
	}
	if err := b.c.Clear(b.tag(42), true); err != nil {
		t.Fatal(err)
	}
	changed := withdraw(43)
	changed.Kernels[0].Release = "7.0.0-45-generic"
	b.ci(t, changed, files)
	if err := b.c.Run(t.Context()); err == nil || b.published(t, 43) {
		t.Errorf("a withdrawal with a changed entry: %v", err)
	}
	if err := b.c.Clear(b.tag(43), true); err != nil {
		t.Fatal(err)
	}
	b.ci(t, withdraw(44), files)
	builds := b.builder.builds
	b.run(t)
	if !b.published(t, 44) || b.builder.builds != builds || !strings.Contains(b.log.String(), "you asked it to withdraw") {
		t.Errorf("the withdrawal: %d builds\n%s", b.builder.builds, b.log)
	}
	if st := b.state(t); st.Base.Withdrawals["2b3c4d5e6f70"] != b.serial(44) {
		t.Errorf("withdrawals: %v", st.Base.Withdrawals)
	}
	// The root withdrawn can't come back unbuilt: an index that adds it
	// to the withdrawal's is refused.
	back := i
	back.Serial = b.serial(45)
	b.ci(t, back, files)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "retry "+b.tag(45)) || b.published(t, 45) || b.builder.builds != builds {
		t.Errorf("the withdrawn root back: %v, %d builds", err, b.builder.builds)
	}
	// Nor beside a root that needs a build, at the same snapshot.
	beside := i
	beside.Serial = b.serial(46)
	beside.Roots = slices.Clone(i.Roots)
	beside.Roots[0].Tag = "v0.2.2"
	b.ci(t, beside, files)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "retry "+b.tag(46)) || b.published(t, 46) || b.builder.builds != builds {
		t.Errorf("the withdrawn root beside a build: %v, %d builds", err, b.builder.builds)
	}
	if !strings.Contains(b.log.String(), "which "+b.tag(44)+" withdrew") {
		t.Errorf("the log doesn't say why:\n%s", b.log)
	}
}

// A base someone else published in the base repository is an alert, as
// is its latest release when it isn't the newest base the co-signer
// published, and a newest base more than 5 days old; a base the
// co-signer signed, however long ago it expired, counts in checkBehind.
func TestBaseRepoWatched(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.gh.addRelease(b.tag(41), false, nil)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: base:"+b.tag(41)) || !strings.Contains(err.Error(), "ALERT: latest:base:") {
		t.Errorf("a base someone else published: %v", err)
	}

	b = newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.run(t)
	b.at(2026, 12, 7)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: stale:"+baseindex.Tag(serialOf(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 41))) {
		t.Errorf("a base 6 days old: %v", err)
	}

	b = newBaseSetup(t, 40)
	old := b.baseIndex(41, baseFiles("image 1", "kernel 1"))
	old.Expires = "2025-01-01"
	data, _ := json.Marshal(old)
	sig, err := b.base.cosign.Sign(data, minisign.Base.Comment(old.Subject()))
	if err != nil {
		t.Fatal(err)
	}
	b.gh.addRelease(b.tag(41), false, map[string][]byte{indexName: data, minisign.SigName(indexName, minisign.Cosign): sig})
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "behind") {
		t.Errorf("an expired base the co-signer signed: %v", err)
	}
}

// A base published with its answer lost is checked as published by the
// next run, then recorded; one whose file was swapped as it was
// published is an alert.
func TestBasePublishChecked(t *testing.T) {
	for _, swap := range []bool{false, true} {
		b := newBaseSetup(t, 40)
		b.draft(t, 41, baseFiles("image 1", "kernel 1"))
		b.gh.publishAnswer = http.StatusBadGateway
		if swap {
			b.gh.onPublish = func(r *fakeRelease) { b.gh.put(r, kernelName, []byte("swapped")) }
		}
		if err := b.c.Run(t.Context()); err == nil {
			t.Fatal("Run with the publish's answer lost")
		}
		b.gh.publishAnswer, b.gh.onPublish = 0, nil
		err := b.c.Run(t.Context())
		switch st := b.state(t); {
		case !swap && (err != nil || !st.Base.Published[b.key(41)]):
			t.Errorf("the next run: %v, %+v", err, st.Base)
		case swap && (err == nil || !strings.Contains(err.Error(), "ALERT: "+b.tag(41)) || st.Base.Published[b.key(41)]):
			t.Errorf("a swapped file: %v", err)
		}
	}
}

// Pruning, once a day, deletes the bases no index of the last 60 days
// names a file of, never the newest, and drops their files' fragments;
// a base it can't delete is an alert.
func TestBasePrune(t *testing.T) {
	for _, immutable := range []bool{false, true} {
		b := newBaseSetup(t, 40)
		first := baseFiles("image 1", "kernel 1")
		b.draft(t, 41, first)
		b.run(t)
		b.at(2027, 1, 15)
		b.draft(t, 1, baseFiles("image 2", "kernel 2"))
		b.run(t)
		if b.gh.release(baseindex.Tag(serialOf(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 41))) == nil {
			t.Fatal("a base of 45 days ago was pruned")
		}
		b.at(2027, 2, 10)
		b.gh.immutable = immutable
		b.draft(t, 1, baseFiles("image 3", "kernel 3"))
		err := b.c.Run(t.Context())
		gone := b.gh.release(baseindex.Tag(serialOf(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 41))) == nil
		kept := b.gh.release(baseindex.Tag(serialOf(time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC), 1))) != nil
		st := b.state(t)
		_, frag := st.Base.Fragments[sha256Hex(first[kernelName])]
		switch {
		case !immutable && (err != nil || !gone || !kept || frag):
			t.Errorf("pruned: %v, gone %v, kept %v, fragment %v\n%s", err, gone, kept, frag, b.log)
		case immutable && (err == nil || !strings.Contains(err.Error(), "ALERT: prune:") || gone):
			t.Errorf("an immutable base: %v, gone %v", err, gone)
		}
		if !b.published(t, 1) {
			t.Errorf("immutable %v: the newest base isn't published", immutable)
		}
	}
}

// Without base keys, bases are left alone; a releases-only run leaves
// them too.
func TestNoBaseKeys(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.c.Base = nil
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Run(t.Context()); err != nil || b.builder.builds != 0 || !strings.Contains(b.log.String(), "no base keys") {
		t.Errorf("Run: %v\n%s", err, b.log)
	}
	b = newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Releases(t.Context()); err != nil || b.builder.builds != 0 || !strings.Contains(b.log.String(), "left to devvm-cosign run") {
		t.Errorf("Releases: %v\n%s", err, b.log)
	}
}
