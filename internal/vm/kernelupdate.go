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
	"github.com/devvmhq/devvm/internal/settings"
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
// snapshot, which gives it the same key). When config.toml or a slim VM
// uses the full set of the kernel's modules (fullWanted), it builds that
// with the kernel, or for the current kernel when it lacks it, so a move
// needs no network. A machine with no current bundle, which has no slim
// VM, builds nothing.

// kernelUpdate is devvm update's kernel, on the Env it runs with.
type kernelUpdate struct{ *Env }

// kernelRefusal is a kernel devvm update won't build or make current,
// whose message says why and what to do: run warns it as it is.
type kernelRefusal struct{ msg.M }

// Unwrap is its message, which errors.As and the tests read.
func (r kernelRefusal) Unwrap() error { return r.M }

// run is devvm update's kernel, as the file's comment says. A kernel that
// can't be built doesn't stop the folder's VM's update: devvm warns, naming
// why (kernel_build_failed), and every slim VM keeps the kernel it has.
// Only an interrupt ends the command.
func (e kernelUpdate) run(ctx context.Context) error {
	err := e.build(ctx)
	if err == nil || ctx.Err() != nil {
		return err
	}
	// devvm's own refusals say what to do themselves.
	if r, ok := errors.AsType[kernelRefusal](err); ok {
		e.Warn(r.M)
		return nil
	}
	e.Warn(msg.KernelBuildFailed(reasonOf(err)).Because(err))
	return nil
}

// build is run's work: the kernel built and made current when one is due.
func (e kernelUpdate) build(ctx context.Context) error {
	pin, err := state.ReadKernelPin(e.Dirs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	at, err := e.plan(pin)
	if err != nil {
		return err
	}
	full, err := e.fullWanted()
	if err != nil {
		return err
	}
	// Nothing to build but, when it's wanted and missing, the current
	// kernel's full set.
	if at == "" && (!full || kernel.HasFullSet(e.Dirs, pin.Current)) {
		return nil
	}
	b, ok := e.Registry.Lookup(cmp.Or(e.Registry.NewVMs, backend.Default))
	if !ok {
		return errors.New("no backend builds a kernel")
	}
	builds := build.Builds{Env: e.Builder(b, "")}
	if at == "" {
		return builds.FullSet(ctx, pin.Current)
	}
	// A snapshot of its own is the newer kernel's: never one before the
	// current kernel's (a clock set back), nor a kernel that isn't newer.
	newer := e.SnapshotAt == "" && at != pin.Snapshot
	if newer && pin.Snapshot != "" && at < pin.Snapshot {
		return kernelRefusal{msg.KernelSnapshotBeforeCurrent(pin.Snapshot, at)}
	}
	stop := e.Status(msg.CheckingKernel(at))
	key, err := builds.Kernel(ctx, at, full)
	stop()
	if err != nil {
		return err
	}
	return e.makeCurrent(ctx, builds, pin, key, at, newer)
}

// fullWanted reports whether a slim VM on this machine may boot the full
// set of the current kernel's modules: config.toml's kernel-modules asks
// for it, or a slim VM's own kernel (kernel.InVM.Settled) is a full set.
// devvm update then builds it with the kernel, so a VM's move to it needs
// no network. A VM whose state can't be read is passed over, as devvm ls
// shows it.
func (e kernelUpdate) fullWanted() (bool, error) {
	set, err := settings.KernelModules(e.Dirs)
	if err != nil || set == settings.ModulesFull {
		return err == nil, err
	}
	inv, err := ReadStates(e.Dirs)
	if err != nil {
		return false, err
	}
	for _, v := range inv.VMs {
		if v.State == nil || v.State.Layout != state.SlimLayout {
			continue
		}
		if k, err := kernel.Of(v.State); err == nil && k.Settled().Boot.Full {
			return true, nil
		}
	}
	return false, nil
}

// makeCurrent makes the bundle with key, built from the snapshot at at,
// current, under the current kernel's lock, where it reads the pin again:
// when another devvm changed it since this one read it, as read, the
// bundle replaces that one only when its kernel is newer, and otherwise
// nothing changes. A newer kernel's bundle (newer) must be newer than the
// current one's.
func (e kernelUpdate) makeCurrent(ctx context.Context, builds build.Builds, read state.KernelPin, key, at string, newer bool) error {
	unlock, err := builds.LockKernelPin(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		return err
	}
	if key == pin.Current {
		return nil
	}
	// Built for a pin another devvm has changed since: only a newer kernel
	// replaces what it made current.
	if !newer && (pin.Current != read.Current || pin.Snapshot != read.Snapshot) {
		return nil
	}
	// A current bundle that's gone has no kernel to be newer than.
	if was, werr := kernel.ReadRecord(e.Dirs, pin.Current); newer && werr == nil {
		now, err := kernel.ReadRecord(e.Dirs, key)
		if err != nil {
			return err
		}
		if !ubuntu.Newer(now.PackageVersion, was.PackageVersion) {
			return kernelRefusal{msg.KernelNotNewer(was.PackageVersion, at, now.PackageVersion)}
		}
	}
	made := state.KernelPin{Current: key, Snapshot: at, Made: time.Now().UTC().Truncate(time.Second), Replaced: pin.Current}
	if err := state.WriteKernelPin(e.Dirs, made); err != nil {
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
	rec, err := kernel.ReadRecord(e.Dirs, pin.Current)
	if err == nil {
		err = kernel.Sound(e.Dirs, pin.Current, runtime.GOARCH)
	}
	if err != nil {
		// Damaged, and there: a build of the same key would find it and
		// refuse it, so it's named first, for the user to delete.
		folder := e.Dirs.Kernel(pin.Current)
		if !kernel.Gone(e.Dirs, pin.Current) {
			return "", kernelRefusal{msg.KernelBundleDamaged(folder, err.Error()).Because(err)}
		}
		return cmp.Or(e.SnapshotAt, pin.Snapshot, ubuntu.SnapshotBefore(time.Now())), nil
	}
	if e.SnapshotAt != "" {
		if e.SnapshotAt != rec.Snapshot {
			return e.SnapshotAt, nil
		}
		return "", nil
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
