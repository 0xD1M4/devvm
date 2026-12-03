package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// devvm keeps the files of each snapshot of Ubuntu's archive it has
// checked, its InRelease files and its package lists for this machine's
// architecture, in a store of its own (paths.Dirs' Snapshots), each
// under its SHA-256 in gzip, with a record of each snapshot's InRelease
// files. A build at a snapshot the store has, a recording of another key
// at the pin, a kernel bundle's full set, or a rebuild that pins the same
// time, needs no snapshot service for them: they're checked again as
// they're read, and the build VM gets them from devvm (snapshotFiles'
// send) rather than fetching them, so apt there reads no list from the
// snapshot service. The store keeps the snapshots devvm may build from
// again, the pinned one and each kernel bundle's on this machine, and
// what it stored in the last hour (prune).

// snapshotFile is one of a snapshot's files the build VM gets: its path
// under the snapshot's archive (dists/<suite>/InRelease, or a list's
// dists/<suite>/main/binary-arm64/Packages), and its SHA-256 and size,
// which it's checked against as it's sent.
type snapshotFile struct {
	path string
	sum  string
	size int64
}

// maxStored is the most of a stored file devvm unpacks: an InRelease, or
// one of the archive's package lists.
const maxStored = maxArchiveList

// at is the snapshot of time at, its InRelease files checked: from the
// store when it holds them (stored), else from the snapshot service
// (snapshots), checked and kept.
func (s snapshotPins) at(ctx context.Context, at string) (state.SnapshotPin, error) {
	if p, _, err := s.stored(at); err == nil {
		return p, nil
	}
	snaps, err := s.snapshots()
	if err != nil {
		return state.SnapshotPin{}, err
	}
	p, files, err := snaps.Snapshot(ctx, at)
	if err != nil {
		return state.SnapshotPin{}, err
	}
	if _, err := s.keepReleases(p, files); err != nil {
		return state.SnapshotPin{}, err
	}
	return p, nil
}

// stored is the snapshot of time at as the store has it, each of its
// InRelease files read again and checked as when it was pinned, with
// the releases they say. Anything missing or changed is an error.
func (s snapshotPins) stored(at string) (state.SnapshotPin, map[string]ubuntu.Release, error) {
	rec, err := state.ReadSnapshotRecord(s.Dirs, at)
	if err != nil {
		return state.SnapshotPin{}, nil, err
	}
	when, err := ubuntu.ParseSnapshotTime(at)
	if err != nil {
		return state.SnapshotPin{}, nil, err
	}
	rels := map[string]ubuntu.Release{}
	for _, suite := range ubuntu.SnapshotSuites() {
		b, err := readStored(s.Dirs.SnapshotFile(rec.InRelease[suite]), rec.InRelease[suite])
		if err != nil {
			return state.SnapshotPin{}, nil, err
		}
		r, why, err := ubuntu.SnapshotRelease(s.Assets, b, suite, when, s.now())
		if why != "" {
			return state.SnapshotPin{}, nil, errors.Join(errors.New(suite+"'s stored InRelease: "+why), err)
		}
		rels[suite] = r
	}
	rec.Pinned = s.now().UTC().Truncate(time.Second)
	return rec, rels, nil
}

// now is the Env's clock (Env's Now, else this machine's), which the
// store's checks and records read.
func (s snapshotPins) now() time.Time { return PublishedBases(s.Builds).now() }

// touch marks the record of the snapshot of time at and files as just
// used, so a devvm storing another snapshot meanwhile doesn't prune them
// before this build has sent them (prune keeps what changed in the last
// hour). A file that's gone is passed over: send then fails.
func (s snapshotPins) touch(at string, files []snapshotFile) {
	now := time.Now()
	_ = os.Chtimes(s.Dirs.SnapshotRecord(at), now, now)
	for _, f := range files {
		_ = os.Chtimes(s.Dirs.SnapshotFile(f.sum), now, now)
	}
}

