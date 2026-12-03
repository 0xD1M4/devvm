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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/vmname"
)

// usage is devvm-basebuild's help.
const usage = `usage:
  devvm-basebuild key --snapshot TIME [--arch ARCH] [--kernel VERSION --busybox VERSION]
      prints the key of the root built at the snapshot of Ubuntu's archive of TIME (20261128T000000Z),
      or with --kernel, of the kernel bundle of that kernel package's VERSION and busybox-static's
  devvm-basebuild build --snapshot TIME --out DIR [--arch ARCH] [--runtime docker|podman] [--image REF] [--work DIR] [--tries N]
      builds the published base of ARCH (this machine's by default; the other under emulation) at TIME
      in a container of REF (scripts/base-builder.digest's), and writes its files and its index's
      entries (index-ARCH.json) to DIR; a build that Ubuntu's archive or its snapshot service didn't
      answer is tried again, up to N tries (1 by default), and it exits 75 or 76 when the last try
      wasn't answered either
  devvm-basebuild window --releases FILE [--tags FILE] [--waiting TAG]
      prints the release tags CI builds a base for, newest first, from --releases, GitHub's list of
      devvm's releases: the newest two that aren't prereleases, a newer prerelease, and the releases
      that wait for their base: each tag in --tags (one a word) newer than every published release,
      and TAG
  devvm-basebuild plan --recipes FILE --out DIR [--snapshot TIME] [--force | --resign | --withdraw KEY]
      decides whether CI builds a base, re-signs the published one, withdraws the root KEY from it
      (a maintainer's, which the co-signer signs only once devvm-cosign withdraw KEY asked it to)
      or does nothing, for the release
      tags FILE names (scripts/base-ci.sh recipes' lines), at TIME (the hour before now by default);
      writes the plan and the published index into DIR, a folder that doesn't exist yet, and prints
      the workflow's outputs, plan-sha256 among them, plan.json's SHA-256
  devvm-basebuild compare --plan DIR --plan-sha256 SUM --builds DIR
      checks that the two copies of each planned build gave the same files, once DIR's plan.json is
      SUM, the plan's printed plan-sha256
  devvm-basebuild index --plan DIR --plan-sha256 SUM --out DIR [--builds DIR]
      writes the index the plan's build or re-sign publishes into DIR, a folder that doesn't exist
      yet, with copies of the build's files that no published base holds yet, once the plan's
      plan.json is SUM and its published index checks out again with the base keys
  devvm-basebuild sign --index FILE
      signs FILE, an index, with CI's base key read from stdin, as CI's signature beside it
`

// Main runs devvm-basebuild with args, its progress and errors on
// stderr, and returns its exit code: 0, 1 for a failure, 2 for a usage
// error, and 75 or 76 for a build Ubuntu's archive or its snapshot
// service didn't answer (exitCode).
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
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
	if err := o.run(ctx, args[0], stdin, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "devvm-basebuild: %v\n", err)
		return exitCode(err)
	}
	return 0
}

// run runs cmd, its flags parsed.
func (o *opts) run(ctx context.Context, cmd string, stdin io.Reader, stdout io.Writer) error {
	switch cmd {
	case "key":
		key, err := o.env(paths.Dirs{}).RootKey(o.snapshot)
		if o.kernel != "" {
			var b image.Bundle
			b, err = image.NewBundle(assets.FS, o.kernel, o.arch, o.snapshot, o.busybox)
			key = b.Key()
		}
		if err == nil {
			_, err = fmt.Fprintln(stdout, key)
		}
		return err
	case "window":
		return o.printWindow(stdout)
	case "plan":
		return o.plan(ctx, stdout)
	case "compare":
		p, err := readPlanFile(o.planDir, o.planSum)
		if err != nil {
			return err
		}
		return compare(p, o.builds, o.log)
	case "index":
		return o.makeIndex()
	case "sign":
		o.ciKey = baseKeys()[minisign.CI]
		return o.sign(stdin)
	default:
		o.wait = retryWait
		return o.withTries(ctx, o.build)
	}
}

