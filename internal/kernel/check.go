package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// The daily check for a newer kernel (design.md's "Finding a newer
// kernel"): at most once a day, a launch on a machine with a current
// kernel bundle reads Ubuntu's live archive, or your mirror, for the
// kernel linux-image-generic depends on (ubuntu.Finder.Kernel), and
// keeps it in images/kernel-check.json. A newer one than the current
// bundle's is said, and devvm update builds it; the check only reports.

// CheckEvery is how often a launch checks for a newer kernel.
const CheckEvery = 24 * time.Hour

// checkTimeout bounds a launch's check, which runs beside the launch.
const checkTimeout = 20 * time.Second

// Known is the daily check's record: the newest kernel's package version
// it found and when, and when it last tried, found or not, so an offline
// machine tries once a day too.
type Known struct {
	Newest  string    `json:"newest,omitempty"`
	Checked time.Time `json:"checked,omitzero"`
	Tried   time.Time `json:"tried,omitzero"`
}

// ReadKnown reads the record. A missing or unreadable one is none, which
// the next check writes again.
func ReadKnown(d paths.Dirs) Known {
	var k Known
	data, err := os.ReadFile(d.KernelCheck())
	if err != nil || json.Unmarshal(data, &k) != nil || !recordWord.MatchString(k.Newest) && k.Newest != "" {
		return Known{}
	}
	return k
}

// Due reports whether k's last try is a day old at now, or not yet made,
// or in the future (a clock set back).
func (k Known) Due(now time.Time) bool {
	return k.Tried.IsZero() || now.Sub(k.Tried) >= CheckEvery || k.Tried.After(now)
}

// StaleAfter is how long the check can go without reading the archive
// before a launch says so: a mirror or a network that holds the archive
// back would otherwise hide every newer kernel without a word.
const StaleAfter = 7 * 24 * time.Hour

// Stale reports whether the check has tried, and failed, to read the
// archive for over StaleAfter since it last did, or, when it never has,
// since made, when the current bundle became current.
func (k Known) Stale(made time.Time) bool {
	from := k.Checked
	if from.IsZero() {
		from = made
	}
	return !from.IsZero() && !k.Tried.IsZero() && k.Tried.Sub(from) > StaleAfter
}

// Newer is the kernel k knows of that's newer than the current bundle's,
// rec: "" for none.
func (k Known) Newer(rec Record) string {
	if k.Newest == "" || !ubuntu.Newer(k.Newest, rec.PackageVersion) {
		return ""
	}
	return k.Newest
}

// Current is the current kernel bundle's record: ok false when none is
// current, as on a machine with no slim base, or its record can't be read.
func Current(d paths.Dirs) (Record, bool) {
	pin, err := state.ReadKernelPin(d)
	if err != nil {
		return Record{}, false
	}
	rec, err := ReadRecord(d, pin.Current)
	return rec, err == nil
}

// Checker checks Ubuntu's archive for a newer kernel than the current
// bundle's, through Finder (its client, CAs and Ubuntu's archive key), at
// Archive, a mirror for this machine's architecture, or Ubuntu's own when
// it's "".
type Checker struct {
	Dirs    paths.Dirs
	Finder  *ubuntu.Finder
	Archive string
}

// Refresh checks the archive, within checkTimeout, and records what it
// found, with now as the try's time. A pocket older than the current
// bundle's snapshot is passed over, so it can't make a newer kernel look
// older, and when every one is, nothing was checked; one over a week old
// fails the check (ubuntu.Finder.Kernel). A failed check, such as offline,
// keeps what was known and returns its error. Nothing without a current
// bundle.
func (c Checker) Refresh(ctx context.Context, now time.Time) error {
	rec, ok := Current(c.Dirs)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	k := ReadKnown(c.Dirs)
	k.Tried = now
	since, err := ubuntu.ParseSnapshotTime(rec.Snapshot)
	if err != nil {
		return err
	}
	v, err := c.Finder.Kernel(ctx, c.Archive, since.Add(-24*time.Hour))
	switch {
	case err == nil:
		k.Newest, k.Checked = v, now
	case errors.Is(err, ubuntu.ErrNoKernel):
		// Nothing read is no check: Checked stays as it was.
		err = nil
	}
	data, merr := json.Marshal(k)
	if merr != nil {
		return merr
	}
	if werr := state.WriteFile(c.Dirs.KernelCheck(), data); werr != nil {
		return werr
	}
	return err
}
