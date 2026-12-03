package basebuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
)

// Each command's flags are checked before anything runs: a snapshot's
// time, an architecture of the two, a runtime of the two, build's --out,
// and nothing else.
func TestParse(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		cmd  string
		args []string
		bad  string // "" for none
	}{
		{"key", []string{"--snapshot", "20261128T000000Z"}, ""},
		{"key", []string{"--snapshot", "20261128T000000Z", "--arch", "amd64"}, ""},
		{"build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--runtime", "podman"}, ""},
		{"key", []string{"--snapshot", "2026-11-28"}, "snapshot's time"},
		{"key", nil, "snapshot's time"},
		{"key", []string{"--snapshot", "20261128T000000Z", "--arch", "riscv64"}, "arm64 or amd64"},
		{"key", []string{"--snapshot", "20261128T000000Z", "--out", "o"}, "not defined"},
		{"key", []string{"--snapshot", "20261128T000000Z", "extra"}, "no arguments"},
		{"key", []string{"--snapshot", "20261128T000000Z", "--kernel", "7.0.0-44.44", "--busybox", "1:1.37.0-6ubuntu1"}, ""},
		{"key", []string{"--snapshot", "20261128T000000Z", "--kernel", "7.0.0-44.44"}, "together"},
		{"build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--kernel", "7.0.0-44.44"}, "not defined"},
		{"build", []string{"--snapshot", "20261128T000000Z"}, "needs --out"},
		{"build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--runtime", "lima"}, "docker or podman"},
		{"build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--tries", "3"}, ""},
		{"build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--tries", "0"}, "1 to 5"},
		{"build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--tries", "9"}, "1 to 5"},
		{"window", []string{"--releases", "r.json"}, ""},
		{"window", []string{"--releases", "r.json", "--waiting", "v0.2.1"}, ""},
		{"window", []string{"--releases", "r.json", "--tags", "t"}, ""},
		{"window", nil, "needs --releases"},
		{"window", []string{"--releases", "r.json", "--snapshot", "20261128T000000Z"}, "not defined"},
		{"plan", []string{"--recipes", "r", "--out", "o"}, ""},
		{"plan", []string{"--recipes", "r", "--out", "o", "--force"}, ""},
		{"plan", []string{"--recipes", "r", "--out", "o", "--resign", "--snapshot", "20261128T000000Z"}, ""},
		{"plan", []string{"--recipes", "r", "--out", "o", "--resign", "--force"}, "one of"},
		{"plan", []string{"--recipes", "r", "--out", "o", "--withdraw", "0123456789ab"}, ""},
		{"plan", []string{"--recipes", "r", "--out", "o", "--withdraw", "0123456789ab", "--resign"}, "one of"},
		{"plan", []string{"--recipes", "r", "--out", "o", "--withdraw", "root"}, "12 hex digits"},
		{"plan", []string{"--out", "o"}, "needs --recipes and --out"},
		{"plan", []string{"--recipes", "r", "--out", "o", "--snapshot", "x"}, "snapshot's time"},
		{"compare", []string{"--plan", "p", "--plan-sha256", sum, "--builds", "b"}, ""},
		{"compare", []string{"--plan", "p", "--plan-sha256", sum}, "needs --plan, --plan-sha256 and --builds"},
		{"compare", []string{"--plan", "p", "--builds", "b"}, "needs --plan, --plan-sha256 and --builds"},
		{"index", []string{"--plan", "p", "--plan-sha256", sum, "--builds", "b", "--out", "o"}, ""},
		{"index", []string{"--plan", "p", "--plan-sha256", sum, "--out", "o"}, ""},
		{"index", []string{"--plan", "p", "--plan-sha256", sum, "--builds", "b"}, "needs --plan, --plan-sha256 and --out"},
		{"index", []string{"--plan", "p", "--plan-sha256", "abc", "--out", "o"}, "a SHA-256"},
		{"sign", []string{"--index", "i"}, ""},
		{"sign", nil, "needs --index"},
		{"publish", nil, "no command"},
	} {
		_, err := parse(c.cmd, c.args)
		if (err == nil) != (c.bad == "") || err != nil && !strings.Contains(err.Error(), c.bad) {
			t.Errorf("%s %q: %v, want %q", c.cmd, c.args, err, c.bad)
		}
	}
}

