package lima

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// stubRecorder runs commands on the stubs, as stubtest.ExecRunner does,
// counting those given a step and keeping each one's standard input.
type stubRecorder struct {
	stubtest.ExecRunner
	labelled int
	inputs   []string
	fail     string              // a limactl command that fails, run or not: edit
	before   func(args []string) // called with each command's arguments before it runs
}

func (r *stubRecorder) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if r.before != nil {
		r.before(cmd.Args)
	}
	if r.fail != "" && len(cmd.Args) > 1 && filepath.Base(cmd.Args[0]) == "limactl" && cmd.Args[1] == r.fail {
		return errors.New("limactl " + r.fail + " failed")
	}
	if step.ID() != "" {
		r.labelled++
	}
	if cmd.Stdin != nil {
		b, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			return err
		}
		r.inputs = append(r.inputs, string(b))
		cmd.Stdin = bytes.NewReader(b)
	}
	return r.ExecRunner.Run(ctx, step, cmd)
}

// sandboxed skips a build's test as macOS (goos) runs it, confined in
// sandbox-exec, on a host that has none.
func sandboxed(t *testing.T, goos string) {
	t.Helper()
	if goos == "darwin" && runtime.GOOS != "darwin" {
		t.Skip("a build confined as on macOS needs macOS's sandbox-exec")
	}
}

// Output runs cmd as Run's fail allows.
func (r *stubRecorder) Output(cmd *exec.Cmd) ([]byte, error) {
	if r.fail != "" && len(cmd.Args) > 1 && filepath.Base(cmd.Args[0]) == "limactl" && cmd.Args[1] == r.fail {
		return nil, errors.New("limactl " + r.fail + " failed")
	}
	return r.ExecRunner.Output(cmd)
}

// buildDiskSetRE is a clone's --set of a build VM's slim disks, with
// their names.
var buildDiskSetRE = regexp.MustCompile(`--set \.additionalDisks = \[\{"name":"(devvm-build-[0-9a-f]{8}-root)","format":false,"mount":false\},\{"name":"(devvm-build-[0-9a-f]{8}-mods)","format":false,"mount":false\}\]`)

// slimLayerSpec is the build of a slim layer, foo, on the stubs' slim
// base, booting its bundle: its script, then its seal.
func slimLayerSpec() backend.ImageSpec {
	return backend.ImageSpec{
		Image: "foo", Key: layerKey, Parent: slimKey, Layout: state.SlimLayout, Net: backend.NetInternet,
		Kernel: backend.Kernel{Bundle: bundleKey},
		Recipe: image.Recipe{Steps: []image.Step{
			{Name: "foo.sh", Data: []byte("echo foo\n")},
			backend.LayerSealStep([]byte("seal\n")),
		}},
		Trust: backend.Trust{
			Add: backend.Script{Name: "ca.sh", Data: []byte("add\n")}, Remove: backend.Script{Name: "ca.sh", Data: []byte("rm\n")},
			Env: []byte("export CA=1; "),
		},
	}
}

