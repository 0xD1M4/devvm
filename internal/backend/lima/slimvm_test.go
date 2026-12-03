package lima

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// The slim base the tests make, its kernel bundle, and a VM on it.
const (
	slimKey    = "0123456789ab"
	bundleKey  = "bbbbbbbbbbbb"
	slimVMName = vmname.VM("devvm-p-0123456789abcd")
)

// qcow2Head is the start of a qcow2 header naming a backing file: what
// root in a VM could write at the start of one of its disks.
func qcow2Head() []byte { return append([]byte("QFI\xfb\x00\x00\x00\x03"), []byte("/etc/shadow")...) }

// slimImage makes l's slim base's files, each with a zero head as the
// build keeps them, and its image's instance, as the build makes it.
func slimImage(t *testing.T, l *Lima) {
	t.Helper()
	zero := make([]byte, 8192)
	for _, f := range []string{l.Dirs.SlimTemplate(slimKey), l.Dirs.SlimRoot(slimKey)} {
		writeReadOnly(t, f, zero)
	}
	slimBundle(t, l, bundleKey)
	files := backend.SlimFiles{
		Template: l.Dirs.SlimTemplate(slimKey), Key: slimKey,
		Kernel: filepath.Join(l.Dirs.Kernel(bundleKey), "kernel"), Initrd: filepath.Join(l.Dirs.Kernel(bundleKey), "initrd"),
	}
	yaml, err := fs.ReadFile(l.Assets, slimConfig)
	if err != nil {
		t.Fatal(err)
	}
	inst := vmname.VM(vmname.ImagePrefix + slimKey)
	if err := l.create(t.Context(), msg.M{}, inst, yaml, createArgs(inst, slimImages(l.OS, l.Arch, files), backend.Size{CPUs: 2, MemoryGiB: 2, DiskGiB: backend.SlimTemplateGiB})); err != nil {
		t.Fatal(err)
	}
}

// writeReadOnly writes path, read-only, as a build keeps its files.
func writeReadOnly(t *testing.T, path string, data []byte) {
	t.Helper()
	writeTestFile(t, path, string(data))
	if err := os.Chmod(path, 0o444); err != nil { //nolint:gosec // read-only, as the build keeps them
		t.Fatal(err)
	}
}

// testKernel is the start of a kernel Lima boots on arch, arm64's Image
// or amd64's bzImage, with key after its header, so each bundle's
// differs.
func testKernel(arch, key string) []byte {
	b := make([]byte, 0x240)
	copy(b, "MZ")
	if arch == "arm64" {
		copy(b[0x38:], "ARMd")
	} else {
		b[0x1fe], b[0x1ff] = 0x55, 0xaa
		copy(b[0x202:], "HdrS")
	}
	return append(b, key...)
}

// testInitrd is an initrd, a gzip stream holding key.
func testInitrd(t *testing.T, key string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write([]byte(key)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// slimBundle makes the kernel bundle with key in l's images: its kernel,
// initrd and both modules images, the full set's with key at the end of
// its zero head's 8 KiB, as a build keeps them.
func slimBundle(t *testing.T, l *Lima, key string) {
	t.Helper()
	writeReadOnly(t, l.Dirs.KernelFile(key, paths.KernelImageFile), testKernel(l.Arch, key))
	writeReadOnly(t, l.Dirs.KernelFile(key, paths.KernelInitrdFile), testInitrd(t, key))
	writeReadOnly(t, l.Dirs.KernelFile(key, paths.KernelModulesFile), make([]byte, 8192))
	writeReadOnly(t, l.Dirs.KernelFile(key, paths.KernelFullFile), append(make([]byte, 8192), key...))
}

// slimStub is the backend on the limactl stub, on host goos, with a slim
// base's image.
func slimStub(t *testing.T, goos string) (*Lima, *stubtest.Stubs) {
	t.Helper()
	l, _, stubs := stubLima(t)
	l.OS = goos
	slimImage(t, l)
	stubs.Reset(t)
	return l, stubs
}

// slimSpec is a slim VM's spec, named vm, its disk 100 GiB.
func slimVMSpec(vm vmname.VM) backend.VMSpec {
	return backend.VMSpec{Name: vm, Layout: state.SlimLayout, Want: backend.Want{Size: backend.Size{DiskGiB: 100}}}
}

// diskSetRE is a clone's --set of a slim VM's disks, with their names.
var diskSetRE = regexp.MustCompile(`--set \.additionalDisks = \[\{"name":"(devvm-0123456789abcd-[0-9a-f]{8}-root)","format":false,"mount":false\},\{"name":"(devvm-0123456789abcd-[0-9a-f]{8}-mods)","format":false,"mount":false\}\]`)

// idSetRE is a clone's --set of a slim VM's ID.
var idSetRE = regexp.MustCompile(`--set \.param\.devvm_vm_id="([0-9a-f]{32})"`)

// cloneOf is the stub's clone of vm, its line.
func cloneOf(t *testing.T, calls []string, vm vmname.VM) string {
	t.Helper()
	for _, c := range calls {
		if strings.HasPrefix(c, "limactl clone ") && strings.Contains(c, " "+vm.String()+" ") {
			return c
		}
	}
	t.Fatalf("no clone of %s in %q", vm, calls)
	return ""
}

// A slim VM is a clone of its base's image with an ID and two disks of
// its own, neither formatted nor mounted by Lima, whose names never
// repeat: not for another VM, nor for the same VM made again. Its disk
// grows from the template's at its creation, in one edit. A legacy VM
// gets neither, and a VM of the other layout than its image's is
// refused.
func TestSlimCreateVM(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	calls := stubCalls(t, stubs)
	clone := cloneOf(t, calls, slimVMName)
	disks, id := diskSetRE.FindStringSubmatch(clone), idSetRE.FindStringSubmatch(clone)
	if disks == nil || id == nil {
		t.Fatalf("the clone sets no ID or disks: %s", clone)
	}
	if want := "limactl edit --tty=false " + slimVMName.String() + " --disk 100"; calls[len(calls)-1] != want {
		t.Errorf("last %q, want %q", calls[len(calls)-1], want)
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "limactl disk") }) {
		t.Errorf("its creation made disks: %q", calls)
	}
	// Made again, as a remake makes it once its old machine is aside.
	aside, _ := slimVMName.Aside()
	if err := l.Rename(ctx, slimVMName, aside); err != nil {
		t.Fatal(err)
	}
	stubs.Reset(t)
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	again := cloneOf(t, stubCalls(t, stubs), slimVMName)
	disks2, id2 := diskSetRE.FindStringSubmatch(again), idSetRE.FindStringSubmatch(again)
	if disks2 == nil || id2 == nil || disks2[1] == disks[1] || disks2[2] == disks[2] || id2[1] == id[1] {
		t.Errorf("made again with the same names or ID:\n%s\n%s", clone, again)
	}
	// The other layout than its image's.
	if err := l.CreateVM(ctx, slimKey, backend.VMSpec{Name: "devvm-q-0123456789abce"}); err == nil || !strings.Contains(err.Error(), "another layout") {
		t.Errorf("a legacy VM from a slim base: %v", err)
	}
	stubs.VM(t, "devvm-img-"+layerKey, "Stopped")
	if err := l.CreateVM(ctx, layerKey, slimVMSpec("devvm-q-0123456789abce")); err == nil || !strings.Contains(err.Error(), "another layout") {
		t.Errorf("a slim VM from a legacy image: %v", err)
	}
}

