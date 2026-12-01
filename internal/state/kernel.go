package state

import (
	"regexp"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
)

// KernelPin is the kernel bundle every slim VM on this machine moves to,
// images/kernel.json: the current bundle, by its key, and when it became
// current. A slim base's first build makes its own bundle current, and
// devvm update a newer one. No image's key hashes it.
type KernelPin struct {
	Current string    `json:"current"`
	Made    time.Time `json:"made,omitzero"`
}

// bundleKey is a kernel bundle's key's shape (image.Bundle's Key).
var bundleKey = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ReadKernelPin reads the current kernel bundle. None made current is an
// error that matches fs.ErrNotExist, and a file whose bundle isn't a key
// is a CorruptError.
func ReadKernelPin(d paths.Dirs) (KernelPin, error) {
	var p KernelPin
	if err := readJSON(d.KernelPin(), &p); err != nil {
		return KernelPin{}, err
	}
	if !bundleKey.MatchString(p.Current) {
		return KernelPin{}, &CorruptError{Path: d.KernelPin(), Reason: "not a kernel bundle's key"}
	}
	return p, nil
}

// WriteKernelPin makes a bundle current, replacing the one that was.
func WriteKernelPin(d paths.Dirs, p KernelPin) error {
	if !bundleKey.MatchString(p.Current) {
		return &CorruptError{Path: d.KernelPin(), Reason: "not a kernel bundle's key"}
	}
	return writeJSON(d.KernelPin(), p)
}
