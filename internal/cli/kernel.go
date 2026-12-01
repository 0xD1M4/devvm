package cli

import (
	"cmp"
	"context"
	"time"

	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// kernelNotice says, at a launch in a terminal on a machine with a current
// kernel bundle, which only slim VMs have, that Ubuntu has a newer kernel
// for them, from the daily check's record (kernel.Known), and starts the
// check beside the launch when it's due. It never builds anything: devvm
// update does. The check runs in the background, and the function it
// returns, which the launch calls once it's done, waits at most
// releaseWait for it, as the release check's does. Nothing without a
// terminal or with --no-input (the UI's CanPick).
func kernelNotice(ctx context.Context, a *app) (wait func()) {
	none := func() {}
	if !a.u.CanPick() {
		return none
	}
	d, err := a.dirs()
	if err != nil {
		return none
	}
	rec, ok := kernel.Current(d)
	if !ok {
		return none
	}
	known := kernel.ReadKnown(d)
	if v := known.Newer(rec); v != "" {
		a.u.Info(msg.KernelNewer(v))
	}
	if pin, err := state.ReadKernelPin(d); err == nil && known.Stale(pin.Made) {
		a.u.Warn(msg.KernelCheckStale(cmp.Or(known.Checked, pin.Made).Format(time.DateOnly)))
	}
	now := time.Now()
	if !known.Due(now) {
		return none
	}
	b, err := a.builder()
	if err != nil {
		return none
	}
	c, err := build.Archive{Env: b}.KernelChecker()
	if err != nil {
		return none
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Refresh(ctx, now) // offline is silent: the next day tries again
	}()
	return func() {
		select {
		case <-done:
		case <-time.After(releaseWait):
		}
	}
}