// A slim VM that isn't stopped, as a broken one whose hostagent runs,
// isn't started, and its disks stay as they are.
func TestSlimVMBusy(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	stubs.VM(t, slimVMName.String(), "Broken")
	stubs.PIDs(t, slimVMName.String(), 4242, 0)
	l.DriverWait = 0
	stubs.Reset(t)
	err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
	if got := msg.NamesOf(err); got != "slim_vm_busy vm="+slimVMName.String() {
		t.Errorf("got %q", got)
	}
	if got := stubCalls(t, stubs); len(got) != 0 {
		t.Errorf("ran %q", got)
	}
}

// On macOS, devvm rm stops a slim VM before Lima's delete, which parses
// its disks, and zeroes their first bytes first; a failed disk delete
// after it fails, naming the VM.
func TestSlimDeleteZeroesFirst(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stubs.Touch(t, "disk-delete-fails")
	stubs.Reset(t)
	err := l.Delete(ctx, slimVMName)
	if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.Names() != "slim_disks_delete_failed vm="+slimVMName.String() {
		t.Errorf("got %v", err)
	}
	if got := stubCalls(t, stubs); len(got) < 2 || got[0] != "limactl stop "+slimVMName.String() || got[1] != "limactl delete -f "+slimVMName.String() {
		t.Errorf("calls %q", got)
	}
	for _, n := range names {
		if b, _ := os.ReadFile(slimDisks{l}.file(n)); !bytes.Equal(b, make([]byte, len(qcow2Head()))) {
			t.Errorf("%s isn't zeroed: %q", n, b)
		}
	}
	// A VM whose stop fails is stopped with --force, then deleted.
	if err := os.Remove(stubs.Path("disk-delete-fails")); err != nil {
		t.Fatal(err)
	}
	const other = vmname.VM("devvm-q-0123456789abce")
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(other)); err != nil {
		t.Fatal(err)
	}
	if err := l.Start(ctx, other, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	stubs.Touch(t, "stop-fails")
	stubs.Reset(t)
	if err := l.Delete(ctx, other); err != nil {
		t.Fatal(err)
	}
	if got := stubCalls(t, stubs); len(got) < 3 || got[1] != "limactl stop --force "+other.String() || got[2] != "limactl delete -f "+other.String() {
		t.Errorf("calls %q", got)
	}
}

// wedgeCase is one of TestSlimStopWedged's: a header in a slim VM's
// copies that fails or holds Lima's forced stop.
type wedgeCase struct {
	name string
	// op is what stops the VM: stop (devvm stop), rm (devvm rm) or start
	// (a start whose VM doesn't answer ssh, degraded).
	op string
	// broken: the VM is broken, so the stop is forced at once; hangs:
	// Lima's forced stop holds until it's stopped (a FIFO), else it fails
	// (a backing file naming itself); stays: the hostagent's and the
	// driver's pids that run on after it, none when zero.
	broken, hangs bool
	stays         [2]int
	want          []string
}

// On macOS, a header a slim VM wrote into its copies that fails Lima's
// forced stop (a backing file naming itself) or holds it (a FIFO) fails
// none of devvm stop, devvm rm and a degraded start's stop: once the
// forced stop, at most ForceWait, leaves neither the hostagent nor the
// driver, the copies' first bytes are zeroed and it's forced once more.
// While either runs, nothing is zeroed and the stop fails.
func TestSlimStopWedged(t *testing.T) {
	for _, c := range []wedgeCase{
		{name: "a backing file naming itself", op: "stop", broken: true, want: []string{"stop --force", "stop --force"}},
		{name: "a FIFO", op: "stop", hangs: true, want: []string{"stop", "stop --force", "stop --force"}},
		{name: "its hostagent runs on", op: "stop", broken: true, stays: [2]int{4242, 0}, want: []string{"stop --force"}},
		{name: "its driver runs on", op: "stop", broken: true, stays: [2]int{0, 4242}, want: []string{"stop --force"}},
		{name: "rm, a FIFO", op: "rm", hangs: true, want: []string{"stop", "stop --force", "stop --force", "delete -f", "disk delete"}},
		{name: "rm, its driver runs on", op: "rm", broken: true, stays: [2]int{0, 4242}, want: []string{"stop --force"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { wedged(t, c) })
		})
	}
	// A start's own forced stop, of a VM that doesn't answer ssh, on the
	// real clock: its ssh is a process that hangs.
	wedged(t, wedgeCase{name: "a start", op: "start", want: []string{"disk delete", "stop --force", "stop --force"}})
}

