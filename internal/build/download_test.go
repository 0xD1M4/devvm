package build

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/memnet"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// The published base the download tests serve: its serial, a time on its
// snapshot's day (slimTest's), and when it expires.
const (
	dlSerial  = 20261128030000
	dlExpires = "2026-12-20"
)

// dlTest is slimTest with a server of published bases, signed by base
// keys of the test's own, which it trusts, its clock at the snapshot's
// noon. root is the key of the root devvm works out for the snapshot.
type dlTest struct {
	*slimTest
	srv  *buildtest.BaseServer
	keys buildtest.BaseSigners
	root string
}

func newDLTest(t *testing.T) *dlTest {
	t.Helper()
	st := newSlimTest(t)
	srv := buildtest.NewBaseServer(t)
	write(t, filepath.Join(st.b.Dirs.TrustedCAs(), "server.pem"), string(srv.CA()))
	write(t, filepath.Join(assetsDir(st.b), "guest", "ca.sh"), "#!/bin/sh\n") // a build trusts the CA too
	keys := buildtest.NewBaseSigners()
	st.b.BaseURL, st.b.BaseKeys = srv.URL, keys.Public()
	st.b.Now = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	root, err := (PublishedBases{st.b}).rootKeyAt(st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	return &dlTest{slimTest: st, srv: srv, keys: keys, root: root}
}

// publish publishes a base of root, its files changed as alter changes
// them, as the latest release, signed by CI and the co-signer, and
// returns it.
func (d *dlTest) publish(t *testing.T, root string, alter func(role string, inner map[string][]byte)) buildtest.Publication {
	t.Helper()
	tag := baseindex.Tag(dlSerial)
	p, err := d.s.Publish(root, tag, alter)
	if err != nil {
		t.Fatal(err)
	}
	d.srv.Publish(tag, d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p}))
	return p
}

// publishLying publishes a base of root as publish does, but with its
// index's entries changed by lie after they're worked out: what two keys
// sign isn't what's packed.
func (d *dlTest) publishLying(t *testing.T, alter func(string, map[string][]byte), lie func(p *buildtest.Publication)) {
	t.Helper()
	tag := baseindex.Tag(dlSerial)
	p, err := d.s.Publish(d.root, tag, alter)
	if err != nil {
		t.Fatal(err)
	}
	lie(&p)
	d.srv.Publish(tag, d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p}))
}

// A downloaded file whose inner files aren't those its signed index
// lists, though its own SHA-256 is the index's, is refused as it's
// unpacked: an inner file of another SHA-256 or size, and a tar entry
// the index doesn't list, a ../ one among them.
func TestDownloadRefusesUnlisted(t *testing.T) {
	inner := func(p *buildtest.Publication, name string) *baseindex.Inner {
		for i := range p.Root.Files[0].Contents {
			if c := &p.Root.Files[0].Contents[i]; c.Name == name {
				return c
			}
		}
		t.Fatalf("no %s", name)
		return nil
	}
	add := func(name string) func(string, map[string][]byte) {
		return func(role string, in map[string][]byte) {
			if role == baseindex.RoleBase {
				in[name] = []byte("x")
			}
		}
	}
	unlist := func(name string) func(*buildtest.Publication) {
		return func(p *buildtest.Publication) {
			p.Root.Files[0].Contents = slices.DeleteFunc(p.Root.Files[0].Contents, func(c baseindex.Inner) bool { return c.Name == name })
		}
	}
	for name, tc := range map[string]struct {
		alter func(string, map[string][]byte)
		lie   func(*buildtest.Publication)
		want  string
	}{
		"another SHA-256":  {lie: func(p *buildtest.Publication) { inner(p, "root.erofs").SHA256 = strings.Repeat("0", 64) }, want: "its SHA-256 differs"},
		"another size":     {lie: func(p *buildtest.Publication) { inner(p, "root.erofs").Size++ }, want: "of its size"},
		"an unlisted file": {alter: add("extra"), lie: unlist("extra"), want: "not a file a build gives back"},
		"a ../ entry":      {alter: add("../x"), lie: unlist("../x"), want: `not a file a build gives back: "./../x"`},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDLTest(t)
			d.publishLying(t, tc.alter, tc.lie)
			if err := d.build(t); err != nil {
				t.Fatal(err)
			}
			if key, built := d.imported(); key != "" || !built {
				t.Errorf("imported %q, built %v", key, built)
			}
			if !slices.ContainsFunc(d.said.Names(), func(s string) bool {
				return strings.HasPrefix(s, "base_download_refused") && strings.Contains(s, tc.want)
			}) {
				t.Errorf("said %q, want a refusal with %q", d.said.Names(), tc.want)
			}
		})
	}
}