// devvm-basebuild key prints the root's key, which an Env of devvm's
// own files works out alike; a usage error exits 2.
func TestMainKey(t *testing.T) {
	var out, errs bytes.Buffer
	if code := Main(t.Context(), []string{"key", "--snapshot", "20261128T000000Z", "--arch", "arm64"}, nil, &out, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	o := opts{arch: "arm64", log: &errs, reporter: newLogReporter(t.Context(), &errs)}
	want, err := o.env(paths.Dirs{}).RootKey("20261128T000000Z")
	if err != nil || strings.TrimSpace(out.String()) != want || !image.IsKey(want) {
		t.Errorf("printed %q, want %q, %v", out.String(), want, err)
	}
	// With --kernel and --busybox, the bundle's key, as devvm works it
	// out from devvm's own copies of the bundle's files.
	out.Reset()
	args := []string{"key", "--snapshot", "20261128T000000Z", "--arch", "arm64", "--kernel", "7.0.0-44.44", "--busybox", "1:1.37.0-6ubuntu1"}
	if code := Main(t.Context(), args, nil, &out, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	b, err := image.NewBundle(assets.FS, "7.0.0-44.44", "arm64", "20261128T000000Z", "1:1.37.0-6ubuntu1")
	if err != nil || strings.TrimSpace(out.String()) != b.Key() || b.Key() == want {
		t.Errorf("the bundle's key: printed %q, want %q, %v", out.String(), b.Key(), err)
	}
	o.arch = "amd64"
	if other, err := o.env(paths.Dirs{}).RootKey("20261128T000000Z"); err != nil || other == want {
		t.Errorf("amd64's key %q, arm64's %q, %v", other, want, err)
	}
	for _, args := range [][]string{nil, {"key"}, {"nope"}} {
		if code := Main(t.Context(), args, nil, &out, &errs); code != 2 {
			t.Errorf("%q: exit %d", args, code)
		}
	}
}

// devvm-basebuild build refuses an --out that isn't empty before it
// starts any container, so nothing an earlier run left is taken for this
// one's.
func TestBuildRefusesFullOut(t *testing.T) {
	rt, calls := fakeRuntime(t, "docker")
	t.Setenv("PATH", filepath.Dir(rt))
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "base-0123456789ab-arm64.tar.gz"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{
		"build", "--snapshot", "20261128T000000Z", "--out", out, "--runtime", "docker", "--work", t.TempDir(),
		"--image", "docker.io/library/ubuntu@sha256:" + strings.Repeat("a", 64),
	}
	if code := Main(t.Context(), args, nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "isn't empty") {
		t.Errorf("exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Errorf("the runtime ran: %v", err)
	}
}

// A build's container is started, readied, given to its work and deleted
// once that's done, even when the work fails, as the run's context ends.
func TestInContainer(t *testing.T) {
	rt, calls := fakeRuntime(t, "podman")
	ctx, cancel := context.WithCancel(t.Context())
	o := opts{runtime: rt, image: "docker.io/library/ubuntu@sha256:" + strings.Repeat("a", 64), arch: "amd64", log: &bytes.Buffer{}}
	var name string
	failed := errors.New("the work failed")
	err := o.inContainer(ctx, func(c *Container) error {
		name = string(c.Name)
		cancel()
		return failed
	})
	if !errors.Is(err, failed) || !strings.HasPrefix(name, "devvm-img-") {
		t.Fatalf("%v, in %q", err, name)
	}
	data, err := os.ReadFile(calls) //nolint:gosec // G304: the test's own log
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if !strings.HasPrefix(lines[0], "run -d --privileged --platform linux/amd64 --name "+name+" ") ||
		lines[len(lines)-1] != "rm -f -t 0 "+name {
		t.Errorf("the runtime's calls:\n%s", data)
	}
}

// The runtime is docker, else podman, from PATH, and the image is the
// first line of scripts/base-builder.digest that isn't a comment, which
// must name it by its digest; a run outside devvm's repository, a file
// of comments and a tag are refused, naming what to do.
func TestDefaults(t *testing.T) {
	ref := "docker.io/library/ubuntu:26.04@sha256:" + strings.Repeat("b", 64)
	for _, c := range []struct {
		name, file string // file "" for none
		want, bad  string
	}{
		{"the digest", "# the image\n\n" + ref + "\n", ref, ""},
		{"no file", "", "", "run from devvm's repository, or give --image"},
		{"comments alone", "# the image\n#\n", "", "names no image"},
		{"a tag", "docker.io/library/ubuntu:26.04\n", "", "by a tag, not its digest"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.file != "" {
				if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "scripts", "base-builder.digest"), []byte(c.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)
			o := opts{runtime: "podman"}
			err := o.defaults()
			if (err == nil) != (c.bad == "") || err != nil && !strings.Contains(err.Error(), c.bad) || o.image != c.want {
				t.Errorf("image %q, %v; want %q, %q", o.image, err, c.want, c.bad)
			}
		})
	}
	for _, c := range []struct {
		on   []string // the runtimes on PATH
		want string
	}{{[]string{"docker", "podman"}, "docker"}, {[]string{"podman"}, "podman"}, {nil, ""}} {
		bin := t.TempDir()
		for _, name := range c.on {
			if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // G306: a fake command, which must run
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", bin)
		o := opts{image: ref}
		if err := o.defaults(); o.runtime != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%q on PATH: %q, %v", c.on, o.runtime, err)
		}
	}
}

// devvm-basebuild's Reporter writes every message, each status line with
// its time once it stops and each logged command with its output to the
// log, refuses each question, as no terminal asks it, and runs the
// cleanups kept, the newest first, when the run ends, but none removed.
func TestLogReporter(t *testing.T) {
	var log bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	r := newLogReporter(ctx, &log)
	r.Info(msg.SnapshotPinned("20261128T000000Z"))
	r.Warn(msg.NothingChanged())
	stop := r.Status(msg.CheckingImage("base"))
	stop()
	stop()
	if err := r.LoggedCmd(ctx, msg.CheckingImage("base"), exec.CommandContext(ctx, "echo", "out")); err != nil {
		t.Fatal(err)
	}
	q := msg.Continue().AnsweredBy("--force")
	if _, err := r.Confirm(q); err == nil {
		t.Error("a question was answered")
	}
	if _, err := r.Ask(q); err == nil {
		t.Error("a question was answered")
	}
	if _, err := r.Answer(q); err == nil || r.CanPick() {
		t.Error("a question was answered")
	}
	if r.LogWriter() != &log || r.Stdout() != &log || r.Stderr() != &log || r.WithSteps(ctx, 3) != ctx {
		t.Error("output goes elsewhere than the log")
	}
	var ran []string
	r.AddCleanup(func(context.Context) { ran = append(ran, "first") })
	remove := r.AddCleanup(func(context.Context) { ran = append(ran, "removed") })
	r.AddCleanup(func(ctx context.Context) {
		if ctx.Err() != nil {
			t.Error("a cleanup's context had ended")
		}
		ran = append(ran, "last")
	})
	remove()
	if r.Interrupted() {
		t.Error("interrupted before the run ended")
	}
	cancel()
	if !r.Interrupted() {
		t.Error("not interrupted once the run ended")
	}
	r.cleanUp(ctx)
	r.cleanUp(ctx)
	if !slices.Equal(ran, []string{"last", "first"}) {
		t.Errorf("cleanups ran %q", ran)
	}
	got := log.String()
	for _, want := range []string{
		"devvm-basebuild: base's packages come from Ubuntu's archive as it was at 20261128T000000Z\n",
		"devvm-basebuild: warning: ",
		"devvm-basebuild: checking image base\n",
		"devvm-basebuild: checking image base: 0s\n",
		"devvm-basebuild: + echo out\nout\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the log has no %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "checking image base: ") != 2 {
		t.Errorf("a status line's end was written more than once:\n%s", got)
	}
}

// fakeRuntime is a docker or podman (name) of the test's own: it logs
// each call's arguments, one line each, and its input after them, to log.
func fakeRuntime(t *testing.T, name string) (runtime, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls")
	runtime = filepath.Join(dir, name)
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\ncase $* in *' -i '*) cat >> " + log + " ;; esac\n"
	if err := os.WriteFile(runtime, []byte(script), 0o700); err != nil { //nolint:gosec // G306: a fake command, which must run
		t.Fatal(err)
	}
	return runtime, log
}

// A container's steps run as Lima's build VM runs them: as root with
// sudo's environment, a step in the root in a chroot of it with its home
// /etc/skel, the step's variables and script on its input; a sudo before
// a command is dropped, as the container's commands run as root; a step
// as a user is refused; the container starts privileged for its
// architecture, is readied, and is killed at once when it stops.
func TestContainer(t *testing.T) {
	rt, log := fakeRuntime(t, "docker")
	var logs bytes.Buffer
	img := "ubuntu@sha256:" + strings.Repeat("a", 64)
	c := &Container{Runtime: rt, Image: img, Arch: "arm64", Name: "devvm-img-0123456789ab", Logs: &logs}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.Start(ctx))
	must(c.Step(ctx, image.Step{Name: "slim/build.sh", Data: []byte("build\n"), Args: []string{"root", "T"}, Root: true}, []byte("export K=1; ")))
	must(c.Step(ctx, image.Step{Name: "base.sh", Data: []byte("base\n"), Chroot: backend.SlimRoot}, nil))
	must(c.Exec(ctx, []string{"sudo", "rm", "-rf", "/x"}, backend.ExecOpts{}))
	must(c.Script(ctx, backend.Script{}, true))
	must(c.Stop(ctx))
	if err := c.Step(ctx, image.Step{Name: "user.sh"}, nil); err == nil {
		t.Error("a step as a user ran")
	}
	data, err := os.ReadFile(log) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	env := "env -i PATH=" + sudoPath + " HOME=/root USER=root LOGNAME=root SHELL=/bin/bash"
	exec := "exec -i -w / devvm-img-0123456789ab " + env
	want := []string{
		"run -d --privileged --platform linux/arm64 --name devvm-img-0123456789ab --label devvm-basebuild=1 --hostname devvm-build " + img + " sleep infinity",
		exec + " sh -c " + prepare,
		exec + " bash -s -- root T", "export K=1; build",
		exec + " chroot " + backend.SlimRoot + " /usr/bin/env HOME=/etc/skel USER=root LOGNAME=root bash -s", "base",
		exec + " rm -rf /x",
		"rm -f devvm-img-0123456789ab",
	}
	if got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"); !slices.Equal(got, want) {
		t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// podman's rm waits ten seconds for a TERM the sleep ignores unless
	// told not to.
	c.Runtime, log = fakeRuntime(t, "podman")
	must(c.Stop(ctx))
	if data, err := os.ReadFile(log); err != nil || string(data) != "rm -f -t 0 devvm-img-0123456789ab\n" { //nolint:gosec // the test's own file
		t.Errorf("podman's stop: %q, %v", data, err)
	}
}