// wedged runs one of TestSlimStopWedged's cases.
func wedged(t *testing.T, c wedgeCase) {
	t.Helper()
	l, stubs := slimStub(t, "darwin")
	l.DriverWait = 0
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	files := []string{slimDisks{l}.file(names[0]), slimDisks{l}.file(names[1])}
	vm := slimVMName.String()
	r := wedgedStop{ExecRunner: stubtest.ExecRunner{}, t: t, stubs: stubs, files: files, hangs: c.hangs, stays: c.stays}
	if c.op == "start" {
		// The VM writes the header once it runs, and never answers ssh.
		r.plant = true
		stubs.Touch(t, "start-fails")
		stubs.Touch(t, "shell-hangs")
		l.SSHTimeout = 200 * time.Millisecond
	} else {
		if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
			t.Fatal(err)
		}
		r.plantHeads()
	}
	if c.broken {
		stubs.VM(t, vm, "Broken")
		stubs.PIDs(t, vm, 4242, 4242)
	} else if !r.plant {
		stubs.Touch(t, "stop-fails")
	}
	l.Runner = r
	stubs.Reset(t)
	var err error
	switch c.op {
	case "stop":
		err = l.Stop(ctx, slimVMName)
	case "rm":
		err = l.Delete(ctx, slimVMName)
	case "start":
		err = l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{})
		// Stopped once it didn't answer: a move can fall back.
		if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.ID() != "start_no_ssh" || !errors.Is(err, backend.ErrNoBoot) {
			t.Errorf("start: %v", err)
		}
	}
	stays := c.stays != [2]int{}
	if c.op != "start" && (err == nil) == stays {
		t.Errorf("%s: %v", c.op, err)
	}
	var got []string
	for _, s := range stubCalls(t, stubs) {
		s = strings.TrimSuffix(strings.TrimPrefix(s, "limactl "), " "+vm)
		switch {
		case strings.HasPrefix(s, "disk delete"):
			got = append(got, "disk delete")
		case strings.HasPrefix(s, "stop"), strings.HasPrefix(s, "delete"):
			got = append(got, s)
		}
	}
	if !slices.Equal(got, c.want) {
		t.Errorf("calls %q, want %q", got, c.want)
	}
	for _, n := range names {
		b, _ := os.ReadFile(slimDisks{l}.file(n))
		if b == nil && c.op == "rm" && !stays {
			continue // deleted
		}
		if zeroed := bytes.Equal(b, make([]byte, len(qcow2Head()))); zeroed == stays {
			t.Errorf("%s zeroed: %v", n, zeroed)
		}
	}
}

// wedgedStop is the stub's runner, with Lima's forced stop of a VM whose
// copies, files, start with a header: the stub never runs it, and it
// ends the VM's processes, but for the pids that stay, then fails, or
// holds until it's stopped when hangs. With plant, the VM writes the
// header into its copies once it starts.
type wedgedStop struct {
	stubtest.ExecRunner
	t            *testing.T
	stubs        *stubtest.Stubs
	files        []string
	hangs, plant bool
	stays        [2]int
}