// A slim layer builds in a clone of its parent's image made a slim VM of
// its own: an ID and root and modules disks named for it, its disk grown
// to base's, on Linux an overlay of its parent's raw disk; its disks made
// again from the base's root and the bundle its spec names before it
// starts. Its seal runs last, once the build's CAs are out, with none of
// the build's variables, and nothing runs in the VM after it. Once it's
// stopped, its disks go: its config names none, and Lima has none of
// them. Its steps are counted.
func TestBuildSlimLayer(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			sandboxed(t, goos)
			l, stubs := slimStub(t, goos)
			var totals []int
			l.Reporter = &msg.Fake{OnSteps: func(n int) { totals = append(totals, n) }}
			rec := &stubRecorder{}
			l.Runner = rec
			const inst = vmname.VM(vmname.ImagePrefix + layerKey)
			base := vmname.VM(vmname.ImagePrefix + slimKey)
			if _, err := l.BuildImage(t.Context(), slimLayerSpec()); err != nil {
				t.Fatal(err)
			}
			calls := stubCalls(t, stubs)
			clone := cloneOf(t, calls, inst)
			names := buildDiskSetRE.FindStringSubmatch(clone)
			if names == nil || !idSetRE.MatchString(clone) || !strings.Contains(clone, " --disk=100") {
				t.Fatalf("the clone: %s", clone)
			}
			want := []string{
				"limactl disk delete --tty=false --force " + names[1] + " " + names[2],
				"limactl disk import --tty=false " + names[1] + " " + l.Dirs.SlimRoot(slimKey),
				"limactl disk import --tty=false " + names[2] + " " + l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile),
			}
			if goos == "linux" {
				if !slices.Contains(calls, "qemu-img create -q -f qcow2 -b "+l.disk(base)+" -F raw "+l.disk(inst)) {
					t.Errorf("no overlay of its parent's disk: %q", calls)
				}
				want = []string{want[0], "qemu-img create", want[1][:strings.LastIndex(want[1], " ")], "qemu-img create", want[2][:strings.LastIndex(want[2], " ")]}
			}
			i := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "limactl disk delete") })
			if i < 0 || i+len(want) > len(calls) {
				t.Fatalf("no disks made before its start: %q", calls)
			}
			for j, w := range want {
				if !strings.HasPrefix(calls[i+j], w) {
					t.Errorf("call %d: %q, want %q", i+j, calls[i+j], w)
				}
			}
			if !strings.HasPrefix(calls[i+len(want)], "limactl edit --tty=false "+inst.String()) ||
				!slices.Contains(calls, "limactl start --tty=false "+inst.String()) {
				t.Errorf("not started after its disks: %q", calls[i:])
			}
			tail := calls[len(calls)-3:]
			if !strings.HasPrefix(tail[0], "limactl stop") || tail[1] != "limactl disk delete --tty=false --force "+names[1]+" "+names[2] ||
				tail[2] != "limactl edit --tty=false "+inst.String()+" --set .additionalDisks = []" {
				t.Errorf("after its build: %q", tail)
			}
			if slices.ContainsFunc(calls, func(c string) bool { return strings.HasSuffix(c, " sync") }) {
				t.Errorf("ran something after the seal: %q", calls)
			}
			for _, n := range names[1:] {
				if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
					t.Errorf("%s is still there", n)
				}
			}
			in, err := l.inspect(t.Context(), inst)
			if err != nil || len(slimNamed(in)) != 0 {
				t.Errorf("the image names disks: %+v, %v", in.Config, err)
			}
			// The seal's input is the script alone, after the CAs' removal.
			if want := []string{"add\n", "export CA=1; echo foo\n", "rm\n", "seal\n"}; !slices.Equal(rec.inputs, want) {
				t.Errorf("the scripts %q, want %q", rec.inputs, want)
			}
			if len(totals) != 1 || totals[0] != rec.labelled {
				t.Errorf("counted %v steps, ran %d", totals, rec.labelled)
			}
		})
	}
}

// slimLayerVM makes the stubs' slim layer's build VM as its build leaves
// it, cloned from the slim base and stopped, and returns its disks'
// names, which its start made.
func slimLayerVM(t *testing.T, l *Lima, stubs *stubtest.Stubs) (vmname.VM, []string) {
	t.Helper()
	const inst = vmname.VM(vmname.ImagePrefix + layerKey)
	base := vmname.VM(vmname.ImagePrefix + slimKey)
	in, err := l.inspect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	if err := cloneLayer(t.Context(), l, slimLayerSpec(), base, in, inst); err != nil {
		t.Fatal(err)
	}
	if err := boot(t.Context(), &l.machines, inst, nil, backend.Kernel{Bundle: bundleKey}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	names := buildDiskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), inst))
	if names == nil {
		t.Fatal("no disks")
	}
	for _, n := range names[1:] {
		if _, err := os.Stat(slimDisks{l}.file(n)); err != nil {
			t.Fatal(err)
		}
	}
	return inst, names[1:]
}

