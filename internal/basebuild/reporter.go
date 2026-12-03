package basebuild

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
)

// logReporter is devvm-basebuild's Reporter (msg.Reporter): a run with no
// terminal, as in CI, so it refuses every question, whose messages,
// status lines with their times, and logged commands with their output
// go to log, and whose cleanups run, the newest first, when the run ends
// (cleanUp).
type logReporter struct {
	log io.Writer
	ctx context.Context // the run's: Interrupted once it ends

	mu       sync.Mutex
	cleanups []*func(context.Context)
}

var _ msg.Reporter = (*logReporter)(nil)

// newLogReporter is a run's Reporter, ctx the run's, writing to log.
func newLogReporter(ctx context.Context, log io.Writer) *logReporter {
	return &logReporter{log: log, ctx: ctx}
}

// line writes one line of the run's to the log.
func (r *logReporter) line(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = fmt.Fprintln(r.log, "devvm-basebuild: "+s)
}

// Info writes m to the log, and so do Say, Note and Warn.
func (r *logReporter) Info(m msg.M) { r.line(m.Error()) }

// Say writes m to the log.
func (r *logReporter) Say(m msg.M) { r.line(m.Error()) }

// Note writes m to the log.
func (r *logReporter) Note(m msg.M) { r.line(m.Error()) }

// Warn writes m to the log as a warning.
func (r *logReporter) Warn(m msg.M) { r.line("warning: " + m.Error()) }

// Status writes label to the log, and once stopped, how long it showed.
func (r *logReporter) Status(label msg.M) (stop func()) {
	r.line(label.Error())
	start := time.Now()
	var once sync.Once
	return func() {
		once.Do(func() { r.line(label.Error() + ": " + time.Since(start).Round(time.Second).String()) })
	}
}

// Ask refuses q, as there's no terminal to ask in, and so do Confirm and
// Answer.
func (r *logReporter) Ask(q msg.Question) (bool, error) { return false, q.Refused(false) }

// Confirm refuses q.
func (r *logReporter) Confirm(q msg.Question) (bool, error) { return false, q.Refused(false) }

// Answer refuses q.
func (r *logReporter) Answer(q msg.Question) (string, error) { return "", q.Refused(false) }

// CanPick is false: there's no picker.
func (r *logReporter) CanPick() bool { return false }

// Logo prints nothing.
func (r *logReporter) Logo() {}

// LogNote says nothing: the log is stderr.
func (r *logReporter) LogNote() {}

// LogWriter is the log.
func (r *logReporter) LogWriter() io.Writer { return r.log }

// LoggedCmd runs cmd, its step and its command line in the log first, and
// its output, where it has none of its own, to the log.
func (r *logReporter) LoggedCmd(_ context.Context, step msg.M, cmd *exec.Cmd) error {
	if step.ID() != "" {
		defer r.Status(step)()
	}
	r.line("+ " + strings.Join(cmd.Args, " "))
	if cmd.Stdout == nil {
		cmd.Stdout = r.log
	}
	if cmd.Stderr == nil {
		cmd.Stderr = r.log
	}
	return cmd.Run()
}

// WithSteps returns ctx: the log numbers no steps.
func (r *logReporter) WithSteps(ctx context.Context, _ int) context.Context { return ctx }

// StepStatus is Status.
func (r *logReporter) StepStatus(_ context.Context, step msg.M) (stop func()) { return r.Status(step) }

// Stdout is the log: devvm-basebuild's data output is its key alone,
// which Main prints itself.
func (r *logReporter) Stdout() io.Writer { return r.log }

// Stderr is the log.
func (r *logReporter) Stderr() io.Writer { return r.log }

// AddCleanup keeps f until remove, or until cleanUp runs it.
func (r *logReporter) AddCleanup(f func(context.Context)) (remove func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := &f
	r.cleanups = append(r.cleanups, p)
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.cleanups = slices.DeleteFunc(r.cleanups, func(c *func(context.Context)) bool { return c == p })
	}
}

// Interrupted reports whether the run's context has ended, as Ctrl+C or
// TERM ends it.
func (r *logReporter) Interrupted() bool { return r.ctx.Err() != nil }

// cleanUp runs the cleanups kept, the newest first, each once, on a
// context of their own of a minute, as ctx, the run's, may have ended.
func (r *logReporter) cleanUp(ctx context.Context) {
	r.mu.Lock()
	cs := r.cleanups
	r.cleanups = nil
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for _, c := range slices.Backward(cs) {
		(*c)(ctx)
	}
}
