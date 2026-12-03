package ubuntu

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// A slim base's packages come from a snapshot of Ubuntu's archive, a
// state of it at a time snapshot.ubuntu.com keeps (state.SnapshotPin).
// devvm pins the time on this machine at the slim base's first build,
// fetching each suite's InRelease from the snapshot itself, checking its
// signature with Ubuntu's archive key and its date, and keeping its
// SHA-256: the build must hand back exactly those files, so the live
// archive's, which Ubuntu signs with the same key, can't pass for them.

// SnapshotURL is snapshot.ubuntu.com's archive, which has every
// architecture under one path and a folder for each time (SnapshotTime).
const SnapshotURL = "https://snapshot.ubuntu.com/ubuntu"

// snapshotLayout is a snapshot's time as snapshot.ubuntu.com names it.
const snapshotLayout = "20060102T150405Z"

// errSnapshotTime is a snapshot's time that isn't one.
var errSnapshotTime = errors.New("not a snapshot's time (YYYYMMDDTHHMMSSZ)")

// SnapshotSuites are the suites a slim base's sources name, whose
// InRelease files a snapshot's pin holds: the release pocket and the
// pockets apt installs from by default.
func SnapshotSuites() []string {
	return []string{Series, Series + "-updates", Series + "-security"}
}

// SnapshotTime is t as snapshot.ubuntu.com names a time, in UTC.
func SnapshotTime(t time.Time) string { return t.UTC().Format(snapshotLayout) }

// SnapshotBefore is the snapshot devvm pins at now: the start of the hour
// before, which the snapshot service has whole.
func SnapshotBefore(now time.Time) string {
	return SnapshotTime(now.Add(-time.Hour).Truncate(time.Hour))
}

// ParseSnapshotTime reads a time as SnapshotTime writes it.
func ParseSnapshotTime(s string) (time.Time, error) {
	t, err := time.Parse(snapshotLayout, s)
	if err != nil || SnapshotTime(t) != s {
		return time.Time{}, errSnapshotTime
	}
	return t, nil
}

// InSnapshot reports whether r is dated as the archive was at the
// snapshot's time at, never after at: the release pocket on or after
// Released's day, as Ubuntu stopped changing it then but may sign it
// again (a new archive key), so no development-era file passes, and any
// other pocket within a day before at, so a snapshot service serving an
// older state, or a newer one, is refused.
func (r Release) InSnapshot(at time.Time) bool {
	if r.Date.After(at) {
		return false
	}
	if r.Suite == Series {
		return !r.Date.Before(day(Released))
	}
	return !r.Date.Before(at.Add(-pocketLag))
}

// SnapshotIn is the address of suite's InRelease at the snapshot of time
// at, under base, the snapshot service's archive.
func SnapshotIn(base, at, suite string) string {
	return base + "/" + at + "/dists/" + suite + "/InRelease"
}

// Snapshot pins the snapshot of time at (SnapshotTime's form): each of
// SnapshotSuites' InRelease files fetched from it, signed by Ubuntu's
// archive key (ArchiveKeyring) and of the suite whose path it's at, dated
// as the snapshot's (SnapshotRelease), with its SHA-256. It returns the
// files too, by suite. A file it can't fetch is snapshot_unreachable, and
// one that doesn't check out snapshot_refused, naming its suite.
func (f *Finder) Snapshot(ctx context.Context, at string) (state.SnapshotPin, map[string][]byte, error) {
	when, err := ParseSnapshotTime(at)
	if err != nil {
		return state.SnapshotPin{}, nil, err
	}
	base := cmp.Or(f.SnapshotURL, SnapshotURL)
	p := state.SnapshotPin{Time: at, InRelease: map[string]string{}, Pinned: f.Now().UTC().Truncate(time.Second)}
	files := map[string][]byte{}
	for _, suite := range SnapshotSuites() {
		u := SnapshotIn(base, at, suite)
		b, err := f.fetch(ctx, u)
		if err != nil {
			return state.SnapshotPin{}, nil, f.failed(ctx, u, err, msg.SnapshotUnreachable(u))
		}
		if _, why, err := SnapshotRelease(f.Assets, b, suite, when, f.Now()); why != "" {
			return state.SnapshotPin{}, nil, msg.SnapshotRefused(suite, u, why).Because(err)
		}
		sum := sha256.Sum256(b)
		p.InRelease[suite], files[suite] = hex.EncodeToString(sum[:]), b
	}
	return p, files, nil
}

// SnapshotRelease checks that b is suite's InRelease at the snapshot of
// time when: signed by Ubuntu's archive key at now, suite's, and dated as
// the archive was then (InSnapshot). why says what's wrong, "" when
// nothing is, and err is the signature's failure, when that's it.
func SnapshotRelease(assets fs.FS, b []byte, suite string, when, now time.Time) (r Release, why string, err error) {
	r, err = VerifyRelease(assets, b, now)
	switch {
	case err != nil:
		return Release{}, "it has no valid signature from Ubuntu's archive key", err
	case r.Suite != suite:
		return Release{}, "it's " + r.Suite + "'s InRelease", nil
	case !r.InSnapshot(when):
		return Release{}, "it's dated " + r.Date.Format(time.RFC3339) + ", not as the archive was at " + SnapshotTime(when), nil
	}
	return r, "", nil
}

// SnapshotList fetches l, one of r's package lists, as the snapshot of
// time at has it, in gzip, the form r names beside it: first from each of
// archives in turn by its SHA-256 (Ubuntu's by-hash folders), as the live
// archive keeps a list it replaced for a while and never changes its
// release pocket's, each tried once, then from the snapshot service,
// tried again as every fetch from it is (snapshotRetries). What a server
// gives must be the gzip r names, and unpack to l, by their SHA-256s and
// sizes, so a list from the archive is the snapshot's as surely as one
// from the snapshot. One that no server gives is
// snapshot_list_unreachable, after the snapshot service's last failure.
func (f *Finder) SnapshotList(ctx context.Context, at string, r Release, l List, archives []string) ([]byte, error) {
	name := r.Suite + "/" + l.Path
	gz, ok := r.gzOf(l)
	if !ok {
		return nil, msg.SnapshotListUnreachable(name, at).Because(errors.New("its InRelease names no gzip of it"))
	}
	dists := "/dists/" + r.Suite + "/"
	for _, a := range archives {
		u := strings.TrimRight(a, "/") + dists + path.Dir(gz.Path) + "/by-hash/SHA256/" + gz.SHA256
		if b, err := fetch.Get(ctx, f.Lists, u, gz.Size); err == nil && listOf(b, gz, l) == nil {
			return b, nil
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	u := cmp.Or(f.SnapshotURL, SnapshotURL) + "/" + at + dists + gz.Path
	b, err := f.get(ctx, f.Lists, u, gz.Size)
	if err == nil {
		err = listOf(b, gz, l)
	}
	if err != nil {
		return nil, f.failed(ctx, u, err, msg.SnapshotListUnreachable(name, at))
	}
	return b, nil
}

// listOf checks that b is gz, by its SHA-256 and size, and that it
// unpacks to l, no further than l's size.
func listOf(b []byte, gz, l List) error {
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != gz.SHA256 || int64(len(b)) != gz.Size {
		return errors.New(gz.Path + " isn't the one its InRelease names")
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(zr, l.Size+1))
	if err != nil {
		return err
	}
	if n != l.Size || hex.EncodeToString(h.Sum(nil)) != l.SHA256 {
		return errors.New(gz.Path + " doesn't unpack to the list its InRelease names")
	}
	return nil
}