// plantHeads writes the header into the VM's copies, as root in it can.
func (r wedgedStop) plantHeads() {
	for _, f := range r.files {
		if err := os.WriteFile(f, qcow2Head(), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r wedgedStop) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if r.plant && slices.Contains(cmd.Args, "start") {
		err := r.ExecRunner.Run(ctx, step, cmd)
		r.plantHeads()
		return err
	}
	b, _ := os.ReadFile(r.files[0])
	if !slices.Contains(cmd.Args, "stop") || !slices.Contains(cmd.Args, "--force") || len(b) == 0 || b[0] == 0 {
		return r.ExecRunner.Run(ctx, step, cmd)
	}
	vm := cmd.Args[len(cmd.Args)-1]
	// Logged as the stub logs its calls.
	f, err := os.OpenFile(r.stubs.Log(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	_, err = f.WriteString("limactl stop --force " + vm + "\n")
	if cerr := f.Close(); err != nil || cerr != nil {
		r.t.Fatal(err, cerr)
	}
	if r.stays == [2]int{} {
		r.stubs.VM(r.t, vm, "Stopped")
	}
	r.stubs.PIDs(r.t, vm, r.stays[0], r.stays[1])
	if r.hangs {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("too many open files")
}

// Each start of a stopped slim VM deletes its root and modules disks in
// one call and imports each again from its file, before Lima starts it,
// its copies the user's alone; a legacy VM's start runs none of that. A
// VM's writes to its copies are gone at its next start, and so are the
// disks once it's deleted.
func TestSlimStartRemakesDisks(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	for range 2 {
		stubs.Reset(t)
		if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"limactl disk delete --tty=false --force " + names[0] + " " + names[1],
			"limactl disk import --tty=false " + names[0] + " " + l.Dirs.SlimRoot(slimKey),
			"limactl disk import --tty=false " + names[1] + " " + l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile),
		}
		got := stubCalls(t, stubs)
		if len(got) < 4 || !slices.Equal(got[:3], want) || !slices.Contains(got[3:], "limactl start --tty=false "+slimVMName.String()) {
			t.Fatalf("calls %q, want %q, then the start", got, want)
		}
		for _, n := range names {
			fi, err := os.Stat(slimDisks{l}.file(n))
			b, _ := os.ReadFile(slimDisks{l}.file(n))
			if err != nil || fi.Mode().Perm() != 0o600 || bytes.Contains(b, qcow2Head()) {
				t.Errorf("%s: %v, %v, its header %v", n, fi.Mode(), err, bytes.Contains(b, qcow2Head()))
			}
		}
		// Root in the VM writes a header into both copies.
		for _, n := range names {
			if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := l.Stop(ctx, slimVMName); err != nil {
			t.Fatal(err)
		}
	}
	stubs.Reset(t)
	if err := l.Delete(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	if got, want := stubCalls(t, stubs), []string{
		"limactl delete -f " + slimVMName.String(), "limactl disk delete --tty=false --force " + names[0] + " " + names[1],
	}; !slices.Equal(got, want) {
		t.Errorf("Delete: %q, want %q", got, want)
	}
	for _, n := range names {
		if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
			t.Errorf("%s is still there", n)
		}
	}
	// A legacy VM: no disk at all.
	stubs.VM(t, "devvm-q-0123456789abce", "Stopped")
	stubs.Reset(t)
	if err := l.Start(ctx, "devvm-q-0123456789abce", backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Delete(ctx, "devvm-q-0123456789abce"); err != nil {
		t.Fatal(err)
	}
	if got := stubCalls(t, stubs); slices.ContainsFunc(got, func(c string) bool { return strings.Contains(c, "limactl disk") }) {
		t.Errorf("a legacy VM's disks: %q", got)
	}
}

// A start boots the kernel its Want names: the bundle's kernel and initrd
// go in the VM's Lima folder before Lima reads them, and its modules disk
// is made from that bundle's subset, or its full set, with no edit for
// the move. A start that names none boots the one its config came with,
// and back again is a move too.
func TestSlimStartMovesKernel(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		l, stubs := slimStub(t, goos)
		ctx := t.Context()
		if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
			t.Fatal(err)
		}
		const moved = "cccccccccccc"
		slimBundle(t, l, moved)
		dir := l.Dirs.LimaVM(slimVMName)
		steps := &stepsOf{ExecRunner: stubtest.ExecRunner{}}
		l.Runner = steps
		// A clone that a start killed before its rename left.
		if err := os.WriteFile(filepath.Join(dir, "."+paths.KernelImageFile+".devvm-killed"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for i, c := range []struct {
			k            backend.Kernel
			bundle, mods string
		}{
			{backend.Kernel{}, bundleKey, paths.KernelModulesFile},
			{backend.Kernel{Bundle: moved}, moved, paths.KernelModulesFile},
			{backend.Kernel{Bundle: moved, Full: true, Rebuild: true}, moved, paths.KernelFullFile},
			{backend.Kernel{Bundle: bundleKey}, bundleKey, paths.KernelModulesFile},
		} {
			stubs.Reset(t)
			steps.started = msg.M{}
			if err := l.Start(ctx, slimVMName, backend.Want{Kernel: c.k}, backend.Confinement{}); err != nil {
				t.Fatal(err)
			}
			// Its start's status line says why it takes long when it builds
			// its DKMS modules.
			if want := map[bool]string{false: "starting", true: "starting_dkms"}[c.k.Rebuild]; steps.started.ID() != want {
				t.Errorf("%s, start %d: its step %s, want %s", goos, i, steps.started.Names(), want)
			}
			for name, want := range map[string][]byte{paths.KernelImageFile: testKernel(l.Arch, c.bundle), paths.KernelInitrdFile: testInitrd(t, c.bundle)} {
				got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the test's own Lima home
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s, start %d: its %s isn't %s's: %v", goos, i, name, c.bundle, err)
				}
			}
			calls := stubCalls(t, stubs)
			mods := l.Dirs.KernelFile(c.bundle, c.mods)
			if !slices.ContainsFunc(calls, func(s string) bool { return strings.Contains(s, " -b "+mods+" ") || strings.HasSuffix(s, " "+mods) }) {
				t.Errorf("%s, start %d: no modules disk of %s: %q", goos, i, mods, calls)
			}
			if slices.ContainsFunc(calls, func(s string) bool { return strings.HasPrefix(s, "limactl edit") }) {
				t.Errorf("%s, start %d: an edit: %q", goos, i, calls)
			}
			if err := l.Stop(ctx, slimVMName); err != nil {
				t.Fatal(err)
			}
		}
		// Nothing left over of the copies, a killed start's included.
		if left, _ := filepath.Glob(filepath.Join(dir, ".*.devvm-*")); len(left) > 0 {
			t.Errorf("%s: left %q", goos, left)
		}
	}
}

// placeKernel finds a killed start's clones by their names in the VM's
// folder, whatever its path holds: a data folder whose path has a glob's
// characters still has them deleted.
func TestPlaceKernelGlobPath(t *testing.T) {
	l, _ := slimStub(t, "darwin")
	l.Dirs.Lima = filepath.Join(t.TempDir(), "li[m]a*")
	dir := l.Dirs.LimaVM(slimVMName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	killed := filepath.Join(dir, "."+paths.KernelInitrdFile+".devvm-killed")
	if err := os.WriteFile(killed, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := slimVM{kernel: l.Dirs.KernelFile(bundleKey, paths.KernelImageFile), initrd: l.Dirs.KernelFile(bundleKey, paths.KernelInitrdFile)}
	if err := (slimDisks{l}).placeKernel(slimVMName, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(killed); err == nil {
		t.Errorf("left %s", killed)
	}
	if got, err := os.ReadFile(filepath.Join(dir, paths.KernelInitrdFile)); err != nil || !bytes.Equal(got, testInitrd(t, bundleKey)) { //nolint:gosec // the test's own Lima home
		t.Errorf("its initrd: %v", err)
	}
}

// stepsOf is the stub's runner, keeping the step limactl start ran as.
type stepsOf struct {
	stubtest.ExecRunner
	started msg.M
}

func (r *stepsOf) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if len(cmd.Args) > 1 && cmd.Args[1] == "start" {
		r.started = step
	}
	return r.ExecRunner.Run(ctx, step, cmd)
}

// A bundle whose kernel or initrd isn't what Lima boots, or isn't there,
// is refused before anything changes: not the VM's own, nor its disks.
func TestSlimKernelRefused(t *testing.T) {
	for name, c := range map[string]struct {
		file string
		data []byte // nil: deleted
	}{
		"a compressed kernel": {paths.KernelImageFile, append([]byte{0x1f, 0x8b}, testKernel("arm64", "x")...)},
		"no kernel's header":  {paths.KernelImageFile, make([]byte, 0x240)},
		"no kernel":           {paths.KernelImageFile, nil},
		"an initrd not gzip":  {paths.KernelInitrdFile, []byte("070701")},
		"no initrd":           {paths.KernelInitrdFile, nil},
	} {
		t.Run(name, func(t *testing.T) {
			l, stubs := slimStub(t, "darwin")
			ctx := t.Context()
			if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
				t.Fatal(err)
			}
			const moved = "cccccccccccc"
			slimBundle(t, l, moved)
			src := l.Dirs.KernelFile(moved, c.file)
			if err := os.Remove(src); err != nil {
				t.Fatal(err)
			}
			if c.data != nil {
				writeTestFile(t, src, string(c.data))
			}
			before, _ := os.ReadFile(filepath.Join(l.Dirs.LimaVM(slimVMName), c.file))
			stubs.Reset(t)
			err := l.Start(ctx, slimVMName, backend.Want{Kernel: backend.Kernel{Bundle: moved}}, backend.Confinement{})
			// The bundle is damaged: its folder named, for devvm update to
			// build it again.
			if m, ok := errors.AsType[msg.M](err); !ok || m.ID() != "slim_bundle_damaged" || !strings.Contains(m.Names(), "file="+src+" folder="+l.Dirs.Kernel(moved)+" ") {
				t.Errorf("got %v", err)
			}
			if got := stubCalls(t, stubs); len(got) != 0 {
				t.Errorf("ran %q", got)
			}
			if after, _ := os.ReadFile(filepath.Join(l.Dirs.LimaVM(slimVMName), c.file)); !bytes.Equal(after, before) {
				t.Error("the VM's own changed")
			}
		})
	}
}

// On macOS, the copies a VM wrote have their first bytes zeroed before
// Lima's disk delete parses them.
func TestSlimZeroesCopiesFirst(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	names := []string{"devvm-0123456789abcd-01234567-root", "devvm-0123456789abcd-01234567-mods"}
	for _, n := range names {
		writeTestFile(t, slimDisks{l}.file(n), string(qcow2Head())+"rest")
	}
	var heads []bool
	f.do = func(c call) {
		if strings.HasPrefix(c.line(), "limactl disk delete") {
			for _, n := range names {
				b, _ := os.ReadFile(slimDisks{l}.file(n))
				heads = append(heads, bytes.Equal(b, make([]byte, len(qcow2Head())+4)))
			}
		}
	}
	if err := (slimDisks{l}).dropOf(t.Context(), slimVMName, names); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(heads, []bool{true, true}) {
		t.Errorf("zeroed before the delete: %v", heads)
	}
	// Its status line says it deletes them.
	if got := f.steps["limactl disk delete --tty=false --force "+strings.Join(names, " ")]; got != "slim_disks_deleting vm="+slimVMName.String() {
		t.Errorf("the delete's status line: %q, of %v", got, f.steps)
	}
	// Linux's copies are overlays whose headers devvm wrote: left.
	l, f, _ = testLima(t, "linux")
	for _, n := range names {
		writeTestFile(t, slimDisks{l}.file(n), string(qcow2Head()))
	}
	if err := (slimDisks{l}).dropOf(t.Context(), slimVMName, names); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(slimDisks{l}.file(names[0])); !bytes.Equal(b, qcow2Head()) || len(f.lines()) != 1 {
		t.Errorf("Linux: %q, %q", b, f.lines())
	}
}

// A copy whose import's chmod was cut short, still 0444, is made the
// user's and zeroed, so the VM still starts and goes.
func TestSlimReadOnlyCopy(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	readOnly := func() {
		t.Helper()
		for _, n := range names {
			writeTestFile(t, slimDisks{l}.file(n), string(qcow2Head()))
			if err := os.Chmod(slimDisks{l}.file(n), 0o444); err != nil { //nolint:gosec // a copy as Lima's clone leaves it
				t.Fatal(err)
			}
		}
	}
	readOnly()
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	readOnly()
	if err := l.Delete(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
}

// A start cut short between the delete and the imports leaves the disks
// gone; the next start makes both again.
func TestSlimStartInterrupted(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	stubs.Touch(t, "disk-import-fails")
	err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{})
	if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.Names() != "slim_disks_failed vm="+slimVMName.String() {
		t.Fatalf("a failed import: %v", err)
	}
	if err := os.Remove(stubs.Path("disk-import-fails")); err != nil {
		t.Fatal(err)
	}
	stubs.Reset(t)
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	got := stubCalls(t, stubs)
	for _, n := range names {
		if !slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "limactl disk import --tty=false "+n+" ") }) {
			t.Errorf("%s isn't imported: %q", n, got)
		}
		if _, err := os.Stat(slimDisks{l}.file(n)); err != nil {
			t.Error(err)
		}
	}
}

// On macOS a slim VM whose main disk's first bytes aren't zero doesn't
// start, and nothing of Lima's runs, until devvm zeroes them, which only
// a terminal answers; on Linux its disk is an overlay devvm wrote, and
// nothing is asked.
func TestSlimMainDiskHead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		goos     string
		terminal bool
		yes      bool
		want     string // the error's names; "" for a start
		zeroed   bool
	}{
		{"no terminal", "darwin", false, false, "slim_disk_head_refused vm=" + slimVMName.String(), false},
		{"no", "darwin", true, false, "slim_disk_head_kept vm=" + slimVMName.String(), false},
		{"yes", "darwin", true, true, "", true},
		{"Linux", "linux", false, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, stubs := slimStub(t, tc.goos)
			if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(slimVMName)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(l.disk(slimVMName), slices.Concat(qcow2Head(), make([]byte, 2048)), 0o600); err != nil {
				t.Fatal(err)
			}
			var asked []string
			l.Reporter = &msg.Fake{Terminal: tc.terminal, OnAsk: func(m msg.M) bool { asked = append(asked, m.Names()); return tc.yes }}
			stubs.Reset(t)
			err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
			if got := msg.NamesOf(err); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if tc.want != "" && len(stubCalls(t, stubs)) != 0 {
				t.Errorf("ran %q", stubCalls(t, stubs))
			}
			b, _ := os.ReadFile(l.disk(slimVMName))
			if zeroed := bytes.Equal(b[:backend.DiskHeadLen], make([]byte, backend.DiskHeadLen)); zeroed != tc.zeroed || len(b) != len(qcow2Head())+2048 {
				t.Errorf("zeroed %v, %d bytes", zeroed, len(b))
			}
			if tc.terminal && !slices.Equal(asked, []string{"slim_disk_head vm=" + slimVMName.String()}) {
				t.Errorf("asked %q", asked)
			}
		})
	}
}