// exitingRuntime is a docker of the test's own that exits with code for
// each command it runs in a container, but the readying, which exits
// with ready.
func exitingRuntime(t *testing.T, ready, code int) string {
	t.Helper()
	rt := filepath.Join(t.TempDir(), "docker")
	script := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\ncase $* in exec*' sh -c '*) exit %d ;; exec*) exit %d ;; esac\n", ready, code)
	if err := os.WriteFile(rt, []byte(script), 0o700); err != nil { //nolint:gosec // G306: a fake command, which must run
		t.Fatal(err)
	}
	return rt
}

// A step that reached none of what it downloads from (75), and
// slim/build.sh's own that reached Ubuntu's archive but not its snapshot
// service (76), are unreachable, with their codes, as a readying that
// failed is (75): another try may get through. A step's other codes, and
// a 76 of a step in the root, any tool's, aren't.
func TestContainerUnreachable(t *testing.T) {
	img := "ubuntu@sha256:" + strings.Repeat("a", 64)
	build := image.Step{Name: backend.SlimBuildScript, Data: []byte("x\n"), Root: true}
	inRoot := image.Step{Name: "base.sh", Data: []byte("x\n"), Chroot: backend.SlimRoot}
	for _, c := range []struct {
		name        string
		ready, code int
		step        *image.Step // nil for the readying
		want        int
	}{
		{"75", 0, 75, &build, 75},
		{"76", 0, 76, &build, 76},
		{"76 in the root", 0, 76, &inRoot, 1},
		{"1", 0, 1, &build, 1},
		{"the readying", 100, 0, nil, 75},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctr := &Container{Runtime: exitingRuntime(t, c.ready, c.code), Image: img, Arch: "arm64", Name: "devvm-img-0123456789ab", Logs: &bytes.Buffer{}}
			err := ctr.Start(t.Context())
			if c.step != nil {
				if err != nil {
					t.Fatal(err)
				}
				err = ctr.Step(t.Context(), *c.step, nil)
			}
			if err == nil || exitCode(err) != c.want {
				t.Errorf("%v: exit %d, want %d", err, exitCode(err), c.want)
			}
		})
	}
}

