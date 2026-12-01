package kernel

import (
	"errors"
	"io/fs"
	"os"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/paths"
)

// Sound checks the bundle with key, kept on this machine, as a start
// boots it from (Bootable), with its subset's modules image, and its full
// set's when it has one (backend.CheckDiskSource). devvm update builds a
// bundle again that isn't, once its folder is deleted.
func Sound(d paths.Dirs, key, arch string) error {
	if err := Bootable(d, key, arch); err != nil {
		return err
	}
	if err := backend.CheckDiskSource(d.KernelFile(key, paths.KernelModulesFile)); err != nil {
		return err
	}
	return FullSetSound(d, key)
}

// Bootable checks the bundle with key, kept on this machine, but for its
// modules: its record is that bundle's, and its kernel and initrd are what
// a backend boots on arch.
func Bootable(d paths.Dirs, key, arch string) error {
	if _, err := ReadRecord(d, key); err != nil {
		return err
	}
	if err := backend.CheckKernel(d.KernelFile(key, paths.KernelImageFile), arch); err != nil {
		return err
	}
	return backend.CheckInitrd(d.KernelFile(key, paths.KernelInitrdFile))
}

// Gone reports whether the folder of the bundle with key isn't on this
// machine at all, which devvm update builds again when it's the current
// bundle's, rather than there and damaged, which is deleted first.
func Gone(d paths.Dirs, key string) bool {
	_, err := os.Lstat(d.Kernel(key))
	return errors.Is(err, fs.ErrNotExist)
}

// HasFullSet reports whether the bundle with key has its full set's
// modules image on this machine, sound or not.
func HasFullSet(d paths.Dirs, key string) bool {
	_, err := os.Lstat(d.KernelFile(key, paths.KernelFullFile))
	return err == nil
}

// FullSetSound checks the full set's modules image of the bundle with
// key: nil when it's sound, or when the bundle has none yet, which a
// launch builds when it's asked for.
func FullSetSound(d paths.Dirs, key string) error {
	if err := backend.CheckDiskSource(d.KernelFile(key, paths.KernelFullFile)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
