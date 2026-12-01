package state

import (
	"regexp"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
)

// SnapshotPin is the state of Ubuntu's archive, on snapshot.ubuntu.com,
// that a slim base's packages come from on this machine,
// images/snapshot.json: its time, and the SHA-256 of each suite's
// InRelease that devvm fetched from the snapshot itself at that time and
// checked, which a build must hand back exactly. It's pinned at the slim
// base's first build and again by devvm rebuild base, and base's key
// hashes its time.
type SnapshotPin struct {
	Time      string            `json:"time"`       // 20261128T000000Z
	InRelease map[string]string `json:"in_release"` // by suite: its InRelease's SHA-256
	Pinned    time.Time         `json:"pinned"`     // when it was pinned
}

var (
	snapshotTime  = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)
	snapshotSuite = regexp.MustCompile(`^[a-z]+(-[a-z]+)?$`)
	sha256Hex     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// valid reports whether p's fields have their shapes: they go into base's
// key and the build's apt sources.
func (p SnapshotPin) valid() bool {
	if !snapshotTime.MatchString(p.Time) || len(p.InRelease) == 0 {
		return false
	}
	for suite, sum := range p.InRelease {
		if !snapshotSuite.MatchString(suite) || !sha256Hex.MatchString(sum) {
			return false
		}
	}
	return true
}

// ReadSnapshotPin reads the pinned snapshot. None pinned is an error that
// matches fs.ErrNotExist, and one whose fields aren't a pin's is a
// CorruptError.
func ReadSnapshotPin(d paths.Dirs) (SnapshotPin, error) {
	var p SnapshotPin
	if err := readJSON(d.SnapshotPin(), &p); err != nil {
		return SnapshotPin{}, err
	}
	if !p.valid() {
		return SnapshotPin{}, &CorruptError{Path: d.SnapshotPin(), Reason: "not a pinned snapshot"}
	}
	return p, nil
}

// WriteSnapshotPin pins a snapshot, replacing the one pinned.
func WriteSnapshotPin(d paths.Dirs, p SnapshotPin) error {
	if !p.valid() {
		return &CorruptError{Path: d.SnapshotPin(), Reason: "not a pinned snapshot"}
	}
	return writeJSON(d.SnapshotPin(), p)
}
