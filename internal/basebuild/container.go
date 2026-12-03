package basebuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// sudoPath is the PATH a step gets, as sudo gives it to a Lima build
// VM's steps on Ubuntu (its secure_path).
const sudoPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/snap/bin"

// stepEnv is env's command that gives each command in the container its
// whole environment, as sudo leaves root's in a Lima build VM: nothing of
// the container's own.
func stepEnv() []string {
	return []string{"env", "-i", "PATH=" + sudoPath, "HOME=/root", "USER=root", "LOGNAME=root", "SHELL=/bin/bash"}
}

// prepare readies the container for the recipe, as Ubuntu's cloud image
// is for a build VM: the image's own apt settings out, as they drop every
// downloaded package (docker-clean), which apt.sh end records, and keep
// the package lists compressed (docker-gzip-indexes), which it gives back
// as they're signed; and Ubuntu's CAs, which the cloud image has and the
// snapshot service's HTTPS needs. They're the builder's alone: no step
// copies them into the root, which installs its own.
const prepare = "rm -f /etc/apt/apt.conf.d/docker-* && apt-get update -q && apt-get install -q -y --no-install-recommends ca-certificates"

// imageRef is a container image named by its digest, as
// scripts/base-builder.digest names it: a tag alone, which can move, or
// anything docker would read as a flag, isn't one.
var imageRef = regexp.MustCompile(`^[a-z0-9][a-z0-9./_-]*(:[A-Za-z0-9_.-]+)?@sha256:[0-9a-f]{64}$`)

// Container is a build's container (backend.Steps), of Image, for Arch,
// run by Runtime (docker or podman) under Name, --privileged, as
// mmdebstrap's root mode and build.sh enter's mounts need. Every command
// runs in it as root, its output to Log.
type Container struct {
	Runtime string    // docker or podman
	Image   string    // the image, by its digest (scripts/base-builder.digest)
	Arch    string    // arm64, amd64: another than this machine's runs under emulation
	Name    vmname.VM // the container's name: an image build VM's, which messages name
	Logs    io.Writer // where each command's output goes
}

// Start starts the container, idle until Stop, and readies it (prepare):
// a readying that exits with a failure, its run not ended, is
// unreachable, as its downloads from Ubuntu's archive are what most often
// fail it, and another try costs only time.
func (c *Container) Start(ctx context.Context) error {
	if !imageRef.MatchString(c.Image) {
		return fmt.Errorf("the build's image isn't named by its digest: %q", c.Image)
	}
	// Labelled, so one that a killed run left can be found and deleted.
	if err := c.run(ctx, nil, nil, "run", "-d", "--privileged", "--platform", "linux/"+c.Arch, "--name", string(c.Name),
		"--label", "devvm-basebuild=1", "--hostname", "devvm-build", c.Image, "sleep", "infinity"); err != nil {
		return fmt.Errorf("starting the build's container: %w", err)
	}
	err := c.Exec(ctx, []string{"sh", "-c", prepare}, backend.ExecOpts{})
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && ctx.Err() == nil:
		return &unreachableError{code: backend.ExitUnreachable, err: fmt.Errorf("readying the build's container: %w", err)}
	}
	return fmt.Errorf("readying the build's container: %w", err)
}

// An unreachableError is a build that failed as Ubuntu's archive, or its
// snapshot service, didn't answer, which another try may get through:
// code is the exit code that says which (backend.ExitUnreachable,
// backend.ExitSnapshotUnreachable), and devvm-basebuild's own.
type unreachableError struct {
	code int
	err  error
}

func (e *unreachableError) Error() string { return e.err.Error() }
func (e *unreachableError) Unwrap() error { return e.err }

// exitCode is devvm-basebuild's exit code for err: 0 for none, an
// unreachableError's code, backend.ExitSnapshotUnreachable for a
// snapshot that couldn't be pinned, as the service didn't answer
// (snapshot_unreachable), and 1 for any other.
func exitCode(err error) int {
	var u *unreachableError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &u):
		return u.code
	case msg.IDOf(err) == "snapshot_unreachable":
		return backend.ExitSnapshotUnreachable
	}
	return 1
}

