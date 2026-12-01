package vm

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"runtime"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// devvm update's kernel (design.md's "Finding a newer kernel"): on a
// machine with a current kernel bundle, it builds the one slim VMs should
// move to and makes it current for every slim VM on this machine, saying
// so, as the command otherwise works on one folder's VM. It builds when the
// daily check found a newer kernel than the current bundle's (from a
// snapshot pinned for the kernel alone), when the current bundle's recipe
// changed since it was built (from its own snapshot, which gives it a new
// key), and when the current bundle is damaged or gone (from its own
// snapshot, which gives it the same key). A machine with no current
// bundle, which has no slim VM, builds nothing.

// kernelUpdate is devvm update's kernel, on the Env it runs with.
type kernelUpdate struct{ *Env }

// run is devvm update's kernel, as the file's comment says.
func (e kernelUpdate) run(ctx context.Context) error {
	pin, err := state.ReadKernelPin(e.Dirs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	at, err := e.plan(pin)
	if err != nil || at == "" {
		return err
	}
	b, ok := e.Registry.Lookup(cmp.Or(e.Registry.NewVMs, backend.Default))
	if !ok {
		return errors.New("no backend builds a kernel")
	}
	stop := e.Status(msg.CheckingKernel(at))
	key, err := (build.Builds{Env: e.Builder(b, "")}).Kernel(ctx, at, false)
	stop()
	if err != nil {
		return err
	}
	if key == pin.Current {
		return nil
	}
	if err := state.WriteKernelPin(e.Dirs, state.KernelPin{Current: key, Snapshot: at, Made: time.Now().UTC().Truncate(time.Second)}); err != nil {
		return err
	}
	e.Info(msg.KernelCurrent(kernel.Version(e.Dirs, key)))
	return nil
}

// plan is the time of the snapshot that devvm update builds the kernel
// of, given pin, the current bundle; "" for none to build. A test build's
// DEVVM_SNAPSHOT (SnapshotAt) builds that snapshot's when it isn't the
// current bundle's.
func (e kernelUpdate) plan(pin state.KernelPin) (string, error) {
	rec, recErr := kernel.ReadRecord(e.Dirs, pin.Current)
	sound := recErr == nil && kernel.Sound(e.Dirs, pin.Current, runtime.GOARCH) == nil
	own := cmp.Or(pin.Snapshot, rec.Snapshot)
	switch {
	case e.SnapshotAt != "":
		if !sound || e.SnapshotAt != own {
			return e.SnapshotAt, nil
		}
		return "", nil
	case !sound && own != "":
		return own, nil
	case !sound:
		return ubuntu.SnapshotBefore(time.Now()), nil
	}
	b, err := image.NewBundle(e.Assets, rec.PackageVersion, rec.Arch, rec.Snapshot, rec.Busybox)
	if err != nil {
		return "", err
	}
	switch {
	case b.Key() != pin.Current:
		return rec.Snapshot, nil
	case kernel.ReadKnown(e.Dirs).Newer(rec) != "":
		return ubuntu.SnapshotBefore(time.Now()), nil
	}
	return "", nil
}
