package lima

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// What a slim VM's and its image's instances read: the slim base's root,
// which both boot, and the kernel bundle their config's kernel came from,
// which a start boots when the VM's state names none; on Linux the backing file of the VM's
// disk and of each disk it names too, its own copies of the root and the
// modules once its start made them. A disk no instance names reads
// nothing, as no start makes or reads it.
func TestSlimBacking(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		l, _ := slimStub(t, goos)
		ctx := t.Context()
		img := vmname.VM(vmname.ImagePrefix + slimKey)
		if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
			t.Fatal(err)
		}
		if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, slimDisks{l}.file("devvm-build-01234567-root"), "QFI\xfb"+l.Dirs.KernelFile("ffffffffffff", paths.KernelModulesFile))
		got, err := (&housekeeping{l}).Backing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []backend.Backing{
			{VM: img, File: l.Dirs.SlimRoot(slimKey)},
			{VM: slimVMName, File: l.Dirs.SlimRoot(slimKey)},
			{VM: img, File: l.Dirs.Kernel(bundleKey)},
			{VM: slimVMName, File: l.Dirs.Kernel(bundleKey)},
		}
		if goos == "linux" {
			want = append(want,
				backend.Backing{VM: slimVMName, File: l.disk(img)},
				backend.Backing{VM: slimVMName, File: l.Dirs.SlimRoot(slimKey)},
				backend.Backing{VM: slimVMName, File: l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile)})
		}
		key := func(a, b backend.Backing) int {
			return strings.Compare(a.VM.String()+" "+a.File, b.VM.String()+" "+b.File)
		}
		slices.SortFunc(got, key)
		slices.SortFunc(want, key)
		if !slices.Equal(got, want) {
			t.Errorf("%s: backing %v, want %v", goos, got, want)
		}
	}
}

// stepRunner is the stub's runner, keeping each step's message, in names.
type stepRunner struct {
	stubtest.ExecRunner
	names []string
}

func (r *stepRunner) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if step.ID() != "" {
		r.names = append(r.names, step.Names())
	}
	return r.ExecRunner.Run(ctx, step, cmd)
}

