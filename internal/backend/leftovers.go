package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/devvmhq/devvm/internal/vmname"
)

// LocationOf is where h's VMs live in this run (Host.Location), as a VM's
// state records it (a hash, so any path fits), and whether that's h's
// default; "" and true for a backend whose VMs can't move.
func LocationOf(h Host) (string, bool) {
	where, isDefault := h.Location()
	if where == "" {
		return "", true
	}
	sum := sha256.Sum256([]byte(where))
	return hex.EncodeToString(sum[:8]), isDefault
}

// Forgetter is a backend that keeps files or resources of its own for a
// VM besides the VM (an ssh key, say, or Lima's disks of a slim VM), which devvm gc
// --orphans deletes once the backend no longer has the VM, as Delete does
// after deleting it. It's the one role a backend may leave out, found
// with As.
type Forgetter interface {
	// Forget deletes what the backend keeps for vm, which it must not
	// have: a VM it has is refused, and nothing is deleted.
	Forget(ctx context.Context, vm vmname.VM) error
	// Unnamed lists what the backend keeps for VMs that none of its VMs
	// or images names any more, whatever devvm's state says, with the disk
	// each takes (devvm space and devvm gc --orphans): Lima's disks of slim
	// VMs and build VMs, which hold nothing of a VM's own, as a start makes
	// them again. It changes nothing.
	Unnamed(ctx context.Context) ([]Unnamed, error)
	// ForgetUnnamed deletes what Unnamed listed, by name, but each that a
	// VM or an image names by now, which stays, and returns how many it
	// deleted.
	ForgetUnnamed(ctx context.Context, names []string) (int, error)
}

// Unnamed is something a backend keeps for VMs that none of its VMs
// names (Forgetter's Unnamed), by its name, with the disk it takes.
type Unnamed struct {
	Name string
	Size int64
}

// Backing is a file outside the backend's own folders that one of its
// instances reads (Housekeeping's Backing): a slim base's root, a kernel
// bundle's modules, or on Linux any disk's backing file.
type Backing struct {
	VM   vmname.VM // the instance that reads it, an image's or a VM's
	File string
}

// Stray is a VM with devvm's label that this devvm has no state for: one
// made by a devvm with another data folder (a sandbox's, a test's), or
// one whose state is gone (Housekeeping.Strays).
type Stray struct {
	Name vmname.VM
	Data string // the data folder its label names
}