// newestStored is the newest snapshot the store has that checks out, as
// stored reads it, and that's no older than a published base may be
// (MaxSnapshotAge) nor than the newest published base's snapshot this
// machine took (state.Published): false for none.
func (s snapshotPins) newestStored() (state.SnapshotPin, bool) {
	entries, err := os.ReadDir(s.Dirs.Snapshots())
	if err != nil {
		return state.SnapshotPin{}, false
	}
	oldest := PublishedBases(s.Builds).now().Add(-MaxSnapshotAge)
	// Nor older than a published base's snapshot this machine took.
	floor := ""
	if acc, err := state.ReadPublished(s.Dirs); err == nil {
		floor = acc.Snapshot
	}
	for _, e := range slices.Backward(entries) {
		at, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || at < floor {
			continue
		}
		if when, err := ubuntu.ParseSnapshotTime(at); err != nil || when.Before(oldest) {
			continue
		}
		if p, _, err := s.stored(at); err == nil {
			return p, true
		}
	}
	return state.SnapshotPin{}, false
}

// keepReleases checks files, p's InRelease files by suite, as when they
// were pinned, and keeps them in the store with p's record, then prunes
// it; it returns the releases they say. One that isn't the one p names,
// or doesn't check out, is snapshot_refused.
func (s snapshotPins) keepReleases(p state.SnapshotPin, files map[string][]byte) (map[string]ubuntu.Release, error) {
	when, err := ubuntu.ParseSnapshotTime(p.Time)
	if err != nil {
		return nil, err
	}
	rels := map[string]ubuntu.Release{}
	for _, suite := range ubuntu.SnapshotSuites() {
		b := files[suite]
		u := ubuntu.SnapshotIn(s.snapshotURL(), p.Time, suite)
		if sha256Of(b) != p.InRelease[suite] {
			return nil, msg.SnapshotRefused(suite, u, "it isn't the InRelease devvm pinned")
		}
		r, why, err := ubuntu.SnapshotRelease(s.Assets, b, suite, when, s.now())
		if why != "" {
			return nil, msg.SnapshotRefused(suite, u, why).Because(err)
		}
		if err := s.keepFile(b); err != nil {
			return nil, err
		}
		rels[suite] = r
	}
	rec := p
	rec.Pinned = s.now().UTC().Truncate(time.Second)
	if err := state.WriteSnapshotRecord(s.Dirs, rec); err != nil {
		return nil, err
	}
	return rels, s.prune(p.Time)
}

// files is pin's InRelease files and its non-empty package lists for
// this machine's architecture, as the build VM gets them: from the
// store, else the InRelease files from the snapshot service, which must
// be those pin names, and each list from SnapshotList, Ubuntu's archive
// tried first (archives), each kept.
func (s snapshotPins) files(ctx context.Context, pin state.SnapshotPin) ([]snapshotFile, error) {
	rels, err := s.releases(ctx, pin)
	if err != nil {
		return nil, err
	}
	var archives []string
	arch := archOf(s.Arch)
	var out []snapshotFile
	stop := func() {}
	defer func() { stop() }()
	for _, suite := range ubuntu.SnapshotSuites() {
		r := rels[suite]
		out = append(out, snapshotFile{path: "dists/" + suite + "/InRelease", sum: pin.InRelease[suite], size: -1})
		for _, l := range r.ListsFor(arch) {
			if l.Size == 0 {
				continue
			}
			out = append(out, snapshotFile{path: "dists/" + suite + "/" + l.Path, sum: l.SHA256, size: l.Size})
			if _, err := readStored(s.Dirs.SnapshotFile(l.SHA256), l.SHA256); err == nil {
				continue
			}
			if archives == nil {
				if archives, err = s.archives(arch); err != nil {
					return nil, err
				}
				stop = s.Status(msg.SnapshotListsFetching(pin.Time))
			}
			if err := s.fetchList(ctx, pin.Time, r, l, archives); err != nil {
				return nil, err
			}
		}
	}
	s.touch(pin.Time, out)
	return out, nil
}

// releases is pin's InRelease files' releases: from the store, else
// fetched from the snapshot service at its time, which must give the
// files pin names, and kept.
func (s snapshotPins) releases(ctx context.Context, pin state.SnapshotPin) (map[string]ubuntu.Release, error) {
	if p, rels, err := s.stored(pin.Time); err == nil && maps.Equal(p.InRelease, pin.InRelease) {
		return rels, nil
	}
	snaps, err := s.snapshots()
	if err != nil {
		return nil, err
	}
	_, files, err := snaps.Snapshot(ctx, pin.Time)
	if err != nil {
		return nil, err
	}
	return s.keepReleases(pin, files)
}

