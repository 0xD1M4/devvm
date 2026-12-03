package ubuntu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// snapshotAt is the time the snapshot tests pin.
const snapshotAt = "20261128T000000Z"

// at is snapshotAt as a time, moved by d.
func at(d time.Duration) time.Time { return time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC).Add(d) }

func TestSnapshotTime(t *testing.T) {
	if got := SnapshotTime(time.Date(2026, 11, 28, 13, 4, 5, 6, time.FixedZone("x", 3600))); got != "20261128T120405Z" {
		t.Errorf("got %s", got)
	}
	if got, err := ParseSnapshotTime(snapshotAt); err != nil || !got.Equal(at(0)) {
		t.Errorf("got %s, %v", got, err)
	}
	for _, bad := range []string{"", "latest", "20261128", "20261128T000000", "20261128T000000Z/x"} {
		if _, err := ParseSnapshotTime(bad); err == nil {
			t.Errorf("%q: read as a time", bad)
		}
	}
}

// A suite's InRelease is the snapshot's when it's dated as the archive
// was then, never after the snapshot's time: the release pocket on or
// after release day, any other pocket within a day before the snapshot's
// time.
func TestInSnapshot(t *testing.T) {
	released := day(Released)
	for _, c := range []struct {
		suite string
		date  time.Time
		want  bool
	}{
		{Series, released.Add(18 * time.Hour), true},
		{Series, released.Add(-time.Minute), false},
		// Republished after release day, as a new archive key would have
		// it signed again, but not after the snapshot.
		{Series, released.Add(24 * time.Hour), true},
		{Series, at(-time.Hour), true},
		{Series, at(time.Minute), false},
		{Series + "-updates", at(-time.Hour), true},
		{Series + "-updates", at(0), true},
		{Series + "-security", at(-24 * time.Hour), true},
		{Series + "-security", at(-25 * time.Hour), false},
		{Series + "-updates", at(time.Minute), false},
	} {
		if got := (Release{Suite: c.suite, Date: c.date}).InSnapshot(at(0)); got != c.want {
			t.Errorf("%s dated %s: %v, want %v", c.suite, c.date, got, c.want)
		}
	}
}

// snapshotDir is a snapshot service's folder, with each suite's InRelease
// at snapshotAt signed by k and dated as dates has it (the snapshot's own
// dates for those it doesn't name).
func snapshotDir(t *testing.T, k ubuntutest.Key, dates map[string]time.Time) string {
	t.Helper()
	dir := t.TempDir()
	for _, suite := range SnapshotSuites() {
		date, ok := dates[suite]
		if !ok {
			date = at(-2 * time.Hour)
			if suite == Series {
				date = day(Released).Add(18 * time.Hour)
			}
		}
		p := filepath.Join(dir, snapshotAt, "dists", suite, "InRelease")
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		write(t, p, string(k.InRelease(suite, date, map[string][]byte{"main/binary-arm64/Packages": []byte("Package: x\n")})))
	}
	return dir
}

// wantWhy checks that err's reason says why.
func wantWhy(t *testing.T, err error, why string) {
	t.Helper()
	got := msg.NamesOf(err)
	if _, rest, ok := strings.Cut(got, " why="); !ok || !strings.Contains(rest, why) {
		t.Errorf("got %s, want why %q", got, why)
	}
}

func snapshotFinder(url string, k ubuntutest.Key) *Finder {
	return &Finder{SnapshotURL: url, Assets: fstest.MapFS{ArchiveKeyring: {Data: k.Keyring}}, Client: NewClient(), Lists: NewClient(), Now: then}
}

