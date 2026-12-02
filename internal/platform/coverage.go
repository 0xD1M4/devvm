package platform

import (
	"os"
	"runtime/coverage"
)

// coverDir is the variable that names the folder a devvm built with
// -cover writes its coverage in.
const coverDir = "GOCOVERDIR"

// writeCoverage writes a devvm built with -cover's coverage counters to
// GOCOVERDIR before it execs another program. Go writes them only as the
// process exits, which a process that execs never does, so without this
// the CLI tests' devvm counted nothing of a run that opens a shell. A
// devvm built without -cover, or with no GOCOVERDIR, writes nothing.
func writeCoverage() {
	dir := os.Getenv(coverDir)
	if dir == "" {
		return
	}
	_ = coverage.WriteCountersDir(dir) // a build without -cover has none to write, and the exec goes ahead either way
}
