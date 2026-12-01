package platform

import (
	"errors"
	"io"
	"os"
)

// CloneFile makes dst, which mustn't exist, a copy of src, a regular file,
// with mode perm: a clone that shares src's blocks where the file system
// makes one (clonefile on macOS, FICLONE on Linux), otherwise a copy.
// Neither src nor dst is followed through a link.
func CloneFile(src, dst string, perm os.FileMode) error {
	// clonefile with CLONE_NOFOLLOW clones a link as a link.
	if fi, err := os.Lstat(src); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return errors.New(src + " isn't a regular file")
	}
	if err := cloneFile(src, dst); err == nil {
		return os.Chmod(dst, perm)
	}
	return copyFile(src, dst, perm)
}

// copyFile copies src, a regular file that isn't a link, into dst, a new
// file of mode perm.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.OpenFile(src, os.O_RDONLY|noFollow, 0) //nolint:gosec // the caller's own file
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New(src + " isn't a regular file")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, perm) //nolint:gosec // the caller's own new file
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(perm); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