// unreachable is err, a step's failure, as an unreachableError when the
// step exited saying it reached none of what it downloads from, or, for
// slim/build.sh's own steps outside the root, not Ubuntu's snapshot
// service, as Lima's build reads those exits; err otherwise.
func unreachable(s image.Step, err error) error {
	var e *exec.ExitError
	if !errors.As(err, &e) {
		return err
	}
	switch {
	case e.ExitCode() == backend.ExitUnreachable,
		e.ExitCode() == backend.ExitSnapshotUnreachable && s.Name == backend.SlimBuildScript && s.Chroot == "":
		return &unreachableError{code: e.ExitCode(), err: err}
	}
	return err
}

// Stop deletes the container, whatever it holds, killing it at once:
// its sleep, the container's first process, ignores a stop's TERM.
func (c *Container) Stop(ctx context.Context) error {
	args := []string{"rm", "-f", string(c.Name)}
	if filepath.Base(c.Runtime) == "podman" {
		args = []string{"rm", "-f", "-t", "0", string(c.Name)}
	}
	return c.run(ctx, nil, nil, args...)
}

// Step runs a recipe's step as root in the container, or in a chroot of
// its Chroot with the root's /etc/skel as its home, as Lima's build VM
// runs it; a container has no user of its own to run another as.
func (c *Container) Step(ctx context.Context, s image.Step, env []byte) error {
	argv := []string{"bash", "-s"}
	switch {
	case s.Chroot != "":
		argv = []string{"chroot", s.Chroot, "/usr/bin/env", "HOME=/etc/skel", "USER=root", "LOGNAME=root", "bash", "-s"}
	case !s.Root:
		return fmt.Errorf("%s runs as a user, which a base's build in a container has none of", s.Name)
	}
	if len(s.Args) > 0 {
		argv = slices.Concat(argv, []string{"--"}, s.Args)
	}
	if err := c.exec(ctx, argv, strings.NewReader(string(env)+string(s.Data)), nil); err != nil {
		return unreachable(s, fmt.Errorf("%s %s: %w", s.Name, strings.Join(s.Args, " "), err))
	}
	return nil
}

// Script runs a build's own script to sh as root; an empty one isn't run.
func (c *Container) Script(ctx context.Context, s backend.Script, _ bool) error {
	if len(s.Data) == 0 {
		return nil
	}
	return c.exec(ctx, []string{"sh", "-s"}, strings.NewReader(string(s.Data)), nil)
}

// In runs a build's own root script to sh as root in a chroot of dir; an
// empty one isn't run.
func (c *Container) In(ctx context.Context, s backend.Script, dir string) error {
	if len(s.Data) == 0 {
		return nil
	}
	return c.exec(ctx, []string{"chroot", dir, "sh", "-s"}, strings.NewReader(string(s.Data)), nil)
}

// Exec runs argv as root, a sudo before it dropped, with o's input and
// output; its errors go to the log, whatever o asks.
func (c *Container) Exec(ctx context.Context, argv []string, o backend.ExecOpts) error {
	if len(argv) > 0 && argv[0] == "sudo" {
		argv = argv[1:]
	}
	return c.exec(ctx, argv, o.Stdin, o.Stdout)
}

// Log is where each command's output goes.
func (c *Container) Log() io.Writer { return c.Logs }

// VM is the container's name.
func (c *Container) VM() vmname.VM { return c.Name }

// exec runs argv in the container, from /, with stepEnv's environment,
// in on its input and its output to out, or the log.
func (c *Container) exec(ctx context.Context, argv []string, in io.Reader, out io.Writer) error {
	args := slices.Concat([]string{"exec", "-i", "-w", "/", string(c.Name)}, stepEnv(), argv)
	return c.run(ctx, in, out, args...)
}

// run runs the container's runtime with args, in on its input, its output
// to out or the log, its errors to the log.
func (c *Container) run(ctx context.Context, in io.Reader, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, c.Runtime, args...) //nolint:gosec // G204: docker or podman, which the base's builder runs
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, c.Logs
	// Once ctx ends, a child that still holds the output pipes is waited
	// for no longer than this.
	cmd.WaitDelay = 10 * time.Second
	if out == nil {
		cmd.Stdout = c.Logs
	}
	return cmd.Run()
}
