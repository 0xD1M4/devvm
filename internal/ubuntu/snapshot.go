package ubuntu

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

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
// as the snapshot's (InSnapshot), with its SHA-256. A file it can't fetch
// is snapshot_unreachable, and one that doesn't check out
// snapshot_refused, naming its suite.
func (f *Finder) Snapshot(ctx context.Context, at string) (state.SnapshotPin, error) {
	when, err := ParseSnapshotTime(at)
	if err != nil {
		return state.SnapshotPin{}, err
	}
	base := cmp.Or(f.SnapshotURL, SnapshotURL)
	p := state.SnapshotPin{Time: at, InRelease: map[string]string{}, Pinned: f.Now().UTC().Truncate(time.Second)}
	for _, suite := range SnapshotSuites() {
		u := SnapshotIn(base, at, suite)
		b, err := f.fetch(ctx, u)
		if err != nil {
			return state.SnapshotPin{}, f.failed(ctx, u, err, msg.SnapshotUnreachable(u))
		}
		r, err := VerifyRelease(f.Assets, b, f.Now())
		switch {
		case err != nil:
			return state.SnapshotPin{}, msg.SnapshotRefused(suite, u, "it has no valid signature from Ubuntu's archive key").Because(err)
		case r.Suite != suite:
			return state.SnapshotPin{}, msg.SnapshotRefused(suite, u, "it's "+r.Suite+"'s InRelease")
		case !r.InSnapshot(when):
			return state.SnapshotPin{}, msg.SnapshotRefused(suite, u, "it's dated "+r.Date.Format(time.RFC3339)+", not as the archive was at "+at)
		}
		sum := sha256.Sum256(b)
		p.InRelease[suite] = hex.EncodeToString(sum[:])
	}
	return p, nil
}