// readTar reads no further into a gzip's stream than its index's files
// and their headers: a stream that unpacks past them is cut there.
func TestReadTarCapped(t *testing.T) {
	var tarball bytes.Buffer
	zw := gzip.NewWriter(&tarball)
	if _, err := zw.Write(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "f.tar.gz")
	write(t, name, tarball.String())
	file := baseindex.File{Name: "f.tar.gz", Contents: []baseindex.Inner{{Name: "a", Size: 10}}}
	got, err := readTar(name, file, func(r io.Reader) (int64, error) { return io.Copy(io.Discard, r) })
	if err != nil || got != tarSize(file.Contents) || got >= 1<<20 {
		t.Errorf("read %d bytes, %v; want %d", got, err, tarSize(file.Contents))
	}
}

// imported is base's key, made from a download (ImportBase), and whether
// a base was built instead.
func (d *dlTest) imported() (key string, built bool) {
	for _, c := range d.f.Calls() {
		switch c.Method {
		case "ImportBase":
			key = c.Args[0].(backend.ImageSpec).Key
		case "BuildImage":
			if c.Args[0].(backend.ImageSpec).Image == image.Base {
				built = true
			}
		}
	}
	return key, built
}

// A first run downloads devvm's newest published base, as two builders
// built and signed it, rather than building one: its files checked and
// taken, the image made from them, recorded as a build's with where it
// came from, the snapshot pinned from its record and its bundle made the
// current kernel. Its downloads go once it's taken. The next run finds
// it built and asks for nothing.
func TestDownloadBase(t *testing.T) {
	d := newDLTest(t)
	p := d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	key, built := d.imported()
	if key == "" || built {
		t.Fatalf("imported %q, built %v: %q", key, built, d.f.Methods())
	}
	rec, err := state.ReadImage(d.b.Dirs, key)
	if err != nil {
		t.Fatal(err)
	}
	src := rec.Source
	root := buildtest.ErofsUUID(d.out["root.erofs"], image.RootUUID(d.root))
	sum := sha256.Sum256(root)
	switch {
	case src == nil || src.Download == nil || src.Build != nil:
		t.Errorf("source %+v", src)
	case src.Download.Serial != dlSerial || src.Download.Tag != baseindex.Tag(dlSerial) || len(src.Download.Index) != 64:
		t.Errorf("download %+v", src.Download)
	case rec.Root != d.root || rec.Kernel != p.Kernel.Key || rec.Layout != state.SlimLayout:
		t.Errorf("record %+v", rec)
	case rec.RootSHA256 != hex.EncodeToString(sum[:]):
		t.Errorf("root_sha256 %s", rec.RootSHA256)
	}
	pin, err := state.ReadSnapshotPin(d.b.Dirs)
	if err != nil || pin.Time != d.s.At || len(pin.InRelease) != 3 {
		t.Errorf("pin %+v, %v", pin, err)
	}
	if kp, err := state.ReadKernelPin(d.b.Dirs); err != nil || kp.Current != p.Kernel.Key {
		t.Errorf("kernel pin %+v, %v", kp, err)
	}
	for _, name := range []string{"packages.json", "snapshot.json", "1.InRelease", "2.InRelease", "3.InRelease"} {
		if _, err := os.Stat(filepath.Join(d.b.Dirs.ImagePackages(key), name)); err != nil {
			t.Error(err)
		}
	}
	if left, _ := os.ReadDir(d.b.Dirs.Downloads()); len(left) != 0 {
		t.Errorf("downloads left: %v", left)
	}
	// The snapshot this machine accepted rises once a download has taken
	// it, its record's dates checked.
	if acc, err := state.ReadPublished(d.b.Dirs); err != nil || acc.Snapshot != d.s.At || acc.Serial != dlSerial {
		t.Errorf("published.json %+v, %v", acc, err)
	}
	if !slices.Contains(d.said.Names(), "base_downloaded tag="+baseindex.Tag(dlSerial)) {
		t.Errorf("said %q", d.said.Names())
	}
	asked := d.srv.Requests()
	if err := (Builds{d.b}).Build(t.Context(), image.Base); err != nil || d.srv.Requests() != asked {
		t.Errorf("built again: %v, %d requests", err, d.srv.Requests()-asked)
	}
	// The record's snapshot files are kept in devvm's store, checked, so a
	// build at its snapshot needs no snapshot service.
	if rec, err := state.ReadSnapshotRecord(d.b.Dirs, d.s.At); err != nil || !maps.Equal(rec.InRelease, pin.InRelease) {
		t.Errorf("the store's record %+v, %v", rec, err)
	}
	d.snaps.err, d.snaps.listErr = errDown, errDown
	files, err := (snapshotPins{Builds{d.b}}).files(t.Context(), pin)
	if err != nil || len(files) != 6 || len(d.snaps.pins)+len(d.snaps.lists) != 0 {
		t.Errorf("the snapshot's files from the store: %v, %v, asked %v %v", files, err, d.snaps.pins, d.snaps.lists)
	}
}

