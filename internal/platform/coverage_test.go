//go:build unix

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A devvm built with -cover that execs another program writes its coverage
// counters to GOCOVERDIR first, as the CLI tests' devvm does when it opens
// a shell: testdata/coverexec, built so, execs true, and leaves them.
// With no GOCOVERDIR it writes none.
func TestWriteCoverage(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "coverexec")
	build := exec.CommandContext(t.Context(), "go", "build", "-cover", "-covermode=atomic", "-o", bin, "./testdata/coverexec") //nolint:gosec // G204: go build of the test's own program, into its temp folder
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building coverexec: %v\n%s", err, out)
	}
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		coverDir bool
	}{{"with GOCOVERDIR", true}, {"without", false}} {
		cov := filepath.Join(dir, c.name)
		if err := os.Mkdir(cov, 0o700); err != nil {
			t.Fatal(err)
		}
		run := exec.CommandContext(t.Context(), bin, truePath) //nolint:gosec // the test's own build
		run.Env = append(os.Environ(), coverDir+"=")
		if c.coverDir {
			run.Env = append(run.Env, coverDir+"="+cov)
		}
		if out, err := run.CombinedOutput(); err != nil {
			t.Fatalf("%s: coverexec didn't exec true: %v\n%s", c.name, err, out)
		}
		counters, err := filepath.Glob(filepath.Join(cov, "covcounters.*"))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(counters) == 1; got != c.coverDir {
			t.Errorf("%s: %d counter files", c.name, len(counters))
		}
	}
}