// A file a slim VM's disk is made from that isn't a regular file with a
// zero head is refused, naming it, before any disk changes: base's root,
// which a new base replaces, or the kernel bundle's modules, which devvm
// update builds again once its folder is gone.
func TestSlimSourceRefused(t *testing.T) {
	for name, c := range map[string]struct {
		spoil func(path string) error
		// cause is the error the refusal wraps, or nil for none.
		cause error
	}{
		"a header": {spoil: func(p string) error { return os.WriteFile(p, qcow2Head(), 0o600) }},
		"short":    {spoil: func(p string) error { return os.WriteFile(p, []byte{0}, 0o600) }},
		"missing":  {spoil: os.Remove, cause: fs.ErrNotExist},
		"a link": {spoil: func(p string) error {
			if err := os.Remove(p); err != nil {
				return err
			}
			return os.Symlink("/etc/hosts", p)
		}, cause: safefile.ErrNotRegular},
	} {
		for _, file := range []string{"root", "modules"} {
			t.Run(name+", "+file, func(t *testing.T) {
				sourceRefused(t, file, c.spoil, c.cause)
			})
		}
	}
}

// sourceRefused is one of TestSlimSourceRefused's cases: file, root or
// modules, spoiled by spoil, refused because of cause, or nil for none.
func sourceRefused(t *testing.T, file string, spoil func(string) error, cause error) {
	t.Helper()
	l, stubs := slimStub(t, "darwin")
	if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	src, id := l.Dirs.SlimRoot(slimKey), "slim_disk_source_refused"
	if file == "modules" {
		src, id = l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile), "slim_bundle_damaged"
	}
	if err := os.Chmod(src, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := spoil(src); err != nil {
		t.Fatal(err)
	}
	stubs.Reset(t)
	err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
	if m, ok := errors.AsType[msg.M](err); !ok || m.ID() != id || !strings.Contains(m.Names(), "file="+src) {
		t.Errorf("got %v", err)
	}
	if cause != nil && !errors.Is(err, cause) {
		t.Errorf("got %v, not because of %v", err, cause)
	}
	if got := stubCalls(t, stubs); len(got) != 0 {
		t.Errorf("ran %q", got)
	}
}

