package state

import (
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/paths"
)

// KernelPin is the kernel bundle every slim VM on this machine moves to,
// images/kernel.json: the current bundle, by its key, the time of the
// snapshot of Ubuntu's archive it came from, so devvm update can build it
// again once it's damaged or gone, and when it became current. A slim
// base's first build makes its own bundle current, and devvm update a
// newer one. No image's key hashes it.
type KernelPin struct {
	Current  string    `json:"current"`
	Snapshot string    `json:"snapshot,omitempty"`
	Made     time.Time `json:"made,omitzero"`
	// Replaced is the bundle Current replaced when it was made current,
	// which a start that read the pin before may still be moving to:
	// devvm gc keeps it for a while after Made.
	Replaced string `json:"replaced,omitempty"`
}

// ReadKernelPin reads the current kernel bundle. None made current is an
// error that matches fs.ErrNotExist, and a file whose bundle isn't a key
// is a CorruptError.
func ReadKernelPin(d paths.Dirs) (KernelPin, error) {
	var p KernelPin
	if err := readJSON(d.KernelPin(), &p); err != nil {
		return KernelPin{}, err
	}
	if !p.valid() {
		return KernelPin{}, &CorruptError{Path: d.KernelPin(), Reason: "not a kernel bundle's key and snapshot"}
	}
	return p, nil
}

// WriteKernelPin makes a bundle current, replacing the one that was.
func WriteKernelPin(d paths.Dirs, p KernelPin) error {
	if !p.valid() {
		return &CorruptError{Path: d.KernelPin(), Reason: "not a kernel bundle's key and snapshot"}
	}
	return writeJSON(d.KernelPin(), p)
}

// valid reports whether p's fields have their shapes: a key, which names
// a folder, and a snapshot's time, or none. A key's shape is the one
// baseindex judges for every key of devvm's (image.IsKey's): state can't
// import image.
func (p KernelPin) valid() bool {
	return baseindex.IsKey(p.Current) && (p.Snapshot == "" || snapshotTime.MatchString(p.Snapshot)) &&
		(p.Replaced == "" || baseindex.IsKey(p.Replaced))
}