// A record's list that none of its checked InRelease files names isn't
// kept in the store.
func TestKeepRecordListsNamed(t *testing.T) {
	st := newSlimTest(t)
	dir := t.TempDir()
	for i, suite := range ubuntu.SnapshotSuites() {
		write(t, filepath.Join(dir, strconv.Itoa(i+1)+".InRelease"), string(st.s.InReleases()[suite]))
	}
	write(t, filepath.Join(dir, "11.Packages"), "Package: unsigned\n")
	pin, err := (snapshotPins{Builds{st.b}}).at(t.Context(), st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	if err := (snapshotPins{Builds{st.b}}).keepRecord(pin, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.b.Dirs.SnapshotFile(sha256Of([]byte("Package: unsigned\n")))); err == nil {
		t.Error("an unsigned list was kept")
	}
	list, err := gunzip(st.s.ListGz(ubuntu.Series))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "12.Packages"), string(list))
	if err := (snapshotPins{Builds{st.b}}).keepRecord(pin, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.b.Dirs.SnapshotFile(sha256Of(list))); err != nil {
		t.Errorf("a signed list wasn't kept: %v", err)
	}
}

// A base whose image is there without its record, a download that didn't
// finish, is left over: it goes, saying so, and base is downloaded
// again. A pin of an older snapshot moves forward to the published
// base's, and the published base's error names what failed.
func TestDownloadAgain(t *testing.T) {
	d := newDLTest(t)
	d.publish(t, d.root, nil)
	old := d.snaps.pin
	old.Time = "20261127T000000Z"
	if err := state.WriteSnapshotPin(d.b.Dirs, old); err != nil {
		t.Fatal(err)
	}
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	key, _ := d.imported()
	if pin, err := state.ReadSnapshotPin(d.b.Dirs); err != nil || pin.Time != d.s.At {
		t.Errorf("pin %+v, %v", pin, err)
	}
	if err := os.Remove(d.b.Dirs.ImageRecord(key)); err != nil {
		t.Fatal(err)
	}
	d.b.looked = false
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.said.Names(), "image_leftover image=base key="+key) || slices.Contains(d.f.Methods(), "BuildImage") {
		t.Errorf("said %q, called %q", d.said.Names(), d.f.Methods())
	}
	if _, err := state.ReadImage(d.b.Dirs, key); err != nil {
		t.Error(err)
	}
	cause := errors.New("a file")
	if e := pubRefused(cause); e.Error() != "a file" || !errors.Is(e, cause) {
		t.Errorf("the error %v", e)
	}
}

