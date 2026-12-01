package vm

import (
	"errors"
	"os"
	"runtime"
	"slices"
	"strconv"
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
// version and its other files the current bundle's, and the current one.
func newBundle(t *testing.T, e *Env, key, version string) {
	t.Helper()
	rec := "key " + key + "\npackage-version " + version + "\nrelease 7.0.0-" + strings.Split(strings.TrimPrefix(version, "7.0.0-"), ".")[0] +
		"-generic\narch " + runtime.GOARCH + "\nsnapshot 20261201T000000Z\nbusybox-static 1\n"
	if err := os.MkdirAll(e.Dirs.Kernel(key), 0o700); err != nil {
		t.Fatal(err)
	}
	pin, err := state.ReadKernelPin(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelModulesFile, paths.KernelConfigFile, paths.KernelMapFile} {
		data, err := os.ReadFile(e.Dirs.KernelFile(pin.Current, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.Dirs.KernelFile(key, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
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
	// A restart in this launch (the self-check's) boots the kernel it
	// runs, never the one its config came with.
	tg := &target{e: e, st: stateOf(t, e, vm), in: backend.Instance{Status: backend.StatusRunning}}
	if err := kernels(starter{e}).move(t.Context(), tg); err != nil || tg.kernel != (kernel.Move{Boot: kernel.Boot{Bundle: first}}) || kernelWant(tg).Bundle != first {
		t.Errorf("a running VM's kernel: %+v, %v", tg.kernel, err)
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
	dkmsGuest(f, true, kmodFor+next+"-subset\nzfs/2.3.4, 7.0.0-45-generic, aarch64: added\nzfs/2.3.4, 7.0.0-45-generic, aarch64: added\n"+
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

// A stopped VM whose current bundle is damaged stays on its own sound
// kernel, with a warning naming the damaged folder, so it starts with no
// network; when its own is damaged too, it moves, and its start says
// what's wrong with the bundle it boots.
func TestKernelMoveDamaged(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	damage := func(key string) {
		t.Helper()
		p := e.Dirs.KernelFile(key, paths.KernelInitrdFile)
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("not gzip"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	damage(next)
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	asked := answers(t, e, true)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != first {
		t.Errorf("started %+v", k)
	}
	if len(*asked) != 0 {
		t.Errorf("asked %q", *asked)
	}
	if !slices.ContainsFunc(said.Names(), func(n string) bool {
		return strings.HasPrefix(n, "kernel_damaged_kept folder="+e.Dirs.Kernel(next)+" from="+kernel.Version(e.Dirs, first)+" version=7.0.0-45.45 ")
	}) {
		t.Errorf("said %q", said.Names())
	}
	if k := kernelOf(t, e, vm); k.Boot.Bundle != first || !k.Failed.IsZero() {
		t.Errorf("its state: %+v", k)
	}
	// Each side is checked by its module set's image: a full set that's
	// damaged keeps a VM that would move to it on its subset, naming only
	// that file, and doesn't stop a move to the same bundle's subset.
	const other = "dddddddddddd"
	if err := state.WriteKernelPin(e.Dirs, state.KernelPin{Current: first}); err != nil {
		t.Fatal(err)
	}
	newBundle(t, e, other, "7.0.0-46.46") // first's files, sound
	full := e.Dirs.KernelFile(other, paths.KernelFullFile)
	if err := os.WriteFile(full, []byte("not a disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{Bundle: other}) || slices.Contains(said.IDs(), "kernel_damaged_kept") {
		t.Errorf("a damaged full set it doesn't boot: started %+v, said %q", k, said.Names())
	}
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
	if k := lastKernel(f); k != (backend.Kernel{Bundle: other}) || !slices.ContainsFunc(said.Names(), func(n string) bool {
		return strings.HasPrefix(n, "kernel_full_set_damaged_kept file="+full+" version=7.0.0-46.46 vm="+vm.String()+" why=")
	}) {
		t.Errorf("a damaged full set it would move to: started %+v, said %q", k, said.Names())
	}
	if err := os.Remove(e.Dirs.ConfigFile()); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteKernelPin(e.Dirs, state.KernelPin{Current: next}); err != nil {
		t.Fatal(err)
	}
	// Its own damaged too: nothing to stay on.
	damage(other)
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != next || slices.Contains(said.IDs(), "kernel_damaged_kept") {
		t.Errorf("both damaged: started %+v, said %q", k, said.Names())
	}
}

// A VM that should boot its kernel's full set, whose bundle this devvm
// can't build the full set of, starts with the subset, with a warning that
// names devvm update.
func TestKernelFullSetUnbuildable(t *testing.T) {
	e, f, said, vm, _ := slimLaunched(t)
	// A bundle whose key isn't the one this devvm's recipe gives it.
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	if err := os.MkdirAll(e.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	n := len(f.Calls())
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{Bundle: next}) {
		t.Errorf("started %+v", k)
	}
	if slices.Contains(f.Methods()[n:], "BuildImage") {
		t.Error("built a full set")
	}
	if want := "kernel_full_set_subset version=7.0.0-45.45 vm=" + vm.String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %s", said.Names(), want)
	}
	if k := kernelOf(t, e, vm); k.Boot != (kernel.Boot{Bundle: next}) {
		t.Errorf("its state: %+v", k)
	}
	// On that kernel's subset already: no move between sets is asked about
	// or said, as none can happen.
	dkmsGuest(f, true, "")
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	asked := answers(t, e, true)
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if len(*asked) != 0 || slices.Contains(said.IDs(), "kernel_modules_moving") || lastKernel(f).Full {
		t.Errorf("asked %q, said %q", *asked, said.Names())
	}
}

// A VM with DKMS on a full set that's gone, which this devvm can't build,
// boots that kernel's subset with no question, a terminal or not; and a
// VM that should boot the full set of a current bundle whose folder is
// gone stays on its own kernel, naming the folder, as a subset VM does.
func TestKernelFullSetGone(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	const next = "cccccccccccc" // a key this devvm's recipe doesn't give
	newBundle(t, e, next, "7.0.0-45.45")
	full := e.Dirs.KernelFile(next, paths.KernelFullFile)
	if err := os.WriteFile(full, make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	dkmsGuest(f, true, "")
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := kernelOf(t, e, vm); k.Boot != (kernel.Boot{Bundle: next, Full: true}) || !k.DKMS {
		t.Fatalf("its state: %+v", k)
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	// The switch to the subset changes its modules as a move does: its
	// DKMS modules are built again, and the ones that didn't build named.
	dkmsGuest(f, true, kmodFor+next+"-subset\nzfs/2.3.4, 7.0.0-45-generic, aarch64: added\n")
	for _, terminal := range []bool{false, true} {
		var asked *[]string
		if terminal {
			asked = answers(t, e, false)
		}
		st := stateOf(t, e, vm)
		if err := st.Update(t.Context(), func(st *state.VM) error {
			return kernel.Set(st, kernel.InVM{Boot: kernel.Boot{Bundle: next, Full: true}, DKMS: true})
		}); err != nil {
			t.Fatal(err)
		}
		stopVM(t, f, st)
		said.Reset()
		if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
			t.Fatalf("terminal %v: %s", terminal, msg.NamesOf(err))
		}
		if k := lastKernel(f); k != (backend.Kernel{Bundle: next, Rebuild: true}) || slices.ContainsFunc(said.IDs(), func(id string) bool { return strings.HasPrefix(id, "kernel_modules_") }) {
			t.Errorf("terminal %v: started %+v, said %q", terminal, k, said.Names())
		}
		if !slices.Contains(said.Names(), "kernel_dkms_failed modules=zfs/2.3.4 version=7.0.0-45.45 vm="+vm.String()) {
			t.Errorf("terminal %v: said %q", terminal, said.Names())
		}
		if asked != nil && len(*asked) != 0 {
			t.Errorf("asked %q", *asked)
		}
	}
	dkmsGuest(f, true, "")

	// The current bundle's folder gone: its own kernel, and devvm update
	// alone to run, as there's no folder to delete.
	if err := state.WriteKernelPin(e.Dirs, state.KernelPin{Current: first}); err != nil {
		t.Fatal(err)
	}
	const gone = "dddddddddddd"
	newBundle(t, e, gone, "7.0.0-46.46")
	if err := os.RemoveAll(e.Dirs.Kernel(gone)); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != next || !slices.Contains(said.Names(), "kernel_gone_kept from=7.0.0-45.45 version="+gone+" vm="+vm.String()) {
		t.Errorf("a gone bundle: started %+v, said %q", k, said.Names())
	}

	// No sound kernel of its own either: the full set's build names the
	// folder and devvm update, not the record's raw error.
	if err := os.RemoveAll(e.Dirs.Kernel(next)); err != nil {
		t.Fatal(err)
	}
	st := stateOf(t, e, vm)
	if err := st.Update(t.Context(), func(st *state.VM) error {
		return kernel.Set(st, kernel.InVM{Boot: kernel.Boot{Bundle: next}})
	}); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, st)
	if err := (Launch{e}).Up(t.Context(), slimOpts()); !strings.HasPrefix(msg.NamesOf(err), "kernel_full_set_no_record folder="+e.Dirs.Kernel(gone)+" why=") {
		t.Errorf("no kernel to stay on: %s", msg.NamesOf(err))
	}
}

// A DKMS module installed after the last launch's read: the VM's record
// says it has none, so its move isn't asked about, but its start reads
// what devvm-kmod wrote all the same and names the module that didn't
// build, and records that it has them.
func TestKernelMoveDKMSLate(t *testing.T) {
	e, f, said, vm, _ := slimLaunched(t)
	if kernelOf(t, e, vm).DKMS {
		t.Fatal("DKMS recorded")
	}
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	dkmsGuest(f, true, kmodFor+next+"-subset\nzfs/2.3.4, 7.0.0-45-generic, aarch64: added\n")
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != next {
		t.Errorf("started %+v", k)
	}
	if want := "kernel_dkms_failed modules=zfs/2.3.4 version=7.0.0-45.45 vm=" + vm.String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %s", said.Names(), want)
	}
	if !kernelOf(t, e, vm).DKMS {
		t.Error("DKMS's modules weren't recorded")
	}
	// The next launch, with no move, reads no report.
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if slices.Contains(said.IDs(), "kernel_dkms_failed") {
		t.Errorf("said %q with no move", said.Names())
	}
	// A move whose boot left the report of another modules image, which
	// devvm-kmod writes only at a boot it builds for, names nothing; nor
	// does the report of this one on a VM whose DKMS has gone.
	answers(t, e, true)
	for i, c := range []struct {
		has    bool
		report func(key string) string
	}{
		{true, func(string) string { return kmodFor + next + "-subset\nzfs/2.3.4, 7.0.0-45-generic, aarch64: added\n" }},
		{false, func(key string) string {
			return kmodFor + key + "-subset\nzfs/2.3.4, 7.0.0-46-generic, aarch64: added\n"
		}},
	} {
		key := strings.Repeat(string(rune('d'+i)), 12)
		newBundle(t, e, key, "7.0.0-46.46")
		dkmsGuest(f, c.has, c.report(key))
		stopVM(t, f, stateOf(t, e, vm))
		said.Reset()
		if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if k := lastKernel(f); k.Bundle != key || slices.Contains(said.IDs(), "kernel_dkms_failed") {
			t.Errorf("case %d: started %+v, said %q", i, k, said.Names())
		}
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
	// A move whose fallback doesn't boot either blames no kernel: the
	// failure it records stays the one it had.
	newBundle(t, e, "dddddddddddd", "7.0.0-46.46")
	if err := (Launch{e}).Up(t.Context(), slimOpts()); !errors.Is(err, backend.ErrNoBoot) {
		t.Errorf("neither boots: %v", err)
	}
	if k := kernelOf(t, e, vm); k.Failed.Bundle != next {
		t.Errorf("neither boots: its state %+v", k)
	}
}

// A fallback start that booted the kernel the VM had but couldn't mount
// its project folder again (backend.RemountError) still blames the
// kernel that didn't boot, and starts once more.
func TestKernelFallBackRemount(t *testing.T) {
	e, f, _, vm, first := slimLaunched(t)
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	remounts := 0
	f.StartErr = func(_ vmname.VM, w backend.Want) error {
		switch {
		case w.Kernel.Bundle == next:
			return &backend.NoBootError{Err: backend.Logged(msg.SlimBootFailed("/console", vm))}
		case remounts == 0:
			remounts++
			return &backend.RemountError{Msg: msg.MountCacheUnmounted(vm)}
		}
		return nil
	}
	stopVM(t, f, stateOf(t, e, vm))
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := kernelOf(t, e, vm); k.Boot.Bundle != first || k.Failed.Bundle != next {
		t.Errorf("its state: %+v", k)
	}
	if remounts != 1 {
		t.Errorf("%d remounts", remounts)
	}
}

// kernelStarts is the bundles the fake's starts were asked for, from the
// call n on.
func kernelStarts(f *backendtest.Fake, n int) []backend.Kernel {
	var starts []backend.Kernel
	for _, c := range f.Calls()[n:] {
		if c.Method != "Start" {
			continue
		}
		if w, ok := c.Args[1].(backend.Want); ok {
			starts = append(starts, w.Kernel)
		}
	}
	return starts
}

// withFullSet gives the slim VM vm the full set of bundle's modules, an
// image a disk can be made from, which its next launch moves it to as
// config.toml asks.
func withFullSet(t *testing.T, e *Env, f *backendtest.Fake, vm vmname.VM, bundle string) {
	t.Helper()
	if err := os.WriteFile(e.Dirs.KernelFile(bundle, paths.KernelFullFile), make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, stateOf(t, e, vm))
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := kernelOf(t, e, vm); k.Boot != (kernel.Boot{Bundle: bundle, Full: true}) {
		t.Fatalf("its state: %+v", k)
	}
}

// A full set whose build fails, as offline, never stops a VM that has a
// kernel it can boot: a move to it stays on the kernel the VM has, and a
// VM whose own full set is gone boots that kernel's subset, its DKMS
// modules built again as for a move. Each says why.
func TestKernelFullSetBuildFails(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	offline := errors.New("offline")
	f.BuildErr = func(backend.ImageSpec) error { return offline }
	if err := os.MkdirAll(e.Dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Dirs.ConfigFile(), []byte("kernel-modules = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	version := kernel.Version(e.Dirs, first)
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatalf("a move to a full set that can't be built: %s", msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{Bundle: first}) {
		t.Errorf("started %+v", k)
	}
	if !slices.ContainsFunc(said.Messages(), func(m msg.M) bool {
		return m.ID() == "kernel_full_set_failed_kept" && m.Value("version") == version && strings.Contains(m.Value("reason"), "offline")
	}) {
		t.Errorf("said %q", said.Names())
	}
	if k := kernelOf(t, e, vm); k != (kernel.InVM{Boot: kernel.Boot{Bundle: first}}) {
		t.Errorf("its state: %+v", k)
	}

	// On the full set already, which is gone: its subset.
	withFullSet(t, e, f, vm, first)
	if err := os.Remove(e.Dirs.KernelFile(first, paths.KernelFullFile)); err != nil {
		t.Fatal(err)
	}
	dkmsGuest(f, true, kmodFor+first+"-subset\nzfs/2.3.4, 7.0.0-44-generic, aarch64: added\n")
	st := stateOf(t, e, vm)
	if err := st.Update(t.Context(), func(st *state.VM) error {
		return kernel.Set(st, kernel.InVM{Boot: kernel.Boot{Bundle: first, Full: true}, DKMS: true})
	}); err != nil {
		t.Fatal(err)
	}
	stopVM(t, f, st)
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatalf("a full set that's gone and can't be built: %s", msg.NamesOf(err))
	}
	if k := lastKernel(f); k != (backend.Kernel{Bundle: first, Rebuild: true}) {
		t.Errorf("started %+v", k)
	}
	if !slices.Contains(said.IDs(), "kernel_full_set_failed_subset") || !slices.Contains(said.IDs(), "kernel_dkms_failed") {
		t.Errorf("said %q", said.Names())
	}
	if k := kernelOf(t, e, vm); k.Boot != (kernel.Boot{Bundle: first}) {
		t.Errorf("its state: %+v", k)
	}
}

// A fallback to a full set whose image was deleted builds it again, or,
// when that fails, falls back to that kernel's subset, rather than ask the
// backend for an image that isn't there.
func TestKernelFallBackFullSetGone(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	withFullSet(t, e, f, vm, first)
	if err := os.Remove(e.Dirs.ConfigFile()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.Dirs.KernelFile(first, paths.KernelFullFile)); err != nil {
		t.Fatal(err)
	}
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	f.BuildErr = func(backend.ImageSpec) error { return errors.New("offline") }
	f.StartErr = func(_ vmname.VM, w backend.Want) error {
		if w.Kernel.Bundle == next {
			return &backend.NoBootError{Err: backend.Logged(msg.SlimBootFailed("/console", vm))}
		}
		return nil
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	n := len(f.Calls())
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got, want := kernelStarts(f, n), []backend.Kernel{{Bundle: next}, {Bundle: first}}; !slices.Equal(got, want) {
		t.Errorf("starts %+v, want %+v", got, want)
	}
	for _, id := range []string{"kernel_full_set_failed_subset", "kernel_fell_back"} {
		if !slices.Contains(said.IDs(), id) {
			t.Errorf("said %q, want %s", said.Names(), id)
		}
	}
	if k := kernelOf(t, e, vm); k.Boot != (kernel.Boot{Bundle: first}) || k.Failed != (kernel.Boot{Bundle: next}) {
		t.Errorf("its state: %+v", k)
	}
}

// A kernel the VM moved to that boots but doesn't mount its project
// folder is treated as one that didn't boot: the start falls back to the
// kernel it had, saying why, and records the new one as failed.
func TestKernelFallBackUnmounted(t *testing.T) {
	e, f, said, vm, first := slimLaunched(t)
	const next = "cccccccccccc"
	newBundle(t, e, next, "7.0.0-45.45")
	var booted string
	f.StartErr = func(_ vmname.VM, w backend.Want) error {
		booted = w.Kernel.Bundle
		return nil
	}
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) != 3 || !strings.Contains(argv[2], "mountpoint -q") || o.Stdout == nil {
			return nil
		}
		word := mountedWord
		if booted == next {
			word = unmountedWord
		}
		_, err := o.Stdout.Write([]byte(word + "\n"))
		return err
	}
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	n := len(f.Calls())
	if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got, want := kernelStarts(f, n), []backend.Kernel{{Bundle: next}, {Bundle: first}}; !slices.Equal(got, want) {
		t.Errorf("starts %+v, want %+v", got, want)
	}
	for _, want := range []string{"project_unmounted vm=" + vm.String(), "kernel_fell_back from=" + kernel.Version(e.Dirs, first) + " version=7.0.0-45.45 vm=" + vm.String()} {
		if !slices.Contains(said.Names(), want) {
			t.Errorf("said %q, want %s", said.Names(), want)
		}
	}
	if k := kernelOf(t, e, vm); k != (kernel.InVM{Boot: kernel.Boot{Bundle: first}, Failed: kernel.Boot{Bundle: next}}) {
		t.Errorf("its state: %+v", k)
	}
}

// A kernel the VM moved to that fails the network self-check: the check
// stops the VM as ever, and its next start boots the kernel it had, its
// recorded previous, asking before it tries the new one again.
func TestKernelSelfCheckFails(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	e.Layout = state.SlimLayout
	slimArchive(t, e, f)
	said := &msg.Recorder{}
	fake(e).OnAny = said.Add
	const next = "cccccccccccc"
	var booted string
	f.StartErr = func(_ vmname.VM, w backend.Want) error {
		booted = w.Kernel.Bundle
		return nil
	}
	// The direct connection the self-check tries gets out on next alone.
	f.ExecFunc = func(_ vmname.VM, argv []string, _ backend.ExecOpts) error {
		if len(argv) > 0 && argv[0] == "curl" && booted != next {
			return errors.New("blocked")
		}
		return nil
	}
	opts := slimOpts()
	opts.Network = "allowlist"
	if err := (Launch{e}).Up(t.Context(), opts); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	vm := vmName(t, e)
	first := kernelOf(t, e, vm).Boot.Bundle
	newBundle(t, e, next, "7.0.0-45.45")
	stopVM(t, f, stateOf(t, e, vm))
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), opts); msg.IDOf(err) != "net_direct_route" {
		t.Fatalf("the self-check on the new kernel: %s", msg.NamesOf(err))
	}
	if f.Instances[vm].Status != backend.StatusStopped {
		t.Error("the VM runs on after its self-check failed")
	}
	if want := "kernel_checks_failed from=" + kernel.Version(e.Dirs, first) + " version=7.0.0-45.45 vm=" + vm.String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %s", said.Names(), want)
	}
	if k := kernelOf(t, e, vm).Settled(); k.Boot.Bundle != first || k.Failed.Bundle != next {
		t.Errorf("its state, settled: %+v", k)
	}
	// Its next start boots the kernel it had, as the question is refused
	// without a terminal, and the self-check passes there.
	said.Reset()
	if err := (Launch{e}).Up(t.Context(), opts); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if k := lastKernel(f); k.Bundle != first {
		t.Errorf("started %+v", k)
	}
	if !slices.Contains(said.IDs(), "kernel_move_refused") {
		t.Errorf("said %q", said.Names())
	}
	if k := kernelOf(t, e, vm); k != (kernel.InVM{Boot: kernel.Boot{Bundle: first}, Failed: kernel.Boot{Bundle: next}}) {
		t.Errorf("its state: %+v", k)
	}
}

// A VM with DKMS whose own bundle is gone has nothing to keep: it moves to
// the current one with no question, a terminal or not, saying so.
func TestKernelOwnGone(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		e, f, said, vm, first := slimLaunched(t)
		dkmsGuest(f, true, "")
		if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		const next = "cccccccccccc"
		newBundle(t, e, next, "7.0.0-45.45")
		if err := os.RemoveAll(e.Dirs.Kernel(first)); err != nil {
			t.Fatal(err)
		}
		var asked *[]string
		if terminal {
			asked = answers(t, e, false)
		}
		stopVM(t, f, stateOf(t, e, vm))
		said.Reset()
		if err := (Launch{e}).Up(t.Context(), slimOpts()); err != nil {
			t.Fatalf("terminal %v: %s", terminal, msg.NamesOf(err))
		}
		if k := lastKernel(f); k != (backend.Kernel{Bundle: next, Rebuild: true}) {
			t.Errorf("terminal %v: started %+v", terminal, k)
		}
		if !slices.ContainsFunc(said.Names(), func(n string) bool {
			return strings.HasPrefix(n, "kernel_own_damaged from="+first+" version=7.0.0-45.45 vm="+vm.String()+" why=")
		}) {
			t.Errorf("terminal %v: said %q", terminal, said.Names())
		}
		if asked != nil && len(*asked) != 0 {
			t.Errorf("asked %q", *asked)
		}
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

// The guest's read of devvm-kmod's report takes as much as the host keeps
// of it, which devvm-kmod writes at most of.
func TestDKMSReadCap(t *testing.T) {
	if !strings.Contains(dkmsReadFailed, "head -c "+strconv.Itoa(failuresMax)+" ") || !strings.HasPrefix(dkmsReadFailed, dkmsRead+";") {
		t.Errorf("dkmsReadFailed reads another amount than failuresMax (%d): %s", failuresMax, dkmsReadFailed)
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
