package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// errDown is a snapshot service that doesn't answer.
var errDown = errors.New("the snapshot service is down")

// storedGz is the file devvm's store keeps of the file whose SHA-256 is
// sum, unpacked.
func storedGz(t *testing.T, st *slimTest, sum string) []byte {
	t.Helper()
	f, err := os.Open(st.b.Dirs.SnapshotFile(sum))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A snapshot devvm has checked once comes from its store: the first pin
// of a time asks the snapshot service and keeps its InRelease files, each
// under its SHA-256, and the time's record; the next asks nothing, even
// with the service down. A stored file that no longer checks out is
// fetched again, and a time the store doesn't have fails as the service
// does.
func TestSnapshotFromStore(t *testing.T) {
	st := newSlimTest(t)
	pins := snapshotPins{Builds{st.b}}
	p, err := pins.at(t.Context(), st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.snaps.pins, []string{st.s.At}) || len(p.InRelease) != 3 {
		t.Fatalf("pinned %+v, asked %v", p, st.snaps.pins)
	}
	for suite, b := range st.s.InReleases() {
		if got := storedGz(t, st, p.InRelease[suite]); !bytes.Equal(got, b) {
			t.Errorf("%s's InRelease isn't kept", suite)
		}
	}
	if rec, err := state.ReadSnapshotRecord(st.b.Dirs, st.s.At); err != nil || rec.InRelease[ubuntu.Series] != p.InRelease[ubuntu.Series] {
		t.Errorf("record %+v, %v", rec, err)
	}
	st.snaps.err = errDown
	again, err := pins.at(t.Context(), st.s.At)
	if err != nil || len(st.snaps.pins) != 1 || again.InRelease[ubuntu.Series+"-updates"] != p.InRelease[ubuntu.Series+"-updates"] {
		t.Errorf("from the store: %+v, %v, asked %v", again, err, st.snaps.pins)
	}
	// A stored InRelease that's changed: asked for again, and kept again.
	write(t, st.b.Dirs.SnapshotFile(p.InRelease[ubuntu.Series+"-security"]), "not gzip")
	if _, err := pins.at(t.Context(), st.s.At); !errors.Is(err, errDown) || len(st.snaps.pins) != 2 {
		t.Errorf("a changed file: %v, asked %v", err, st.snaps.pins)
	}
	st.snaps.err = nil
	if _, err := pins.at(t.Context(), st.s.At); err != nil || len(st.snaps.pins) != 3 {
		t.Errorf("fetched again: %v, asked %v", err, st.snaps.pins)
	}
	st.snaps.err = errDown
	if _, err := pins.at(t.Context(), st.s.At); err != nil || len(st.snaps.pins) != 3 {
		t.Errorf("kept again: %v, asked %v", err, st.snaps.pins)
	}
	if _, err := pins.at(t.Context(), "20261129T000000Z"); !errors.Is(err, errDown) {
		t.Errorf("a time not stored: %v", err)
	}
}

// A first build, which pins the snapshot of the hour before now, pins
// instead the newest snapshot devvm has checked already, such as the one
// of a published base's record whose download was refused, when the
// snapshot service doesn't answer, and says so; not one older than a
// published base may be, nor when the service answered with something
// devvm refused, and never once a snapshot is pinned.
func TestSnapshotFirstFromStore(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		now    time.Time
		pinned bool
		want   string // the snapshot pinned, "" for a build that fails
	}{
		"the service down":       {msg.SnapshotUnreachable("x"), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), false, "20261128T000000Z"},
		"the stored one too old": {msg.SnapshotUnreachable("x"), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), false, ""},
		"the service refused":    {msg.SnapshotRefused("resolute", "x", "y"), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), false, ""},
		"a snapshot pinned":      {msg.SnapshotUnreachable("x"), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), true, ""},
		// Older than a published base's snapshot this machine took.
		"below the published floor": {msg.SnapshotUnreachable("x"), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			st := newSlimTest(t)
			p, err := (snapshotPins{Builds{st.b}}).at(t.Context(), st.s.At)
			if err != nil {
				t.Fatal(err)
			}
			if name == "below the published floor" {
				if err := state.WritePublished(st.b.Dirs, state.Published{Serial: 1, Snapshot: "20261128T120000Z", Index: strings.Repeat("a", 64)}); err != nil {
					t.Fatal(err)
				}
			}
			if c.pinned {
				p.Time = "20261127T000000Z"
				if err := state.WriteSnapshotPin(st.b.Dirs, p); err != nil {
					t.Fatal(err)
				}
			}
			st.b.Now = func() time.Time { return c.now }
			st.b.SnapshotAt, st.snaps.err = "20261129T000000Z", c.err
			err = st.build(t)
			pin, _ := state.ReadSnapshotPin(st.b.Dirs)
			if c.want == "" {
				if err == nil && !c.pinned {
					t.Errorf("built, pinned %+v", pin)
				}
				if slices.ContainsFunc(st.said.Names(), func(n string) bool { return strings.HasPrefix(n, "snapshot_pinned_stored") }) {
					t.Errorf("said %q", st.said.Names())
				}
				return
			}
			if err != nil || pin.Time != c.want {
				t.Fatalf("pinned %+v: %v", pin, msg.NamesOf(err))
			}
			if !slices.Contains(st.said.Names(), "snapshot_pinned_stored time="+c.want) {
				t.Errorf("said %q", st.said.Names())
			}
		})
	}
}

