package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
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
		got, newer, err := u.plan(pin)
		if newer {
			t.Errorf("%s: newer", name)
		}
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
	if got, newer, err := u.plan(pin); err != nil || got == "" || got == at || !newer {
		t.Errorf("a newer kernel: %q, %v, %v", got, newer, err)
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
	if got, newer, err := u.plan(changed); err != nil || got != at || newer {
		t.Errorf("a recipe changed: %q, %v, %v; want %q", got, newer, err, at)
	}
	// Damaged and there: named, for the user to delete, before anything
	// builds (a build would refuse the folder it finds). Gone: its own
	// snapshot again.
	if err := os.Remove(rec); err != nil {
		t.Fatal(err)
	}
	if got, _, err := u.plan(changed); got != "" || msg.IDOf(err) != "kernel_bundle_damaged" || !strings.Contains(msg.NamesOf(err), "folder="+e.Dirs.Kernel(changed.Current)+" ") {
		t.Errorf("damaged: %q, %v", got, msg.NamesOf(err))
	}
	if err := os.RemoveAll(e.Dirs.Kernel(changed.Current)); err != nil {
		t.Fatal(err)
	}
	if got, newer, err := u.plan(changed); err != nil || got != at || newer {
		t.Errorf("gone: %q, %v, %v; want %q", got, newer, err, at)
	}
	// devvm update warns of either, and goes on to the folder's VM.
	said := &msg.Recorder{}
	fake(e).OnAny = said.Add
	if err := os.WriteFile(e.Dirs.KernelPin(), []byte(`{"current": "cccccccccccc", "snapshot": "20261201T000000Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.SnapshotURL = "file:///nowhere"
	if err := u.run(t.Context()); err != nil {
		t.Fatalf("run: %v", err)
	}
	// Its reason is the inner message's text, without its doc link.
	n := 0
	for _, m := range said.Messages() {
		if m.ID() != "kernel_build_failed" {
			continue
		}
		n++
		inner, ok := errors.AsType[msg.M](m.Unwrap())
		if reason := m.Value("reason"); !ok || inner.ID() == "" || reason != inner.Text() || strings.Contains(reason, "https://") {
			t.Errorf("its reason %q isn't its cause's text", reason)
		}
	}
	if n != 1 {
		t.Errorf("warned kernel_build_failed %d times", n)
	}
}

// devvm update makes the kernel it built current under the current
// kernel's lock, reading the pin again there: when another devvm made a
// newer kernel current meanwhile, an older one never replaces it, and a
// kernel built for a pin that has changed since (its own snapshot's,
// again) leaves the new one as it is.
func TestKernelMakeCurrent(t *testing.T) {
	e, f, _, _, first := slimLaunched(t)
	read, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	const built, theirs = "dddddddddddd", "cccccccccccc"
	newBundle(t, e, built, "7.0.0-45.45")
	newBundle(t, e, theirs, "7.0.0-46.46") // another devvm's, current since this one read the pin
	u := kernelUpdate{e}
	builds := build.Builds{Env: e.Builder(f, "")}
	current := func(name string) {
		t.Helper()
		if pin, err := state.ReadKernelPin(e.Dirs); err != nil || pin.Current != theirs {
			t.Errorf("%s: current %+v, %v; want %s", name, pin, err, theirs)
		}
	}
	if err := u.makeCurrent(t.Context(), builds, read, built, "20261201T000000Z", true); msg.IDOf(err) != "kernel_not_newer" {
		t.Errorf("an older kernel: %v", msg.NamesOf(err))
	}
	current("an older kernel")
	if err := u.makeCurrent(t.Context(), builds, read, built, read.Snapshot, false); err != nil {
		t.Errorf("a pin changed since: %v", err)
	}
	current("a pin changed since")
	// Another devvm holds the lock: this one waits, and an interrupt ends
	// the wait with nothing changed.
	unlock, err := builds.LockKernelPin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := u.makeCurrent(ctx, builds, state.KernelPin{Current: theirs}, first, read.Snapshot, false); err == nil {
		t.Error("changed the pin while another devvm held its lock")
	}
	unlock()
	current("the lock held")
	// A newer kernel made current records the bundle it replaced, which
	// gc keeps for a while (state.KernelPin's Replaced).
	newest := "eeeeeeeeeeee"
	newBundle(t, e, newest, "7.0.0-47.47") // which makes it current: theirs is again
	now := state.KernelPin{Current: theirs}
	if err := state.WriteKernelPin(e.Dirs, now); err != nil {
		t.Fatal(err)
	}
	if err := u.makeCurrent(t.Context(), builds, now, newest, "20261202T000000Z", true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if pin, err := state.ReadKernelPin(e.Dirs); err != nil || pin.Current != newest || pin.Replaced != theirs {
		t.Errorf("made current: %+v, %v; want %s replacing %s", pin, err, newest, theirs)
	}
}

// config.toml's kernel-modules = "full" moves a stopped slim VM to its
// kernel's full set of modules at its next launch, saying so, which a
// launch builds first when the bundle lacks it; back to the subset is a
// move too. A layer of the VM's image that declares an option only the
// full set builds asks for it the same way.
func TestKernelFullSet(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	e.Layout = state.SlimLayout
	s := slimArchive(t, e, f)
	said := &msg.Recorder{}
	fake(e).OnAny = said.Add
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	vm := vmName(t, e)
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	full, err := s.Bundle(true)
	if err != nil {
		t.Fatal(err)
	}
	f.SlimOut = buildtest.BundleOut(full)
	if err := os.MkdirAll(e.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != pin.Current || !k.Full {
		t.Errorf("the full set's start: %+v", k)
	}
	if !slices.Contains(said.Names(), "kernel_modules_moving version="+buildtest.PackageVersion+" vm="+vm.String()) {
		t.Errorf("said %q", said.Names())
	}
	if _, err := os.Stat(e.Dirs.KernelFile(pin.Current, paths.KernelFullFile)); err != nil {
		t.Errorf("the full set wasn't built: %v", err)
	}
	if k := kernelOf(t, e, vm); !k.Boot.Full || k.Previous != (kernel.Boot{Bundle: pin.Current}) {
		t.Errorf("its state: %+v", k)
	}
	// Back to the subset.
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"subset\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Full {
		t.Errorf("the subset's start: %+v", k)
	}
	// A layer of its image that declares an option only the full set
	// builds: its state's image, as a VM on that layer has it.
	if err := os.MkdirAll(e.Dirs.Layers(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Dirs.Layers(), "sound.sh"), []byte("#!/bin/bash\n# devvm-kernel: CONFIG_SND_DUMMY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := stateOf(t, e, vm)
	if err := st.Update(t.Context(), func(st *state.VM) error { st.Image = "sound"; return nil }); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, st)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); !k.Full {
		t.Errorf("a layer's option: %+v", k)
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

	// A newer kernel the daily check found is built from the snapshot
	// before now, and made current only when it's newer: here it's the
	// same kernel, so devvm warns and every VM keeps the one it has.
	e.SnapshotAt = ""
	if err := os.WriteFile(e.Dirs.KernelCheck(), []byte(`{"newest": "7.0.0-99.99"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.At = ubuntu.SnapshotBefore(time.Now())
	if _, err := s.Snapshot(snapshotsIn(e)); err != nil {
		t.Fatal(err)
	}
	if files, err = s.Bundle(false); err != nil {
		t.Fatal(err)
	}
	f.PackagesOut, f.SlimOut = s.Packages(), buildtest.BundleOut(files)
	said.Reset()
	n = len(f.Calls())
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got, _ := state.ReadKernelPin(e.Dirs); got.Current != pin.Current || !slices.Contains(f.Methods()[n:], "BuildImage") || !slices.Contains(said.IDs(), "kernel_not_newer") {
		t.Errorf("a kernel that isn't newer: current %+v, said %q", got, said.Names())
	}
	// A pin with no snapshot, as one written before it kept one, gets the
	// same check.
	if err := os.WriteFile(e.Dirs.KernelPin(), []byte(`{"current": "`+pin.Current+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	said.Reset()
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got, _ := state.ReadKernelPin(e.Dirs); got.Current != pin.Current || !slices.Contains(said.IDs(), "kernel_not_newer") {
		t.Errorf("a pin with no snapshot: current %+v, said %q", got, said.Names())
	}
	// A clock set back: the snapshot before now is before the current
	// kernel's, so nothing builds.
	if err := os.WriteFile(e.Dirs.KernelPin(), []byte(`{"current": "`+pin.Current+`", "snapshot": "20991201T000000Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	said.Reset()
	n = len(f.Calls())
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if slices.Contains(f.Methods()[n:], "BuildImage") || !slices.ContainsFunc(said.Names(), func(n string) bool {
		return strings.HasPrefix(n, "kernel_snapshot_before_current current=20991201T000000Z time=")
	}) {
		t.Errorf("a clock set back: said %q", said.Names())
	}
}

// devvm update builds the full set of the kernel's modules when
// config.toml or a slim VM uses it, so a VM's move to it needs no network:
// the current kernel's when it lacks it, and a newer kernel's with it.
// Nothing uses it: none.
func TestKernelUpdateFullSet(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	e.Layout = state.SlimLayout
	s := slimArchive(t, e, f)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	vm := vmName(t, e)
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	files, err := s.Bundle(true)
	if err != nil {
		t.Fatal(err)
	}
	f.SlimOut = buildtest.BundleOut(files)
	full := e.Dirs.KernelFile(pin.Current, paths.KernelFullFile)
	n := len(f.Calls())
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if slices.Contains(f.Methods()[n:], "BuildImage") || kernel.HasFullSet(e.Dirs, pin.Current) {
		t.Error("built a full set nothing uses")
	}
	// config.toml's kernel-modules.
	if err := os.MkdirAll(e.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if err := kernel.FullSetSound(e.Dirs, pin.Current); err != nil || !kernel.HasFullSet(e.Dirs, pin.Current) {
		t.Errorf("config.toml's full set: %v", err)
	}
	// A slim VM on a full set.
	if err := os.Remove(e.Dirs.ConfigFile()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	st := stateOf(t, e, vm)
	if err := st.Update(t.Context(), func(st *state.VM) error {
		return kernel.Set(st, kernel.InVM{Boot: kernel.Boot{Bundle: pin.Current, Full: true}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !kernel.HasFullSet(e.Dirs, pin.Current) {
		t.Error("a VM's full set wasn't built")
	}
	// A newer kernel's, built with it.
	s.At = "20261201T000000Z"
	if _, err := s.Snapshot(snapshotsIn(e)); err != nil {
		t.Fatal(err)
	}
	if files, err = s.Bundle(true); err != nil {
		t.Fatal(err)
	}
	f.PackagesOut, f.SlimOut = s.Packages(), buildtest.BundleOut(files)
	e.SnapshotAt = s.At
	if err := (kernelUpdate{e}).run(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	now, err := state.ReadKernelPin(e.Dirs)
	if err != nil || now.Current == pin.Current {
		t.Fatalf("current: %+v, %v", now, err)
	}
	if !kernel.HasFullSet(e.Dirs, now.Current) {
		t.Error("the newer kernel's full set wasn't built with it")
	}
}
