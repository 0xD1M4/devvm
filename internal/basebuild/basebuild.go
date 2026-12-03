// Package basebuild is devvm-basebuild: the published slim base, built
// by CI and the co-signer in a container of a pinned image where devvm
// builds one in a Lima VM, from the same recipe and through the same
// checks (internal/build's BaseBuild). It writes what's published of one
// architecture's base: the root and its template, its kernel bundle and
// that bundle's full set of modules, each a file of devvm's own making
// whose bytes any builder gives again, the build's record, and the
// index's entries for them. Only cmd/devvm-basebuild runs it.
package basebuild

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/vmname"
)

// usage is devvm-basebuild's help.
const usage = `usage:
  devvm-basebuild key --snapshot TIME [--arch ARCH]
      prints the key of the root built at the snapshot of Ubuntu's archive of TIME (20261128T000000Z)
  devvm-basebuild build --snapshot TIME --out DIR [--arch ARCH] [--runtime docker|podman] [--image REF] [--work DIR]
      builds the published base of ARCH (this machine's by default; the other under emulation) at TIME
      in a container of REF (scripts/base-builder.digest's), and writes its files and its index's
      entries (index-ARCH.json) to DIR
`

// Main runs devvm-basebuild with args, its progress and errors on
// stderr, and returns its exit code: 0, 1 for a failure, 2 for a usage
// error.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	o, err := parse(args[0], args[1:])
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "devvm-basebuild: %v\n%s", err, usage)
		return 2
	}
	o.log = stderr
	o.reporter = newLogReporter(ctx, stderr)
	defer o.reporter.cleanUp(ctx)
	switch args[0] {
	case "key":
		key, err := o.env(paths.Dirs{}).RootKey(o.snapshot)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "devvm-basebuild: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, key)
		return 0
	default:
		if err := o.build(ctx); err != nil {
			_, _ = fmt.Fprintf(stderr, "devvm-basebuild: %v\n", err)
			return 1
		}
		return 0
	}
}

// opts is a run's flags, and where it reports.
type opts struct {
	snapshot, arch, out, runtime, image, work string
	log                                       io.Writer
	reporter                                  *logReporter // the run's, on log
}

// parse reads cmd's flags, checking each.
func parse(cmd string, args []string) (opts, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o opts
	fs.StringVar(&o.snapshot, "snapshot", "", "")
	fs.StringVar(&o.arch, "arch", runtime.GOARCH, "")
	if cmd == "build" {
		fs.StringVar(&o.out, "out", "", "")
		fs.StringVar(&o.runtime, "runtime", "", "")
		fs.StringVar(&o.image, "image", "", "")
		fs.StringVar(&o.work, "work", "", "")
	} else if cmd != "key" {
		return opts{}, fmt.Errorf("no command %q", cmd)
	}
	if err := fs.Parse(args); err != nil {
		return opts{}, err
	}
	switch {
	case fs.NArg() > 0:
		return opts{}, fmt.Errorf("%s takes no arguments: %q", cmd, fs.Args())
	case o.arch != "arm64" && o.arch != "amd64":
		return opts{}, fmt.Errorf("--arch is arm64 or amd64, not %q", o.arch)
	}
	if _, err := ubuntu.ParseSnapshotTime(o.snapshot); err != nil {
		return opts{}, fmt.Errorf("--snapshot is a snapshot's time, such as 20261128T000000Z: %q", o.snapshot)
	}
	if cmd == "build" {
		if o.out == "" {
			return opts{}, errors.New("build needs --out")
		}
		if o.runtime != "" && o.runtime != "docker" && o.runtime != "podman" {
			return opts{}, fmt.Errorf("--runtime is docker or podman, not %q", o.runtime)
		}
		if o.image != "" && !imageRef.MatchString(o.image) {
			return opts{}, fmt.Errorf("--image names an image by its digest (name@sha256:…), not %q", o.image)
		}
	}
	return o, nil
}

// env is the build's Env: devvm's own files, its folders d (a work
// folder of the build's), the architecture asked for and the run's
// Reporter, which writes every message and status line to the log.
func (o opts) env(d paths.Dirs) build.BaseBuild {
	return build.BaseBuild{Env: &build.Env{Dirs: d, Assets: assets.FS, Arch: o.arch, Reporter: o.reporter}}
}