// fakeServer is a server at fake:// of files, by host and path, which
// counts each path asked for in asked; anything else is a 404.
func fakeServer(files map[string][]byte, asked map[string]int) roundTrip {
	return func(r *http.Request) (*http.Response, error) {
		p := r.URL.Host + r.URL.Path
		asked[p]++
		b, ok := files[p]
		if !ok {
			return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: http.NoBody, Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
	}
}

// A snapshot's package list comes from Ubuntu's archive by its SHA-256
// when the archive still has it, from a mirror first, and else from the
// snapshot service; what a server gives that isn't the list its InRelease
// names, packed or unpacked, is passed over, and a list no server gives
// is snapshot_list_unreachable, naming it.
func TestSnapshotList(t *testing.T) {
	t.Parallel()
	k := ubuntutest.NewKey()
	list := []byte("Package: x\nVersion: 1\n")
	gz := gzipped(t, string(list))
	other := gzipped(t, "Package: y\nVersion: 1\n")
	in := k.InRelease(Series+"-updates", at(-time.Hour), map[string][]byte{"main/binary-arm64/Packages": list, "main/binary-arm64/Packages.gz": gz})
	r, err := VerifyRelease(fstest.MapFS{ArchiveKeyring: {Data: k.Keyring}}, in, then())
	if err != nil {
		t.Fatal(err)
	}
	l := r.ListsFor("arm64")[0]
	sum := sha256.Sum256(gz)
	byHash := "/dists/" + Series + "-updates/main/binary-arm64/by-hash/SHA256/" + hex.EncodeToString(sum[:])
	snap := "snap/" + snapshotAt + "/dists/" + Series + "-updates/main/binary-arm64/Packages.gz"
	for _, c := range []struct {
		name  string
		files map[string][]byte
		want  string // the path it comes from; "" when none gives it
	}{
		{"the archive", map[string][]byte{"archive" + byHash: gz, snap: gz}, "archive" + byHash},
		{"the mirror first", map[string][]byte{"mirror" + byHash: gz, "archive" + byHash: gz}, "mirror" + byHash},
		{"the snapshot", map[string][]byte{snap: gz}, snap},
		{"another list from the archive", map[string][]byte{"mirror" + byHash: other, "archive" + byHash: append(slices.Clone(gz), 0), snap: gz}, snap},
		{"none", map[string][]byte{"archive" + byHash: other}, ""},
		{"another list from the snapshot", map[string][]byte{snap: other}, ""},
	} {
		asked := map[string]int{}
		f := snapshotFinder("fake://snap", k)
		f.Lists.Transport().RegisterProtocol("fake", fakeServer(c.files, asked))
		b, err := f.SnapshotList(t.Context(), snapshotAt, r, l, []string{"fake://mirror", "fake://archive/"})
		if c.want == "" {
			wantMsg(t, err, "snapshot_list_unreachable", "list="+Series+"-updates/main/binary-arm64/Packages", "time="+snapshotAt)
			continue
		}
		if err != nil || !bytes.Equal(b, gz) {
			t.Errorf("%s: %v", c.name, err)
		}
		for p, n := range asked {
			if n != 1 {
				t.Errorf("%s: asked for %s %d times", c.name, p, n)
			}
		}
		if _, after := asked[snap]; after && c.want != snap {
			t.Errorf("%s: asked the snapshot service too", c.name)
		}
		if asked[c.want] != 1 {
			t.Errorf("%s: not from %s: %v", c.name, c.want, asked)
		}
	}
	// A run that's been stopped asks for nothing more.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	asked := map[string]int{}
	f := snapshotFinder("fake://snap", k)
	f.Lists.Transport().RegisterProtocol("fake", fakeServer(map[string][]byte{snap: gz}, asked))
	if _, err := f.SnapshotList(ctx, snapshotAt, r, l, []string{"fake://archive"}); !errors.Is(err, context.Canceled) {
		t.Errorf("stopped: %v", err)
	}
	// An InRelease whose gzip, though its SHA-256 is the one named, isn't
	// one, is cut short, or unpacks to another list.
	for name, named := range map[string][]byte{"not gzip": []byte("not gzip"), "cut short": gz[:len(gz)-6], "another list": other} {
		odd := k.InRelease(Series+"-updates", at(-time.Hour), map[string][]byte{"main/binary-arm64/Packages": list, "main/binary-arm64/Packages.gz": named})
		ro, err := VerifyRelease(fstest.MapFS{ArchiveKeyring: {Data: k.Keyring}}, odd, then())
		if err != nil {
			t.Fatal(err)
		}
		f = snapshotFinder("fake://snap", k)
		f.Lists.Transport().RegisterProtocol("fake", fakeServer(map[string][]byte{snap: named}, map[string]int{}))
		if _, err = f.SnapshotList(t.Context(), snapshotAt, ro, ro.ListsFor("arm64")[0], nil); msg.IDOf(err) != "snapshot_list_unreachable" {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An InRelease that names no gzip of the list.
	bare := k.InRelease(Series+"-updates", at(-time.Hour), map[string][]byte{"main/binary-arm64/Packages": list})
	if r, err = VerifyRelease(fstest.MapFS{ArchiveKeyring: {Data: k.Keyring}}, bare, then()); err != nil {
		t.Fatal(err)
	}
	_, err = snapshotFinder("fake://snap", k).SnapshotList(t.Context(), snapshotAt, r, r.ListsFor("arm64")[0], nil)
	wantMsg(t, err, "snapshot_list_unreachable")
}

// Pinning a snapshot fetches each suite's InRelease at its time, checks
// its signature and dates, and keeps its SHA-256.
func TestSnapshot(t *testing.T) {
	t.Parallel()
	k := ubuntutest.NewKey()
	dir := snapshotDir(t, k, nil)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	for _, url := range []string{"file://" + dir, srv.URL} {
		p, files, err := snapshotFinder(url, k).Snapshot(t.Context(), snapshotAt)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		if p.Time != snapshotAt || len(p.InRelease) != 3 || len(files) != 3 {
			t.Fatalf("%s: pinned %+v", url, p)
		}
		for _, suite := range SnapshotSuites() {
			b, err := os.ReadFile(filepath.Join(dir, snapshotAt, "dists", suite, "InRelease")) //nolint:gosec // the test's own
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(b)
			if p.InRelease[suite] != hex.EncodeToString(sum[:]) {
				t.Errorf("%s: %s's SHA-256 is %s", url, suite, p.InRelease[suite])
			}
			if !bytes.Equal(files[suite], b) {
				t.Errorf("%s: %s's InRelease isn't the one it fetched", url, suite)
			}
		}
		if !p.Pinned.Equal(then()) {
			t.Errorf("pinned at %s", p.Pinned)
		}
	}
}

// roundTrip is an http.RoundTripper of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// failing is a snapshot service at fake://snap that answers 503 to the
// first fails requests for each file, then serves dir's, counting the
// requests for each path.
func failing(dir string, fails int, tries map[string]int) roundTrip {
	return func(r *http.Request) (*http.Response, error) {
		tries[r.URL.Path]++
		if tries[r.URL.Path] <= fails {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Body: http.NoBody, Request: r}, nil
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(r.URL.Path))) //nolint:gosec // the test's own folder
		if err != nil {
			return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: http.NoBody, Request: r}, nil //nolint:nilerr // a file the server doesn't have is its 404
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
	}
}

// The snapshot service is tried again for over a minute, waiting longer
// each time, as it has answered 502 and 503 for minutes at a time: six
// failures in a row still pin, a seventh doesn't, and a file it doesn't
// have (404) isn't asked for again.
func TestSnapshotTriedAgain(t *testing.T) {
	t.Parallel()
	k := ubuntutest.NewKey()
	dir := snapshotDir(t, k, nil)
	// 1, 2, 4, 8, 16 and 32 s before each try after a file's first: for
	// each of the three files, or for the first alone, which fails.
	for _, c := range []struct {
		fails  int
		want   string
		waited time.Duration
	}{{6, "", 3 * 63 * time.Second}, {7, "snapshot_unreachable", 63 * time.Second}} {
		synctest.Test(t, func(t *testing.T) {
			tries := map[string]int{}
			f := snapshotFinder("fake://snap", k)
			f.RetryDelay = time.Second
			f.Client.Transport().RegisterProtocol("fake", failing(dir, c.fails, tries))
			start := time.Now()
			_, _, err := f.Snapshot(t.Context(), snapshotAt)
			first := "/" + snapshotAt + "/dists/" + Series + "/InRelease"
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("%d failures: %v", c.fails, err)
			case c.want != "":
				wantMsg(t, err, c.want)
				if tries[first] != 7 {
					t.Errorf("%d failures: asked %d times, want 7", c.fails, tries[first])
				}
			}
			if waited := time.Since(start); waited < c.waited || waited > c.waited+time.Second {
				t.Errorf("%d failures: waited %s, want %s", c.fails, waited, c.waited)
			}
		})
	}
	tries := map[string]int{}
	f := snapshotFinder("fake://snap", k)
	f.Client.Transport().RegisterProtocol("fake", failing(t.TempDir(), 0, tries))
	_, _, err := f.Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_unreachable")
	if n := tries["/"+snapshotAt+"/dists/"+Series+"/InRelease"]; n != 1 {
		t.Errorf("a missing file was asked for %d times", n)
	}
}