// A slim VM's config is devvm's or refused: its own two disks in order,
// neither formatted nor mounted, booting a base whose kernel is a
// bundle's in devvm's folder. A VM naming no disk of devvm's is legacy.
func TestSlimOf(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	kernel := filepath.Join(l.Dirs.Kernel(bundleKey), "kernel")
	disk := func(name string) limaDisk { return limaDisk{Name: name, Format: ptr(false), Mount: ptr(false)} }
	root, mods := disk("devvm-0123456789abcd-01234567-root"), disk("devvm-0123456789abcd-01234567-mods")
	in := func(k string, ds ...limaDisk) instance {
		return instance{Name: slimVMName, Config: &config{
			AdditionalDisks: ds,
			Images:          []limaImage{{Location: "/t", Kernel: &limaKernel{Location: k, Cmdline: "quiet devvm.base=fedcba987654 devvm.image=" + slimKey}}},
		}}
	}
	s, ok, err := slimDisks{l}.of(in(kernel, root, mods), backend.Kernel{})
	if err != nil || !ok || !slices.Equal(s.names, []string{root.Name, mods.Name}) ||
		!slices.Equal(s.sources, []string{l.Dirs.SlimRoot(slimKey), l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile)}) ||
		s.kernel != kernel || s.initrd != l.Dirs.KernelFile(bundleKey, paths.KernelInitrdFile) {
		t.Errorf("slimOf = %+v, %v, %v", s, ok, err)
	}
	// The kernel its state names, the full set of its modules or not.
	moved := "cccccccccccc"
	for full, file := range map[bool]string{false: paths.KernelModulesFile, true: paths.KernelFullFile} {
		s, ok, err = slimDisks{l}.of(in(kernel, root, mods), backend.Kernel{Bundle: moved, Full: full})
		if err != nil || !ok || s.sources[1] != l.Dirs.KernelFile(moved, file) ||
			s.kernel != l.Dirs.KernelFile(moved, paths.KernelImageFile) || s.initrd != l.Dirs.KernelFile(moved, paths.KernelInitrdFile) {
			t.Errorf("slimOf with %s, full %v = %+v, %v, %v", moved, full, s, ok, err)
		}
	}
	if _, _, err := (slimDisks{l}).of(in(kernel, root, mods), backend.Kernel{Bundle: "../x"}); err == nil {
		t.Error("took a bundle that isn't a key")
	}
	if _, ok, err := (slimDisks{l}).of(in(kernel), backend.Kernel{}); ok || err != nil {
		t.Errorf("no disks: %v, %v", ok, err)
	}
	other := mods
	other.Name = "devvm-0123456789abce-01234567-mods"
	formatted := mods
	formatted.Format = ptr(true)
	for name, c := range map[string]instance{
		"in the other order":   in(kernel, mods, root),
		"another VM's":         in(kernel, root, other),
		"one more":             in(kernel, root, mods, disk("data")),
		"formatted":            in(kernel, root, formatted),
		"a kernel elsewhere":   in("/tmp/kernel", root, mods),
		"a bundle that isn't":  in(filepath.Join(l.Dirs.Kernels(), "x", "kernel"), root, mods),
		"no base on its line":  {Name: slimVMName, Config: &config{AdditionalDisks: []limaDisk{root, mods}, Images: []limaImage{{Kernel: &limaKernel{Location: kernel}}}}},
		"two images":           {Name: slimVMName, Config: &config{AdditionalDisks: []limaDisk{root, mods}, Images: []limaImage{{}, {}}}},
		"only its root of two": in(kernel, root),
	} {
		if _, ok, err := (slimDisks{l}).of(c, backend.Kernel{}); !ok || msg.IDOf(err) != "slim_vm_config_refused" {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
	}
}

