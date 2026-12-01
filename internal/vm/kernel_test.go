package vm

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// slimOpts are a slim VM's launch's options in these tests.
func slimOpts() Options {
	return Options{Network: "open", Ports: "none", Toolchains: &[]string{}, Agents: &[]string{}}
}

// slimLaunched is a slim VM made and launched on the fake backend, its
// first kernel the slim base's bundle, which is current: the env, the
// fake, what devvm says, the VM and that bundle.
func slimLaunched(t *testing.T) (*Env, *backendtest.Fake, *msg.Recorder, vmname.VM, string) {
	t.Helper()
	e, f, _ := upEnv(t, allNative())
	e.Layout = state.SlimLayout
	slimArchive(t, e, f)
	said := &msg.Recorder{}
	fake(e).OnAny = said.Add
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	return e, f, said, vmName(t, e), pin.Current
}

// newBundle makes key a bundle kept on this machine, its record naming its
// version, and the current one.
func newBundle(t *testing.T, e *Env, key, version string) {
	t.Helper()
	rec := "key " + key + "\npackage-version " + version + "\nrelease 7.0.0-" + strings.Split(strings.TrimPrefix(version, "7.0.0-"), ".")[0] +
		"-generic\narch arm64\nsnapshot 20261201T000000Z\nbusybox-static 1\n"
	if err := os.MkdirAll(e.Dirs.Kernel(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.KernelFile(key, paths.KernelRecordFile), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteKernelPin(e.Dirs, state.KernelPin{Current: key}); err != nil {
		t.Fatal(err)
	}
}

// stateOf is vm's state.
func stateOf(t *testing.T, e *Env, vm vmname.VM) *state.VM {
	t.Helper()
	st, err := state.ReadVM(e.Dirs, vm)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// kernelOf is vm's kernel section.
func kernelOf(t *testing.T, e *Env, vm vmname.VM) kernel.InVM {
	t.Helper()
	k, err := kernel.Of(stateOf(t, e, vm))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// lastKernel is the kernel the fake's last start was asked for.
func lastKernel(f *backendtest.Fake) backend.Kernel {
	w, _ := call(f, "Start").Args[1].(backend.Want)
	return w.Kernel
}

// dkmsGuest answers kernels.after's guest command as a VM whose DKMS has
// modules, or none, and whose devvm-kmod wrote failures.
func dkmsGuest(f *backendtest.Fake, has bool, failures string) {
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) != 3 || !strings.Contains(argv[2], "dkms status") || o.Stdout == nil {
			return nil
		}
		word := noDKMSWord
		if has {
			word = dkmsWord
		}
		out := word + "\n"
		if strings.Contains(argv[2], "kmod-failed") {
			out += failures
		}
		_, err := o.Stdout.Write([]byte(out))
		return err
	}
}

// A new slim VM boots the current bundle, which its state records; a
// stopped one moves to a newer current bundle at its next launch, saying
// so, with no question when it has no DKMS modules, and the one it had is
// its previous. A running VM moves nothing.
func TestKernelMove(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	if k := lastKernel(f); k != (backend.Kernel{Bundle: first}) {
		t.Errorf("a new VM's start: %+v, want %s", k, first)
	}
	if k := kernelOf(t, e, vm); k != (kernel.InVM{Boot: kernel.Boot{Bundle: first}}) {
		t.Errorf("its state: %+v", k)
	}
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	// Running: nothing moves.
	n := len(f.Calls())
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if slices.ContainsFunc(f.Calls()[n:], func(c backendtest.Call) bool { return c.Method == "Start" }) {
		t.Error("a running VM started again")
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{Bundle: next}) {
		t.Errorf("the move's start: %+v", k)
	}
	if !slices.Contains(said.Names(), "kernel_moving version=7.0.0-45.45 vm="+vm.String()) {
		t.Errorf("said %q", said.Names())
	}
	if k := kernelOf(t, e, vm); k != (kernel.InVM{Boot: kernel.Boot{Bundle: next}, Previous: kernel.Boot{Bundle: first}}) {
		t.Errorf("its state: %+v", k)
	}
}

// A launch records whether the VM has DKMS modules, read within a bound,
// and a VM that has them is asked before it moves: without a terminal
// it's refused, and it starts on the kernel it has with a warning that
// says so; a no keeps it too; a yes moves it, its modules built as it
// boots, and names the ones devvm-kmod didn't build.
func TestKernelMoveDKMS(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	dkmsGuest(f, true, "")
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !kernelOf(t, e, vm).DKMS {
		t.Fatal("DKMS's modules weren't recorded")
	}
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	firstV := kernel.Version(e.Dirs, first)

	// No terminal: refused, kept, said.
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != first || k.Rebuild {
		t.Errorf("refused: started %+v", k)
	}
	if want := "kernel_move_refused version=7.0.0-45.45 vm=" + vm.String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %s", said.Names(), want)
	}

	// No.
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	asked := answers(t, e, false)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := []string{"kernel_move from=" + firstV + " version=7.0.0-45.45 vm=" + vm.String()}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}
	if k := lastKernel(f); k.Bundle != first {
		t.Errorf("no: started %+v", k)
	}
	if want := "kernel_kept from=" + firstV + " version=7.0.0-45.45 vm=" + vm.String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %s", said.Names(), want)
	}

	// Yes, and two modules didn't build.
	dkmsGuest(f, true, "zfs/2.3.4, 7.0.0-45-generic, aarch64: added\nzfs/2.3.4, 7.0.0-45-generic, aarch64: added\n"+
		"hello/1.0, 7.0.0-45-generic, aarch64: built\ndevvm-kmod: dkms autoinstall failed\n\x1b[31mnot a module\n")
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	answers(t, e, true)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{Bundle: next, Rebuild: true}) {
		t.Errorf("yes: started %+v", k)
	}
	if want := "kernel_dkms_failed modules=zfs/2.3.4, hello/1.0 version=7.0.0-45.45 vm=" + vm.String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %s", said.Names(), want)
	}
	if k := kernelOf(t, e, vm); k.Boot.Bundle != next || k.Previous.Bundle != first || !k.DKMS {
		t.Errorf("its state: %+v", k)
	}

	// Its DKMS modules gone: recorded at the next launch.
	dkmsGuest(f, false, "")
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if kernelOf(t, e, vm).DKMS {
		t.Error("still DKMS")
	}
}

