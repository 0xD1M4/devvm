package lima

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim layer's or a shared tool's build VM (design.md's "Layers") is a
// slim VM of its own: a clone of its parent's image with an ID and root
// and modules disks named for it (slimDisks.names), made again before its
// start from its base's root and the kernel bundle its spec names, its
// disk grown to base's, and on Linux an overlay of its parent's. A layer's
// build ends with its seal (backend.LayerSealStep), and then its disks go,
// emptied from its config and deleted (slimBuilds.sealed), so an image's
// instance names none; on macOS the layer's disk, which every VM made
// from it starts from, must have a zero head, as Lima parses a main disk
// at every start. A tool's build VM is deleted with its disks (delete).

// knownHosts is the file in a Lima instance's folder in which Lima pins
// its guest's ssh host key.
const knownHosts = "ssh.known_hosts"

// slimBuilds is what Lima does with slim build VMs, on the Lima it's part
// of: a type of its own, as slimDisks is.
type slimBuilds struct{ *Lima }

// sets is the clone's --set options and size that make vm, a build VM
// cloned from the image from, a slim build VM: its ID and disks
// (slimDisks.sets) and base's disk, as the slim base's template is the
// smallest disk a slim VM has. None for a legacy image.
func (b slimBuilds) sets(vm vmname.VM, from instance) ([]string, error) {
	if _, slim := slimBaseOf(from); !slim {
		return nil, nil
	}
	sets, err := slimDisks(b).sets(vm, from, state.SlimLayout)
	if err != nil {
		return nil, err
	}
	return append(sets, "--disk="+gibString(backend.BaseDiskGiB)), nil
}

// steps is how many steps a slim build VM adds to its build's count: its
// disks made again before its start (one delete and two imports, and on
// Linux the overlay each import is of) and deleted after it.
func (b slimBuilds) steps() int {
	if b.overlays() {
		return 6
	}
	return 4
}

// layerSteps is how many steps spec's build adds when it's a slim
// layer's: its disks (steps), and its config emptied of them (sealed);
// none for any other image.
func (b slimBuilds) layerSteps(spec backend.ImageSpec) int {
	if !spec.SlimLayer() {
		return 0
	}
	return b.steps() + 1
}

// sealed ends a slim layer's build, its VM inst stopped and sealed: on
// macOS, its disk's first bytes must be zero, or the image is refused
// (slim_layer_refused), kept for inspection until the next build deletes
// it; then Lima's pin of the build VM's host key goes, and its disks,
// deleted before its config is emptied of them, so the image names none.
// Nothing for a legacy layer.
func (b slimBuilds) sealed(ctx context.Context, inst vmname.VM, image string) error {
	in, err := b.inspect(ctx, inst)
	if err != nil {
		return err
	}
	names := slimNamed(in)
	if len(names) == 0 {
		return nil
	}
	if b.OS == "darwin" {
		head, _, err := backend.ReadHead(b.disk(inst), backend.DiskHeadLen)
		if err == nil {
			err = backend.ZeroHead(head)
		}
		if err != nil {
			return msg.SlimLayerRefused(image, inst, err.Error()).Because(err)
		}
	}
	// Lima's pin of the build VM's host key, which every clone would copy
	// and devvm-init makes anew in each, so Lima's hostagent would refuse
	// it: each clone pins its own at its first start.
	if err := os.Remove(filepath.Join(b.Dirs.LimaVM(inst), knownHosts)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Deleted first (drop zeroes their first bytes, and --force deletes
	// disks a config names), so a run cut short between the two leaves no
	// disk that no instance names; a config naming deleted disks is
	// replaced in every clone.
	if err := slimDisks(b).dropOf(ctx, inst, names); err != nil {
		return err
	}
	return b.edit(ctx, inst, "--set", ".additionalDisks = []")
}

// cloneLayer makes a layer's instance, inst, a clone of its parent's
// (parentIn, stopped): a slim layer's a slim build VM (slimBuilds.sets),
// on Linux an overlay of its parent's disk, as its VMs' are.
func cloneLayer(ctx context.Context, l *Lima, spec backend.ImageSpec, parent vmname.VM, parentIn instance, inst vmname.VM) error {
	args := layerArgs(parent, inst)
	if spec.SlimLayer() {
		sets, err := slimBuilds{l}.sets(inst, parentIn)
		if err != nil {
			return err
		}
		if sets == nil {
			return fmt.Errorf("lima: %s isn't a slim image, so the slim layer %s can't be built on it", parent, spec.Image)
		}
		args = append(args, sets...)
	}
	if err := l.Runner.Run(ctx, msg.CloningImage(image.Name(spec.Image).Parent().String()), l.limactl(ctx, args...)); err != nil {
		return backend.Logged(msg.VMCreateFailed(inst))
	}
	if spec.SlimLayer() && l.overlays() {
		return l.overlay(ctx, parent, inst, spec.Layout)
	}
	return nil
}

// stopFailed stops an image's build VM, inst, whose build failed once it
// ran, leaving it for inspection: a slim layer's as a slim VM is stopped
// (Stop), as root in it may have written a header that holds Lima's stop.
func stopFailed(ctx context.Context, l *Lima, inst vmname.VM, spec backend.ImageSpec) {
	if spec.SlimLayer() {
		_ = l.Stop(ctx, inst)
		return
	}
	_ = l.stop(ctx, inst)
}

// stopBuilt stops an image's build VM, inst, once its recipe has run:
// flushed first, as a guest that ignores Lima's stop request is stopped
// hard (failed, which stops it, when that fails), but for a slim
// layer's, whose seal flushed it and took the keys ssh logs in with,
// which is stopped as a slim VM is (Stop).
func stopBuilt(ctx context.Context, l *Lima, inst vmname.VM, spec backend.ImageSpec, failed func(error) (backend.Built, error)) error {
	if spec.SlimLayer() {
		return l.Stop(ctx, inst)
	}
	if err := l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, "shell", "--workdir", "/", inst.String(), "sync")); err != nil {
		_, err := failed(backend.Logged(msg.StopFailed(inst)))
		return err
	}
	return l.stop(ctx, inst)
}
