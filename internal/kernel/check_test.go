package kernel

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// checkArchive writes a made-up live archive into dir whose updates
// pocket has the kernel at abi and version, signed by k and dated date,
// and returns a Checker of it for d.
func checkArchive(t *testing.T, d paths.Dirs, dir string, k ubuntutest.Key, date time.Time, abi, version string) Checker {
	t.Helper()
	list := "Package: linux-image-generic\nVersion: 9\nDepends: linux-image-" + abi + "-generic\n\n" +
		"Package: linux-image-unsigned-" + abi + "-generic\nVersion: " + version + "\n"
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write([]byte(list)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suite := range ubuntu.RequiredSuites() {
		files := map[string][]byte{"main/binary-arm64/Packages.gz": gz.Bytes()}
		in := k.InRelease(suite, date, files)
		at := filepath.Join(dir, "dists", suite)
		if err := os.MkdirAll(filepath.Join(at, "main", "binary-arm64"), 0o750); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string][]byte{"InRelease": in, "main/binary-arm64/Packages.gz": gz.Bytes()} {
			if err := os.WriteFile(filepath.Join(at, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The archive is read on a day of the tests' own, never the real clock's.
	now := func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
	f := &ubuntu.Finder{Arch: "arm64", Assets: fstest.MapFS{ubuntu.ArchiveKeyring: {Data: k.Keyring}}, Client: ubuntu.NewClient(), Now: now}
	return Checker{Dirs: d, Finder: f, Archive: "file://" + dir}
}

// current makes a bundle of version from the snapshot at the current one
// in d.
func current(t *testing.T, d paths.Dirs, version, snapshot string) Record {
	t.Helper()
	key := "0123456789ab"
	rec := "key " + key + "\npackage-version " + version + "\nrelease 7.0.0-44-generic\narch arm64\nsnapshot " + snapshot + "\nbusybox-static 1\n"
	if err := os.MkdirAll(d.Kernel(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.KernelFile(key, paths.KernelRecordFile), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteKernelPin(d, state.KernelPin{Current: key}); err != nil {
		t.Fatal(err)
	}
	got, ok := Current(d)
	if !ok {
		t.Fatal("no current bundle")
	}
	return got
}

// The check records the archive's newest kernel and when it tried, and a
// newer one than the current bundle's is Newer; one that fails keeps what
// was known but the try's time; it's due a day after its last try. A
// machine with no current bundle checks nothing.
func TestCheck(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	k := ubuntutest.NewKey()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := checkArchive(t, d, t.TempDir(), k, now.Add(-time.Hour), "7.0.0-45", "7.0.0-45.45")
	if err := c.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.KernelCheck()); err == nil {
		t.Error("checked with no current bundle")
	}
	rec := current(t, d, "7.0.0-44.44", "20261128T000000Z")
	if !ReadKnown(d).Due(now) {
		t.Error("not due before any check")
	}
	if err := c.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	known := ReadKnown(d)
	if known.Newest != "7.0.0-45.45" || !known.Checked.Equal(now) || !known.Tried.Equal(now) {
		t.Errorf("known %+v", known)
	}
	if v := known.Newer(rec); v != "7.0.0-45.45" {
		t.Errorf("Newer = %q", v)
	}
	if known.Due(now.Add(time.Hour)) || !known.Due(now.Add(CheckEvery)) || !known.Due(now.Add(-time.Hour)) {
		t.Error("due at the wrong times")
	}
	// Stale once it has tried for over a week since it last read the
	// archive, or, when it never has, since the bundle became current.
	var never time.Time
	if known.Stale(never) || (Known{Tried: now}).Stale(never) || (Known{Checked: now, Tried: now.Add(StaleAfter)}).Stale(never) ||
		!(Known{Checked: now, Tried: now.Add(StaleAfter + time.Hour)}).Stale(never) ||
		(Known{Tried: now.Add(StaleAfter)}).Stale(now) || !(Known{Tried: now.Add(StaleAfter + time.Hour)}).Stale(now) {
		t.Error("stale at the wrong times")
	}
	// The same kernel as the bundle's, or an older one: none newer.
	for _, v := range []string{"7.0.0-44.44", "7.0.0-43.43", "not a version!"} {
		if got := (Known{Newest: v}).Newer(rec); got != "" {
			t.Errorf("Newer of %q = %q", v, got)
		}
	}
	// Offline: what was known stays, the try is recorded.
	c.Archive = "file://" + filepath.Join(t.TempDir(), "gone")
	later := now.Add(CheckEvery)
	if err := c.Refresh(t.Context(), later); err == nil {
		t.Error("an archive that isn't there checked out")
	}
	if known := ReadKnown(d); known.Newest != "7.0.0-45.45" || !known.Checked.Equal(now) || !known.Tried.Equal(later) {
		t.Errorf("offline: %+v", known)
	}
	// A mirror older than the current bundle's snapshot names nothing,
	// and checks nothing; one over a week old fails the check.
	older := checkArchive(t, d, t.TempDir(), k, time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), "7.0.0-99", "7.0.0-99.99")
	if err := older.Refresh(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if known := ReadKnown(d); known.Newest != "7.0.0-45.45" || !known.Checked.Equal(now) {
		t.Errorf("an older mirror: %+v", known)
	}
	stale := checkArchive(t, d, t.TempDir(), k, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), "7.0.0-99", "7.0.0-99.99")
	if err := stale.Refresh(t.Context(), later); err == nil {
		t.Error("a mirror a month old checked out")
	}
	if known := ReadKnown(d); known.Newest != "7.0.0-45.45" || !known.Checked.Equal(now) {
		t.Errorf("a stale mirror: %+v", known)
	}
	// A record that isn't one is none.
	for _, bad := range []string{`{"newest": "a b"}`, `{"published": "a b"}`} {
		if err := os.WriteFile(d.KernelCheck(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if known := ReadKnown(d); known != (Known{}) {
			t.Errorf("a bad record %s: %+v", bad, known)
		}
	}
}

// With devvm's published base to download kernels from, the check also
// records the newest kernel it has, which is the newer one a launch says,
// and when the archive first had its newest; a published base that lags
// the archive by over a week is Behind, and one that can't be read keeps
// what was known.
func TestCheckPublished(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	k := ubuntutest.NewKey()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := checkArchive(t, d, t.TempDir(), k, now.Add(-time.Hour), "7.0.0-45", "7.0.0-45.45")
	rec := current(t, d, "7.0.0-44.44", "20261128T000000Z")
	published, perr := "7.0.0-44.44", error(nil)
	c.Published = func(context.Context) (string, error) { return published, perr }
	if err := c.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	known := ReadKnown(d)
	if known.Published != "7.0.0-44.44" || !known.Since.Equal(now) || known.PublishedNewer(rec) != "" {
		t.Errorf("known %+v", known)
	}
	if v, _ := known.Behind(rec, now.Add(StaleAfter)); v != "" {
		t.Errorf("behind within a week: %q", v)
	}
	if v, since := known.Behind(rec, now.Add(StaleAfter+time.Hour)); v != "7.0.0-45.45" || !since.Equal(now) {
		t.Errorf("behind after a week: %q, %v", v, since)
	}
	// The archive moving on while the published base lags keeps when it
	// started lagging, so a pipeline that stopped is still found a week on.
	later := now.Add(CheckEvery)
	c2 := checkArchive(t, d, t.TempDir(), k, later.Add(-time.Hour), "7.0.0-46", "7.0.0-46.46")
	c2.Published = c.Published
	if err := c2.Refresh(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if known = ReadKnown(d); known.Newest != "7.0.0-46.46" || !known.Since.Equal(now) {
		t.Errorf("the archive moved on: %+v", known)
	}
	// The published kernel moving on, still behind, starts the week again:
	// a pipeline that runs behind isn't one that stopped.
	published = "7.0.0-45.45"
	later = later.Add(CheckEvery)
	if err := c2.Refresh(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if known = ReadKnown(d); !known.Since.Equal(later) {
		t.Errorf("the published kernel moved on: %+v", known)
	}
	// The published base catching up is newer, and nothing's behind.
	published = "7.0.0-46.46"
	later = later.Add(CheckEvery)
	if err := c2.Refresh(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	known = ReadKnown(d)
	if !known.Since.IsZero() || known.PublishedNewer(rec) != "7.0.0-46.46" {
		t.Errorf("known %+v", known)
	}
	if v, _ := known.Behind(rec, later.Add(StaleAfter*2)); v != "" {
		t.Errorf("behind once published: %q", v)
	}
	// An index that can't be read fails the check and keeps what was known.
	published, perr = "", errors.New("offline")
	if err := c2.Refresh(t.Context(), later.Add(CheckEvery)); err == nil {
		t.Error("an index that can't be read checked out")
	}
	if known := ReadKnown(d); known.Published != "7.0.0-46.46" {
		t.Errorf("known %+v", known)
	}
}
