package lima

import (
	"context"
	"io"
	"path"
	"sync/atomic"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim base (design.md's "The slim base") builds in a VM of Ubuntu's
// pinned cloud image, as a legacy base does, under the image's own
// instance name. Its recipe's steps make a root in it, run base.sh and the
// features in a chroot of that root, and leave its files in out/, which
// devvm takes (backend.Slim); then the build VM goes, and the image's
// instance is made again from those files, with slim.yaml: the template
// as its disk, the kernel and initrd booted directly, with base's key on
// the kernel's command line. It never starts, and its VMs are clones of
// it (slimvm.go), as a slim layer's build VM is (slimbuild.go).

// buildable refuses spec in a layout Lima doesn't build: a slim image but
// a base from Ubuntu and a layer on one (image_layout_unbuilt), such as a
// slim --from base, which devvm never asks for, as a --from base keeps
// the legacy layout.
func buildable(spec backend.ImageSpec) error {
	if spec.SlimBase() || spec.SlimLayer() && spec.From == nil {
		return nil
	}
	return layoutBuilt(spec.Image, spec.Layout)
}

// slimCmdline is a slim VM's kernel command line on a host of goos and
// goarch: its console, which Lima logs (vz's virtio console, QEMU's
// serial port), quiet, systemd told the console's size so it doesn't
// ask, eth0 by its name and no dummy device, the key of the root the
// initrd mounts (devvm.base=), and the image key of the base whose folder
// holds it (devvm.image=), which devvm reads back (slimBaseOf).
func slimCmdline(goos, goarch string, f backend.SlimFiles) string {
	console := "hvc0"
	if goos == "linux" {
		console = "ttyS0"
		if goarch == "arm64" {
			console = "ttyAMA0"
		}
	}
	return "console=" + console + " quiet systemd.show_status=0 TERM=linux systemd.tty.term.console=linux " +
		"systemd.tty.rows.console=24 systemd.tty.columns.console=80 net.ifnames=0 dummy.numdummies=0 devvm.base=" + f.Root +
		" " + imageParam + f.Key
}

// imageParam names a slim base's image key on the kernel's command line.
const imageParam = "devvm.image="

// slimImages is a slim base's instance's images on a host of goos and
// goarch: its template as the disk, its bundle's kernel and initrd, and
// slimCmdline.
func slimImages(goos, goarch string, f backend.SlimFiles) []limaImage {
	return []limaImage{{
		Location: f.Template, Arch: limaArch(goarch),
		Kernel: &limaKernel{Location: f.Kernel, Cmdline: slimCmdline(goos, goarch, f)},
		Initrd: &limaFile{Location: f.Initrd},
	}}
}

// slimSteps is how many steps a slim base's build adds to the count:
// taking its files out (takeSlim), the build VM's deletion and the
// image's instance's creation, which a kernel bundle's build alone
// doesn't make, and around each step in its root, the CAs' and sudo's
// scripts that host needs.
func slimSteps(spec backend.ImageSpec, host backend.HostProxy) int {
	if spec.Slim == nil {
		return 0
	}
	n := 3
	if spec.Bundle {
		n = 2
	}
	for _, s := range spec.Recipe.Steps {
		if !inRoot(s) {
			continue
		}
		if !spec.Trust.None() {
			n += 2
		}
		if !host.None() {
			n += 2
		}
	}
	return n
}

// remakeSlim, for a slim base (spec's Slim), deletes the build VM inst,
// stopped, and makes the image's instance under its name from files, with
// yaml's settings (slim.yaml) and size, at the template's disk: created is false
// meanwhile, so a failure's cleanup deletes what's left of it. A kernel
// bundle's build alone (spec's Bundle) makes no image. Nothing for any
// other image.
func (l *images) remakeSlim(ctx context.Context, inst vmname.VM, spec backend.ImageSpec, yaml []byte, size backend.Size, files backend.SlimFiles, created *atomic.Bool) error {
	if spec.Slim == nil {
		return nil
	}
	created.Store(false)
	if err := l.delete(ctx, inst); err != nil {
		return err
	}
	if spec.Bundle {
		return nil
	}
	size.DiskGiB = backend.SlimTemplateGiB
	if err := l.create(ctx, msg.Creating(inst), inst, yaml, createArgs(inst, slimImages(l.OS, l.Arch, files), size)); err != nil {
		return err
	}
	created.Store(true)
	return nil
}

// slimExports are a slim base's build's own variables, which each step
// gets before its script: its root's key, which the root's devvm/root-key
// holds (assets/slim/build.sh image). Nothing for any other build, a
// kernel bundle's alone among them.
func slimExports(spec backend.ImageSpec) []byte {
	if spec.Root == "" {
		return nil
	}
	return []byte("export DEVVM_ROOT_KEY=" + spec.Root + "; ")
}

// takeSlim hands s.Take a tar stream of the build VM's out/
// (assets/slim/build.sh out), made as root, the template in it sparse,
// as a step of the build's under a status line of its own; nothing for a
// build without s.
func takeSlim(ctx context.Context, l *Lima, vm vmname.VM, s *backend.Slim) (backend.SlimFiles, error) {
	var files backend.SlimFiles
	if s == nil {
		return files, nil
	}
	defer l.StepStatus(ctx, msg.TakingSlim(vm))()
	err := takeOut(ctx, l, vm, []string{"sudo", "bash", path.Join(backend.SlimDir, "files", "build.sh"), "out"},
		func(r io.Reader) error {
			var err error
			files, err = s.Take(r)
			return err
		}, msg.SlimTakeFailed(vm))
	return files, err
}

// chrootArgv is the argv of limactl shell that runs a script on its
// standard input in vm, in a chroot of dir as root (image.Step's Chroot),
// with shell (sh or bash) and args: its home the root's /etc/skel, so
// what it sets up for a user is every user's.
func chrootArgv(vm vmname.VM, dir, shell string, args []string) []string {
	argv := []string{
		"shell", "--workdir", "/", vm.String(), "sudo", "chroot", dir,
		"/usr/bin/env", "HOME=/etc/skel", "USER=root", "LOGNAME=root", shell, "-s",
	}
	if len(args) > 0 {
		argv = append(append(argv, "--"), args...)
	}
	return argv
}

// inRoot is s run in the root, where the user's CAs and the build's proxy
// for sudo go too while it runs: around each step in a chroot, as around
// the build's steps in the VM itself.
func inRoot(s image.Step) bool { return s.Chroot != "" }
