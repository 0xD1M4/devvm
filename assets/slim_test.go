package assets

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// slimHarness is a fake machine for the slim base's guest scripts
// (slim/), through their DEVVM_SLIM_TEST seam: its root/ is the file
// tree a script sees as /, and its bin/ is the script's whole PATH,
// which holds fakes that log each call to calls, one line each, and the
// real commands a test lends it.
type slimHarness struct {
	dir, root, bin string
	env            []string // more of the script's environment, NAME=value
}

// newSlimHarness makes an empty harness in a folder of the test's own.
func newSlimHarness(t *testing.T) *slimHarness {
	t.Helper()
	dir := t.TempDir()
	h := &slimHarness{dir: dir, root: filepath.Join(dir, "root"), bin: filepath.Join(dir, "bin")}
	for _, d := range []string{h.root, h.bin} {
		must(t, os.MkdirAll(d, 0o750))
	}
	must(t, os.WriteFile(filepath.Join(dir, "calls"), nil, 0o600))
	return h
}

// fake puts a command called name on the PATH: a sh script that logs its
// name and arguments, then runs body, in which $T is the harness's
// folder and $R its root.
func (h *slimHarness) fake(t *testing.T, name, body string) {
	t.Helper()
	s := "#!/bin/sh\nT=" + shellQuote(h.dir) + " R=" + shellQuote(h.root) + "\n" +
		`printf '%s\n' "` + name + ` $*" >> "$T/calls"` + "\n" + body + "\n"
	must(t, os.WriteFile(filepath.Join(h.bin, name), []byte(s), 0o755)) //nolint:gosec // G306: a fake command, which must run
}

// lend puts the real commands on the PATH, each by its path on this machine.
func (h *slimHarness) lend(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Skip("no " + n)
		}
		must(t, os.Symlink(p, filepath.Join(h.bin, n)))
	}
}

// put writes a file under the root, with its folders.
func (h *slimHarness) put(t *testing.T, path, body string) {
	t.Helper()
	p := filepath.Join(h.root, path)
	must(t, os.MkdirAll(filepath.Dir(p), 0o750))
	must(t, os.WriteFile(p, []byte(body), 0o600))
}

// read returns a file under the root, or "" when there's none.
func (h *slimHarness) read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, path)) //nolint:gosec // G304: the harness's own root
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// calls returns the fakes' calls, in order.
func (h *slimHarness) calls(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	must(t, err)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// run runs slim/NAME with shell and args, its seam set to the harness,
// and returns its combined output and whether it succeeded.
func (h *slimHarness) run(t *testing.T, shell, name string, args ...string) (string, bool) {
	t.Helper()
	out, code := h.exit(t, shell, name, args...)
	return out, code == 0
}

// exit is run, with the script's exit code.
func (h *slimHarness) exit(t *testing.T, shell, name string, args ...string) (string, int) {
	t.Helper()
	b, err := fs.ReadFile(FS, "slim/"+name)
	must(t, err)
	script := filepath.Join(h.dir, name)
	must(t, os.WriteFile(script, b, 0o755))                                              //nolint:gosec // G306: the script under test, which runs itself again
	cmd := exec.CommandContext(t.Context(), shell, append([]string{script}, args...)...) //nolint:gosec // G204: devvm's own embedded script, with the test's arguments
	cmd.Env = append([]string{"DEVVM_SLIM_TEST=" + h.dir, "PATH=" + h.bin, "HOME=" + h.dir}, h.env...)
	out, err := cmd.CombinedOutput()
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		return string(out), e.ExitCode()
	}
	must(t, err)
	return string(out), 0
}

// slimBash is the bash a test that runs a script once runs it with: the
// oldest of bashes', macOS's /bin/bash 3.2 where there is one.
func slimBash(t *testing.T) string {
	t.Helper()
	b := bashes(t)
	return b[len(b)-1]
}

// shellQuote quotes s for a POSIX shell, in single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// hasCall reports whether a call begins with prefix.
func hasCall(calls []string, prefix string) bool {
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// poweroffFake is the fakes' poweroff: it logs its call and kills the
// script that called it, so a script that would wait forever once it
// has powered the VM off ends.
const poweroffFake = `kill -9 "$PPID"`

// mountFake is the fakes' mount and umount: a mount of DEVICE on TARGET
// copies DEVICE.tree, when there is one, into TARGET, and adds TARGET to
// the list mountpointFake reads, unless the list $T/unbound names it; an
// umount empties TARGET.
const mountFake = `last= prev=
for a; do prev=$last; last=$a; done
case $0 in
*umount) /bin/rm -rf "$last" && /bin/mkdir -p "$last"; exit 0 ;;
esac
case " $* " in *" --move "*|*" --bind "*) ;; *) [ ! -d "$prev.tree" ] || /bin/cp -R "$prev.tree/." "$last/" ;; esac
[ -f "$T/unbound" ] && /usr/bin/grep -qxF "$last" "$T/unbound" && exit 0
printf '%s\n' "$last" >> "$T/mounted"`

// mountpointFake is the fakes' mountpoint -q: whether mountFake mounted
// its last argument.
const mountpointFake = `last=
for a; do last=$a; done
[ -f "$T/mounted" ] && /usr/bin/grep -qxF "$last" "$T/mounted"`