// A list's request may take minutes, but one whose server hasn't begun
// its answer after a minute has stalled, and is tried again.
func TestListClient(t *testing.T) {
	t.Parallel()
	if got := New(nil, "").Lists.Transport().ResponseHeaderTimeout; got != listWait || listWait != time.Minute {
		t.Errorf("waits %s for an answer", got)
	}
}

// Every fetch from the snapshot service, Ubuntu's or the one a test build
// names, gets its longer retries, the kernel check's lists at a snapshot
// among them; any other server gets the usual three.
func TestRetriesFor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		snapshot, u string
		want        int
	}{
		{"", SnapshotURL + "/" + snapshotAt + "/dists/resolute/InRelease", snapshotRetries},
		{"", SnapshotURL + "/" + snapshotAt + "/dists/resolute-updates/main/binary-arm64/Packages.gz", snapshotRetries},
		{"file:///tmp/snap", "file:///tmp/snap/" + snapshotAt + "/dists/resolute/InRelease", snapshotRetries},
		{"file:///tmp/snap", SnapshotURL + "/x", retries},
		{"", "http://ports.ubuntu.com/ubuntu-ports/dists/resolute-updates/InRelease", retries},
		{"", SnapshotURL + "x/y", retries},
	} {
		if got := (&Finder{SnapshotURL: c.snapshot}).retriesFor(c.u); got != c.want {
			t.Errorf("%s with %q: %d, want %d", c.u, c.snapshot, got, c.want)
		}
	}
}

