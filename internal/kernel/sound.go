package kernel

import (
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/paths"
)

// Sound checks the bundle with key, kept on this machine, as a start
// boots it from: its record is that bundle's, its kernel and initrd are
// what Lima boots on arch, and its subset's modules image has a zero head
// (backend.ZeroHead). devvm update builds a bundle again that isn't.
func Sound(d paths.Dirs, key, arch string) error {
	if _, err := ReadRecord(d, key); err != nil {
		return err
	}
	if err := backend.CheckKernel(d.KernelFile(key, paths.KernelImageFile), arch); err != nil {
		return err
	}
	if err := backend.CheckInitrd(d.KernelFile(key, paths.KernelInitrdFile)); err != nil {
		return err
	}
	head, _, err := backend.ReadHead(d.KernelFile(key, paths.KernelModulesFile), backend.DiskHeadLen)
	if err != nil {
		return err
	}
	return backend.ZeroHead(head)
}
