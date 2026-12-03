//go:build unix

package cosign

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock takes the state folder's lock for one run, or fails at once when
// another run holds it, such as the timer's while a maintainer runs it by
// hand. The returned func lets it go; so does the process ending.
func Lock(dir string) (func(), error) { return LockFile(filepath.Join(dir, "lock"), false) }

// LockFile takes the lock of the file at path, waiting for it when wait
// and failing at once when another process holds it otherwise: the state
// folder's lock (Lock), which a base's build lets go and takes again, and
// the base build's own, base.lock.
func LockFile(path string, wait bool) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the state folder's own lock file
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another devvm-cosign run holds %s: %w", f.Name(), err)
	}
	return func() { _ = f.Close() }, nil
}