// build builds the base and writes what's published of it to o.out: the
// root and its bundle in one container, the bundle's full set of modules
// in another, as devvm builds it apart, each packed (build.sh pack) and
// taken out, then the record and the index's entries.
func (o opts) build(ctx context.Context) error {
	if err := o.defaults(); err != nil {
		return err
	}
	work, err := os.MkdirTemp(o.work, "devvm-basebuild-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	if err := os.MkdirAll(o.out, 0o755); err != nil { //nolint:gosec // G301: what's published is public
		return err
	}
	// An empty folder, so nothing an earlier run left is taken for this
	// one's, before a build that takes half an hour.
	if entries, err := os.ReadDir(o.out); err != nil || len(entries) > 0 {
		return cmp.Or(err, fmt.Errorf("--out %s isn't empty", o.out))
	}
	b := o.env(paths.Dirs{Data: filepath.Join(work, "data"), Config: filepath.Join(work, "config")})
	start := time.Now()
	var root build.Root
	if err := o.inContainer(ctx, func(c *Container) error {
		if root, err = b.Root(ctx, c, o.snapshot); err != nil {
			return err
		}
		return packed(ctx, c, root.Key, o.out, []string{
			baseindex.FileName(baseindex.RoleBase, root.Key, o.arch), baseindex.FileName(baseindex.RoleKernel, root.Bundle, o.arch),
		})
	}); err != nil {
		return err
	}
	o.logf("the root %s and its bundle %s: %s", root.Key, root.Bundle, time.Since(start).Round(time.Second))
	start = time.Now()
	if err := o.inContainer(ctx, func(c *Container) error {
		bundle, err := b.Bundle(ctx, c, o.snapshot)
		if err != nil {
			return err
		}
		if bundle != root.Bundle {
			return fmt.Errorf("the full set's build made the bundle %s, not the root's %s", bundle, root.Bundle)
		}
		return packed(ctx, c, "", o.out, []string{
			baseindex.FileName(baseindex.RoleKernel, bundle, o.arch), baseindex.FileName(baseindex.RoleModulesFull, bundle, o.arch),
		})
	}); err != nil {
		return err
	}
	o.logf("the bundle's full set: %s", time.Since(start).Round(time.Second))
	return publish{dirs: b.Dirs, out: o.out, arch: o.arch, snapshot: o.snapshot}.write(root)
}

// defaults fills in the runtime (docker, else podman) and the image
// (scripts/base-builder.digest's, from the folder it runs in).
func (o *opts) defaults() error {
	if o.runtime == "" {
		for _, rt := range []string{"docker", "podman"} {
			if _, err := exec.LookPath(rt); err == nil {
				o.runtime = rt
				break
			}
		}
		if o.runtime == "" {
			return errors.New("no docker or podman to build in")
		}
	}
	if o.image != "" {
		return nil
	}
	data, err := safefile.Read(filepath.Join("scripts", "base-builder.digest"), 4<<10, safefile.Opts{})
	if err != nil {
		return fmt.Errorf("the builder's image: %w (run from devvm's repository, or give --image)", err)
	}
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !imageRef.MatchString(line) {
			return fmt.Errorf("scripts/base-builder.digest names an image by a tag, not its digest (name@sha256:…): %q", line)
		}
		o.image = line
		return nil
	}
	return errors.New("scripts/base-builder.digest names no image")
}

// inContainer runs f with a container of its own, deleted once f returns
// (on a context of its own, as ctx may have ended).
func (o opts) inContainer(ctx context.Context, f func(*Container) error) error {
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	name, err := vmname.Image(hex.EncodeToString(id[:]))
	if err != nil {
		return err
	}
	c := &Container{Runtime: o.runtime, Image: o.image, Arch: o.arch, Name: name, Logs: o.log}
	defer func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = c.Stop(stop)
	}()
	if err := c.Start(ctx); err != nil {
		return err
	}
	return f(c)
}

// logf writes a line of progress to the log.
func (o opts) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(o.log, "devvm-basebuild: "+format+"\n", a...)
}
