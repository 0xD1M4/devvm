package vm

import (
	"context"
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/state"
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
// (fullFor). Zero when neither bundle is known, so it keeps the one it
// has.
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
		if err != nil {
			return kernel.Boot{}, nil //nolint:nilerr // an image without a record names no kernel: it keeps its own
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
	return b, nil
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
// when its bundle lacks it (build.Builds.FullSet). Nothing for a running
// VM or one of another layout.
func (s kernels) move(ctx context.Context, t *target) error {
	t.kernel = kernel.Move{}
	if t.st.Layout != state.SlimLayout || t.in.Status == backend.StatusRunning {
		return nil
	}
	if err := s.choose(t); err != nil {
		return err
	}
	if !t.kernel.Boot.Full {
		return nil
	}
	return (build.Builds{Env: s.Builder(t.b, "")}).FullSet(ctx, t.kernel.Boot.Bundle)
}

// choose is move's decision, its question included.
func (s kernels) choose(t *target) error {
	k, err := kernel.Of(t.st)
	if err != nil {
		return err
	}
	want, err := s.want(t)
	if err != nil {
		return err
	}
	if want.IsZero() {
		t.kernel = kernel.Move{Boot: k.Boot}
		return nil
	}
	m := kernel.Decide(k, want)
	vm := t.f.Name
	version := kernel.Version(s.Dirs, m.Boot.Bundle)
	from := kernel.Version(s.Dirs, m.From.Bundle)
	sameBundle := m.Boot.Bundle == m.From.Bundle
	var q msg.M
	switch {
	case m.Ask == kernel.AskFailed:
		q = msg.KernelRetry(from, version, vm)
	case m.Ask == kernel.AskDKMS && sameBundle:
		q = msg.KernelModulesMove(version, vm)
	case m.Ask == kernel.AskDKMS:
		q = msg.KernelMove(from, version, vm)
	}
	if q.ID() != "" {
		yes, err := s.Ask(q.RefusedWith(msg.KernelMoveRefused(version, vm)))
		if r, ok := errors.AsType[*msg.Refusal](err); ok {
			s.Warn(r.Msg)
		} else if err != nil {
			return err
		} else if !yes {
			s.Warn(msg.KernelKept(from, version, vm))
		}
		if !yes {
			t.kernel = m.Stay()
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

// kernelWant is the kernel t's start asks its backend for: the one
// move chose, its DKMS modules built as it boots when it moves one
// that has them.
func kernelWant(t *target) backend.Kernel {
	if t.kernel.Boot.IsZero() {
		return backend.Kernel{}
	}
	k, _ := kernel.Of(t.st)
	return backend.Kernel{Bundle: t.kernel.Boot.Bundle, Full: t.kernel.Boot.Full, Rebuild: k.DKMS && t.kernel.Moves()}
}

// booted records that t's VM booted the kernel its start asked for:
// the one it had becomes its previous. Nothing when none was asked for.
func (s kernels) booted(ctx context.Context, t *target) error {
	if t.kernel.Boot.IsZero() {
		return nil
	}
	return t.st.Update(ctx, func(st *state.VM) error {
		k, err := kernel.Of(st)
		if err != nil {
			return err
		}
		return kernel.Set(st, k.Booted(t.kernel.Boot))
	})
}

// fallBack is a start's answer to a start of t's VM that didn't boot it
// (backend.ErrNoBoot), why saying why: when that start moved the VM to
// another kernel, the kernel is recorded as failed, so the next start
// asks before it tries it again, and devvm says why it didn't boot and
// that it starts the VM on the kernel it had, which t.kernel then is. It
// reports whether to start again.
func (s kernels) fallBack(ctx context.Context, t *target, why msg.M) (bool, error) {
	back, ok := t.kernel.FallBack()
	if !ok {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	failed := t.kernel.Boot
	if uerr := t.st.Update(ctx, func(st *state.VM) error {
		k, err := kernel.Of(st)
		if err != nil {
			return err
		}
		k.Failed = failed
		return kernel.Set(st, k)
	}); uerr != nil {
		return false, uerr
	}
	if why.ID() != "" {
		s.Warn(why)
	}
	s.Warn(msg.KernelFellBack(kernel.Version(s.Dirs, back.Boot.Bundle), kernel.Version(s.Dirs, failed.Bundle), t.f.Name))
	t.kernel = back
	return true, nil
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

// after reads, once t's slim VM runs, whether it has DKMS modules,
// within dkmsWait, and records it, so its next move to another kernel is
// asked about; a list that failed or didn't answer changes nothing. When
// this start moved a VM that has them, it says which modules weren't
// built for its new kernel, from what devvm-kmod wrote. Nothing for a VM
// of another layout.
func (s kernels) after(ctx context.Context, t *target, agent string) error {
	if t.st.Layout != state.SlimLayout {
		return nil
	}
	k, err := kernel.Of(t.st)
	if err != nil {
		return err
	}
	moved := k.DKMS && t.kernel.Moves()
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
	if moved && strings.TrimSpace(failures) != "" {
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
