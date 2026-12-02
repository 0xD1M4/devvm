// coverexec replaces itself with the program its argument names, through
// platform.Exec, for TestWriteCoverage, which builds it with -cover: the
// coverage counters it leaves are the ones Exec wrote before the exec, as
// the process never reaches its own exit.
package main

import (
	"os"

	"github.com/devvmhq/devvm/internal/platform"
)

func main() {
	panic(platform.Exec(os.Args[1], os.Args[1:], os.Environ()))
}
