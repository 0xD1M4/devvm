package vm

import (
	"context"
	"errors"
	"io/fs"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim VM boots the current kernel bundle (state.KernelPin), which it
// moves to at a start while it's stopped (kernel.Decide): asked first when
// it has DKMS modules or that kernel didn't boot it before, falling back
// to the one it had when the new one doesn't boot. Each launch reads
// whether it has DKMS modules (dkmsWait), and a start that moved one
// that does says which modules didn't build.

// kernels is what a start does with a slim VM's kernel, on the Env it
// starts with: a type of its own, as a start does much else.
type kernels struct{ *Env }

// dkmsWait bounds a launch's read of a slim VM's DKMS modules.
const dkmsWait = 10 * time.Second

// failuresMax is the most a launch reads of what devvm-kmod wrote about
// the DKMS modules it didn't build, which it caps at as much.
const failuresMax = 16 << 10

// want is the kernel t's slim VM should boot: the current bundle, or,
// before any is current, the one its image was built with, with the full
// set of its modules when config.toml's kernel-modules asks for it or a
// layer of its image declares an option that only the full set builds
// (fullFor), and this devvm can build it (build.Builds.FullSetBuildable):
// otherwise the subset, with a warning that names devvm update
// (kernel_full_set_subset), before any question about a move. Zero when
// neither bundle is known, so it keeps the one it has.
func (s kernels) want(t *target) (kernel.Boot, error) {
	var b kernel.Boot
	pin, err := state.ReadKernelPin(s.Dirs)
	switch {
	case err == nil:
		b.Bundle = pin.Current
	case !errors.Is(err, fs.ErrNotExist):
		return kernel.Boot{}, err
	default:
		rec, err := state.ReadImage(s.Dirs, image.ParseChain(t.st.Chain).Key())
		if errors.Is(err, fs.ErrNotExist) {
			return kernel.Boot{}, nil // an image without a record names no kernel: it keeps its own
		} else if err != nil {
			return kernel.Boot{}, err
		}
		b.Bundle = rec.Kernel
	}
	if b.IsZero() {
		return b, nil
	}
	set, err := settings.KernelModules(s.Dirs)
	if err != nil {
		return kernel.Boot{}, err
	}
	if b.Full = set == settings.ModulesFull; !b.Full {
		b.Full = s.fullFor(t, b.Bundle)
	}
	if b.Full && s.fullSetUnbuildable(t, b.Bundle) {
		s.Warn(msg.KernelFullSetSubset(kernel.Version(s.Dirs, b.Bundle), t.f.Name))
		b.Full = false
	}
	return b, nil
}

// fullSetUnbuildable reports whether bundle's full set is missing and this
// devvm can't build it (build.Builds.FullSetBuildable). A bundle whose
// record can't be read says nothing here: the check before a move
// (damaged) names it.
func (s kernels) fullSetUnbuildable(t *target, bundle string) bool {
	ok, err := (build.Builds{Env: s.Builder(t.b, "")}).FullSetBuildable(bundle)
	return err == nil && !ok
}

// fullFor reports whether a layer of t's VM's image declares a kernel
// option that only the full set of bundle's modules builds. A layer that
// isn't there, or whose lines or the bundle's features can't be read,
// asks nothing: its build checked them against the bundle it was built
// with.
func (s kernels) fullFor(t *target, bundle string) bool {
	layers := image.Name(t.st.Image).Layers()
	if len(layers) == 0 {
		return false
	}
	f, err := kernel.ReadFeatures(s.Dirs, bundle)
	if err != nil {
		return false
	}
	b := s.Builder(t.b, t.st.From)
	for _, layer := range layers {
		data, err := b.LayerData(layer)
		if err != nil {
			continue
		}
		opts, err := kernel.Declarations(data)
		if err != nil {
			continue
		}
		if _, full := f.Need(opts); full {
			return true
		}
	}
	return false
}

// move decides the kernel t's slim VM, stopped, boots at this start
// (t.kernel), before any status line, as it may ask: a move that
// kernel.Decide asks about is asked in a terminal, and refused without
// one, a no or a refusal keeping the kernel the VM has with a warning
// that says so. A kernel with the full set of modules has it built first
// when its bundle lacks it (build.Builds.FullSet). A running VM keeps the
// kernel it booted, which a restart in this launch (the self-check's)
// boots again; a VM of another layout has none.
func (s kernels) move(ctx context.Context, t *target) error {
	t.kernel = kernel.Move{}
	if t.st.Layout != state.SlimLayout {
		return nil
	}
	if t.in.Status == backend.StatusRunning {
		k, err := kernel.Of(t.st)
		t.kernel = kernel.Move{Boot: k.Boot}
		return err
	}
	if err := s.choose(t); err != nil {
		return err
	}
	return s.fullSet(ctx, t)
}

// choose is move's decision, its question included. The VM's kernel is
// its settled one (kernel.InVM.Settled): a move whose checks never passed
// didn't happen.
func (s kernels) choose(t *target) error {
	k, err := kernel.Of(t.st)
	if err != nil {
		return err
	}
	want, err := s.want(t)
	if err != nil {
		return err
	}
	k = k.Settled()
	// A VM on a full set that's gone and that this devvm can't build has
	// that kernel's subset as its own: it stays on it, or moves from it,
	// with no question about a set it can't boot, its modules changed as
	// a move's are.
	switched := k.Boot.Full && s.fullSetUnbuildable(t, k.Boot.Bundle)
	if switched {
		if k.Boot.Bundle != want.Bundle {
			s.Warn(msg.KernelFullSetSubset(kernel.Version(s.Dirs, k.Boot.Bundle), t.f.Name))
		}
		k.Boot.Full = false
	}
	if want.IsZero() {
		t.kernel = kernel.Move{Boot: k.Boot, Switched: switched}
		return nil
	}
	m := kernel.Decide(k, want)
	m.Switched = switched
	stay := func() { t.kernel = m.Stay() }
	vm := t.f.Name
	version := kernel.Version(s.Dirs, m.Boot.Bundle)
	from := kernel.Version(s.Dirs, m.From.Bundle)
	sameBundle := m.Boot.Bundle == m.From.Bundle
	if why := s.damaged(m, from, version, vm); why.ID() != "" {
		s.Warn(why)
		stay()
		return nil
	}
	// A VM whose own kernel can't boot has nothing to keep: it moves to a
	// sound kernel with no question, which a no would only strand it on.
	if m.Ask != kernel.AskNone && s.bootSound(m.Boot) == nil {
		if err := s.bootSound(m.From); err != nil {
			s.Warn(msg.KernelOwnDamaged(from, version, vm, err.Error()).Because(err))
			m.Ask = kernel.AskNone
		}
	}
	// A move between module sets of one kernel says so, never "kernel X
	// to kernel X".
	var q msg.Question
	switch retry := m.Ask == kernel.AskFailed; {
	case sameBundle && retry:
		q = msg.KernelModulesRetry(version, vm).RefusedWith(msg.KernelModulesMoveRefused(version, vm))
	case sameBundle:
		q = msg.KernelModulesMove(version, vm).RefusedWith(msg.KernelModulesMoveRefused(version, vm))
	case retry:
		q = msg.KernelRetry(from, version, vm).RefusedWith(msg.KernelMoveRefused(version, vm))
	default:
		q = msg.KernelMove(from, version, vm).RefusedWith(msg.KernelMoveRefused(version, vm))
	}
	kept := msg.KernelKept(from, version, vm)
	if sameBundle {
		kept = msg.KernelModulesKept(version, vm)
	}
	if m.Ask != kernel.AskNone {
		yes, err := s.Ask(q)
		if r, ok := errors.AsType[*msg.Refusal](err); ok {
			s.Warn(r.Msg)
		} else if err != nil {
			return err
		} else if !yes {
			s.Warn(kept)
		}
		if !yes {
			stay()
			return nil
		}
	}
	if m.Moves() && sameBundle {
		s.Info(msg.KernelModulesMoving(version, vm))
	} else if m.Moves() {
		s.Info(msg.KernelMoving(version, vm))
	}
	t.kernel = m
	return nil
}

// damaged is the warning for a move m to a kernel whose files are damaged,
// when the kernel the VM has is sound, each checked by the files its
// module set boots (bootSound): such a VM stays on its own kernel, which
// boots with no network, rather than fail its start on the check. The
// warning names what to delete, the bundle's folder
// (kernel_damaged_kept), or a full set's image alone
// (kernel_full_set_damaged_kept), or, for a bundle whose folder is gone,
// devvm update alone (kernel_gone_kept). Zero for a move to a sound
// kernel, or from a damaged one, whose start then says what's wrong with
// the kernel it boots.
func (s kernels) damaged(m kernel.Move, from, version string, vm vmname.VM) msg.M {
	if !m.Moves() || s.bootSound(m.From) != nil {
		return msg.M{}
	}
	err := s.bootSound(m.Boot)
	switch {
	case err == nil:
		return msg.M{}
	case kernel.Gone(s.Dirs, m.Boot.Bundle):
		return msg.KernelGoneKept(from, version, vm).Because(err)
	case m.Boot.Full && kernel.Bootable(s.Dirs, m.Boot.Bundle, runtime.GOARCH) == nil:
		return msg.KernelFullSetDamagedKept(s.Dirs.KernelFile(m.Boot.Bundle, paths.KernelFullFile), version, vm, err.Error()).Because(err)
	}
	return msg.KernelDamagedKept(s.Dirs.Kernel(m.Boot.Bundle), from, version, vm, err.Error()).Because(err)
}

// fullSet builds the full set of the kernel t's start boots when that's
// the set it boots and its bundle lacks it (build.Builds.FullSet). A build
// that fails, offline, out of space, refused or for any other reason but
// an interrupt, never stops a VM that has a kernel it can boot without
// one: a move from a kernel that's ready to boot (ready) stays on it
// (kernel_full_set_failed_kept), and any other start boots that kernel's
// subset when it's sound (kernel_full_set_failed_subset), its modules
// changed as a move's are. A start with neither fails with the build's
// error.
func (s kernels) fullSet(ctx context.Context, t *target) error {
	m := t.kernel
	if !m.Boot.Full {
		return nil
	}
	err := (build.Builds{Env: s.Builder(t.b, "")}).FullSet(ctx, m.Boot.Bundle)
	if err == nil || ctx.Err() != nil {
		return err
	}
	version := kernel.Version(s.Dirs, m.Boot.Bundle)
	if m.Moves() && s.ready(m.From) {
		s.Warn(msg.KernelFullSetFailedKept(reasonOf(err), version, t.f.Name).Because(err))
		t.kernel = m.Stay()
		return nil
	}
	sub := kernel.Boot{Bundle: m.Boot.Bundle}
	if s.bootSound(sub) != nil || sub == m.From {
		return err
	}
	s.Warn(msg.KernelFullSetFailedSubset(reasonOf(err), version, t.f.Name).Because(err))
	t.kernel = kernel.Move{Boot: sub, From: m.From, Switched: m.Switched || !m.Moves()}
	return nil
}

// ready reports whether kernel b boots as it is, with no build: its files
// are sound (bootSound), and a full set's image is there.
func (s kernels) ready(b kernel.Boot) bool {
	return s.bootSound(b) == nil && (!b.Full || kernel.HasFullSet(s.Dirs, b.Bundle))
}

// reasonOf is err as the reason inside another message's sentence: a
// message's text, without its doc link.
func reasonOf(err error) string {
	if le, ok := errors.AsType[*backend.LoggedError](err); ok {
		return le.Msg.Text()
	} else if m, ok := errors.AsType[msg.M](err); ok {
		return m.Text()
	}
	return err.Error()
}

// bootSound checks what a start boots of kernel b (kernel.Bootable), and
// the modules image of its set: the subset's, or the full set's, which a
// launch builds when it's missing.
func (s kernels) bootSound(b kernel.Boot) error {
	if err := kernel.Bootable(s.Dirs, b.Bundle, runtime.GOARCH); err != nil {
		return err
	}
	if b.Full {
		return kernel.FullSetSound(s.Dirs, b.Bundle)
	}
	return backend.CheckDiskSource(s.Dirs.KernelFile(b.Bundle, paths.KernelModulesFile))
}

// kernelWant is the kernel t's start asks its backend for: the one
// move chose, its DKMS modules built as it boots when it moves one
// that has them.
func kernelWant(t *target) backend.Kernel {
	if t.kernel.Boot.IsZero() {
		return backend.Kernel{}
	}
	k, _ := kernel.Of(t.st) // move read it already, refusing one that can't be read
	return backend.Kernel{Bundle: t.kernel.Boot.Bundle, Full: t.kernel.Boot.Full, Rebuild: k.DKMS && t.kernel.Changes()}
}

// booted records that t's VM booted the kernel its start asked for
// (kernel.InVM.Booted): a move's is on trial until the checks after the
// boot pass (checked). Nothing when none was asked for.
func (s kernels) booted(ctx context.Context, t *target) error {
	if t.kernel.Boot.IsZero() {
		return nil
	}
	return t.st.Update(ctx, func(st *state.VM) error {
		k, err := kernel.Of(st)
		if err != nil {
			return err
		}
		return kernel.Set(st, k.Booted(t.kernel))
	})
}

// onTrial reports whether t's VM runs a move on trial (kernel.InVM's
// Unchecked) that is the kernel its start chose.
func onTrial(t *target) bool {
	k, err := kernel.Of(t.st)
	return err == nil && k.Unchecked && !t.kernel.Boot.IsZero() && k.Boot == t.kernel.Boot
}

// checked records that the checks after t's VM's boot passed, its project
// folder's mount and the network self-check: a move on trial is the VM's
// kernel from now on.
func (s kernels) checked(ctx context.Context, t *target) error {
	if !onTrial(t) {
		return nil
	}
	return t.st.Update(ctx, func(st *state.VM) error {
		k, err := kernel.Of(st)
		if err != nil {
			return err
		}
		return kernel.Set(st, k.Checked())
	})
}

// checksFailedOn is err, a check after t's VM's boot that failed, once
// it's recorded on a move on trial, which the VM then isn't left on: its
// next start boots the kernel it moved from, its recorded previous, and
// asks before it tries this one again (kernel_checks_failed). err says
// why. Nothing is recorded for a kernel that isn't on trial, or for an
// interrupt.
func (s kernels) checksFailedOn(ctx context.Context, t *target, err error) error {
	if ctx.Err() != nil || !onTrial(t) {
		return err
	}
	k, _ := kernel.Of(t.st) // onTrial read it
	if uerr := t.st.Update(ctx, func(st *state.VM) error {
		k, err := kernel.Of(st)
		if err != nil {
			return err
		}
		return kernel.Set(st, k.ChecksFailed())
	}); uerr != nil {
		return errors.Join(err, uerr)
	}
	s.Warn(msg.KernelChecksFailed(kernel.Version(s.Dirs, k.Previous.Bundle), kernel.Version(s.Dirs, k.Boot.Bundle), t.f.Name))
	return err
}

// fallBack is a start's answer to a start of t's VM that moved it to
// another kernel that didn't start it: it didn't boot
// (backend.ErrNoBoot), or its project folder wasn't mounted on it
// (checksError). why says why. devvm says why and that it starts the VM on
// the kernel it had, which t.kernel then is, and returns the kernel that
// failed, which failedOn records once the VM started on the one it had. A
// kernel it had whose full set is gone has it built again first, or,
// when that fails, falls back to its subset (fallBackReady). ok reports
// whether to start again.
func (s kernels) fallBack(ctx context.Context, t *target, why msg.M) (failed kernel.Boot, ok bool, err error) {
	back, ok := t.kernel.FallBack()
	if !ok {
		return kernel.Boot{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return kernel.Boot{}, false, err
	}
	if back, ok, err = s.fallBackReady(ctx, t, back); !ok || err != nil {
		return kernel.Boot{}, false, err
	}
	failed = t.kernel.Boot
	if why.ID() != "" {
		s.Warn(why)
	}
	if back.Boot.Bundle == failed.Bundle {
		s.Warn(msg.KernelModulesFellBack(kernel.Version(s.Dirs, failed.Bundle), t.f.Name))
	} else {
		s.Warn(msg.KernelFellBack(kernel.Version(s.Dirs, back.Boot.Bundle), kernel.Version(s.Dirs, failed.Bundle), t.f.Name))
	}
	t.kernel = back
	return failed, true, nil
}

// fallBackReady makes back, the kernel a fallback starts t's VM on, ready
// to boot: a full set that's gone is built again (build.Builds.FullSet),
// and when that fails, the fallback boots that kernel's subset
// (kernel_full_set_failed_subset) when it's sound, so a fallback never
// asks the backend for an image that isn't there. ok is false when
// neither can boot, and the start's own error stands.
func (s kernels) fallBackReady(ctx context.Context, t *target, back kernel.Move) (kernel.Move, bool, error) {
	if !back.Boot.Full || kernel.HasFullSet(s.Dirs, back.Boot.Bundle) {
		return back, true, nil
	}
	err := (build.Builds{Env: s.Builder(t.b, "")}).FullSet(ctx, back.Boot.Bundle)
	switch {
	case err == nil:
		return back, true, nil
	case ctx.Err() != nil:
		return back, false, ctx.Err()
	}
	sub := kernel.Boot{Bundle: back.Boot.Bundle}
	if s.bootSound(sub) != nil {
		return back, false, nil //nolint:nilerr // no fallback: the start's own error stands, as fallBackReady says
	}
	s.Warn(msg.KernelFullSetFailedSubset(reasonOf(err), kernel.Version(s.Dirs, sub.Bundle), t.f.Name).Because(err))
	return kernel.Move{Boot: sub, Switched: true}, true, nil
}

// failedOn records that t's VM didn't boot failed, once it booted the
// kernel it had, so its next start asks before it tries failed again: a VM
// that boots neither has nothing that blames the new kernel.
func (s kernels) failedOn(ctx context.Context, t *target, failed kernel.Boot) error {
	return t.st.Update(ctx, func(st *state.VM) error {
		k, err := kernel.Of(st)
		if err != nil {
			return err
		}
		k.Failed = failed
		return kernel.Set(st, k)
	})
}

// The words after's guest command answers with: DKMS has modules,
// it has none (or isn't installed), or its list failed.
const (
	dkmsWord        = "devvm-dkms"
	noDKMSWord      = "devvm-no-dkms"
	dkmsUnknownWord = "devvm-dkms-unknown"
)

// after's guest commands: whether DKMS has modules registered, and
// that, then what devvm-kmod wrote about the modules it didn't build for
// this kernel, at most failuresMax of it.
const (
	dkmsRead = "if ! command -v dkms >/dev/null 2>&1; then echo " + noDKMSWord +
		"; elif s=$(dkms status 2>/dev/null); then if [ -n \"$s\" ]; then echo " + dkmsWord + "; else echo " + noDKMSWord +
		"; fi; else echo " + dkmsUnknownWord + "; fi"
	dkmsReadFailed = dkmsRead + "; head -c 16384 /var/lib/devvm/kmod-failed 2>/dev/null; true"
)

// kmodFor starts devvm-kmod's report, followed by the key of the modules
// image it built for (the image's devvm/key, kmodKey).
const kmodFor = "devvm-kmod: for "

// kmodKey is the key of b's modules image, which bundle.sh writes into its
// devvm/key: the bundle's key and its set.
func kmodKey(b kernel.Boot) string {
	if b.Full {
		return b.Bundle + "-full"
	}
	return b.Bundle + "-subset"
}

// after reads, once t's slim VM runs, whether it has DKMS modules,
// within dkmsWait, and records it, so its next move to another kernel is
// asked about; a list that failed or didn't answer changes nothing. When
// this start moved the VM, it says which modules weren't built for its
// new kernel, from what devvm-kmod wrote, whatever the VM's record said:
// a module installed since the last launch's read is built and named too,
// though its move wasn't asked about. Only a report for the modules image
// this start booted counts, and none while the VM has no DKMS. Nothing for
// a VM of another layout.
func (s kernels) after(ctx context.Context, t *target, agent string) error {
	if t.st.Layout != state.SlimLayout {
		return nil
	}
	k, err := kernel.Of(t.st)
	if err != nil {
		return err
	}
	moved := t.kernel.Changes()
	argv := []string{"sh", "-c", dkmsRead}
	if moved {
		argv = []string{"sh", "-c", dkmsReadFailed}
	}
	out := &guestOutput{max: failuresMax + 64}
	dctx, cancel := context.WithTimeout(ctx, dkmsWait)
	err = t.b.Exec(dctx, t.f.Name, argv, backend.ExecOpts{Agent: agent, Stdout: out})
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	word, failures, _ := strings.Cut(out.String(), "\n")
	if err == nil && (word == dkmsWord || word == noDKMSWord) && (word == dkmsWord) != k.DKMS {
		if err := t.st.Update(ctx, func(st *state.VM) error {
			k, err := kernel.Of(st)
			if err != nil {
				return err
			}
			k.DKMS = word == dkmsWord
			return kernel.Set(st, k)
		}); err != nil {
			return err
		}
	}
	// Only a report of this boot's modules, on a VM whose DKMS is there:
	// one a build for another kernel or set left, or one from before DKMS
	// went, names nothing.
	report, ok := strings.CutPrefix(failures, kmodFor+kmodKey(t.kernel.Boot)+"\n")
	if moved && ok && word != noDKMSWord && strings.TrimSpace(report) != "" {
		failures = report
		version := kernel.Version(s.Dirs, t.kernel.Boot.Bundle)
		if names := dkmsFailed(failures); len(names) > 0 {
			s.Warn(msg.KernelDkmsFailed(strings.Join(names, ", "), version, t.f.Name))
		} else {
			s.Warn(msg.KernelDkmsFailedUnnamed(version, t.f.Name))
		}
	}
	return nil
}

// dkmsModule is a line of dkms status that devvm-kmod wrote for a module
// it didn't build: "name/version, release, arch: state".
var dkmsModule = regexp.MustCompile(`^([A-Za-z0-9_.+-]{1,64}/[A-Za-z0-9_.+~:-]{1,64}), `)

// dkmsFailed is the modules, by name and version, that devvm-kmod's
// report, failures, names, in order, each once, at most 8: what a VM
// writes there is its own, so only what has a module's shape is taken.
func dkmsFailed(failures string) []string {
	var names []string
	for line := range strings.Lines(failures) {
		m := dkmsModule.FindStringSubmatch(line)
		if m == nil || slices.Contains(names, m[1]) {
			continue
		}
		if names = append(names, m[1]); len(names) == 8 {
			break
		}
	}
	return names
}
