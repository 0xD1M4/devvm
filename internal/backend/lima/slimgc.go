package lima

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/vmname"
)

// What devvm gc and devvm space ask of Lima for the slim layout
// (design.md's "gc"): the files in devvm's images folder its instances
// read (Backing), so no image or kernel bundle a VM boots goes, and its
// slim disks that no instance names (Unnamed), which gc --orphans
// deletes.

// Backing lists the files outside Lima's home that its instances read:
// each slim instance's base's root, which its start makes its root disk
// from, and the folder of the kernel bundle its config's kernel came
// from, which a start boots when the VM's state names no bundle (of), on
// both hosts; and on Linux, where every disk of a slim VM's is a qcow2 overlay,
// the backing file of each instance's main disk and of each slim disk it
// names, read with qemu-img info -U, as a running VM's QEMU holds its
// disks' locks. A disk no instance names is left out: gc --orphans
// deletes it, and no start reads it.
func (l *housekeeping) Backing(ctx context.Context) ([]backend.Backing, error) {
	return slimDisks{l.Lima}.backing(ctx)
}

func (l slimDisks) backing(ctx context.Context) ([]backend.Backing, error) {
	ins, err := l.list(ctx)
	if err != nil {
		return nil, err
	}
	var out []backend.Backing
	for _, in := range ins {
		if err := l.readable(in); err != nil {
			return nil, err
		}
		if key, ok := slimBaseOf(in); ok {
			out = append(out, backend.Backing{VM: in.Name, File: l.Dirs.SlimRoot(key)})
			// The bundle its config's kernel came from, which its start
			// boots when the VM's state names none (of).
			out = append(out, backend.Backing{VM: in.Name, File: filepath.Dir(in.Config.Images[0].Kernel.Location)})
		}
		if !l.overlays() {
			continue
		}
		files := []string{l.disk(in.Name)}
		for _, n := range slimNamed(in) {
			files = append(files, l.file(n))
		}
		for _, f := range files {
			if _, err := os.Lstat(f); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			info, err := l.diskInfo(ctx, f)
			if err != nil {
				return nil, err
			}
			// Cleaned, as overlayUsers compares it, so each caller compares
			// one form of the path.
			if info.Backing != "" {
				out = append(out, backend.Backing{VM: in.Name, File: filepath.Clean(info.Backing)})
			}
		}
	}
	return out, nil
}

// readable fails for an instance whose config Lima can't load
// (slim_vm_config_unreadable): what it boots and which disks it names are
// unknown, so Backing and Unnamed can't say, and gc, gc --orphans and a
// slim base's delete delete nothing it might need.
func (l slimDisks) readable(in instance) error {
	if in.unreadable {
		return msg.SlimVMConfigUnreadable(filepath.Join(l.Dirs.LimaVM(in.Name), "lima.yaml"), in.Name)
	}
	return nil
}

// users returns the instances but image whose start makes a root disk
// from key's root (Backing): a slim base's layers' images and every VM on
// it, which its image can't be deleted under.
func (l slimDisks) users(ctx context.Context, image vmname.VM, key string) ([]vmname.VM, error) {
	bs, err := l.backing(ctx)
	if err != nil {
		return nil, err
	}
	var users []vmname.VM
	for _, b := range bs {
		if b.VM != image && b.File == l.Dirs.SlimRoot(key) && !slices.Contains(users, b.VM) {
			users = append(users, b.VM)
		}
	}
	return users, nil
}

// unnamed returns devvm's slim disks in Lima's home that no instance
// names: a project VM's whose instance went outside devvm, or a build
// VM's whose delete was cut short.
func (l *housekeeping) unnamed(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(disksDir(l.Dirs.Lima))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var disks []string
	for _, e := range entries {
		if slimDiskRE.MatchString(e.Name()) {
			disks = append(disks, e.Name())
		}
	}
	if len(disks) == 0 {
		return nil, nil
	}
	ins, err := l.list(ctx)
	if err != nil {
		return nil, err
	}
	for _, in := range ins {
		if err := (slimDisks{l.Lima}).readable(in); err != nil {
			return nil, err
		}
		named := slimNamed(in)
		disks = slices.DeleteFunc(disks, func(n string) bool { return slices.Contains(named, n) })
	}
	return disks, nil
}

// Unnamed lists devvm's slim disks that no instance names (unnamed), with
// the disk each one's folder takes.
func (l *housekeeping) Unnamed(ctx context.Context) ([]backend.Unnamed, error) {
	names, err := l.unnamed(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]backend.Unnamed, 0, len(names))
	for _, n := range names {
		// 0 for one that can't be read: it's listed all the same.
		out = append(out, backend.Unnamed{Name: n, Size: platform.Du(slimDisks{l.Lima}.dir(n))})
	}
	return out, nil
}

// ForgetUnnamed deletes those of names that are still devvm's slim disks
// no instance names, read again first, in one limactl disk delete.
func (l *housekeeping) ForgetUnnamed(ctx context.Context, names []string) (int, error) {
	now, err := l.unnamed(ctx)
	if err != nil {
		return 0, err
	}
	var gone []string
	for _, n := range names {
		if slices.Contains(now, n) {
			gone = append(gone, n)
		}
	}
	if err := (slimDisks{l.Lima}).drop(ctx, msg.SlimDisksUnnamedDeleting(len(gone)), msg.SlimDisksUnnamedFailed(), gone); err != nil {
		return 0, err
	}
	return len(gone), nil
}
