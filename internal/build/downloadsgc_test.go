package build

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
)

// devvm gc deletes what downloads of the published base left in
// Downloads: a file or a part a week old, and a record's folder a killed
// run left, at any age; never one whose download a devvm holds, a part
// younger than a week, which the next run resumes, or a name devvm
// doesn't make.
func TestStaleDownloads(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	e := &Env{Dirs: d}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sum := func(c string) string { return strings.Repeat(c, 64) }
	old, fresh := now.Add(-DownloadsAge-time.Hour), now.Add(-DownloadsAge+time.Hour)
	for name, at := range map[string]time.Time{
		sum("a"):                            old,   // a whole file, a week old
		sum("b") + ".part":                  old,   // a part, a week old
		sum("c") + ".part":                  fresh, // a part the next run resumes
		sum("d"):                            old,   // held: another devvm downloads it
		recordDirPrefix + sum("e") + "-123": fresh, // a killed run's record
		recordDirPrefix + sum("d") + "-456": fresh, // held
		"notes.txt":                         old,   // not devvm's making
		sum("f")[:10] + ".part":             old,   // not a SHA-256
		recordDirPrefix + "x-1":             old,   // not a record's name
		filepath.Join(recordDirPrefix+sum("e")+"-123", "1.InRelease"): fresh,
	} {
		path := filepath.Join(d.Downloads(), name)
		if strings.HasPrefix(name, recordDirPrefix) && !strings.Contains(name, string(filepath.Separator)) {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			write(t, path, "x")
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(d.ImageLocks(), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := platform.LockFile(t.Context(), d.DownloadLock(sum("d")), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	s, err := Images{e}.StaleDownloads(now)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range s.Paths {
		names = append(names, filepath.Base(p))
	}
	want := []string{recordDirPrefix + sum("e") + "-123", sum("a"), sum("b") + ".part"}
	if !slices.Equal(names, want) || s.Size <= 0 {
		t.Fatalf("stale %q (%d bytes), want %q", names, s.Size, want)
	}
	n, err := Images{e}.DeleteDownloads(s)
	if err != nil || n != 3 {
		t.Fatalf("deleted %d, %v", n, err)
	}
	left, err := os.ReadDir(d.Downloads())
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 6 {
		t.Errorf("left %v", left)
	}
	if locks, _ := os.ReadDir(d.ImageLocks()); len(locks) != 1 {
		t.Errorf("locks left: %v", locks)
	}
	// None there: nothing to delete.
	if s, err := (Images{&Env{Dirs: paths.Dirs{Data: t.TempDir()}}}).StaleDownloads(now); err != nil || len(s.Paths) != 0 {
		t.Errorf("no downloads: %+v, %v", s, err)
	}
}

// One a devvm took the lock of since gc planned stays.
func TestDeleteDownloadsHeld(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	e := &Env{Dirs: d}
	sum := strings.Repeat("a", 64)
	write(t, d.Download(sum), "x")
	old := time.Now().Add(-2 * DownloadsAge)
	if err := os.Chtimes(d.Download(sum), old, old); err != nil {
		t.Fatal(err)
	}
	s, err := Images{e}.StaleDownloads(time.Now())
	if err != nil || len(s.Paths) != 1 {
		t.Fatalf("stale %+v, %v", s, err)
	}
	if err := os.MkdirAll(d.ImageLocks(), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := platform.LockFile(t.Context(), d.DownloadLock(sum), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if n, err := (Images{e}).DeleteDownloads(s); err != nil || n != 0 {
		t.Errorf("deleted %d, %v", n, err)
	}
	if _, err := os.Stat(d.Download(sum)); err != nil {
		t.Error(err)
	}
	// Resumed since, and left again: changed, so it stays too.
	unlock()
	now := time.Now()
	if err := os.Chtimes(d.Download(sum), now, now); err != nil {
		t.Fatal(err)
	}
	if n, err := (Images{e}).DeleteDownloads(s); err != nil || n != 0 {
		t.Errorf("resumed: deleted %d, %v", n, err)
	}
	if _, err := os.Stat(d.Download(sum)); err != nil {
		t.Error(err)
	}
}