// A devvm without base keys, as every release is until packaging/keys
// has them, asks the published base's server nothing: base is built on
// this machine after one base_download_none line, the daily kernel check
// reads no index (On), and devvm update's look for a published kernel ends
// in kernel_download_fallback, so its kernel is built too.
func TestNoBaseKeysAsksNothing(t *testing.T) {
	d := newDLTest(t)
	d.publish(t, d.root, nil)
	d.b.BaseKeys = nil
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	if key, built := d.imported(); key != "" || !built {
		t.Errorf("imported %q, built %v", key, built)
	}
	pk := PublishedKernels{Builds{d.b}}
	if pk.On() {
		t.Error("the daily kernel check would read the index")
	}
	_, wanted, err := pk.Newest(t.Context())
	if pe, ok := errors.AsType[*PublishedError](err); !wanted || !ok || pe.Reason != PublishedNone {
		t.Fatalf("Newest = %v, %v", wanted, err)
	}
	if err := pk.SayFallback(t.Context(), err); err != nil {
		t.Errorf("SayFallback = %v", err)
	}
	for _, want := range []string{"base_download_none why=this devvm has no base keys", "kernel_download_fallback why=this devvm has no base keys"} {
		said := slices.DeleteFunc(d.said.Names(), func(s string) bool { return !strings.HasPrefix(s, want) })
		if len(said) != 1 {
			t.Errorf("said %q, want one %s", d.said.Names(), want)
		}
	}
	if n := d.srv.Requests(); n != 0 {
		t.Errorf("%d requests to the published base's server", n)
	}
}

