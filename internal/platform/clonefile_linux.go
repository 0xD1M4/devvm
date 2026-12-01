package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// noFollow refuses a link in a file's place.
const noFollow = unix.O_NOFOLLOW

// cloneFile clones src to dst with FICLONE, a reflink that shares src's
// blocks on a file system that has them (Btrfs, XFS), a link at src not
// followed: elsewhere it fails, leaving no dst.
func cloneFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|noFollow, 0) //nolint:gosec // the caller's own file
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, 0o600) //nolint:gosec // the caller's own new file
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		_ = out.Close()
		return errors.Join(err, os.Remove(dst))
	}
	return out.Close()
}