// On macOS a slim layer whose disk's first bytes aren't zero, as
// something in its build wrote past its file system, is refused, and its
// build VM kept with its disks for inspection; a deletion of that image,
// as the next build makes, deletes its disks too, their first bytes
// zeroed first. One whose first bytes are zero is the image, naming no
// disk.
func TestSlimLayerHead(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	inst, names := slimLayerVM(t, l, stubs)
	if err := os.WriteFile(l.disk(inst), qcow2Head(), 0o600); err != nil {
		t.Fatal(err)
	}
	err := slimBuilds{l}.sealed(t.Context(), inst, "base+foo")
	if got := msg.NamesOf(err); !strings.HasPrefix(got, "slim_layer_refused image=base+foo vm="+inst.String()+" why=") {
		t.Errorf("got %q", got)
	}
	in, _ := l.inspect(t.Context(), inst)
	if got := slimNamed(in); !slices.Equal(got, names) {
		t.Errorf("the refused image names %q, want %q", got, names)
	}
	// Root in the build VM wrote into its copies too.
	for _, n := range names {
		if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stubs.Reset(t)
	if err := l.DeleteImage(t.Context(), layerKey); err != nil {
		t.Fatal(err)
	}
	if got, want := stubCalls(t, stubs), []string{
		"limactl delete -f " + inst.String(), "limactl disk delete --tty=false --force " + names[0] + " " + names[1],
	}; !slices.Equal(got, want) {
		t.Errorf("DeleteImage: %q, want %q", got, want)
	}
	for _, n := range names {
		if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
			t.Errorf("%s is still there", n)
		}
	}
	// Zero: its disks go before its config forgets them, so a failure
	// there leaves no disk that no instance names, and a second try
	// empties its config.
	inst, names = slimLayerVM(t, l, stubs)
	// Lima pinned the build VM's host key, which its clones mustn't get.
	pin := filepath.Join(l.Dirs.LimaVM(inst), knownHosts)
	writeTestFile(t, pin, "[127.0.0.1]:60022 ssh-ed25519 AAAA\n")
	l.Runner = &stubRecorder{fail: "edit"}
	if err := (slimBuilds{l}).sealed(t.Context(), inst, "base+foo"); err == nil {
		t.Error("a failed edit passed")
	}
	for _, n := range names {
		if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
			t.Errorf("%s is still there after a failed edit", n)
		}
	}
	if _, err := os.Lstat(pin); err == nil {
		t.Error("the image keeps Lima's pin of its build VM's host key")
	}
	l.Runner = stubtest.ExecRunner{}
	if err := (slimBuilds{l}).sealed(t.Context(), inst, "base+foo"); err != nil {
		t.Fatal(err)
	}
	in, _ = l.inspect(t.Context(), inst)
	if got := slimNamed(in); len(got) != 0 {
		t.Errorf("the image names %q", got)
	}
	for _, n := range names {
		if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
			t.Errorf("%s is still there", n)
		}
	}
}

// A build interrupted while its VM runs: deleting what it left stops it
// first on macOS, as a slim VM is stopped, zeroes its copies' first bytes
// and deletes its disks after it.
func TestSlimBuildLeftover(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	inst, names := slimLayerVM(t, l, stubs)
	stubs.VM(t, inst.String(), "Running")
	for _, n := range names {
		if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// What Lima's delete would parse, as it runs.
	parsed := 0
	l.Runner = &stubRecorder{before: func(args []string) {
		if len(args) > 1 && filepath.Base(args[0]) == "limactl" && args[1] == "delete" {
			for _, n := range names {
				if b, _ := os.ReadFile(slimDisks{l}.file(n)); bytes.Contains(b, qcow2Head()) {
					parsed++
				}
			}
		}
	}}
	stubs.Reset(t)
	l.unfinished(t.Context(), inst)
	got := stubCalls(t, stubs)
	if len(got) != 3 || !strings.HasPrefix(got[0], "limactl stop ") || got[1] != "limactl delete -f "+inst.String() ||
		got[2] != "limactl disk delete --tty=false --force "+names[0]+" "+names[1] {
		t.Errorf("calls %q", got)
	}
	if parsed > 0 {
		t.Errorf("Lima's delete would parse %d headers the VM wrote", parsed)
	}
	for _, n := range names {
		if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
			t.Errorf("%s is still there", n)
		}
	}
}

// A build VM that Lima can't say anything of isn't deleted, as devvm
// can't stop it as a slim VM or zero its disks first.
func TestSlimBuildDeleteUnlisted(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	inst, _ := slimLayerVM(t, l, stubs)
	l.Runner = &stubRecorder{fail: "list"}
	stubs.Reset(t)
	if err := l.delete(t.Context(), inst); err == nil {
		t.Error("deleted with no list")
	}
	if got := stubCalls(t, stubs); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "limactl delete") }) {
		t.Errorf("ran %q", got)
	}
}

// A slim layer's build whose step fails stops its VM as a slim VM is
// stopped on macOS: with --force when its stop fails, as a header the VM
// wrote may hold Lima's stop.
func TestSlimLayerFailedStops(t *testing.T) {
	sandboxed(t, "darwin")
	l, stubs := slimStub(t, "darwin")
	l.Runner = &stubRecorder{fail: "shell"}
	stubs.Touch(t, "stop-fails")
	if _, err := l.BuildImage(t.Context(), slimLayerSpec()); err == nil {
		t.Fatal("a failed step passed")
	}
	if got := stubCalls(t, stubs); !slices.Contains(got, "limactl stop --force "+vmname.ImagePrefix+layerKey) {
		t.Errorf("not forced: %q", got)
	}
}

// A slim layer isn't built on a legacy image, which boots no slim base.
func TestSlimLayerOnLegacy(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	const legacy = "fedcba987654"
	stubs.VM(t, "devvm-img-"+legacy, "Stopped")
	spec := slimLayerSpec()
	spec.Parent = legacy
	if _, err := l.BuildImage(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "isn't a slim image") {
		t.Errorf("got %v", err)
	}
}