// opts is a run's flags, and where it reports.
type opts struct {
	snapshot, arch, out, runtime, image, work string
	// key's --kernel and --busybox: a kernel bundle's package version and
	// busybox-static's, whose bundle's key it prints in place of the root's.
	kernel, busybox string
	tries           int
	// window's, plan's, compare's, index's and sign's.
	releases, tags, waiting, recipes, planDir, builds, index string
	planSum                                                  string // plan.json's SHA-256, as the plan job gave it
	force, resign                                            bool
	withdraw                                                 string // plan's --withdraw: a root's key
	log                                                      io.Writer
	reporter                                                 *logReporter // the run's, on log

	// wait is how long a build waits before it's tried again: retryWait,
	// or none where a test leaves it unset.
	wait time.Duration
	// ciKey is the CI base key that sign's signature must check out with,
	// and keys the base keys index checks the plan's copy of the
	// published index with: devvm-basebuild's own, built in from
	// packaging/keys (baseKeys), when nil.
	ciKey string
	keys  map[minisign.Role]string
	// now, latest, pin and kernelAt are the plan's and the index's clock,
	// and how they read the published base and Ubuntu's snapshots: nil
	// for this machine's and the network's (planDefaults).
	now      func() time.Time
	latest   func(context.Context) (build.Fetched, error)
	pin      func(ctx context.Context, at string) (state.SnapshotPin, error)
	kernelAt func(ctx context.Context, at, arch string) (string, error)
}

// retryWait is how long a build that Ubuntu's archive or its snapshot
// service didn't answer waits before it's tried again.
const retryWait = time.Minute

// maxTries is the most tries a build's --tries asks for.
const maxTries = 5

// parse reads cmd's flags, each command's own, and checks them.
func parse(cmd string, args []string) (opts, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o := opts{tries: 1}
	switch cmd {
	case "key", "build":
		fs.StringVar(&o.snapshot, "snapshot", "", "")
		fs.StringVar(&o.arch, "arch", runtime.GOARCH, "")
		if cmd == "key" {
			fs.StringVar(&o.kernel, "kernel", "", "")
			fs.StringVar(&o.busybox, "busybox", "", "")
		}
		if cmd == "build" {
			fs.StringVar(&o.out, "out", "", "")
			fs.StringVar(&o.runtime, "runtime", "", "")
			fs.StringVar(&o.image, "image", "", "")
			fs.StringVar(&o.work, "work", "", "")
			fs.IntVar(&o.tries, "tries", 1, "")
		}
	case "window":
		fs.StringVar(&o.releases, "releases", "", "")
		fs.StringVar(&o.waiting, "waiting", "", "")
		fs.StringVar(&o.tags, "tags", "", "")
	case "plan":
		fs.StringVar(&o.recipes, "recipes", "", "")
		fs.StringVar(&o.out, "out", "", "")
		fs.StringVar(&o.snapshot, "snapshot", "", "")
		fs.BoolVar(&o.force, "force", false, "")
		fs.BoolVar(&o.resign, "resign", false, "")
		fs.StringVar(&o.withdraw, "withdraw", "", "")
	case "compare", "index":
		fs.StringVar(&o.planDir, "plan", "", "")
		fs.StringVar(&o.planSum, "plan-sha256", "", "")
		fs.StringVar(&o.builds, "builds", "", "")
		if cmd == "index" {
			fs.StringVar(&o.out, "out", "", "")
		}
	case "sign":
		fs.StringVar(&o.index, "index", "", "")
	default:
		return opts{}, fmt.Errorf("no command %q", cmd)
	}
	if err := fs.Parse(args); err != nil {
		return opts{}, err
	}
	if fs.NArg() > 0 {
		return opts{}, fmt.Errorf("%s takes no arguments: %q", cmd, fs.Args())
	}
	return o, o.check(cmd)
}

