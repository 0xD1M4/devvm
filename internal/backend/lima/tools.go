package lima

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// The throwaway VMs shared tools are built in, one for each slot of the
// builds running side by side (backend.MaxToolSlots): ToolsVM is the
// first's.
const (
	ToolsVM  vmname.VM = "devvm-tools-build"
	ToolsVM2 vmname.VM = "devvm-tools-build-2"
	ToolsVM3 vmname.VM = "devvm-tools-build-3"
	ToolsVM4 vmname.VM = "devvm-tools-build-4"
)

// toolsVMs are the slots' build VMs, by slot.
func toolsVMs() [backend.MaxToolSlots]vmname.VM {
	return [...]vmname.VM{ToolsVM, ToolsVM2, ToolsVM3, ToolsVM4}
}

// BuildTools clones base's instance into its slot's build VM (toolsVMs),
// with spec.Out its only mount and spec.Size's CPUs and memory where
// they're set, starts it confined as spec.Net asks, runs the script with
// its arguments, and deletes it. A build VM a killed run left in the slot
// is deleted first, and the first slot's build deletes those left in the
// slots this run doesn't use (spec.Slots), so none stays however few
// later runs use. The VM goes however the run ends (a cleanup on the ui
// stack). On a slim base it's a slim build VM booting spec.Kernel
// (slimbuild.go), whose disks go with it. The registry's guard has
// checked spec (ToolsSpec.Validate).
func (l *images) BuildTools(ctx context.Context, spec backend.ToolsSpec) error {
	base, err := vmname.Image(spec.Base)
	if err != nil {
		return msg.ImageMissing(spec.Base)
	}
	ins, err := l.list(ctx)
	if err != nil {
		return err
	}
	in, ok := findInstance(ins, base)
	if !ok {
		return msg.ImageMissing(spec.Base)
	}
	if backend.Status(in.Status) != backend.StatusStopped {
		if err := l.stop(ctx, base); err != nil {
			return err
		}
	}
	vm := toolsVMs()[spec.Slot]
	for _, left := range toolsLeft(ins, spec) {
		if err := l.delete(ctx, left); err != nil {
			return err
		}
	}
	mounts, err := mountsSet([]mount{outMount(spec.Out, spec.OutAt)})
	if err != nil {
		return err
	}
	// A failure leaves it to the cleanup, which runs once the caller has
	// shown the run log's end, by then without the share's lock: unless
	// it gets the lock again, another devvm's build may be using the
	// slot, and that build deletes the leftover itself.
	done := l.AddCleanup(func(ctx context.Context) {
		if spec.Hold != nil {
			release, ok := spec.Hold()
			if !ok {
				return
			}
			defer release()
		}
		_ = l.deleteIfThere(ctx, vm)
	})
	// A slim base's build VM is a slim VM of its own (slimbuild.go).
	slim, err := slimBuilds{l.Lima}.sets(vm, in)
	if err != nil {
		return err
	}
	if (slim != nil) != (spec.Kernel != backend.Kernel{}) {
		return fmt.Errorf("lima: a tools build in %s boots %+v, and a slim base's build VM, only its, boots a kernel bundle", base, spec.Kernel)
	}
	// Its steps: clone, configure (its new ssh port) and start, the script
	// (the user's CAs before it), delete; a slim one's disks, and its stop
	// before its delete.
	steps := 5
	if !spec.Trust.None() {
		steps++
	}
	if slim != nil {
		steps += slimBuilds{l.Lima}.steps() + 1
	}
	// Each step names the tool it builds, not the build VM, which every
	// tool's build in its slot shares.
	ctx = withShown(l.WithSteps(ctx, steps), vm, msg.ToolsBuildVM(spec.Name).Text())
	if err := l.Runner.Run(ctx, msg.CloningForTools(spec.Name), l.limactl(ctx, append(toolsArgs(base, vm, mounts, spec.Size), slim...)...)); err != nil {
		return backend.Logged(msg.VMCreateFailed(vm))
	}
	if slim != nil && l.overlays() {
		if err := l.overlay(ctx, base, vm, state.SlimLayout); err != nil {
			return err
		}
	}
	// Behind a company proxy, through a proxy of devvm's (buildproxy.go).
	conf, hp, proxyDone, err := buildProxy(ctx, l.Lima, vm, spec.Net)
	if err != nil {
		return err
	}
	if err := boot(ctx, &l.machines, vm, nil, spec.Kernel, conf); err != nil {
		return err
	}
	if err := l.runScript(ctx, vm, spec.Trust.Add, true); err != nil {
		return err
	}
	cmd := l.limactl(ctx, append([]string{"shell", "--workdir", "/", vm.String(), "bash", "-s", "--"}, spec.Args...)...)
	// The CAs' variables and the build's proxy for its commands, as each
	// image build's step has them, never written into the VM.
	cmd.Stdin = bytes.NewReader(slices.Concat(spec.Trust.Env, withProxy(hp, spec.Script).Data))
	if err := l.Runner.Run(ctx, msg.BuildingTool(spec.Name), cmd); err != nil {
		return backend.Logged(msg.ToolsBuildFailed())
	}
	// A slim one stopped first, as a slim VM is, so its disks are read
	// as it's deleted only once it's stopped (delete).
	if slim != nil {
		if err := l.Stop(ctx, vm); err != nil {
			return err
		}
	}
	if err := l.delete(ctx, vm); err != nil {
		return err
	}
	proxyDone(true)
	done()
	return nil
}