// A start on the kernel a VM moved to that doesn't boot falls back to
// the one it had, saying why and that it does, and records the failure:
// the next start asks before trying it again, and keeps the kernel it has
// without a terminal. A VM that doesn't boot on the kernel it has, or a
// start that fails another way, isn't started again.
func TestKernelFallBack(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	firstV := kernel.Version(e.Dirs, first)
	noBoot := &backend.NoBootError{Err: backend.Logged(msg.SlimBootFailed("/console", vm))}
	f.StartErr = func(_ vmname.VM, w backend.Want) error {
		if w.Kernel.Bundle == next {
			return noBoot
		}
		return nil
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	var starts []string
	for _, c := range f.Calls() {
		if c.Method != "Start" {
			continue
		}
		if w, ok := c.Args[1].(backend.Want); ok {
			starts = append(starts, w.Kernel.Bundle)
		}
	}
	if want := []string{first, next, first}; !slices.Equal(starts, want) {
		t.Errorf("starts on %q, want %q", starts, want)
	}
	for _, want := range []string{"slim_boot_failed console=/console vm=" + vm.String(), "kernel_fell_back from=" + firstV + " version=7.0.0-45.45 vm=" + vm.String()} {
		if !slices.Contains(said.Names(), want) {
			t.Errorf("said %q, want %s", said.Names(), want)
		}
	}
	if k := kernelOf(t, e, vm); k != (kernel.InVM{Boot: kernel.Boot{Bundle: first}, Failed: kernel.Boot{Bundle: next}}) {
		t.Errorf("its state: %+v", k)
	}

	// The next start asks: kept without a terminal.
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != first {
		t.Errorf("tried again: %+v", k)
	}
	if !slices.Contains(said.Names(), "kernel_move_refused version=7.0.0-45.45 vm="+vm.String()) {
		t.Errorf("said %q", said.Names())
	}
	stopVM(t, f, stateOf(t, e, vm))
	asked := answers(t, e, false)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := []string{"kernel_retry from=" + firstV + " version=7.0.0-45.45 vm=" + vm.String()}; !slices.Equal(*asked, want) {
		t.Errorf("asked %q, want %q", *asked, want)
	}

	// The kernel it has doesn't boot either: no other start.
	stopVM(t, f, stateOf(t, e, vm))
	f.StartErr = func(vmname.VM, backend.Want) error { return noBoot }
	n := len(f.Calls())
	err := (Launch{e}).Up(t.Context(), slimOpts())
	if !errors.Is(err, backend.ErrNoBoot) {
		t.Errorf("got %v", err)
	}
	if got := slices.DeleteFunc(f.Methods()[n:], func(m string) bool { return m != "Start" }); len(got) != 1 {
		t.Errorf("started %d times", len(got))
	}
}

// A legacy VM has no kernel: its start asks for none, and no launch reads
// its DKMS modules.
func TestKernelLegacy(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	if err := state.WriteKernelPin(e.Dirs, state.KernelPin{Current: "cccccccccccc"}); err != nil {
		t.Fatal(err)
	}
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{}) {
		t.Errorf("a legacy VM's start: %+v", k)
	}
	for _, c := range f.Calls() {
		if c.Method != "Exec" {
			continue
		}
		if argv, _ := c.Args[1].([]string); len(argv) == 3 && strings.Contains(argv[2], "dkms") {
			t.Errorf("read DKMS: %q", argv)
		}
	}
	vm := vmName(t, e)
	if k := kernelOf(t, e, vm); k != (kernel.InVM{}) {
		t.Errorf("its state: %+v", k)
	}
}

// devvm-kmod's report names the modules it didn't build, by what has a
// module's shape alone, each once, at most 8.
func TestDKMSFailed(t *testing.T) {
	var many strings.Builder
	for i := range 12 {
		many.WriteString("m" + string(rune('a'+i)) + "/1, 7.0.0-45-generic, aarch64: added\n")
	}
	for in, want := range map[string][]string{
		"":                                       nil,
		"devvm-kmod: timed out after 230 s\n":    nil,
		"a/1, r, x: added\na/1, r, x: added\n":   {"a/1"},
		"\x1b]0;x\x07/1, r: added\nb/2, r: y\n":  {"b/2"},
		many.String():                            {"ma/1", "mb/1", "mc/1", "md/1", "me/1", "mf/1", "mg/1", "mh/1"},
		strings.Repeat("x", 70) + "/1, r: added": nil,
	} {
		if got := dkmsFailed(in); !slices.Equal(got, want) {
			t.Errorf("dkmsFailed(%q) = %q, want %q", in, got, want)
		}
	}
}
