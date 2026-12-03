package build

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/devvmhq/devvm/internal/platform"
)

// What devvm gc deletes of Downloads, the published base's files while
// they download: a download goes as soon as base is made from it, or a
// check refused it, and a stalled one's part stays for the next run to
// resume, so what's left there is a download nothing took for a week, or
// a record's folder that a killed run left. Each is passed over while a
// devvm holds its file's lock (paths.Dirs' DownloadLock), as it's
// downloading or reading it.

// DownloadsAge is how long devvm gc leaves a published file, whole or in
// part, after it last changed: a download stalled on a slow network is
// resumed by the next run that needs it, and one left for a week is
// likely of a base no run takes any more.
const DownloadsAge = 7 * 24 * time.Hour

// downloadName is the name of a published file in Downloads, or of its
// part.
var downloadName = regexp.MustCompile(`^([0-9a-f]{64})(\.part)?$`)

// recordName is the name of a downloaded record's folder in Downloads.
var recordName = regexp.MustCompile(`^` + regexp.QuoteMeta(recordDirPrefix) + `([0-9a-f]{64})-`)

// StaleDownloads is what devvm gc deletes of Downloads: each path, sorted,
// and the disk they take; with each path's file's SHA-256, by path, and
// the time they were found stale at.
type StaleDownloads struct {
	Paths []string
	Size  int64
	sums  map[string]string
	at    time.Time
}

// StaleDownloads finds what devvm gc deletes of Downloads at now: a
// published file or its part that hasn't changed for DownloadsAge, and a
// record's folder, but none whose file's lock a devvm holds, and no name
// devvm doesn't make. It changes nothing.
func (b Images) StaleDownloads(now time.Time) (StaleDownloads, error) {
	entries, err := os.ReadDir(b.Dirs.Downloads())
	if errors.Is(err, fs.ErrNotExist) {
		return StaleDownloads{}, nil
	} else if err != nil {
		return StaleDownloads{}, err
	}
	s := StaleDownloads{sums: map[string]string{}, at: now}
	for _, e := range entries {
		path := filepath.Join(b.Dirs.Downloads(), e.Name())
		sum, ok := staleDownload(path, now)
		if !ok {
			continue
		}
		if held, err := platform.LockHeld(b.Dirs.DownloadLock(sum)); err != nil || held {
			continue
		}
		s.Paths = append(s.Paths, path)
		s.sums[path] = sum
		s.Size += platform.Du(path)
	}
	slices.Sort(s.Paths)
	return s, nil
}

// staleDownload is the SHA-256 of the published file that path, an entry
// of Downloads, is of, when it's stale at now: a file or a part
// unchanged for DownloadsAge, or a record's folder, never a link.
func staleDownload(path string, now time.Time) (string, bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", false
	}
	if m := recordName.FindStringSubmatch(fi.Name()); m != nil && fi.IsDir() {
		return m[1], true
	}
	m := downloadName.FindStringSubmatch(fi.Name())
	if m == nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) < DownloadsAge {
		return "", false
	}
	return m[1], true
}

// DeleteDownloads deletes s's paths, each holding its file's lock and
// still stale by the time s was found at, so it passes over one a devvm
// took since, or resumed and left again while gc asked. It returns how
// many it deleted, up to a failure too.
func (b Images) DeleteDownloads(s StaleDownloads) (int, error) {
	if len(s.Paths) == 0 {
		return 0, nil
	}
	if err := os.MkdirAll(b.Dirs.ImageLocks(), 0o700); err != nil {
		return 0, err
	}
	n := 0
	for _, path := range s.Paths {
		lock := b.Dirs.DownloadLock(s.sums[path])
		unlock, ok, err := platform.TryLockFile(lock)
		if err != nil {
			return n, err
		}
		if _, stale := staleDownload(path, s.at); !ok || !stale {
			if ok {
				unlock()
			}
			continue
		}
		err = os.RemoveAll(path)
		// Its lock's file, safe while held, as lockFiles' unlock does.
		_ = os.Remove(lock)
		unlock()
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