// check checks cmd's flags, as parse read them.
func (o opts) check(cmd string) error {
	switch cmd {
	case "key", "build":
		return o.checkBuild(cmd)
	case "window":
		if o.releases == "" {
			return errors.New("window needs --releases")
		}
	case "plan":
		switch {
		case o.recipes == "" || o.out == "":
			return errors.New("plan needs --recipes and --out")
		case o.force && o.resign, o.withdraw != "" && (o.force || o.resign):
			return errors.New("plan takes one of --force, --resign and --withdraw")
		case o.withdraw != "" && !image.IsKey(o.withdraw):
			return fmt.Errorf("--withdraw names a root's key, 12 hex digits, not %q", o.withdraw)
		case o.snapshot != "":
			return checkSnapshot(o.snapshot)
		}
	case "compare":
		if o.planDir == "" || o.planSum == "" || o.builds == "" {
			return errors.New("compare needs --plan, --plan-sha256 and --builds")
		}
		return checkSum(o.planSum)
	case "index":
		if o.planDir == "" || o.planSum == "" || o.out == "" {
			return errors.New("index needs --plan, --plan-sha256 and --out")
		}
		return checkSum(o.planSum)
	case "sign":
		if o.index == "" {
			return errors.New("sign needs --index")
		}
	}
	return nil
}

// checkBuild checks key's and build's flags.
func (o opts) checkBuild(cmd string) error {
	if o.arch != "arm64" && o.arch != "amd64" {
		return fmt.Errorf("--arch is arm64 or amd64, not %q", o.arch)
	}
	if err := checkSnapshot(o.snapshot); err != nil {
		return err
	}
	if cmd == "key" {
		if (o.kernel == "") != (o.busybox == "") {
			return errors.New("key takes --kernel and --busybox together, or neither")
		}
		return nil
	}
	switch {
	case o.out == "":
		return errors.New("build needs --out")
	case o.runtime != "" && o.runtime != "docker" && o.runtime != "podman":
		return fmt.Errorf("--runtime is docker or podman, not %q", o.runtime)
	case o.image != "" && !imageRef.MatchString(o.image):
		return fmt.Errorf("--image names an image by its digest (name@sha256:…), not %q", o.image)
	case o.tries < 1 || o.tries > maxTries:
		return fmt.Errorf("--tries is 1 to %d, not %d", maxTries, o.tries)
	}
	return nil
}

// checkSum checks a --plan-sha256, a SHA-256 in hex.
func checkSum(sum string) error {
	if len(sum) != sha256.Size*2 || strings.Trim(sum, "0123456789abcdef") != "" {
		return fmt.Errorf("--plan-sha256 is a SHA-256, in hex, not %q", sum)
	}
	return nil
}

// checkSnapshot checks a --snapshot, a snapshot's time.
func checkSnapshot(at string) error {
	if _, err := ubuntu.ParseSnapshotTime(at); err != nil {
		return fmt.Errorf("--snapshot is a snapshot's time, such as 20261128T000000Z: %q", at)
	}
	return nil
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

// withTries runs build, a build into o.out, up to o.tries times while it
// fails as unreachable (exitCode 75 or 76), emptying o.out and waiting
// o.wait before each try after the first: Ubuntu's archive and its
// snapshot service reset connections now and then, and a build that
// reached neither failed for no fault of its recipe's. Any other failure
// ends it at once.
func (o opts) withTries(ctx context.Context, build func(context.Context) error) error {
	for try := 1; ; try++ {
		err := build(ctx)
		if err == nil || exitCode(err) == 1 || try >= o.tries {
			return err
		}
		o.logf("try %d of %d failed, as Ubuntu's archive or its snapshot service didn't answer: %v; trying again in %s", try, o.tries, err, o.wait)
		if err := emptied(o.out); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(o.wait):
		}
	}
}

// emptied deletes everything in the folder dir, which stays; nothing
// when there's no dir.
func emptied(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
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
