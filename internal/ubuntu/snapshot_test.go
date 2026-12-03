package ubuntu

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	return &Finder{SnapshotURL: url, Assets: fstest.MapFS{ArchiveKeyring: {Data: k.Keyring}}, Client: NewClient(), Now: then}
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
		p, err := snapshotFinder(url, k).Snapshot(t.Context(), snapshotAt)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		if p.Time != snapshotAt || len(p.InRelease) != 3 {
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
			_, err := f.Snapshot(t.Context(), snapshotAt)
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
	_, err := f.Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_unreachable")
	if n := tries["/"+snapshotAt+"/dists/"+Series+"/InRelease"]; n != 1 {
		t.Errorf("a missing file was asked for %d times", n)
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
	if _, err := snapshotFinder("file://"+t.TempDir(), k).Snapshot(t.Context(), snapshotAt); err == nil {
		t.Fatal("pinned a snapshot that isn't there")
	} else {
		wantMsg(t, err, "snapshot_unreachable")
	}
	other := snapshotDir(t, ubuntutest.NewKey(), nil)
	_, err := snapshotFinder("file://"+other, k).Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series)
	wantWhy(t, err, "no valid signature")
	stale := snapshotDir(t, k, map[string]time.Time{Series + "-security": at(-48 * time.Hour)})
	_, err = snapshotFinder("file://"+stale, k).Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series+"-security")
	wantWhy(t, err, "dated")
	swapped := snapshotDir(t, k, nil)
	updates := filepath.Join(swapped, snapshotAt, "dists", Series+"-updates", "InRelease")
	if err := os.Rename(updates, filepath.Join(swapped, snapshotAt, "dists", Series+"-security", "InRelease")); err != nil {
		t.Fatal(err)
	}
	write(t, updates, string(k.InRelease(Series+"-security", at(-time.Hour), nil)))
	_, err = snapshotFinder("file://"+swapped, k).Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series+"-updates")
	wantWhy(t, err, "it's "+Series+"-security's InRelease")
	if _, err := snapshotFinder("file://"+swapped, k).Snapshot(t.Context(), "../x"); err == nil {
		t.Error("pinned a time that isn't one")
	}
}
