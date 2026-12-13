package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/shell"
	"github.com/devvmhq/devvm/internal/vmname"
)

// Steps runs an image's build's steps where it builds: Lima's build VM,
// through limactl shell, or devvm-basebuild's container, through docker
// or podman exec. RunSteps runs a recipe with it, so every builder runs
// the same steps in the same order with the same variables, and the
// packages and a slim base's files come back the same way (TakeOut).
type Steps interface {
	// Step runs a recipe's step: its script after env, fed on its
	// standard input to bash with its arguments, as the build's user, as
	// root, or as root in a chroot of its Chroot, its home the root's
	// /etc/skel.
	Step(ctx context.Context, s image.Step, env []byte) error
	// Script runs a build's own script, fed on its standard input to
	// bash as the build's user, or with root to sh as root: an empty
	// one isn't run.
	Script(ctx context.Context, s Script, root bool) error
	// In runs a build's own root script, fed to sh on its standard
	// input, as root in a chroot of dir: an empty one isn't run.
	In(ctx context.Context, s Script, dir string) error
	// Exec runs argv as the build's user, which may run sudo, with opts.
	Exec(ctx context.Context, argv []string, o ExecOpts) error
	// Log is where what a step's failure left is written: the run log.
	Log() io.Writer
	// VM is the build's VM, or the container in its place, by the name
	// its messages give it.
	VM() vmname.VM
}

// Around is what a builder puts around a recipe's steps besides the
// user's CAs (ImageSpec's Trust): sudo told to keep the build's proxy, and
// taken out again (On, Off), and the variables each step gets after the
// CAs' (Env). None for a builder without a proxy.
type Around struct {
	On, Off Script
	Env     []byte
}

// RunSteps runs spec's steps with r, in order: the user's CAs added and
// sudo told to keep the build's proxy (around's On) as root, base's
// packages sent (SendPackages), spec's recipe as it is, each step after
// the CAs' and around's variables and a slim base's own (rootExports),
// then the packages taken back (TakePackages) and the CAs and sudo's
// proxy taken out again. A step in a slim base's root gets the CAs and
// sudo's proxy in that root, added before it and taken out after it, so
// the root keeps neither. A slim layer's seal (LayerSeal), its last
// step, runs once both are out of the build, with none of its variables,
// as it checks that the layer's disk keeps neither.
func RunSteps(ctx context.Context, r Steps, spec ImageSpec, around Around) error {
	for _, s := range []Script{spec.Trust.Add, around.On} {
		if err := r.Script(ctx, s, true); err != nil {
			return err
		}
	}
	if err := SendPackages(ctx, r, spec.Packages); err != nil {
		return err
	}
	env := slices.Concat(spec.Trust.Env, around.Env, rootExports(spec))
	steps := spec.Recipe.Steps
	var seal []image.Step
	if n := len(steps); n > 0 && LayerSeal(steps[n-1]) {
		steps, seal = steps[:n-1], steps[n-1:]
	}
	for _, s := range steps {
		if s.Chroot == "" {
			if err := r.Step(ctx, s, env); err != nil {
				return err
			}
			continue
		}
		for _, sc := range []Script{spec.Trust.Add, around.On} {
			if err := r.In(ctx, sc, s.Chroot); err != nil {
				return err
			}
		}
		if err := r.Step(ctx, s, env); err != nil {
			return err
		}
		for _, sc := range []Script{around.Off, spec.Trust.Remove} {
			if err := r.In(ctx, sc, s.Chroot); err != nil {
				return err
			}
		}
	}
	if err := TakePackages(ctx, r, spec.Packages); err != nil {
		return err
	}
	for _, s := range []Script{around.Off, spec.Trust.Remove} {
		if err := r.Script(ctx, s, true); err != nil {
			return err
		}
	}
	for _, s := range seal {
		if err := r.Step(ctx, s, nil); err != nil {
			return err
		}
	}
	return nil
}

// rootExports are a slim base's build's own variables, which each step
// gets before its script: its root's key, which the root's devvm/base-key
// holds (assets/slim/build.sh image). Nothing for any other build, a
// kernel bundle's alone among them.
func rootExports(spec ImageSpec) []byte {
	if spec.Root == "" {
		return nil
	}
	return []byte("export DEVVM_ROOT_KEY=" + spec.Root + "; ")
}

// SendPackages unpacks what p.Send writes into the build's PackagesDir,
// as root, emptied first: before the recipe's steps. Nothing without p's
// Send.
func SendPackages(ctx context.Context, r Steps, p *Packages) error {
	if p == nil || p.Send == nil {
		return nil
	}
	d := shell.Quote(PackagesDir)
	pr, pw := io.Pipe()
	sent := make(chan error, 1)
	go func() {
		err := p.Send(pw)
		_ = pw.CloseWithError(err)
		sent <- err
	}()
	err := r.Exec(ctx, []string{"sudo", "sh", "-c", "rm -rf " + d + " && mkdir -p " + d + " && tar -x -C " + d}, ExecOpts{Stdin: pr})
	_ = pr.CloseWithError(errors.New("the build stopped reading its packages"))
	if serr := <-sent; serr != nil {
		return serr
	}
	if err != nil {
		return msg.PackagesSendFailed(r.VM()).Because(err)
	}
	return nil
}

