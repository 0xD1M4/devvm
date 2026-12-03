// Command devvm-basebuild builds the published slim base: devvm's own
// recipe, in a container of a pinned image instead of a Lima VM, for CI
// and the co-signer, which must give the same bytes. Its code is in
// internal/basebuild. No user runs it: it's built from the release tag
// whose recipe it builds, as release.sh builds devvm.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/devvmhq/devvm/internal/basebuild"
)

func main() {
	// The run's own context, ended by Ctrl+C or TERM, which ends the
	// build and deletes its container.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := basebuild.Main(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