// toolsArgs are limactl clone's arguments for a build VM: a clone of
// base's instance with mounts (mountsSet's), size's CPUs and memory where
// they're set, and nothing else from the host.
func toolsArgs(base, vm vmname.VM, mounts string, size backend.Size) []string {
	args := []string{"clone", "--tty=false", "--mount-none", "--set", mounts}
	if size.CPUs > 0 {
		args = append(args, "--cpus="+strconv.Itoa(size.CPUs))
	}
	if size.MemoryGiB > 0 {
		args = append(args, "--memory="+gibString(size.MemoryGiB))
	}
	return append(args, base.String(), vm.String())
}

// findInstance is the one of ins named vm.
func findInstance(ins []instance, vm vmname.VM) (instance, bool) {
	for _, in := range ins {
		if in.Name == vm {
			return in, true
		}
	}
	return instance{}, false
}

// toolsLeft are the build VMs in ins that spec's build deletes first, as
// a killed run left them: its own slot's, and from the first slot, those
// of the slots past the ones this run uses, which none of its builds is
// in (the share's lock keeps every other devvm of this data folder's out).
func toolsLeft(ins []instance, spec backend.ToolsSpec) []vmname.VM {
	var out []vmname.VM
	for s, vm := range toolsVMs() {
		if s != spec.Slot && (spec.Slot != 0 || s < max(spec.Slots, 1)) {
			continue
		}
		if _, ok := findInstance(ins, vm); ok {
			out = append(out, vm)
		}
	}
	return out
}

// DeleteToolsLeft deletes the slots' build VMs that are there (toolsVMs),
// and no other VM, returning those it deleted: the caller holds the
// share's lock, so none is a build of this data folder's that's running.
func (l *images) DeleteToolsLeft(ctx context.Context) ([]vmname.VM, error) {
	ins, err := l.list(ctx)
	if err != nil {
		return nil, err
	}
	var deleted []vmname.VM
	for _, vm := range toolsVMs() {
		if _, ok := findInstance(ins, vm); ok {
			if err := l.delete(ctx, vm); err != nil {
				return deleted, err
			}
			deleted = append(deleted, vm)
		}
	}
	return deleted, nil
}

// ToolFormat is build.sh's own: Lima's guests mount compressed EROFS.
func (l *images) ToolFormat() string { return "" }

type shownKey struct{}

// shownName is what a phase's steps call one VM.
type shownName struct {
	vm vmname.VM
	as string
}

// withShown has the steps on vm under ctx name it as as: a tool's build
// VM by its tool.
func withShown(ctx context.Context, vm vmname.VM, as string) context.Context {
	return context.WithValue(ctx, shownKey{}, shownName{vm, as})
}

// shown is the name the steps on vm under ctx give it: withShown's, else
// its own.
func shown(ctx context.Context, vm vmname.VM) string {
	if s, ok := ctx.Value(shownKey{}).(shownName); ok && s.vm == vm {
		return s.as
	}
	return vm.String()
}

// deleteIfThere deletes a VM if devvm's Lima home has it.
func (l *images) deleteIfThere(ctx context.Context, vm vmname.VM) error {
	if _, err := l.inspect(ctx, vm); errors.Is(err, backend.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return l.delete(ctx, vm)
}