// When downloading isn't possible, devvm says why and builds base on
// this machine: config.toml turns it off, the backend lacks it, there's
// nothing for it, the published snapshot is older than the pin, the
// server is gone, or a file fails a check after two keys signed it (a
// file that's gone, a disk header, a gzip kernel, a root of another key
// or architecture by its UUID, a name that isn't the build's, a template
// past its size).
func TestDownloadFallsBack(t *testing.T) {
	setUUID := func(file string, u [16]byte) func(string, map[string][]byte) {
		return func(_ string, in map[string][]byte) {
			if f, ok := in[file]; ok {
				in[file] = buildtest.ErofsUUID(f, u)
			}
		}
	}
	for name, tc := range map[string]struct {
		before func(t *testing.T, d *dlTest)
		alter  func(role string, in map[string][]byte)
		want   string
	}{
		"turned off": {before: func(t *testing.T, d *dlTest) {
			write(t, d.b.Dirs.ConfigFile(), "base-download = false\n")
		}, want: "base_download_off"},
		"a backend without it": {before: func(_ *testing.T, d *dlTest) {
			d.f.Capabilities[backend.FeatureBaseDownload] = backend.None
		}, want: "base_download_backend"},
		"no base keys": {before: func(_ *testing.T, d *dlTest) { d.b.BaseKeys = nil }, want: "base_download_none"},
		"other features": {before: func(t *testing.T, d *dlTest) {
			write(t, filepath.Join(assetsDir(d.b), "features", "omb.sh"), "#!/bin/bash\n")
			write(t, d.b.Dirs.Settings(), `{"features": ["omb"]}`)
		}, want: "base_download_none"},
		"an older snapshot": {before: func(t *testing.T, d *dlTest) {
			if err := state.WriteSnapshotPin(d.b.Dirs, d.snaps.pin); err != nil {
				t.Fatal(err)
			}
			old := d.s
			old.At = "20261127T000000Z"
			root, err := (PublishedBases{d.b}).rootKeyAt(old.At)
			if err != nil {
				t.Fatal(err)
			}
			tag := baseindex.Tag(dlSerial)
			p, err := old.Publish(root, tag, nil)
			if err != nil {
				t.Fatal(err)
			}
			d.srv.Publish(tag, d.keys.Release(old.Index(dlSerial, dlExpires, p), []buildtest.Publication{p}))
		}, want: "base_download_older"},
		"the server gone": {before: func(_ *testing.T, d *dlTest) { d.srv.Close() }, want: "base_download_unreachable"},
		"one signature": {before: func(_ *testing.T, d *dlTest) {
			tag := baseindex.Tag(dlSerial)
			p, _ := d.s.Publish(d.root, tag, nil)
			d.srv.Publish(tag, d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p}, minisign.CI))
		}, want: "base_download_refused why=base-20261128030000's base-index.json"},
		"a file gone": {before: func(_ *testing.T, d *dlTest) {
			d.srv.Fail(baseindex.FileName(baseindex.RoleBase, d.root, d.s.Arch), buildtest.Failure{Status: http.StatusNotFound})
		}, want: "base_download_refused why=a file its index lists"},
		"a qcow2 header": {alter: func(_ string, in map[string][]byte) {
			if f, ok := in["root.erofs"]; ok {
				in["root.erofs"] = append([]byte("QFI\xfb"), f[4:]...)
			}
		}, want: "base_download_refused why=root.erofs: its first 1024"},
		"a gzip kernel": {alter: func(_ string, in map[string][]byte) {
			if _, ok := in["kernel"]; ok {
				var b bytes.Buffer
				zw := gzip.NewWriter(&b)
				_, _ = zw.Write([]byte("a kernel"))
				_ = zw.Close()
				in["kernel"] = b.Bytes()
			}
		}, want: "base_download_refused why=kernel"},
		"a root of another key":  {alter: setUUID("root.erofs", image.RootUUID("ffffffffffff")), want: "base_download_refused why=root.erofs: its UUID"},
		"modules of another key": {alter: setUUID("modules.erofs", image.ModulesUUID("ffffffffffff", "subset")), want: "base_download_refused why=modules.erofs: its UUID"},
		"a name it doesn't make": {alter: func(_ string, in map[string][]byte) { in["../escape"] = []byte("x") }, want: "base_download_refused why=base-index.json"},
		"a record's InRelease unsigned": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				in["1.InRelease"] = []byte("Suite: resolute\n")
			}
		}, want: "base_download_refused why=an InRelease that Ubuntu's archive key didn't sign"},
		"a record's suite left out": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				delete(in, "2.InRelease")
			}
		}, want: "base_download_refused why=" + msg.PackagesListsMissing(ubuntu.Series+"-updates").Text()},
		"a record's list left out": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				delete(in, "12.Packages")
			}
		}, want: "base_download_refused why=linux-image-generic 7.0.0-44.44's SHA-256 isn't in the archive's signed package lists"},
		"a record's packages.json not JSON": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				in["packages.json"] = []byte("nope")
			}
		}, want: "base_download_refused why=packages.json: "},
		"a record's package without a name": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				in["packages.json"] = []byte(`{"packages": [{"version": "1"}]}`)
			}
		}, want: "base_download_refused why=packages.json has a package without"},
		"a record of no packages": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				in["packages.json"] = []byte(`{"packages": []}`)
			}
		}, want: "base_download_refused why=the record names no package"},
		"a record's InRelease twice": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				in["4.InRelease"] = in["1.InRelease"]
			}
		}, want: "base_download_refused why=twice: "},
		"a record's file of another name": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleRecord {
				in["notes.txt"] = []byte("x")
			}
		}, want: "base_download_refused why=not a file of a record's"},
		"a template past its cap": {alter: func(role string, in map[string][]byte) {
			if role == baseindex.RoleBase {
				in["template.raw"] = make([]byte, 2*testTemplate)
			}
		}, want: "base_download_refused why=template.raw"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDLTest(t)
			d.publish(t, d.root, tc.alter)
			if tc.before != nil {
				tc.before(t, d)
			}
			if err := d.build(t); err != nil {
				t.Fatal(err)
			}
			if key, built := d.imported(); key != "" || !built {
				t.Errorf("imported %q, built %v", key, built)
			}
			if !slices.ContainsFunc(d.said.Names(), func(s string) bool { return strings.HasPrefix(s, tc.want) }) {
				t.Errorf("said %q, want %s", d.said.Names(), tc.want)
			}
			if left, _ := os.ReadDir(d.b.Dirs.Downloads()); len(left) != 0 {
				t.Errorf("downloads left: %v", left)
			}
			// No download took a snapshot, so none is accepted.
			if acc, err := state.ReadPublished(d.b.Dirs); err == nil && acc.Snapshot != "" {
				t.Errorf("published.json %+v", acc)
			}
		})
	}
}