// A build is tried again, out emptied first, after a failure another try
// may mend, up to its tries, and gives up with that failure's code; any
// other failure ends it at once.
func TestTries(t *testing.T) {
	unreachable := &unreachableError{code: 76, err: errors.New("no snapshot")}
	for _, c := range []struct {
		name  string
		fails []error // each try's, nil once it builds
		tries int
		want  int // tries made
		code  int
	}{
		{"built", []error{nil}, 3, 1, 0},
		{"built at the second", []error{unreachable, nil}, 3, 2, 0},
		{"a snapshot not pinned", []error{fmt.Errorf("pinning: %w", msg.SnapshotUnreachable("u")), nil}, 3, 2, 0},
		{"a snapshot never pinned", []error{msg.SnapshotUnreachable("u"), msg.SnapshotUnreachable("u")}, 2, 2, 76},
		{"unreachable", []error{unreachable, unreachable, unreachable}, 3, 3, 76},
		{"failed", []error{errors.New("a script failed"), nil}, 3, 1, 1},
		{"one try", []error{unreachable, nil}, 1, 1, 76},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				o := opts{out: out, tries: c.tries, log: &log, wait: retryWait}
				n, start := 0, time.Now()
				err := o.withTries(t.Context(), func(context.Context) error {
					if entries, _ := os.ReadDir(out); len(entries) > 0 {
						t.Errorf("try %d: out holds %d files", n+1, len(entries))
					}
					if waited := time.Since(start); waited != time.Duration(n)*retryWait {
						t.Errorf("try %d after %s", n+1, waited)
					}
					err := c.fails[n]
					n++
					if err != nil {
						_ = os.WriteFile(filepath.Join(out, "part"), nil, 0o600)
					}
					return err
				})
				if n != c.want || exitCode(err) != c.code {
					t.Errorf("%d tries, %v (%d); want %d, %d\n%s", n, err, exitCode(err), c.want, c.code, log.String())
				}
			})
		})
	}
	// A run that ends while a build waits to be tried again ends at once,
	// with no try more.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		o := opts{out: t.TempDir(), tries: 3, log: &bytes.Buffer{}, wait: retryWait}
		n := 0
		time.AfterFunc(retryWait/2, cancel)
		err := o.withTries(ctx, func(context.Context) error { n++; return unreachable })
		if n != 1 || !errors.Is(err, context.Canceled) {
			t.Errorf("%d tries, %v", n, err)
		}
	})
}

