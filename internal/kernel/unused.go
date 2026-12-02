package kernel

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// Fresh is how long devvm gc leaves a kernel bundle, or a full set of
// modules, after it was made, and the bundle the current one replaced
// after that: devvm update builds a bundle before it makes it current,
// under no lock gc takes, and a start that read the pin before may still
// be moving to the bundle it replaced.
const Fresh = time.Hour

// Unused is what of the kernel bundles on this machine no slim VM boots
// or falls back to (design.md's "gc"), which devvm gc deletes: whole
// bundles, and the full sets of modules of the bundles it keeps that no
// VM uses. Each by its bundle's key, sorted.
type Unused struct {
	Bundles  []string
	FullSets []string
}

// Any reports whether there's anything to delete.
func (u Unused) Any() bool { return len(u.Bundles)+len(u.FullSets) > 0 }

// FindUnused finds what devvm gc deletes of the kernel bundles in d's
// images folder. It keeps the current bundle (state.KernelPin), which
// every slim VM moves to, with its full set; each bundle a slim VM's
// kernel section names as the kernel it boots or the one before it (vms),
// which a move falls back to, with its full set while that VM uses it;
// each bundle a file in backing is in, which a backend's disk reads
// (backend.Housekeeping's Backing); each bundle or full set made in the
// last hour (Fresh, by its folder's or file's time against now); and the
// bundle the current one replaced, for an hour after. With no current
// bundle nothing goes, as a VM may boot any bundle then, and a pin that
// can't be read is an error, which fails gc. It changes nothing.
func FindUnused(d paths.Dirs, vms []InVM, backing []string, now time.Time) (Unused, error) {
	keys, err := Bundles(d)
	if err != nil || len(keys) == 0 {
		return Unused{}, err
	}
	pin, err := state.ReadKernelPin(d)
	if errors.Is(err, fs.ErrNotExist) {
		return Unused{}, nil
	} else if err != nil {
		return Unused{}, err
	}
	keep := map[string]bool{pin.Current: true}
	full := map[string]bool{pin.Current: true}
	// The bundle the current one replaced, for as long as a new one
	// stays: a start that read the pin before may be moving to it.
	if pin.Replaced != "" && now.Sub(pin.Made) < Fresh {
		keep[pin.Replaced], full[pin.Replaced] = true, true
	}
	for _, k := range vms {
		for _, b := range []Boot{k.Boot, k.Previous} {
			if b.IsZero() {
				continue
			}
			keep[b.Bundle] = true
			full[b.Bundle] = full[b.Bundle] || b.Full
		}
	}
	for _, f := range backing {
		rel, err := filepath.Rel(d.Kernels(), f)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		// The bundle's folder, and the file in it: "" for the folder.
		key, name, _ := strings.Cut(filepath.ToSlash(rel), "/")
		keep[key] = true
		full[key] = full[key] || name == paths.KernelFullFile
	}
	var u Unused
	for _, key := range keys {
		switch {
		case Recent(d.Kernel(key), now):
		case !keep[key]:
			u.Bundles = append(u.Bundles, key)
		case !full[key] && HasFullSet(d, key) && !Recent(d.KernelFile(key, paths.KernelFullFile), now):
			u.FullSets = append(u.FullSets, key)
		}
	}
	return u, nil
}

// Recent reports whether path was made or changed less than Fresh before
// now: one that can't be read counts as recent, so it stays.
func Recent(path string, now time.Time) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return true
	}
	return now.Sub(fi.ModTime()) < Fresh
}

// Bundles lists the keys of the kernel bundles on this machine, sorted:
// the folders in d's kernels' folder named by a key.
func Bundles(d paths.Dirs) ([]string, error) {
	entries, err := os.ReadDir(d.Kernels())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if e.IsDir() && image.IsKey(e.Name()) {
			keys = append(keys, e.Name())
		}
	}
	slices.Sort(keys)
	return keys, nil
}