// A slim base's image can't be deleted while another instance boots its
// root, a VM on it or a layer's image, naming each (image_in_use), on
// macOS too; once none does it goes. A legacy image is deleted as it was,
// with no more asked of Lima.
func TestSlimBaseInUse(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	stubs.Reset(t)
	err := l.DeleteImage(ctx, slimKey)
	if got := msg.NamesOf(err); got != "image_in_use key="+slimKey+" vms="+slimVMName.String() {
		t.Errorf("a slim VM's base: %q", got)
	}
	if got := stubCalls(t, stubs); slices.ContainsFunc(got, func(c string) bool { return c != "limactl list --json" }) {
		t.Errorf("ran %q", got)
	}
	// Its instance deleted outside devvm: still refused while the VM boots
	// its root, which its folder holds.
	img := vmname.VM(vmname.ImagePrefix + slimKey)
	if err := l.delete(ctx, img); err != nil {
		t.Fatal(err)
	}
	if got := msg.NamesOf(l.DeleteImage(ctx, slimKey)); got != "image_in_use key="+slimKey+" vms="+slimVMName.String() {
		t.Errorf("a slim VM's base with no instance: %q", got)
	}
	if err := l.Delete(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	if err := l.DeleteImage(ctx, slimKey); err != nil {
		t.Errorf("with no VM on it: %v", err)
	}
	stubs.VM(t, vmname.ImagePrefix+"0123456789ac", "Stopped")
	stubs.Reset(t)
	if err := l.DeleteImage(ctx, "0123456789ac"); err != nil {
		t.Fatal(err)
	}
	if got := stubCalls(t, stubs); !slices.Equal(got, []string{"limactl delete -f devvm-img-0123456789ac"}) {
		t.Errorf("a legacy image: %q", got)
	}
}

// An instance whose config Lima can't load may boot any base and name
// any disk, so Backing and Unnamed fail naming its lima.yaml
// (slim_vm_config_unreadable), and a slim base's image isn't deleted while
// it's there; once Lima reads it again, the base is refused as any VM's.
func TestSlimConfigUnreadable(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	stubs.Touch(t, "config-unreadable-"+slimVMName.String())
	h := &housekeeping{l}
	want := "slim_vm_config_unreadable file=" + filepath.Join(l.Dirs.LimaVM(slimVMName), "lima.yaml") + " vm=" + slimVMName.String()
	if bs, err := h.Backing(ctx); msg.NamesOf(err) != want {
		t.Errorf("Backing: %v, %q", bs, msg.NamesOf(err))
	}
	writeTestFile(t, slimDisks{l}.file("devvm-build-01234567-root"), "data")
	if ds, err := h.Unnamed(ctx); msg.NamesOf(err) != want {
		t.Errorf("Unnamed: %v, %q", ds, msg.NamesOf(err))
	}
	if n, err := h.ForgetUnnamed(ctx, []string{"devvm-build-01234567-root"}); n != 0 || msg.NamesOf(err) != want {
		t.Errorf("ForgetUnnamed: %d, %q", n, msg.NamesOf(err))
	}
	if err := l.DeleteImage(ctx, slimKey); msg.NamesOf(err) != want {
		t.Errorf("the slim base's image: %q", msg.NamesOf(err))
	}
	if !exists(l.Dirs.SlimRoot(slimKey)) {
		t.Error("the base's root went")
	}
	if err := os.Remove(stubs.Path("config-unreadable-" + slimVMName.String())); err != nil {
		t.Fatal(err)
	}
	if got := msg.NamesOf(l.DeleteImage(ctx, slimKey)); got != "image_in_use key="+slimKey+" vms="+slimVMName.String() {
		t.Errorf("once Lima reads it: %q", got)
	}
}

// Unnamed lists devvm's slim disks that no instance names, with what
// each takes, and nothing else in Lima's disks' folder; ForgetUnnamed
// deletes those still unnamed in one disk delete, saying so, and a VM's
// own disks stay.
func TestSlimUnnamed(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	h := &housekeeping{l}
	if got, err := h.Unnamed(ctx); err != nil || len(got) != 0 {
		t.Fatalf("none: %v, %v", got, err)
	}
	if got := stubCalls(t, stubs); len(got) != 0 {
		t.Errorf("with no disks: ran %q", got)
	}
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	named := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	left := []string{"devvm-build-01234567-mods", "devvm-build-01234567-root", "devvm-0123456789abce-89abcdef-root"}
	for _, n := range left {
		writeTestFile(t, slimDisks{l}.file(n), "data")
	}
	writeTestFile(t, slimDisks{l}.file("yours"), "data")
	got, err := h.Unnamed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, u := range got {
		names = append(names, u.Name)
		if u.Size <= 0 {
			t.Errorf("%s: no size", u.Name)
		}
	}
	slices.Sort(names)
	want := slices.Sorted(slices.Values(left))
	if !slices.Equal(names, want) {
		t.Errorf("unnamed %q, want %q", names, want)
	}
	stubs.Reset(t)
	steps := &stepRunner{}
	l.Runner = steps
	n, err := h.ForgetUnnamed(ctx, append(slices.Clone(want), named[0]))
	if err != nil || n != 3 {
		t.Fatalf("ForgetUnnamed = %d, %v", n, err)
	}
	if got := stubCalls(t, stubs); !slices.Equal(got, []string{"limactl disk delete --tty=false --force " + want[0] + " " + want[1] + " " + want[2]}) {
		t.Errorf("calls %q", got)
	}
	if !slices.Equal(steps.names, []string{"slim_disks_unnamed_deleting count=3"}) {
		t.Errorf("status lines %q", steps.names)
	}
	for _, n := range append(named, "yours") {
		if _, err := os.Stat(slimDisks{l}.file(n)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	// Nothing left to delete: no command.
	stubs.Reset(t)
	if n, err := h.ForgetUnnamed(ctx, want); err != nil || n != 0 || slices.Contains(stubCalls(t, stubs), "limactl disk delete") {
		t.Errorf("again: %d, %v, %q", n, err, stubCalls(t, stubs))
	}
}

// A slim VM's size counts its root and modules disks, and a slim base's
// its root and template in devvm's images folder.
func TestSlimUsage(t *testing.T) {
	l, _ := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	u, err := (&housekeeping{l}).Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before := u.VMs[slimVMName]
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if u, err = (&housekeeping{l}).Usage(ctx); err != nil || u.VMs[slimVMName] <= before {
		t.Errorf("with its disks: %d, before %d, %v", u.VMs[slimVMName], before, err)
	}
	if _, ok := u.VMs[vmname.VM(vmname.ImagePrefix+slimKey)]; ok {
		t.Error("an image counted as a VM")
	}
	inst, err := platform.DiskUsage(l.Dirs.LimaVM(vmname.VM(vmname.ImagePrefix + slimKey)))
	if err != nil {
		t.Fatal(err)
	}
	size, err := (&images{l}).ImageSize(ctx, slimKey)
	if err != nil || size <= inst {
		t.Errorf("the base's size %d, its instance's %d: %v", size, inst, err)
	}
}

// On macOS, a slim VM whose Lima home is on another volume than devvm's
// images, where each start's imports are full copies, is warned of at its
// start, naming both folders; on one volume, or on Linux, it isn't.
func TestSlimDisksCopied(t *testing.T) {
	for _, c := range []struct {
		goos string
		same bool
		warn bool
	}{{"darwin", false, true}, {"darwin", true, false}, {"linux", false, false}} {
		l, _, warned, stubs := limaOn(t, c.goos)
		l.Runner = stubtest.ExecRunner{}
		slimImage(t, l)
		stubs.Reset(t)
		l.SameVolume = func(a, b string) bool {
			if a != l.Dirs.SlimRoot(slimKey) || b != l.Dirs.Lima {
				t.Errorf("compared %s and %s", a, b)
			}
			return c.same
		}
		if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(slimVMName)); err != nil {
			t.Fatal(err)
		}
		if err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
			t.Fatal(err)
		}
		want := "slim_disks_copied home=" + l.Dirs.Lima + " images=" + l.Dirs.Images() + " vm=" + slimVMName.String()
		if got := slices.Contains(warned.Names(), want); got != c.warn {
			t.Errorf("%s, one volume %v: warned %q", c.goos, c.same, warned.Names())
		}
	}
}
