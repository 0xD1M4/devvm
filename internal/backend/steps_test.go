package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/leaktest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

func TestMain(m *testing.M) { leaktest.Main(m) }

// fakeSteps is a builder that records what it runs, one line each, and
// answers Exec's tar of what a build gives back with out.
type fakeSteps struct {
	calls []string
	out   string
	fail  string // a call that begins with this fails
	log   strings.Builder
}

func (f *fakeSteps) add(s string) error {
	f.calls = append(f.calls, s)
	if f.fail != "" && strings.HasPrefix(s, f.fail) {
		return errors.New("failed")
	}
	return nil
}

func (f *fakeSteps) Step(_ context.Context, s image.Step, env []byte) error {
	where := ""
	if s.Chroot != "" {
		where = " in " + s.Chroot
	}
	return f.add("step " + s.Name + where + " " + string(env))
}

func (f *fakeSteps) Script(_ context.Context, s Script, root bool) error {
	if len(s.Data) == 0 && root {
		return nil
	}
	return f.add("script " + s.Name)
}

func (f *fakeSteps) In(_ context.Context, s Script, dir string) error {
	if len(s.Data) == 0 {
		return nil
	}
	return f.add("in " + dir + " " + s.Name)
}

func (f *fakeSteps) Exec(_ context.Context, argv []string, o ExecOpts) error {
	if o.Stdin != nil {
		b, err := io.ReadAll(o.Stdin)
		if err != nil {
			return err
		}
		return f.add("exec in " + string(b))
	}
	if o.Stdout != nil {
		if _, err := io.WriteString(o.Stdout, f.out); err != nil {
			return err
		}
		return f.add("exec out")
	}
	return f.add("exec " + strings.Join(argv, " "))
}

func (f *fakeSteps) Log() io.Writer { return &f.log }

func (f *fakeSteps) VM() vmname.VM { return "devvm-img-0123456789ab" }