// fetchList fetches l, one of r's lists at the snapshot of time at,
// trying archives first, and keeps it in the store as it came, in gzip.
func (s snapshotPins) fetchList(ctx context.Context, at string, r ubuntu.Release, l ubuntu.List, archives []string) error {
	snaps, err := s.snapshots()
	if err != nil {
		return err
	}
	gz, err := snaps.SnapshotList(ctx, at, r, l, archives)
	if err != nil {
		return err
	}
	return writeStored(s.Dirs.SnapshotFile(l.SHA256), gz)
}

// archives are the archives a snapshot's list is fetched from first, by
// its SHA-256: a test build's DEVVM_ARCHIVE_URL alone, or your
// ubuntu-mirror and then Ubuntu's archive for arch.
func (s snapshotPins) archives(arch string) ([]string, error) {
	if s.ArchiveURL != "" {
		return []string{s.ArchiveURL}, nil
	}
	mirror, err := settings.UbuntuMirror(s.Dirs)
	if err != nil {
		return nil, err
	}
	var out []string
	if mirror != "" {
		out = append(out, mirror)
	}
	return append(out, ubuntu.ArchiveURL(arch)), nil
}

// snapshotURL is the snapshot service's archive, as messages name it.
func (s snapshotPins) snapshotURL() string {
	if s.SnapshotURL != "" {
		return s.SnapshotURL
	}
	return ubuntu.SnapshotURL
}