// A download that stalls once some of it came keeps what came, and fails
// saying the next run goes on from there, rather than building base: the
// next run asks only for the rest.
func TestDownloadStalled(t *testing.T) {
	d := newDLTest(t)
	p := d.publish(t, d.root, nil)
	name := baseindex.FileName(baseindex.RoleBase, d.root, d.s.Arch)
	d.srv.Fail(name, buildtest.Failure{Cut: 100}, buildtest.Failure{Status: http.StatusForbidden})
	d.b.downloadDelay = time.Millisecond
	err := d.build(t)
	if msg.IDOf(err) != "base_download_stalled" {
		t.Fatalf("got %v", err)
	}
	part := d.b.Dirs.Download(d.fileOf(p, baseindex.RoleBase).SHA256) + ".part"
	if fi, err := os.Stat(part); err != nil || fi.Size() != 100 {
		t.Fatalf("part: %v, %v", fi, err)
	}
	if key, built := d.imported(); key != "" || built {
		t.Errorf("imported %q, built %v", key, built)
	}
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	if got := d.srv.Ranges(name); len(got) != 3 || got[2] != "bytes=100-" {
		t.Errorf("ranges %q", got)
	}
	if key, built := d.imported(); key == "" || built {
		t.Errorf("imported %q, built %v", key, built)
	}
}

// A download whose network stops sending tries again from what came, and
// once five tries in a row bring nothing, it stalls (base_download_stalled)
// keeping its part; one that never brought a byte is unreachable, as a
// network that blocks GitHub's files is, and falls back. On a network in
// memory, in a bubble of its own time.
func TestDownloadStallsInTime(t *testing.T) {
	body := bytes.Repeat([]byte("published"), 4096)
	sum := sha256.Sum256(body)
	file := baseindex.File{Name: "base-x", Tag: "base-1", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}
	for name, tc := range map[string]struct {
		fails []buildtest.Failure
		want  string
		had   int64 // the part an earlier run left
		part  int64
		// kernel is a kernel's download, whose stall says so.
		kernel bool
	}{
		"stalled midway": {
			fails: []buildtest.Failure{{Cut: 100, Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}},
			want:  "base_download_stalled", part: 100,
		},
		"a kernel's, stalled midway": {
			fails: []buildtest.Failure{{Cut: 100, Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}},
			want:  "kernel_download_stalled", part: 100, kernel: true,
		},
		"nothing ever came": {
			fails: []buildtest.Failure{{Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}},
			want:  "unreachable",
		},
		"nothing more came after an earlier run's part": {
			had:   100,
			fails: []buildtest.Failure{{Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}, {Hang: true}},
			want:  "unreachable", part: 100,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := buildtest.NewBaseHandler()
				h.Publish("base-1", map[string][]byte{"base-x": body})
				h.Fail("base-x", tc.fails...)
				c, stop := serveMem(t, h)
				defer stop()
				dir := t.TempDir()
				e := &Env{Dirs: paths.Dirs{Data: dir}, Reporter: &msg.Fake{}, BaseURL: "http://base", publishedClient: c}
				if tc.had > 0 {
					write(t, e.Dirs.Download(file.SHA256)+".part", string(body[:tc.had]))
				}
				f := fetched{Builds: Builds{e}, p: Published{Index: baseindex.Index{Serial: 1}}, kernel: tc.kernel}
				_, err := f.fetchAll(t.Context(), []baseindex.File{file})
				got := msg.IDOf(err)
				if pe, ok := errors.AsType[*PublishedError](err); ok && pe.Reason == PublishedUnreachable {
					got = "unreachable"
				}
				if got != tc.want {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
				fi, err := os.Stat(e.Dirs.Download(file.SHA256) + ".part")
				if tc.part > 0 && (err != nil || fi.Size() != tc.part) || tc.part == 0 && err == nil && fi.Size() != 0 {
					t.Errorf("part: %v, %v", fi, err)
				}
			})
		})
	}
}

// serveMem serves h on a network in memory, returning a client that
// reaches it as http://base and a stop that ends both.
func serveMem(t *testing.T, h http.Handler) (c *fetch.Client, stop func()) {
	t.Helper()
	var n memnet.Network
	l, err := n.Listen("base:80")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(l)
	}()
	c = fetch.NewClient(time.Hour, fetch.SameScheme)
	c.Transport().DialContext = n.DialContext
	c.Transport().Proxy = nil
	return c, func() {
		c.Transport().CloseIdleConnections()
		_ = srv.Close()
		<-done
	}
}