// A snapshot that doesn't answer is unreachable; an InRelease another key
// signed, one dated outside the snapshot's time or another suite's is
// refused, naming the suite; a time that isn't one is refused before
// anything is fetched.
func TestSnapshotRefused(t *testing.T) {
	t.Parallel()
	k := ubuntutest.NewKey()
	if _, _, err := snapshotFinder("file://"+t.TempDir(), k).Snapshot(t.Context(), snapshotAt); err == nil {
		t.Fatal("pinned a snapshot that isn't there")
	} else {
		wantMsg(t, err, "snapshot_unreachable")
	}
	other := snapshotDir(t, ubuntutest.NewKey(), nil)
	_, _, err := snapshotFinder("file://"+other, k).Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series)
	wantWhy(t, err, "no valid signature")
	stale := snapshotDir(t, k, map[string]time.Time{Series + "-security": at(-48 * time.Hour)})
	_, _, err = snapshotFinder("file://"+stale, k).Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series+"-security")
	wantWhy(t, err, "dated")
	swapped := snapshotDir(t, k, nil)
	updates := filepath.Join(swapped, snapshotAt, "dists", Series+"-updates", "InRelease")
	if err := os.Rename(updates, filepath.Join(swapped, snapshotAt, "dists", Series+"-security", "InRelease")); err != nil {
		t.Fatal(err)
	}
	write(t, updates, string(k.InRelease(Series+"-security", at(-time.Hour), nil)))
	_, _, err = snapshotFinder("file://"+swapped, k).Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series+"-updates")
	wantWhy(t, err, "it's "+Series+"-security's InRelease")
	if _, _, err := snapshotFinder("file://"+swapped, k).Snapshot(t.Context(), "../x"); err == nil {
		t.Error("pinned a time that isn't one")
	}
}