// keepFile keeps b, an InRelease or a list, unpacked, in the store under
// its SHA-256, unless it's there already.
func (s snapshotPins) keepFile(b []byte) error {
	sum := sha256Of(b)
	name := s.Dirs.SnapshotFile(sum)
	if _, err := readStored(name, sum); err == nil {
		return nil
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(b); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return writeStored(name, gz.Bytes())
}

// keepRecord keeps what a published base's record, checked, holds of its
// snapshot, pin: its InRelease files and its lists, from dir, the
// record's folder, so a build at the pin needs no snapshot service.
func (s snapshotPins) keepRecord(pin state.SnapshotPin, dir string) error {
	files := map[string][]byte{}
	ins, err := filepath.Glob(filepath.Join(dir, "*.InRelease"))
	if err != nil {
		return err
	}
	for _, n := range ins {
		b, err := os.ReadFile(n) //nolint:gosec // the record's own folder, a name its take checked
		if err != nil {
			return err
		}
		for suite, sum := range pin.InRelease {
			if sha256Of(b) == sum {
				files[suite] = b
			}
		}
	}
	rels, err := s.keepReleases(pin, files)
	if err != nil {
		return err
	}
	// Only a list one of those InRelease files names, by its SHA-256 and
	// size, is kept.
	names, err := filepath.Glob(filepath.Join(dir, "*.Packages"))
	if err != nil {
		return err
	}
	for _, n := range names {
		b, err := os.ReadFile(n) //nolint:gosec // the record's own folder, a name its take checked
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(slices.Collect(maps.Values(rels)), func(r ubuntu.Release) bool { return len(r.Lists(sha256Of(b), int64(len(b)))) > 0 }) {
			continue
		}
		if err := s.keepFile(b); err != nil {
			return err
		}
	}
	return nil
}

// basePackages is the package cache's basePackages for the build of key
// at pin, a slim build's snapshot, whose files (files) the build VM gets
// with its packages' input, sent from the store (send); with no pin, a
// legacy base's, it gets none.
func (s snapshotPins) basePackages(ctx context.Context, key string, pin *state.SnapshotPin) (*packages, error) {
	c := cache{s.Dirs, s.Assets}
	if pin == nil {
		return c.basePackages(key, nil, nil)
	}
	files, err := s.files(ctx, *pin)
	if err != nil {
		return nil, err
	}
	return c.basePackages(key, pin, func(tw *tar.Writer) error { return s.send(tw, files) })
}

// send writes files, read from the store and checked again, into tw
// under snapshot/, as the build VM gets them (assets/slim/build.sh
// sources): unpacked, each of the SHA-256 it's named by, and a list of
// its size too.
func (s snapshotPins) send(tw *tar.Writer, files []snapshotFile) error {
	for _, f := range files {
		b, err := readStored(s.Dirs.SnapshotFile(f.sum), f.sum)
		if err != nil {
			return err
		}
		if f.size >= 0 && int64(len(b)) != f.size {
			return errors.New(f.path + " in devvm's store of snapshots isn't its size")
		}
		if err := writeTarFile(tw, "snapshot/"+f.path, b); err != nil {
			return err
		}
	}
	return nil
}

// prune deletes the store's records and files of the snapshots devvm
// won't build from again: all but the one pinned, each kernel bundle's
// on this machine and at, the one just stored, and what changed in the
// last hour (kernel.Fresh, as gc leaves a new bundle), so a build that
// stored them a moment ago still reads them. A file that a kept
// snapshot's InRelease files name, or are, stays.
func (s snapshotPins) prune(at string) error {
	keep := map[string]bool{at: true}
	if p, err := state.ReadSnapshotPin(s.Dirs); err == nil {
		keep[p.Time] = true
	}
	bundles, err := kernel.Bundles(s.Dirs)
	if err != nil {
		return err
	}
	for _, key := range bundles {
		if rec, err := kernel.ReadRecord(s.Dirs, key); err == nil {
			keep[rec.Snapshot] = true
		}
	}
	entries, err := os.ReadDir(s.Dirs.Snapshots())
	if err != nil {
		return err
	}
	now := time.Now()
	named := map[string]bool{}
	var stale []string
	for _, e := range entries {
		t, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if !keep[t] && !kernel.Recent(filepath.Join(s.Dirs.Snapshots(), e.Name()), now) {
			stale = append(stale, e.Name())
			continue
		}
		if err := s.names(t, named); err != nil {
			return err
		}
	}
	for _, e := range entries {
		sum, ok := strings.CutSuffix(e.Name(), ".gz")
		if ok && !named[sum] && !kernel.Recent(filepath.Join(s.Dirs.Snapshots(), e.Name()), now) {
			stale = append(stale, e.Name())
		}
	}
	for _, name := range stale {
		if err := os.Remove(filepath.Join(s.Dirs.Snapshots(), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// names adds to named the SHA-256 of each file the stored snapshot of
// time at names: its InRelease files and every list they name. A record
// that can't be read names nothing, and one whose InRelease file is gone
// names that file alone.
func (s snapshotPins) names(at string, named map[string]bool) error {
	rec, err := state.ReadSnapshotRecord(s.Dirs, at)
	if err != nil {
		return nil //nolint:nilerr // a record that can't be read keeps nothing: the next pin of its time stores it again
	}
	for _, sum := range slices.Sorted(maps.Values(rec.InRelease)) {
		named[sum] = true
		b, err := readStored(s.Dirs.SnapshotFile(sum), sum)
		if err != nil {
			continue
		}
		r, err := ubuntu.VerifyRelease(s.Assets, b, s.now())
		if err != nil {
			continue
		}
		for _, l := range r.ListsFor(archOf(s.Arch)) {
			named[l.SHA256] = true
		}
	}
	return nil
}

// readStored reads the stored file at name, unpacked, which must have the
// SHA-256 sum.
func readStored(name, sum string) ([]byte, error) {
	f, err := os.Open(name) //nolint:gosec // a path from paths.Dirs, a SHA-256's name
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	b, err := fetch.ReadCapped(zr, maxStored)
	if err != nil {
		return nil, err
	}
	if sha256Of(b) != sum {
		return nil, errors.New(name + " isn't the file of its SHA-256")
	}
	return b, nil
}

// writeStored writes gz, a file in gzip, whole, at name in the store.
func writeStored(name string, gz []byte) error {
	if err := state.PrivateDir(filepath.Dir(name)); err != nil {
		return err
	}
	return state.WriteFileMode(name, gz, 0o600)
}

// sha256Of is b's SHA-256, in hex.
func sha256Of(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