// RunSteps runs a recipe as every builder does: the CAs and sudo's proxy
// first, the packages sent, each step after the CAs', the proxy's and a
// slim base's root key's variables, a step in the root between the CAs
// and the proxy added to it and taken out, the packages taken back, the
// CAs and the proxy taken out, and a slim layer's seal last, with none.
func TestRunSteps(t *testing.T) {
	f := &fakeSteps{out: "packages"}
	var took string
	spec := ImageSpec{
		Root: "fedcba987654",
		Recipe: image.Recipe{Steps: []image.Step{
			{Name: "build.sh", Root: true}, {Name: "base.sh", Chroot: SlimRoot}, LayerSealStep([]byte("seal\n")),
		}},
		Trust: Trust{Add: Script{Name: "ca-add", Data: []byte("a")}, Remove: Script{Name: "ca-rm", Data: []byte("r")}, Env: []byte("CA; ")},
		Packages: &Packages{
			Send: func(w io.Writer) error { _, err := io.WriteString(w, "mirrors"); return err },
			Take: func(r io.Reader) error { b, err := io.ReadAll(r); took = string(b); return err },
		},
	}
	around := Around{On: Script{Name: "sudo-on", Data: []byte("on")}, Off: Script{Name: "sudo-off", Data: []byte("off")}, Env: []byte("PROXY; ")}
	if err := RunSteps(t.Context(), f, spec, around); err != nil {
		t.Fatal(err)
	}
	env := "CA; PROXY; export DEVVM_ROOT_KEY=fedcba987654; "
	want := []string{
		"script ca-add", "script sudo-on", "exec in mirrors",
		"step build.sh " + env,
		"in " + SlimRoot + " ca-add", "in " + SlimRoot + " sudo-on", "step base.sh in " + SlimRoot + " " + env,
		"in " + SlimRoot + " sudo-off", "in " + SlimRoot + " ca-rm",
		"exec out", "exec sudo rm -rf " + PackagesDir,
		"script sudo-off", "script ca-rm",
		"step " + SlimBuildScript + " ",
	}
	if !slices.Equal(f.calls, want) {
		t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	if took != "packages" {
		t.Errorf("took %q", took)
	}
	// No root's key, no variable of its own.
	f = &fakeSteps{}
	spec.Root, spec.Packages, spec.Trust, spec.Recipe.Steps = "", nil, Trust{}, spec.Recipe.Steps[:1]
	if err := RunSteps(t.Context(), f, spec, Around{}); err != nil || !slices.Equal(f.calls, []string{"step build.sh "}) {
		t.Errorf("ran %q, %v", f.calls, err)
	}
}

// Each script and step around a recipe that fails stops the build there:
// the CAs', sudo's, a step's in a root and what's around it, the
// packages' send and take, and the seal; Send's own error is the build's,
// a tar that fails the packages' message.
func TestRunStepsEachFails(t *testing.T) {
	spec := ImageSpec{
		Root: "fedcba987654",
		Recipe: image.Recipe{Steps: []image.Step{
			{Name: "build.sh", Root: true}, {Name: "base.sh", Chroot: SlimRoot}, LayerSealStep([]byte("seal\n")),
		}},
		Trust: Trust{Add: Script{Name: "ca-add", Data: []byte("a")}, Remove: Script{Name: "ca-rm", Data: []byte("r")}},
		Packages: &Packages{
			Send: func(w io.Writer) error { _, err := io.WriteString(w, "in"); return err },
			Take: func(r io.Reader) error { _, err := io.ReadAll(r); return err },
		},
	}
	around := Around{On: Script{Name: "sudo-on", Data: []byte("on")}, Off: Script{Name: "sudo-off", Data: []byte("off")}}
	for _, fail := range []string{
		"script ca-add", "script sudo-off", "in " + SlimRoot + " ca-add", "in " + SlimRoot + " sudo-off",
		"step base.sh", "step " + SlimBuildScript, "exec in", "exec out", "exec sudo rm",
	} {
		f := &fakeSteps{fail: fail}
		err := RunSteps(t.Context(), f, spec, around)
		if err == nil || !strings.HasPrefix(f.calls[len(f.calls)-1], fail) {
			t.Errorf("%s: %v, ran %q", fail, err, f.calls)
		}
		if fail == "exec in" && msg.IDOf(err) != "packages_send_failed" {
			t.Errorf("a send that fails: %v", err)
		}
	}
	sendErr := errors.New("send")
	spec.Packages.Send = func(io.Writer) error { return sendErr }
	if err := RunSteps(t.Context(), &fakeSteps{}, spec, around); !errors.Is(err, sendErr) {
		t.Errorf("Send's own error: %v", err)
	}
}

// TakeSlim hands Take the build's tar of out/, made with build.sh out,
// and gives back what Take kept.
func TestTakeSlim(t *testing.T) {
	f := &fakeSteps{out: "files"}
	want := SlimFiles{Key: "0123456789ab"}
	var took string
	got, err := TakeSlim(t.Context(), f, &Slim{Take: func(r io.Reader) (SlimFiles, error) {
		b, err := io.ReadAll(r)
		took = string(b)
		return want, err
	}})
	if err != nil || got != want || took != "files" {
		t.Errorf("took %q, gave %+v, %v", took, got, err)
	}
}

// procSteps runs Exec as a real process that writes "files" and ends, or
// runs script, with the short grace for its output after it ends that a
// backend gives (Lima's is a second), and closes ran once it has.
type procSteps struct {
	fakeSteps
	ran    chan struct{}
	script string
}

func (p *procSteps) Exec(ctx context.Context, _ []string, o ExecOpts) error {
	defer close(p.ran)
	script := p.script
	if script == "" {
		script = "printf files"
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", script) //nolint:gosec // the test's own scripts
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = o.Stdout, o.Stderr, time.Millisecond
	return cmd.Run()
}

// A take that reads nothing until the build's command has ended still
// gets all of its output: the command writes into the pipe itself, so the
// backend's grace for its output never cuts the take's last bytes off,
// however slowly the take reads. (Copied through by exec, the output
// would hold the command's Wait until the take read it: the take stops
// waiting after 5 seconds, so that fails rather than hangs.)
func TestTakeOutSlowTake(t *testing.T) {
	p := &procSteps{ran: make(chan struct{})}
	var took string
	err := TakeOut(t.Context(), p, []string{"tar"}, func(r io.Reader) error {
		select {
		case <-p.ran:
		case <-time.After(5 * time.Second):
		}
		b, err := io.ReadAll(r)
		took = string(b)
		return err
	}, msg.SlimTakeFailed(p.VM()))
	if err != nil || took != "files" {
		t.Errorf("took %q, %v; logged %q", took, err, p.log.String())
	}
}

// takeFiles is a take that reads the five bytes of "files", the whole of
// the tar procSteps' scripts give back, and is done.
func takeFiles(r io.Reader) error {
	b := make([]byte, 5)
	if _, err := io.ReadFull(r, b); err != nil || string(b) != "files" {
		return fmt.Errorf("took %q, %w", b, err)
	}
	return nil
}

// takeWithin runs takeOut on p with drain and take, and fails the test
// when it takes longer than within: the real-process tests of each bound
// on the take. (Their kind's one real-process test: a child holding the
// pipe is a process's.)
func takeWithin(ctx context.Context, t *testing.T, p *procSteps, drain, within time.Duration, take func(io.Reader) error) error {
	t.Helper()
	start := time.Now()
	err := takeOut(ctx, p, []string{"tar"}, take, msg.SlimTakeFailed(p.VM()), drain)
	if d := time.Since(start); d > within {
		t.Errorf("took %v, want at most %v: %v; logged %q", d, within, err, p.log.String())
	}
	return err
}

// A child the build's command leaves holding its output, as limactl
// shell's ssh can, holds the take's drain only for the drain's bound once
// the command has ended: the take still gets what came back.
func TestTakeOutDrainBound(t *testing.T) {
	p := &procSteps{ran: make(chan struct{}), script: "(sleep 5 2>/dev/null &); printf files"}
	if err := takeWithin(t.Context(), t, p, 300*time.Millisecond, 3*time.Second, takeFiles); err != nil {
		t.Errorf("%v; logged %q", err, p.log.String())
	}
}

// A take that reads to the end, while a child the build's command left
// behind holds its output, is still reading when the command ends: the
// drain's bound from then ends the read, with the read's error, though
// the child holds the pipe for longer.
func TestTakeOutDrainAfterCommand(t *testing.T) {
	p := &procSteps{ran: make(chan struct{}), script: "(sleep 5 2>/dev/null &); printf files"}
	err := takeWithin(t.Context(), t, p, 300*time.Millisecond, 3*time.Second, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a take still reading when the command ended: %v; logged %q", err, p.log.String())
	}
}

// A take that refuses what came back while the VM goes on writing ends
// at once, with no drain, and its refusal is the error, not the broken
// pipe that it gave the VM's command.
func TestTakeOutRefusedWhileWriting(t *testing.T) {
	p := &procSteps{ran: make(chan struct{}), script: "printf files; while printf x; do :; done"}
	refused := errors.New("refused")
	err := takeWithin(t.Context(), t, p, time.Minute, 3*time.Second, func(r io.Reader) error {
		if err := takeFiles(r); err != nil {
			return err
		}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Errorf("a refused take: %v; logged %q", err, p.log.String())
	}
}

// A command that fails on its own, its tar cut short, is the step's
// failure, though the take then refuses the short tar: the command's
// failure explains it, and only a refusal while the command still ran
// wins.
func TestTakeOutCommandFailsFirst(t *testing.T) {
	p := &procSteps{ran: make(chan struct{}), script: "printf fil; exit 1"}
	if err := takeWithin(t.Context(), t, p, 300*time.Millisecond, 3*time.Second, takeFiles); msg.IDOf(err) != "slim_take_failed" {
		t.Errorf("a short tar: %v; logged %q", err, p.log.String())
	}
}

// A VM that gives back its tar and then never stops writing holds the
// take only for the drain's bound: then the read end closes, and its
// command gets a broken pipe and fails.
func TestTakeOutEndlessWriter(t *testing.T) {
	p := &procSteps{ran: make(chan struct{}), script: "printf files; while printf x; do :; done"}
	if err := takeWithin(t.Context(), t, p, 300*time.Millisecond, 3*time.Second, takeFiles); msg.IDOf(err) != "slim_take_failed" {
		t.Errorf("a VM that never ends its tar: %v; logged %q", err, p.log.String())
	}
}

// An interrupted take ends at once, though a child of the command, which
// the interrupt doesn't kill, as it doesn't kill limactl shell's ssh,
// still writes: the drain's minute never starts.
func TestTakeOutInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	p := &procSteps{ran: make(chan struct{}), script: "(while printf x; do sleep 0.01; done &); sleep 30"}
	time.AfterFunc(300*time.Millisecond, cancel)
	err := takeWithin(ctx, t, p, time.Minute, 5*time.Second, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
	if msg.IDOf(err) != "slim_take_failed" {
		t.Errorf("an interrupted take: %v", err)
	}
}

// A step that fails stops the build there with its error; a take that
// refuses what came back is its own error, and a tar that fails is the
// message given, with both sides in the log.
func TestRunStepsFails(t *testing.T) {
	f := &fakeSteps{fail: "step base.sh"}
	spec := ImageSpec{Recipe: image.Recipe{Steps: []image.Step{{Name: "base.sh"}, {Name: "feature.sh"}}}}
	if err := RunSteps(t.Context(), f, spec, Around{}); err == nil || len(f.calls) != 1 {
		t.Errorf("ran %q, %v", f.calls, err)
	}
	refused := errors.New("refused")
	f = &fakeSteps{out: "x"}
	if err := TakeOut(t.Context(), f, []string{"tar"}, func(io.Reader) error { return refused }, msg.SlimTakeFailed(f.VM())); !errors.Is(err, refused) {
		t.Errorf("a refusal: %v", err)
	}
	f = &fakeSteps{fail: "exec out"}
	err := TakeOut(t.Context(), f, []string{"tar"}, func(r io.Reader) error { _, _ = io.Copy(io.Discard, r); return nil }, msg.SlimTakeFailed(f.VM()))
	if msg.IDOf(err) != "slim_take_failed" || !strings.Contains(f.log.String(), "devvm-img-0123456789ab") {
		t.Errorf("a failed tar: %v; logged %q", err, f.log.String())
	}
}