// What the snapshot service gives is checked before it's kept: InRelease
// files that don't check out as the snapshot's leave nothing in the store.
func TestSnapshotStoreChecks(t *testing.T) {
	st := newSlimTest(t)
	st.snaps.s.At = "20261127T000000Z" // the files of another day's snapshot
	if _, err := (snapshotPins{Builds{st.b}}).at(t.Context(), st.s.At); msg.IDOf(err) != "snapshot_refused" {
		t.Errorf("got %v", msg.NamesOf(err))
	}
	if _, err := state.ReadSnapshotRecord(st.b.Dirs, st.s.At); err == nil {
		t.Error("recorded")
	}
}

// A snapshot's package lists for the build's architecture come from the
// store once devvm has them, and else from the snapshot service's
// SnapshotList, tried with Ubuntu's archive first, then kept: the second
// build's asks for none, even with the service down. One the store has
// lost, with the service down, fails the build.
func TestSnapshotListsFromStore(t *testing.T) {
	st := newSlimTest(t)
	pins := snapshotPins{Builds{st.b}}
	p, err := pins.at(t.Context(), st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	var shown []string
	fake(st.b).OnStatus = func(m msg.M) { shown = append(shown, m.Names()) }
	files, err := pins.files(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	// Under a status line, as it fetches; none for the store's.
	if !slices.Equal(shown, []string{"snapshot_lists_fetching time=" + st.s.At}) {
		t.Errorf("status lines %q", shown)
	}
	shown = nil
	if _, err := pins.files(t.Context(), p); err != nil || shown != nil {
		t.Errorf("from the store: %v, status lines %q", err, shown)
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.path)
	}
	want := []string{}
	for _, suite := range ubuntu.SnapshotSuites() {
		want = append(want, "dists/"+suite+"/InRelease", "dists/"+suite+"/"+st.s.List())
	}
	slices.Sort(paths)
	slices.Sort(want)
	if !slices.Equal(paths, want) {
		t.Errorf("files %q, want %q", paths, want)
	}
	// The release pocket's list and -security's are the same file, which
	// is fetched once.
	if len(st.snaps.lists) != 2 || !slices.Equal(st.snaps.archives, []string{ubuntu.ArchiveURL(archOf(st.b.Arch))}) {
		t.Errorf("asked for %q, the archive first %q", st.snaps.lists, st.snaps.archives)
	}
	st.snaps.err, st.snaps.listErr = errDown, errDown
	if _, err := pins.files(t.Context(), p); err != nil || len(st.snaps.lists) != 2 {
		t.Errorf("from the store: %v, asked %q", err, st.snaps.lists)
	}
	for _, f := range files {
		if strings.HasSuffix(f.path, "/Packages") {
			if err := os.Remove(st.b.Dirs.SnapshotFile(f.sum)); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if _, err := pins.files(t.Context(), p); !errors.Is(err, errDown) {
		t.Errorf("a list lost: %v", err)
	}
	// Your ubuntu-mirror is tried before Ubuntu's archive, and a test
	// build's archive alone in their place.
	st.snaps.listErr = nil
	write(t, st.b.Dirs.ConfigFile(), "ubuntu-mirror = \"http://mirror.example/ubuntu\"\n")
	if _, err := pins.files(t.Context(), p); err != nil || !slices.Equal(st.snaps.archives, []string{"http://mirror.example/ubuntu", ubuntu.ArchiveURL(archOf(st.b.Arch))}) {
		t.Errorf("the mirror first: %v, %q", err, st.snaps.archives)
	}
}

// packagesIn is the files of a build's packages' input, by name.
func packagesIn(t *testing.T, b []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = data
	}
}

// A slim base's build gets the snapshot's InRelease files and lists from
// devvm, under snapshot/ beside the packages' own input, so the build VM
// reads none from the snapshot service; a build of another key at the
// same snapshot then needs no snapshot service at all.
func TestSlimBuildSendsSnapshot(t *testing.T) {
	st := newSlimTest(t)
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	in := packagesIn(t, st.f.PackagesSent)
	for suite, b := range st.s.InReleases() {
		if !bytes.Equal(in["snapshot/dists/"+suite+"/InRelease"], b) {
			t.Errorf("%s's InRelease not sent", suite)
		}
		list, err := gunzip(st.s.ListGz(suite))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(in["snapshot/dists/"+suite+"/"+st.s.List()], list) {
			t.Errorf("%s's list not sent", suite)
		}
	}
	if _, ok := in["in/mirrors"]; !ok {
		t.Errorf("sent %v", slices.Collect(maps.Keys(in)))
	}
	// Another key at the same snapshot, its packages recorded again, with
	// the snapshot service down.
	key, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.RemovePackageSet(st.b.Dirs, key); err != nil {
		t.Fatal(err)
	}
	if err := (Images{st.b}).DeleteKey(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	st.snaps.err, st.snaps.listErr = errDown, errDown
	if err := st.build(t); err != nil {
		t.Fatalf("with the snapshot service down: %v", err)
	}
	if !bytes.Equal(packagesIn(t, st.f.PackagesSent)["snapshot/dists/"+ubuntu.Series+"/InRelease"], st.s.InReleases()[ubuntu.Series]) {
		t.Error("not sent from the store")
	}
}

// gunzip is b unpacked.
func gunzip(b []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// The store keeps the snapshots devvm may build from again, the one
// pinned and each kernel bundle's on this machine, and what was stored
// in the last hour; storing a snapshot deletes the rest's files, but a
// file another kept snapshot names.
func TestSnapshotStorePruned(t *testing.T) {
	st := newSlimTest(t)
	pins := snapshotPins{Builds{st.b}}
	old := st.s.At
	p, err := pins.at(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pins.files(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	// An hour and more on, a newer snapshot is pinned and stored.
	aged := time.Now().Add(-2 * time.Hour)
	entries, err := os.ReadDir(st.b.Dirs.Snapshots())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Chtimes(filepath.Join(st.b.Dirs.Snapshots(), e.Name()), aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	st.at(t, "20261129T000000Z")
	newer, err := pins.at(t.Context(), st.s.At)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.WriteSnapshotPin(st.b.Dirs, newer); err != nil {
		t.Fatal(err)
	}
	if _, err := pins.files(t.Context(), newer); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.b.Dirs.SnapshotRecord(old)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old snapshot's record stays: %v", err)
	}
	if _, err := os.Stat(st.b.Dirs.SnapshotFile(p.InRelease[ubuntu.Series+"-updates"])); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old snapshot's -updates stays: %v", err)
	}
	for suite, sum := range newer.InRelease {
		if _, err := os.Stat(st.b.Dirs.SnapshotFile(sum)); err != nil {
			t.Errorf("the pinned snapshot's %s: %v", suite, err)
		}
	}
	// A kernel bundle of the old snapshot keeps it.
	kd := st.b.Dirs.Kernel("0123456789ab")
	write(t, filepath.Join(kd, "bundle.txt"), "key 0123456789ab\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch "+archOf(st.b.Arch)+"\nsnapshot "+old+"\nbusybox-static 1\n")
	st.snaps.s.At = old
	if _, err := pins.at(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadDir(st.b.Dirs.Snapshots())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range stored {
		if err := os.Chtimes(filepath.Join(st.b.Dirs.Snapshots(), e.Name()), aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	if err := pins.prune("20261129T000000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := state.ReadSnapshotRecord(st.b.Dirs, old); err != nil {
		t.Errorf("the bundle's snapshot: %v", err)
	}
	for suite, sum := range p.InRelease {
		if _, err := os.Stat(st.b.Dirs.SnapshotFile(sum)); err != nil {
			t.Errorf("the bundle's snapshot's %s: %v", suite, err)
		}
	}
	// Without the bundle, it goes.
	if err := os.RemoveAll(kd); err != nil {
		t.Fatal(err)
	}
	if err := pins.prune("20261129T000000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.b.Dirs.SnapshotRecord(old)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old snapshot's record stays with no bundle: %v", err)
	}
}
