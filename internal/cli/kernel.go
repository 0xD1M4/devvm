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

// kernelNews says, from the daily check's record known, that a newer
// kernel than the current bundle's, rec, is there for slim VMs: once
// devvm's published base has it, when devvm takes its kernels from there
// (published), and once Ubuntu's archive has it otherwise. With
// published, a kernel the archive has had for over a week that the
// published base still lacks is warned of (kernel_published_behind).
func kernelNews(a *app, known kernel.Known, rec kernel.Record, published bool, now time.Time) {
	// No published kernel known, as when its index can't be read: devvm
	// update builds the archive's.
	if !published || known.Published == "" {
		if v := known.Newer(rec); v != "" {
			a.u.Info(msg.KernelNewer(v))
		}
		return
	}
	if v := known.PublishedNewer(rec); v != "" {
		a.u.Info(msg.KernelNewer(v))
	} else if v, since := known.Behind(rec, now); v != "" {
		a.u.Warn(msg.KernelPublishedBehind(since.Format(time.DateOnly), v))
	}
}

// kernelNotice says, at a launch in a terminal on a machine with a current
// kernel bundle, which only slim VMs have, that a newer kernel is there
// for them, from the daily check's record (kernelNews), and starts the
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
	now := time.Now()
	known := kernel.ReadKnown(d)
	// Without a builder, as the archive's news: nothing is checked then.
	b, berr := a.builder()
	kernelNews(a, known, rec, berr == nil && build.PublishedKernels{Builds: build.Builds{Env: b}}.On(), now)
	if pin, err := state.ReadKernelPin(d); err == nil && known.Stale(pin.Made) {
		a.u.Warn(msg.KernelCheckStale(cmp.Or(known.Checked, pin.Made).Format(time.DateOnly)))
	}
	if berr != nil || !known.Due(now) {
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
