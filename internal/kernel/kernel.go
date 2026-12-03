// Package kernel is the kernel slim VMs boot (design.md's "Kernel
// updates"): each slim VM's bundle in its state (InVM), the record of
// what a bundle was made of (Record), when a VM moves to the current
// bundle and when it's asked first (Decide), the daily check for a newer
// kernel, what layers declare of the kernel, and which bundles no VM
// boots any more (FindUnused).
package kernel

import (
	"errors"
	"io"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
)

// Section is the name of the kernel's section in a slim VM's state.
const Section = "kernel"

// Boot is a kernel a slim VM boots: a bundle, by its key, and its set of
// modules, the subset or the full set.
type Boot struct {
	Bundle string `json:"bundle"`
	Full   bool   `json:"full,omitempty"`
}

// IsZero reports whether b is no kernel.
func (b Boot) IsZero() bool { return b.Bundle == "" }

// InVM is a slim VM's kernel section: the kernel it booted at its last
// start, the one before it, which a move falls back to, whether the
// kernel it booted is a move whose checks after the boot haven't passed
// yet (Unchecked), a kernel that didn't start it, which the next start
// asks about before it tries it again, and whether it has DKMS modules, as
// its last launch read them.
type InVM struct {
	Boot     Boot `json:"boot,omitzero"`
	Previous Boot `json:"previous,omitzero"`
	// Unchecked is set while Boot is a move on trial: the VM booted it,
	// but its project folder's mount and its network self-check haven't
	// passed on it yet. Until they do, the VM's kernel is still Previous
	// (Settled).
	Unchecked bool `json:"unchecked,omitempty"`
	Failed    Boot `json:"failed,omitzero"`
	DKMS      bool `json:"dkms,omitempty"`
}

// Of returns a VM's kernel section.
func Of(st *state.VM) (InVM, error) { return state.Section[InVM](st, Section) }

// Set sets a VM's kernel section, in st alone: inside st.Update.
func Set(st *state.VM, k InVM) error { return state.SetSection(st, Section, k) }

// Booted is k once its VM booted m's kernel. A move's kernel is on trial
// (Unchecked), with the kernel it moved from as its previous, until the
// checks after its boot pass (Checked). Any other boot's kernel is the
// VM's own, and the one it had before (Settled) is its previous when they
// differ. Either way a failure of the kernel it booted is forgotten.
func (k InVM) Booted(m Move) InVM {
	if m.Moves() {
		k.Previous, k.Unchecked = m.From, true
	} else {
		k = k.Settled()
		if !k.Boot.IsZero() && k.Boot != m.Boot {
			k.Previous = k.Boot
		}
	}
	k.Boot = m.Boot
	if k.Failed == m.Boot {
		k.Failed = Boot{}
	}
	return k
}

// Checked is k once the checks after its VM's boot passed: a move on
// trial is the VM's own kernel.
func (k InVM) Checked() InVM {
	k.Unchecked = false
	return k
}

// ChecksFailed is k once the checks after its VM's boot failed: a move on
// trial is recorded as a kernel that didn't start the VM, so the next
// start boots the kernel it moved from (Settled) and asks before it tries
// that one again. Nothing changes for a kernel that isn't on trial.
func (k InVM) ChecksFailed() InVM {
	if k.Unchecked {
		k.Failed = k.Boot
	}
	return k
}

// Settled is k as its VM's next start sees it: a move whose checks never
// passed, as they failed or its start was cut short, didn't happen, and
// the VM's kernel is still the one it moved from, its recorded previous.
func (k InVM) Settled() InVM {
	if !k.Unchecked {
		return k
	}
	if !k.Previous.IsZero() {
		k.Boot = k.Previous
	}
	k.Previous, k.Unchecked = Boot{}, false
	return k
}

// Record is what a kernel bundle's bundle.txt says it was made of
// (assets/slim/bundle.sh): its key, the kernel's package version and
// release, the architecture, the snapshot and busybox-static's version
// (image.Bundle), and each .deb's package, version and SHA-256.
type Record struct {
	image.Bundle
	Key, Release string
	Debs         []Deb
}

// Deb is one of the .deb files a bundle was made of.
type Deb struct{ Name, Version, Sum string }

// recordMax is the most of a bundle.txt devvm reads.
const recordMax = baseindex.MaxBundleRecord

// ErrRecord is a bundle.txt devvm can't read.
var ErrRecord = errors.New("not a kernel bundle's record")

// ParseRecord reads a bundle.txt: a line each of "key", "package-version",
// "release", "arch", "snapshot" and "busybox-static" with its value, and
// "deb NAME VERSION SHA256" lines, every word of a package's characters.
// Anything else, a line twice or a release that isn't a kernel's whose
// package version starts with its ABI, is ErrRecord with why: baseindex
// owns the format, which the co-signer reads too.
func ParseRecord(data []byte) (Record, error) {
	r, err := baseindex.ParseBundleRecord(data)
	if err != nil {
		return Record{}, recordErr(err.Error())
	}
	rec := Record{
		Bundle: image.Bundle{PackageVersion: r.PackageVersion, Arch: r.Arch, Snapshot: r.Snapshot, Busybox: r.Busybox},
		Key:    r.Key, Release: r.Release,
	}
	for _, d := range r.Debs {
		rec.Debs = append(rec.Debs, Deb(d))
	}
	return rec, nil
}

// ABI is the kernel's ABI, its release without its flavour: 7.0.0-44.
func (rec Record) ABI() string { return baseindex.BundleRecord{Release: rec.Release}.ABI() }

func recordErr(why string) error { return &RecordError{Why: why} }

// RecordError is a bundle.txt devvm can't read, and why: errors.Is finds
// ErrRecord.
type RecordError struct{ Why string }

func (e *RecordError) Error() string { return ErrRecord.Error() + ": " + e.Why }

// Is reports ErrRecord.
func (e *RecordError) Is(target error) bool { return target == ErrRecord }

// ReadRecord reads the record of the bundle with key, kept in d's images
// (paths.Dirs.Kernel), through safefile, at most recordMax of it, and
// checks that it's that bundle's.
func ReadRecord(d paths.Dirs, key string) (Record, error) {
	f, err := safefile.Open(d.KernelFile(key, paths.KernelRecordFile), safefile.Opts{})
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, recordMax+1))
	if err != nil {
		return Record{}, err
	}
	rec, err := ParseRecord(data)
	if err != nil {
		return Record{}, err
	}
	if rec.Key != key {
		return Record{}, recordErr("it's the record of " + rec.Key + ", not " + key)
	}
	return rec, nil
}

// Version is how a message names the bundle with key: its kernel's
// package version, or the key when its record can't be read.
func Version(d paths.Dirs, key string) string {
	if rec, err := ReadRecord(d, key); err == nil {
		return rec.PackageVersion
	}
	return key
}
