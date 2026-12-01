package vm

import (
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// devvm update builds the kernel slim VMs should move to only when one
// is due: a newer kernel the daily check found, from a new snapshot; the
// current bundle's recipe changed, or the bundle is damaged or gone, from
// its own snapshot; a test build's DEVVM_SNAPSHOT when it isn't the
// current bundle's. Otherwise nothing.
func TestKernelUpdatePlan(t *testing.T) {
	e, _, _, _, first := slimLaunched(t)
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	u := kernelUpdate{e}
	at := pin.Snapshot
	check := func(name, want string) {
		t.Helper()
		got, err := u.plan(pin)
		if err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
	check("DEVVM_SNAPSHOT, the current one's", "")
	e.SnapshotAt = "20261201T000000Z"
	check("DEVVM_SNAPSHOT, another", "20261201T000000Z")
	e.SnapshotAt = ""
	check("current", "")
	// A newer kernel the daily check found: the snapshot before now.
	if err := os.WriteFile(e.Dirs.KernelCheck(), []byte(`{"newest": "7.0.0-99.99"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := u.plan(pin); err != nil || got == "" || got == at {
		t.Errorf("a newer kernel: %q, %v", got, err)
	}
	if err := os.Remove(e.Dirs.KernelCheck()); err != nil {
		t.Fatal(err)
	}
	// Its recipe changed: its key isn't the one devvm works out now.
	changed := pin
	changed.Current = "cccccccccccc"
	if err := os.Rename(e.Dirs.Kernel(first), e.Dirs.Kernel(changed.Current)); err != nil {
		t.Fatal(err)
	}
	rec := e.Dirs.KernelFile(changed.Current, paths.KernelRecordFile)
	data, err := os.ReadFile(rec) //nolint:gosec // the test's own data folder
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec, []byte(string(data[:4])+"cccccccccccc"+string(data[16:])), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := u.plan(changed); err != nil || got != at {
		t.Errorf("a recipe changed: %q, %v; want %q", got, err, at)
	}
	// Damaged, or gone: its own snapshot again.
	if err := os.Remove(rec); err != nil {
		t.Fatal(err)
	}
	if got, err := u.plan(changed); err != nil || got != at {
		t.Errorf("damaged: %q, %v; want %q", got, err, at)
	}
}

// devvm update builds a newer kernel on a machine with a slim VM and
// makes it current, saying so; one with no current bundle builds none.
func TestKernelUpdateRun(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.Methods(), "BuildImage") {
		t.Error("built a kernel with no slim VM")
	}

	e, f, _ = upEnv(t, allNative())
	e.Layout = state.SlimLayout
	s := slimArchive(t, e, f)
	said := &msg.Recorder{}
	fake(e).OnAny = said.Add
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	before, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	first := before.Current
	// A snapshot of later, with the same kernel: a bundle of its own.
	s.At = "20261201T000000Z"
	if _, err := s.Snapshot(snapshotsIn(e)); err != nil {
		t.Fatal(err)
	}
	files, err := s.Bundle(false)
	if err != nil {
		t.Fatal(err)
	}
	f.PackagesOut, f.SlimOut = s.Packages(), buildtest.BundleOut(files)
	e.SnapshotAt = s.At
	said.Reset()
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	want, err := image.NewBundle(e.Assets, buildtest.PackageVersion, runtime.GOARCH, s.At, buildtest.Busybox)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil || pin.Current != want.Key() || pin.Current == first || pin.Snapshot != s.At {
		t.Errorf("current: %+v, %v; want %s", pin, err, want.Key())
	}
	if !slices.Contains(said.Names(), "kernel_current version="+buildtest.PackageVersion) {
		t.Errorf("said %q", said.Names())
	}
	// Run again: the current one is DEVVM_SNAPSHOT's, so nothing.
	n := len(f.Calls())
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.Methods()[n:], "BuildImage") {
		t.Error("built it again")
	}
	if err := kernel.Sound(e.Dirs, pin.Current, runtime.GOARCH); err != nil {
		t.Errorf("the new bundle isn't sound: %v", err)
	}
}