// On Linux a slim layer's disk is devvm's overlay of its parent's, and a
// VM made from it gets an overlay of that, with qcow2 as its backing
// format; a qcow2 image disk backed by anything but an image's disk is
// refused. The base's disk can't be deleted while the layer's is an
// overlay of it.
func TestSlimLayerOverlays(t *testing.T) {
	l, stubs := slimStub(t, "linux")
	ctx := t.Context()
	base := vmname.VM(vmname.ImagePrefix + slimKey)
	if _, err := l.BuildImage(ctx, slimLayerSpec()); err != nil {
		t.Fatal(err)
	}
	const inst = vmname.VM(vmname.ImagePrefix + layerKey)
	stubs.Write(t, "backing-"+inst.String(), l.disk(base))
	stubs.Reset(t)
	if err := l.CreateVM(ctx, layerKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	if got := stubCalls(t, stubs); !slices.Contains(got, "qemu-img create -q -f qcow2 -b "+l.disk(inst)+" -F qcow2 "+l.disk(slimVMName)) {
		t.Errorf("no qcow2 overlay: %q", got)
	}
	// The layer's image and the VM boot the base's root, as on macOS.
	err := l.DeleteImage(ctx, slimKey)
	if got := msg.NamesOf(err); got != "image_in_use key="+slimKey+" vms="+inst.String()+" "+slimVMName.String() {
		t.Errorf("the base under a layer: %q", got)
	}
	stubs.Write(t, "backing-"+inst.String(), "/etc/shadow")
	if err := l.CreateVM(ctx, layerKey, slimVMSpec("devvm-q-0123456789abce")); err == nil || !strings.Contains(err.Error(), "not a slim base's raw disk") {
		t.Errorf("an overlay of anything else: %v", err)
	}
}

// A shared tool builds in a slim build VM of a slim base: an ID and disks
// of its own, base's disk, on Linux an overlay of the base's, its disks
// made from the kernel its spec names before it starts; it's stopped
// before its deletion, which deletes its disks too. Its steps are
// counted.
func TestBuildToolsSlim(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			sandboxed(t, goos)
			l, stubs := slimStub(t, goos)
			var totals []int
			l.Reporter = &msg.Fake{OnSteps: func(n int) { totals = append(totals, n) }}
			rec := &stubRecorder{}
			l.Runner = rec
			spec := toolsSpec(t, t.TempDir())
			spec.Base, spec.Kernel = slimKey, backend.Kernel{Bundle: bundleKey}
			if err := l.BuildTools(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			calls := stubCalls(t, stubs)
			clone := cloneOf(t, calls, ToolsVM)
			names := buildDiskSetRE.FindStringSubmatch(clone)
			if names == nil || !idSetRE.MatchString(clone) || !strings.Contains(clone, " --disk=100") {
				t.Fatalf("the clone: %s", clone)
			}
			if !slices.Contains(calls, "limactl disk import --tty=false "+names[2]+" "+l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile)) &&
				goos == "darwin" {
				t.Errorf("its modules aren't its kernel's: %q", calls)
			}
			if goos == "linux" && !slices.Contains(calls, "qemu-img create -q -f qcow2 -b "+l.disk(vmname.VM(vmname.ImagePrefix+slimKey))+" -F raw "+l.disk(ToolsVM)) {
				t.Errorf("no overlay of the base's disk: %q", calls)
			}
			tail := calls[len(calls)-3:]
			if !strings.HasPrefix(tail[0], "limactl stop") || tail[1] != "limactl delete -f "+ToolsVM.String() ||
				tail[2] != "limactl disk delete --tty=false --force "+names[1]+" "+names[2] {
				t.Errorf("after its build: %q", tail)
			}
			for _, n := range names[1:] {
				if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
					t.Errorf("%s is still there", n)
				}
			}
			if len(totals) != 1 || totals[0] != rec.labelled {
				t.Errorf("counted %v steps, ran %d", totals, rec.labelled)
			}
		})
	}
	// A slim base's build without a kernel, or a legacy one's with one, is
	// refused before anything is made.
	l, stubs := slimStub(t, "linux")
	stubs.VM(t, "devvm-img-fedcba987654", "Stopped")
	for base, k := range map[string]backend.Kernel{slimKey: {}, "fedcba987654": {Bundle: bundleKey}} {
		spec := toolsSpec(t, t.TempDir())
		spec.Base, spec.Kernel = base, k
		stubs.Reset(t)
		if err := l.BuildTools(t.Context(), spec); err == nil || slices.ContainsFunc(stubCalls(t, stubs), func(c string) bool { return strings.HasPrefix(c, "limactl clone") }) {
			t.Errorf("%s booting %+v: %v", base, k, err)
		}
	}
}