// A slim VM that didn't start because it powered itself off fails
// naming its console log: vz's virtio console on macOS, QEMU's serial
// port on Linux. A legacy VM's is start_failed.
func TestSlimBootFailed(t *testing.T) {
	for goos, console := range map[string]string{"darwin": serialvLog, "linux": serialLog} {
		// The stub's VMs are QEMU's on a Linux machine, whatever l.OS.
		if runtime.GOOS == "linux" {
			console = serialLog
		}
		l, stubs := slimStub(t, goos)
		if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(slimVMName)); err != nil {
			t.Fatal(err)
		}
		// The stub leaves a failed start running; this VM powered off,
		// and its boot wrote its console's log.
		path := filepath.Join(l.Dirs.LimaVM(slimVMName), console)
		stubs.Touch(t, "start-fails")
		l.Runner = stopAfterStart{stubtest.ExecRunner{}, stubs, t, path, "devvm: no devvm-disk\n"}
		err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
		want := "slim_boot_failed console=" + path + " vm=" + slimVMName.String()
		if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.Names() != want {
			t.Errorf("%s: %v, want %s", goos, err, want)
		}
		// It didn't boot, and it's stopped: a move can fall back.
		if !errors.Is(err, backend.ErrNoBoot) {
			t.Errorf("%s: not ErrNoBoot: %v", goos, err)
		}
		// A start that left this boot's log empty has nothing in it to
		// read: start_failed.
		l.Runner = stopAfterStart{stubtest.ExecRunner{}, stubs, t, path, ""}
		err = l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
		// Nor is it the kernel's to blame: no fallback.
		if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.Names() != "start_failed vm="+slimVMName.String() || errors.Is(err, backend.ErrNoBoot) {
			t.Errorf("%s, an empty log: %v", goos, err)
		}
		// A start that failed before the guest booted left the last
		// boot's log: start_failed.
		then := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatal(err)
		}
		l.Runner = stopAfterStart{stubtest.ExecRunner{}, stubs, t, "", ""}
		err = l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
		if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.Names() != "start_failed vm="+slimVMName.String() {
			t.Errorf("%s, an old log: %v", goos, err)
		}
	}
}

// stopAfterStart is the stub's runner, with each VM it starts stopped
// again once its start returns, as a VM that powers itself off is.
type stopAfterStart struct {
	stubtest.ExecRunner
	stubs *stubtest.Stubs
	t     *testing.T
	// console is the console log the boot writes, "" for none, and text
	// what it writes there, which may be nothing.
	console, text string
}

func (r stopAfterStart) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	err := r.ExecRunner.Run(ctx, step, cmd)
	if len(cmd.Args) > 2 && cmd.Args[1] == "start" {
		r.stubs.VM(r.t, cmd.Args[len(cmd.Args)-1], "Stopped")
		if r.console != "" {
			writeTestFile(r.t, r.console, r.text)
		}
	}
	return err
}

