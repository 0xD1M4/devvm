//go:build e2e

package e2e

import (
	"io"
	"os"
	"regexp"
	"runtime"
	"time"
)

// TTYRun runs args in dir on a terminal of its own (macOS's script,
// Python's pty on Linux, where script isn't always installed), input
// typed into it, as a question in a terminal needs. Its output is the
// terminal's. input is typed once the question ([y/N] or [Y/n]) shows,
// within 30 s, and the input stays open a moment after, as the end of
// input in a terminal is an answer of its own.
func TTYRun(s *S, dir, input string, args ...string) (Res, error) {
	var at int64
	if st, err := os.Stat(s.sb.logFile()); err == nil {
		at = st.Size()
	}
	return s.Run(Cmd{Args: OnTTY(args...), Dir: dir, Input: &typist{log: s.sb.logFile(), at: at, input: input + "\n"}})
}

// OnTTY is args run on a terminal of their own: macOS's script, or
// Python's pty on Linux, where script isn't always installed.
func OnTTY(args ...string) []string {
	if runtime.GOOS != "darwin" {
		return append([]string{"python3", "-c", ptyRun}, args...)
	}
	return append([]string{"script", "-q", "/dev/null"}, args...)
}

// ptyRun runs its arguments on a pty of their own and ends when they do,
// with what they printed by then. pty.spawn would wait for the terminal's
// end instead, which never comes after a start: Lima's hostagent stays in
// the command's session with the terminal open as its /dev/tty.
const ptyRun = `import os, pty, select, sys
pid, fd = pty.fork()
if pid == 0:
    os.execvp(sys.argv[1], sys.argv[1:])
fds, st = [fd, 0], None
while True:
    if st is None:
        done, s = os.waitpid(pid, os.WNOHANG)
        if done:
            st = s
    r = select.select(fds, [], [], 0.1)[0]
    if fd in r:
        try:
            b = os.read(fd, 65536)
        except OSError:
            b = b""
        if not b:
            break
        os.write(1, b)
    elif st is not None:
        break
    if 0 in r:
        b = os.read(0, 65536)
        if b:
            os.write(fd, b)
        else:
            fds.remove(0)
if st is None:
    st = os.waitpid(pid, 0)[1]
sys.exit(os.waitstatus_to_exitcode(st))
`

// typist is a terminal's input: its answer once the check's log, past
// at, shows a question, then nothing for 3 s, then its end.
type typist struct {
	log   string
	at    int64
	input string
	typed bool
}

func (t *typist) Read(p []byte) (int, error) {
	if t.typed {
		time.Sleep(3 * time.Second)
		return 0, io.EOF
	}
	question := regexp.MustCompile(`\[(y/N|Y/n)\]`)
	for range 150 {
		if b, err := os.ReadFile(t.log); err == nil && int64(len(b)) > t.at && question.Match(b[t.at:]) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.typed = true
	return copy(p, t.input), nil
}