// fileOf is p's file of role.
func (d *dlTest) fileOf(p buildtest.Publication, role string) baseindex.File {
	for _, f := range slices.Concat(p.Root.Files, p.Kernel.Files) {
		if f.Role == role {
			return f
		}
	}
	return baseindex.File{}
}

// Base is made from a download holding its bundle's lock, though the
// bundle is kept already, so devvm gc can't delete the bundle base boots
// meanwhile, and each downloaded file's own lock, so two devvms whose
// images share a file never write it at once. A failure of this
// machine's, such as the backend's, keeps what came for the next run,
// which downloads nothing again.
func TestDownloadLocks(t *testing.T) {
	d := newDLTest(t)
	p := d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	key, _ := d.imported()
	if err := (Images{d.b}).DeleteKey(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	base := d.fileOf(p, baseindex.RoleBase)
	var held []bool
	d.f.OnCall = func(method string) {
		if method != "ImportBase" {
			return
		}
		for _, path := range []string{mustLock(t, d.b.Dirs, p.Kernel.Key), d.b.Dirs.DownloadLock(base.SHA256)} {
			h, err := platform.LockHeld(path)
			held = append(held, h && err == nil)
		}
	}
	d.f.Errs = map[string]error{"ImportBase": errors.New("the backend failed")}
	d.b.looked = false
	if err := d.build(t); err == nil || !strings.Contains(err.Error(), "the backend failed") {
		t.Fatalf("got %v", err)
	}
	if !slices.Equal(held, []bool{true, true}) {
		t.Errorf("locks held as base was made: %v", held)
	}
	if _, err := os.Stat(d.b.Dirs.Download(base.SHA256)); err != nil {
		t.Errorf("the download went: %v", err)
	}
	asked := len(d.srv.Ranges(base.Name))
	d.f.Errs, d.b.looked = nil, false
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	if got := len(d.srv.Ranges(base.Name)); got != asked {
		t.Errorf("the base's file asked for again: %d, then %d", asked, got)
	}
	if left, _ := os.ReadDir(d.b.Dirs.Downloads()); len(left) != 0 {
		t.Errorf("downloads left: %v", left)
	}
}

// devvm rebuild base takes the newest published base when its snapshot
// is newer than the pin: it downloads it, moving the pin, with no build,
// and deletes the old base. One no newer than the pin, and a download
// refused after the question, say why and build at the newest snapshot;
// --local (Local) asks the server nothing and builds.
func TestRebuildDownloads(t *testing.T) {
	rebuild := func(t *testing.T, d *dlTest) {
		t.Helper()
		d.b.Force, d.b.looked = true, false
		if err := (Builds{d.b}).Rebuild(t.Context(), image.Base); err != nil {
			t.Fatal(err)
		}
	}
	// builtAt builds base on this machine at the snapshot of at, before
	// anything is published, then moves the snapshot service back to the
	// published base's.
	builtAt := func(t *testing.T, d *dlTest, at string) string {
		t.Helper()
		published := d.s.At
		d.at(t, at)
		if err := d.build(t); err != nil {
			t.Fatal(err)
		}
		old, err := d.b.Key(image.Base)
		if err != nil {
			t.Fatal(err)
		}
		d.at(t, published)
		return old
	}
	pinned := func(t *testing.T, d *dlTest) string {
		t.Helper()
		pin, err := state.ReadSnapshotPin(d.b.Dirs)
		if err != nil {
			t.Fatal(err)
		}
		return pin.Time
	}
	t.Run("newer", func(t *testing.T) {
		d := newDLTest(t)
		old := builtAt(t, d, "20261127T000000Z")
		d.publish(t, d.root, nil)
		n := len(d.f.Calls())
		rebuild(t, d)
		calls := d.f.Calls()[n:]
		if slices.ContainsFunc(calls, func(c backendtest.Call) bool { return c.Method == "BuildImage" }) ||
			!slices.ContainsFunc(calls, func(c backendtest.Call) bool { return c.Method == "ImportBase" }) {
			t.Errorf("called %q", d.f.Methods())
		}
		if got := pinned(t, d); got != d.s.At {
			t.Errorf("pinned %s", got)
		}
		if !slices.ContainsFunc(calls, func(c backendtest.Call) bool { return c.Method == "DeleteImage" && c.Args[0] == old }) {
			t.Errorf("the old base %s stays", old)
		}
	})
	t.Run("no newer", func(t *testing.T) {
		d := newDLTest(t)
		d.publish(t, d.root, nil)
		if err := d.build(t); err != nil {
			t.Fatal(err)
		}
		d.at(t, "20261129T000000Z")
		n := len(d.f.Calls())
		rebuild(t, d)
		if !slices.ContainsFunc(d.f.Calls()[n:], func(c backendtest.Call) bool { return c.Method == "BuildImage" }) {
			t.Errorf("not built: %q", d.f.Methods())
		}
		if !slices.Contains(d.said.Names(), "base_download_older pinned=20261128T000000Z published=20261128T000000Z") {
			t.Errorf("said %q", d.said.Names())
		}
		if got := pinned(t, d); got != "20261129T000000Z" {
			t.Errorf("pinned %s", got)
		}
	})
	t.Run("refused", func(t *testing.T) {
		d := newDLTest(t)
		builtAt(t, d, "20261127T000000Z")
		d.publish(t, d.root, baseAlterQcow2)
		n := len(d.f.Calls())
		rebuild(t, d)
		calls := d.f.Calls()[n:]
		if !slices.ContainsFunc(calls, func(c backendtest.Call) bool { return c.Method == "BuildImage" }) ||
			slices.ContainsFunc(calls, func(c backendtest.Call) bool { return c.Method == "ImportBase" }) {
			t.Errorf("called %q", d.f.Methods())
		}
		if !slices.ContainsFunc(d.said.Names(), func(s string) bool { return strings.HasPrefix(s, "base_download_refused") }) {
			t.Errorf("said %q", d.said.Names())
		}
		if got := pinned(t, d); got != d.s.At {
			t.Errorf("pinned %s", got)
		}
	})
	t.Run("local", func(t *testing.T) {
		d := newDLTest(t)
		builtAt(t, d, "20261127T000000Z")
		d.publish(t, d.root, nil)
		asked := d.srv.Requests()
		d.b.Local = true
		n := len(d.f.Calls())
		rebuild(t, d)
		if got := d.srv.Requests(); got != asked {
			t.Errorf("asked the server %d times", got-asked)
		}
		if !slices.ContainsFunc(d.f.Calls()[n:], func(c backendtest.Call) bool { return c.Method == "BuildImage" }) {
			t.Errorf("not built: %q", d.f.Methods())
		}
	})
}

// baseAlterQcow2 puts a disk image's header in a published root.
func baseAlterQcow2(_ string, in map[string][]byte) {
	if f, ok := in["root.erofs"]; ok {
		in["root.erofs"] = append([]byte("QFI\xfb"), f[4:]...)
	}
}

// mustLock is the path of the image lock of key.
func mustLock(t *testing.T, d paths.Dirs, key string) string {
	t.Helper()
	path, err := state.ImageLock(d, key)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Two devvms that make base at once download it once: the second waits
// for the first's lock, then finds base made.
func TestDownloadOnceAtATime(t *testing.T) {
	d := newDLTest(t)
	p := d.publish(t, d.root, nil)
	b := d.b
	other := &Env{
		Dirs: b.Dirs, Assets: b.Assets, Backend: b.Backend, Review: b.Review, Tools: b.Tools, Layout: b.Layout,
		Snapshots: b.Snapshots, SnapshotAt: b.SnapshotAt, BaseURL: b.BaseURL, BaseKeys: b.BaseKeys, Now: b.Now,
		Reporter: &msg.Fake{}, templateSize: b.templateSize,
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, e := range []*Env{d.b, other} {
		wg.Go(func() { errs[i] = (Builds{e}).Build(t.Context(), image.Base) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if got := d.srv.Ranges(d.fileOf(p, baseindex.RoleBase).Name); len(got) != 1 {
		t.Errorf("the base's file asked for %d times", len(got))
	}
}