// gc --orphans (Forget) deletes the disks of a VM Lima no longer has that
// no instance names, its old machine's aside kept, and runs nothing for a
// VM with none; a VM Lima has is refused.
func TestSlimForget(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	aside, _ := slimVMName.Aside()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	kept := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	if err := l.Forget(ctx, slimVMName); err == nil {
		t.Error("forgot a VM Lima has")
	}
	if err := l.Rename(ctx, slimVMName, aside); err != nil {
		t.Fatal(err)
	}
	orphan := []string{"devvm-0123456789abcd-89abcdef-root", "devvm-0123456789abcd-89abcdef-mods"}
	other := "devvm-0123456789abce-89abcdef-root"
	for _, n := range append(slices.Clone(orphan), other) {
		writeTestFile(t, slimDisks{l}.file(n), string(qcow2Head()))
	}
	stubs.Reset(t)
	if err := l.Forget(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	if got, want := stubCalls(t, stubs), []string{"limactl disk delete --tty=false --force " + orphan[1] + " " + orphan[0]}; !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	for _, n := range append(slices.Clone(kept), other) {
		if _, err := os.Stat(slimDisks{l}.file(n)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	// A VM with no disks runs nothing.
	stubs.Reset(t)
	if err := l.Forget(ctx, "devvm-q-0123456789abcf"); err != nil || len(stubs.Calls(t)) != 0 {
		t.Errorf("no disks: %v, %q", err, stubs.Calls(t))
	}
}

// On Linux a slim VM's disk is an overlay of its image's raw disk, named
// raw, and each of its root and modules disks an overlay of its file,
// imported; a disk that isn't the image's raw one is refused.
func TestSlimOverlays(t *testing.T) {
	l, stubs := slimStub(t, "linux")
	ctx := t.Context()
	img := vmname.VM(vmname.ImagePrefix + slimKey)
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	if got := stubCalls(t, stubs); !slices.Contains(got, "qemu-img create -q -f qcow2 -b "+l.disk(img)+" -F raw "+l.disk(slimVMName)) {
		t.Errorf("no raw overlay: %q", got)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	stubs.Reset(t)
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	got := stubCalls(t, stubs)
	for i, src := range []string{l.Dirs.SlimRoot(slimKey), l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile)} {
		over := regexp.MustCompile(`^qemu-img create -q -f qcow2 -b ` + regexp.QuoteMeta(src) + ` -F raw (\S+/disk\.qcow2)$`)
		j := slices.IndexFunc(got, over.MatchString)
		if j < 0 || j+1 >= len(got) || got[j+1] != "limactl disk import --tty=false "+names[i]+" "+over.FindStringSubmatch(got[j])[1] {
			t.Errorf("%s: %q", names[i], got)
		}
	}
	// A clone whose disk is qcow2 isn't a slim base's.
	if err := os.WriteFile(l.disk(img), []byte("QFI\xfb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.CreateVM(ctx, slimKey, slimVMSpec("devvm-q-0123456789abce")); err == nil || !strings.Contains(err.Error(), "not a slim base's raw disk") {
		t.Errorf("an overlay of a qcow2 image's disk: %v", err)
	}
	// Nor is one whose image has no disk.
	if err := os.Remove(l.disk(img)); err != nil {
		t.Fatal(err)
	}
	if err := l.CreateVM(ctx, slimKey, slimVMSpec("devvm-r-0123456789abcf")); err == nil || !strings.Contains(err.Error(), "has no disk to share") {
		t.Errorf("an image without its disk: %v", err)
	}
}

// A slim base's origin ends with slim.yaml, which its image's instance
// gets; a legacy or --from base's has none, and a recipe of the other
// layout's is refused.
func TestOriginSlim(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	slim, err := l.Origin(nil, state.SlimLayout)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := l.Origin(nil, state.LegacyLayout)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := fs.ReadFile(l.Assets, slimConfig)
	if last := slim[len(slim)-1]; last.Name != slimConfig || !bytes.Equal(last.Data, want) || !slices.Equal(stepNames(slim[:len(slim)-1]), stepNames(legacy)) {
		t.Errorf("slim: %q", stepNames(slim))
	}
	if slices.Contains(stepNames(legacy), slimConfig) {
		t.Errorf("legacy: %q", stepNames(legacy))
	}
	if o, err := l.originOf(slim, nil, true); err != nil || !bytes.Equal(o.slimYAML, want) {
		t.Errorf("originOf(slim) = %v", err)
	}
	if _, err := l.originOf(slim, nil, false); err == nil {
		t.Error("a legacy base with slim.yaml")
	}
	if _, err := l.originOf(legacy, nil, true); err == nil {
		t.Error("a slim base without slim.yaml")
	}
}

// A slim base's origin marks the steps only its build VM uses, the cloud
// image's pin and base.yaml, which its image key leaves out, so a slim
// base's key doesn't move with the cloud image pinned and equals a
// downloaded one's; base's disk and slim.yaml make its image's instance
// and aren't marked. Nothing of a legacy or --from base's is marked, as
// its key hashes every step.
func TestOriginSlimBuildVM(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	l.User = func() (*user.User, error) { return &user.User{Username: "me", Uid: "501"}, nil }
	marked := func(steps []image.Step) []string {
		var names []string
		for _, s := range steps {
			if s.BuildVM {
				names = append(names, s.Name)
			}
		}
		return names
	}
	slim, err := l.Origin(nil, state.SlimLayout)
	if err != nil {
		t.Fatal(err)
	}
	if got := marked(slim); !slices.Equal(got, []string{originUbuntu, originConfig}) {
		t.Errorf("slim: marked %q", got)
	}
	for name, f := range map[string]*backend.From{"legacy": nil, "--from": {Ref: "debian:12", Digest: "debian@sha256:aaaa"}} {
		steps, err := l.Origin(f, state.LegacyLayout)
		if err != nil {
			t.Fatal(err)
		}
		if got := marked(steps); len(got) > 0 {
			t.Errorf("%s: marked %q", name, got)
		}
	}
	// Its key at two cloud images pinned, each in its step.
	l.Arch = "arm64"
	key := func(sum string) string {
		pinUbuntu(t, l, testUbuntuURL, sum)
		steps, err := l.Origin(nil, state.SlimLayout)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(steps[0].Args[0], "sha256:"+sum) {
			t.Fatalf("the cloud image's step: %q", steps[0].Args)
		}
		in := image.Input{Backend: Name, Image: image.Base, Root: "0123456789ab", Layout: string(state.SlimLayout), Recipe: image.Recipe{Origin: steps}}
		return in.Key()
	}
	if before, after := key(testUbuntuSum), key(strings.Repeat("2", 64)); after != before {
		t.Errorf("a slim base's key moved with the cloud image: %s, then %s", before, after)
	}
}