// tarGz is a tar in gzip of files, in order, each name then its data.
func tarGz(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for pair := range slices.Chunk(files, 2) {
		name, data := pair[0], pair[len(pair)-1]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o444, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarOf is a tar stream of name's files, as build.sh pack's folder gives
// them back.
func tarOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for n := range files {
			if !yield(n) {
				return
			}
		}
	}) {
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(files[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// What build.sh pack made is taken only by the names the host expects,
// each one there; a file out holds already must come again with the same
// bytes, as the root's build and its full set's each make the bundle.
func TestTakePublished(t *testing.T) {
	out := t.TempDir()
	const name = "kernel-0123456789ab-arm64.tar.gz"
	want := []string{name}
	kernel := tarGz(t, "kernel", "k")
	if err := takePublished(bytes.NewReader(tarOf(t, map[string][]byte{name: kernel})), out, want); err != nil {
		t.Fatal(err)
	}
	if err := takePublished(bytes.NewReader(tarOf(t, map[string][]byte{name: kernel})), out, want); err != nil {
		t.Errorf("the same bundle again: %v", err)
	}
	for why, files := range map[string]map[string][]byte{
		"another bundle under its name": {name: tarGz(t, "kernel", "other")},
		"a name it doesn't make":        {name: kernel, "evil.sh": nil},
		"a path":                        {"../" + name: nil},
		"another key":                   {name: kernel, "kernel-ba9876543210-arm64.tar.gz": kernel},
		"none of what it expects":       {},
	} {
		if err := takePublished(bytes.NewReader(tarOf(t, files)), out, want); err == nil {
			t.Errorf("%s: taken", why)
		}
	}
}

// The builder's image is named by its digest, never a tag alone or
// anything docker could read as a flag.
func TestImageRef(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for ref, ok := range map[string]bool{
		"docker.io/library/ubuntu:26.04" + digest: true,
		"ubuntu" + digest:                         true,
		"ubuntu:26.04":                            false,
		"--privileged" + digest:                   false,
		"ubuntu@sha256:abc":                       false,
	} {
		if got := imageRef.MatchString(ref); got != ok {
			t.Errorf("%q: %v, want %v", ref, got, ok)
		}
	}
	if _, err := parse("build", []string{"--snapshot", "20261128T000000Z", "--out", "o", "--image", "ubuntu:26.04"}); err == nil {
		t.Error("an image by its tag")
	}
}

// asIndex reads fr as the index CI would make of it, with its own
// serial, expiry, release tag and commit, and every file in its release,
// through the parser devvm and the co-signer read an index with.
func asIndex(t *testing.T, fr baseindex.Fragment) error {
	t.Helper()
	i := baseindex.Index{Format: baseindex.Format, Serial: 20261128031700, Expires: "2026-12-27", Snapshot: fr.Snapshot, Roots: fr.Roots, Kernels: fr.Kernels}
	for n := range i.Roots {
		i.Roots[n].Tag, i.Roots[n].Commit = "v0.2.1", strings.Repeat("a", 40)
	}
	for _, fs := range [][]baseindex.File{i.Roots[0].Files, i.Kernels[0].Files} {
		for n := range fs {
			fs[n].Tag = baseindex.Tag(i.Serial)
		}
	}
	data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
	_, err := baseindex.Parse(data)
	return err
}

// The index's entries hold each published file's SHA-256 and size and
// its inner files', each checked against what the build kept: a file
// that isn't refuses the whole.
func TestPublishWrite(t *testing.T) {
	dir := t.TempDir()
	d := paths.Dirs{Data: dir}
	out := filepath.Join(dir, "out")
	const root, bundle = "0123456789ab", "ba9876543210"
	kept := map[string]string{
		d.SlimRoot(root): "root", d.SlimTemplate(root): "template",
		d.KernelFile(bundle, paths.KernelImageFile): "kernel", d.KernelFile(bundle, paths.KernelInitrdFile): "initrd",
		d.KernelFile(bundle, paths.KernelModulesFile): "mods", d.KernelFile(bundle, paths.KernelConfigFile): "config",
		d.KernelFile(bundle, paths.KernelMapFile): "map", d.KernelFile(bundle, paths.KernelFullFile): "full",
		d.KernelFile(bundle, paths.KernelRecordFile): "key " + bundle + "\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\nsnapshot 20261128T000000Z\nbusybox-static 1:1.37.0-7ubuntu1\ndeb busybox-static 1:1.37.0-7ubuntu1 " + strings.Repeat("a", 64) + "\n",
	}
	for p, data := range kept {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put := func(name string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(out, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("base-"+root+"-arm64.tar.gz", tarGz(t, "root.erofs", "root", "template.raw", "template"))
	put("kernel-"+bundle+"-arm64.tar.gz", tarGz(t, "kernel", "kernel", "initrd", "initrd", "modules.erofs", "mods", "config", "config",
		"modules.map", "map", "bundle.txt", kept[d.KernelFile(bundle, paths.KernelRecordFile)]))
	var full bytes.Buffer
	zw := gzip.NewWriter(&full)
	_, _ = zw.Write([]byte("full"))
	_ = zw.Close()
	put("modules-full-"+bundle+"-arm64.erofs.gz", full.Bytes())
	p := publish{dirs: d, out: out, arch: "arm64", snapshot: "20261128T000000Z"}
	if err := p.write(build.Root{Key: root, Bundle: bundle, Record: tarGz(t, "1.InRelease", "r")}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "index-arm64.json")) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	var fr baseindex.Fragment
	if err := json.Unmarshal(data, &fr); err != nil {
		t.Fatal(err)
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	r, k := fr.Roots[0], fr.Kernels[0]
	if r.Key != root || r.Kernel != bundle || r.Arch != "arm64" || len(r.Files) != 2 || r.Files[0].Role != "base" || r.Files[1].Name != "record-"+root+"-arm64.tar.gz" ||
		!slices.Equal(r.Files[0].Contents, []baseindex.Inner{{Name: "root.erofs", SHA256: sum("root"), Size: 4}, {Name: "template.raw", SHA256: sum("template"), Size: 8}}) {
		t.Errorf("the root's entry: %+v", r)
	}
	if k.Key != bundle || k.PackageVersion != "7.0.0-44.44" || k.Release != "7.0.0-44-generic" || len(k.Files) != 2 ||
		!slices.Equal(k.Files[1].Contents, []baseindex.Inner{{Name: paths.KernelFullFile, SHA256: sum("full"), Size: 4}}) {
		t.Errorf("the kernel's entry: %+v", k)
	}
	// The fragment is the index's entries as devvm and the co-signer read
	// them: given what CI adds (a serial, an expiry, its release's tag and
	// commit, and each file's tag), it's an index baseindex takes.
	if err := asIndex(t, fr); err != nil {
		t.Errorf("the fragment as an index: %v", err)
	}
	// A record or an index there already isn't written over, or through.
	if err := p.write(build.Root{Key: root, Bundle: bundle}); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Errorf("written over the record: %v", err)
	}
	rewrite := func() error {
		for _, f := range []string{"record-" + root + "-arm64.tar.gz", "index-arm64.json"} {
			if err := os.Remove(filepath.Join(out, f)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		return p.write(build.Root{Key: root, Bundle: bundle, Record: tarGz(t, "1.InRelease", "r")})
	}
	// A published file whose inner file isn't what the build kept.
	put("base-"+root+"-arm64.tar.gz", tarGz(t, "root.erofs", "other", "template.raw", "template"))
	if err := rewrite(); err == nil || !strings.Contains(err.Error(), "root.erofs isn't what the build gave back") {
		t.Errorf("another root: %v", err)
	}
	// Only the files a build gives back, in their order, each once.
	for why, files := range map[string][]string{
		"one more":    {"root.erofs", "root", "template.raw", "template", "evil", "x"},
		"one missing": {"root.erofs", "root"},
		"twice":       {"root.erofs", "root", "./root.erofs", "root", "template.raw", "template"},
		"reordered":   {"template.raw", "template", "root.erofs", "root"},
	} {
		put("base-"+root+"-arm64.tar.gz", tarGz(t, files...))
		if err := rewrite(); err == nil {
			t.Errorf("%s: written", why)
		}
	}
}
