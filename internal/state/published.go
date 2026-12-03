package state

import (
	"time"

	"github.com/devvmhq/devvm/internal/paths"
)

// Published is what this machine has accepted of devvm's published bases,
// images/published.json: the highest serial of an index it accepted, one
// sequence for every format (an index of a format this devvm doesn't read
// is never accepted, and a devvm that reads it records its serial here),
// the SHA-256 of the index of that serial, when an index was last read,
// and the newest snapshot that a download from one took, once its
// record's dates checked out against Ubuntu's signatures ("" before any
// did). An index below either is refused from then on, so a mirror, a
// network or an account that replays an older base can't bring it back.
// It's written whole under PublishedLock, never lowered, and nothing
// deletes it.
type Published struct {
	Serial   uint64    `json:"serial"`
	Snapshot string    `json:"snapshot"` // 20261209T000000Z, or ""
	Index    string    `json:"index"`    // the SHA-256 of Serial's index
	Read     time.Time `json:"read"`
}

// valid reports whether p's fields have their shapes.
func (p Published) valid() bool {
	return p.Serial > 0 && (p.Snapshot == "" || snapshotTime.MatchString(p.Snapshot)) && sha256Hex.MatchString(p.Index)
}

// ReadPublished reads what this machine accepted of the published bases.
// None accepted is an error that matches fs.ErrNotExist; a file that
// isn't one, or can't be read, fails, never reading as none, which would
// let an older base back in.
func ReadPublished(d paths.Dirs) (Published, error) {
	var p Published
	if err := readJSON(d.Published(), &p); err != nil {
		return Published{}, err
	}
	if !p.valid() {
		return Published{}, &CorruptError{Path: d.Published(), Reason: "not a published base's serial, snapshot and index"}
	}
	return p, nil
}

// WritePublished records p, whole, replacing what was: its caller holds
// PublishedLock and never lowers it.
func WritePublished(d paths.Dirs, p Published) error {
	if !p.valid() {
		return &CorruptError{Path: d.Published(), Reason: "not a published base's serial, snapshot and index"}
	}
	return writeJSON(d.Published(), p)
}