// TakePackages hands p.Take a tar stream of the build's PackagesDir/out,
// made as root, then deletes PackagesDir: after the recipe's steps, so
// the image keeps none of it. Nothing without p.
func TakePackages(ctx context.Context, r Steps, p *Packages) error {
	if p == nil {
		return nil
	}
	d := shell.Quote(PackagesDir)
	if p.Take != nil {
		if err := TakeOut(ctx, r, []string{"sudo", "sh", "-c", "mkdir -p " + d + "/out && tar -c -C " + d + "/out ."}, p.Take, msg.PackagesTakeFailed(r.VM())); err != nil {
			return err
		}
	}
	if err := r.Exec(ctx, []string{"sudo", "rm", "-rf", PackagesDir}, ExecOpts{}); err != nil {
		return msg.PackagesTakeFailed(r.VM()).Because(err)
	}
	return nil
}

// TakeSlim hands s.Take a tar stream of the build's out/, made as root
// (assets/slim/build.sh out), the template in it sparse.
func TakeSlim(ctx context.Context, r Steps, s *Slim) (SlimFiles, error) {
	var files SlimFiles
	err := TakeOut(ctx, r, []string{"sudo", "bash", path.Join(SlimDir, "files", "build.sh"), "out"},
		func(rd io.Reader) error {
			var err error
			files, err = s.Take(rd)
			return err
		}, msg.SlimTakeFailed(r.VM()))
	return files, err
}

// takeDrain is how long take may still read the command's output once
// the command has ended, and how long what take leaves unread is drained
// once it returns without refusing: what's left then is what the pipe
// holds, but a child the command left behind, such as limactl shell's
// ssh, can hold the pipe open, or the VM can go on writing past its tar's
// end, and the take ends at most this long after.
const takeDrain = time.Minute

// TakeOut hands take the standard output of argv, a command of the
// build's that writes a tar stream of what it gives back: failed when the
// command fails, and take's own error when it refuses what came back,
// which wins when take refused while the command still ran, because
// closing the pipe on a refusal fails the command. The output goes
// through an OS pipe, which the command writes itself, so it waits for
// take however slowly take writes and checks the files. An
// io.Pipe would leave exec copying into it, and the backend's grace for a
// command's output after it ends (Lima's Exec gives a second) would cut a
// slow take's last bytes off.
func TakeOut(ctx context.Context, r Steps, argv []string, take func(io.Reader) error, failed msg.M) error {
	return takeOut(ctx, r, argv, take, failed, takeDrain)
}

// takeOut is TakeOut, with drain for takeDrain. The read end's deadline
// only ever moves closer: drain after the command ends, drain after take
// returns, and now once ctx ends, so an interrupted build stops reading
// at once though a child of the command still writes. A refusal closes
// the read end at once.
func takeOut(ctx context.Context, r Steps, argv []string, take func(io.Reader) error, failed msg.M, drain time.Duration) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return failed.Because(err)
	}
	defer func() { _ = pr.Close() }()
	var mu sync.Mutex
	var deadline time.Time
	until := func(at time.Time) {
		mu.Lock()
		defer mu.Unlock()
		if deadline.IsZero() || at.Before(deadline) {
			deadline = at
			_ = pr.SetReadDeadline(at)
		}
	}
	stop := context.AfterFunc(ctx, func() { until(time.Now()) })
	defer stop()
	taken := make(chan error, 1)
	var refused atomic.Bool
	go func() {
		err := take(pr)
		if err != nil {
			// Nothing of a refused stream is used, so the read end closes
			// at once, and a VM still writing gets a broken pipe, which
			// ends its command. A refusal before the command ended is
			// what failed it, unless ctx ended first.
			refused.Store(ctx.Err() == nil)
			_ = pr.Close()
			taken <- err
			return
		}
		// What's left unread is drained, so the build's tar ends, for at
		// most drain: then the read end closes, as above.
		until(time.Now().Add(drain))
		_, _ = io.Copy(io.Discard, pr)
		_ = pr.Close()
		taken <- nil
	}()
	// The tar's own error output goes to the run log, and so does either
	// side's failure.
	err = r.Exec(ctx, argv, ExecOpts{Stdout: pw, Stderr: r.Log()})
	// Read before pw closes: a take still reading gets its end only then,
	// so a refusal of a tar cut short, which the command's own failure
	// explains, is never early. That holds because Exec never closes the
	// Stdout it's given or hands it to a copier that does, so pw stays
	// open until here.
	early := refused.Load()
	_ = pw.Close()
	until(time.Now().Add(drain))
	terr := <-taken
	if err != nil || terr != nil {
		_, _ = fmt.Fprintf(r.Log(), "taking what the build gave back out of %s: the VM's tar: %v; reading it: %v\n", r.VM(), err, terr)
	}
	if err != nil && !early {
		return failed.Because(err)
	}
	return terr
}
