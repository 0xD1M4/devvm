package lima

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim VM (design.md's "The disks Lima attaches") is a clone of its
// slim base's image instance, whose main disk, the VM's own, starts as
// the base's template. Its root and its modules are Lima disks of its
// own, devvm-<hash>-<random>-root and -mods (slimDisks.names), which its
// config names (additionalDisks, neither formatted nor mounted by Lima)
// and which devvm makes again before every start (slimDisks.remake): Lima
// converts an additional disk in place at each start on vz, following a
// backing file a header names, so no disk a VM wrote is one at its next
// start. Each is copied from a file nothing writes once it's built, the
// base's root and its kernel bundle's modules (slimDisks.of): with APFS's
// clone on macOS, and on Linux as a qcow2 overlay of devvm's, whose
// header devvm wrote. On macOS the main disk's first bytes are checked
// before every start too (slimDisks.checkHead), as Lima parses it.

// slimDisks is what Lima does with slim VMs' disks, on the Lima it's part
// of: a type of its own, as each of Lima's roles has one.
type slimDisks struct{ *Lima }

// slimDiskRE is a slim VM's disk's name: devvm-, the 14 hex digits that
// end the VM's name, 8 random hex digits and its role, root or mods; or a
// build VM's (an image's or a shared tool's, slimbuild.go), with build
// in the place of the hash, which no project VM's name ends with, so the
// first group is "", as vmname.VM's Hash is for a build VM.
var slimDiskRE = regexp.MustCompile(`^` + regexp.QuoteMeta(vmname.Prefix) + `(?:([0-9a-f]{` + fmt.Sprint(vmname.HashLen) + `})|` + buildDisk + `)-[0-9a-f]{8}-(root|mods)$`)

// buildDisk is what names a build VM's disk in the place of a project
// VM's hash.
const buildDisk = "build"

// The roles of a slim VM's disks, which end their names.
const (
	roleRoot = "root"
	roleMods = "mods"
)

// limaDisk is one of a VM's additionalDisks as Lima's config and --set
// have it: devvm's are neither formatted nor mounted by Lima's own boot
// script, which devvm-init refuses otherwise.
type limaDisk struct {
	Name   string `json:"name"`
	Format *bool  `json:"format,omitempty"`
	Mount  *bool  `json:"mount,omitempty"`
}

// UnmarshalJSON reads a disk as an object or, as Lima's YAML allows, its
// name alone.
func (d *limaDisk) UnmarshalJSON(b []byte) error {
	var name string
	if err := json.Unmarshal(b, &name); err == nil {
		*d = limaDisk{Name: name}
		return nil
	}
	type plain limaDisk
	return json.Unmarshal(b, (*plain)(d))
}

// names names a new slim VM's root and modules disks, in that order,
// with a random part no disk in Lima's home has: no VM, nor a VM made
// again while its old machine is aside, ever names another's. A build
// VM's, which isn't a project VM, have build in the place of its hash.
func (d slimDisks) names(vm vmname.VM) ([]string, error) {
	h, ok := vm.Hash()
	if !ok {
		h = buildDisk
	}
	for range 8 {
		var r [4]byte
		if _, err := rand.Read(r[:]); err != nil {
			return nil, err
		}
		names := []string{
			vmname.Prefix + h + "-" + hex.EncodeToString(r[:]) + "-" + roleRoot,
			vmname.Prefix + h + "-" + hex.EncodeToString(r[:]) + "-" + roleMods,
		}
		if !exists(d.dir(names[0])) && !exists(d.dir(names[1])) {
			return names, nil
		}
	}
	return nil, errors.New("lima: no free name for a VM's disks")
}

// exists reports whether path is there, a link included.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// sets is clone's --set edits that make vm, a clone of img in layout, a
// slim VM: its ID and its disks' names (slim.yaml's param and
// additionalDisks). None for a legacy VM. An image of the other layout
// than the VM's is refused: a slim VM from a legacy image would get disks
// it doesn't boot, and a legacy VM from a slim image none of the disks it
// needs.
func (d slimDisks) sets(vm vmname.VM, img instance, layout state.ImageLayout) ([]string, error) {
	_, slim := slimBaseOf(img)
	if slim != (layout == state.SlimLayout) {
		return nil, fmt.Errorf("lima: %s is an image of another layout than %s's, %s", img.Name, vm, layout)
	}
	if !slim {
		return nil, nil
	}
	id, err := newVMID()
	if err != nil {
		return nil, err
	}
	names, err := d.names(vm)
	if err != nil {
		return nil, err
	}
	disks := make([]limaDisk, len(names))
	for i, n := range names {
		disks[i] = limaDisk{Name: n, Format: ptr(false), Mount: ptr(false)}
	}
	return []string{"--set", ".param.devvm_vm_id=" + yqJSON(id), "--set", ".additionalDisks = " + yqJSON(disks)}, nil
}

// newVMID is a slim VM's ID, which devvm-init tells its first boot by
// (slim.yaml's param): 32 random hex digits.
func newVMID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// slimBaseOf is the image key of the slim base in boots, as its config
// has it from its image (slimImages): the kernel's command line's
// devvm.image=, and whether it boots one.
func slimBaseOf(in instance) (string, bool) {
	if in.Config == nil || len(in.Config.Images) != 1 || in.Config.Images[0].Kernel == nil {
		return "", false
	}
	for _, f := range strings.Fields(in.Config.Images[0].Kernel.Cmdline) {
		if k, ok := strings.CutPrefix(f, imageParam); ok && image.IsKey(k) {
			return k, true
		}
	}
	return "", false
}

// slimNamed is the names of the disks of devvm's slim VMs that in's
// config names, in order.
func slimNamed(in instance) []string {
	var names []string
	if in.Config == nil {
		return nil
	}
	for _, d := range in.Config.AdditionalDisks {
		if slimDiskRE.MatchString(d.Name) {
			names = append(names, d.Name)
		}
	}
	return names
}

// slimVM is a slim VM's disks as its start makes them, each Lima disk's
// name and the file on this machine it's made from, and the kernel and
// initrd its start puts in its Lima folder, which Lima boots.
type slimVM struct {
	names, sources []string
	kernel, initrd string
}

// of reads a VM's disks from its config (in), and whether it's slim: it
// names devvm's disks. A slim VM must name its own two disks and no
// other, unformatted and unmounted, and boot a slim base whose files are
// in devvm's images folder: the root of the base its command line names,
// and the kernel, initrd and modules of the kernel bundle k names, with
// its module set, or else of the bundle its kernel came from, the subset.
func (d slimDisks) of(in instance, k backend.Kernel) (slimVM, bool, error) {
	if len(slimNamed(in)) == 0 {
		return slimVM{}, false, nil
	}
	h, _ := in.Name.Hash()
	bad := func(why string) (slimVM, bool, error) {
		return slimVM{}, true, msg.SlimVMConfigRefused(filepath.Join(d.Dirs.LimaVM(in.Name), "lima.yaml"), in.Name, why)
	}
	disks := in.Config.AdditionalDisks
	if len(disks) != 2 {
		return bad("it names other disks than its root and modules")
	}
	s := slimVM{names: make([]string, 2), sources: make([]string, 2)}
	for i, disk := range disks {
		m := slimDiskRE.FindStringSubmatch(disk.Name)
		role := []string{roleRoot, roleMods}[i]
		switch {
		case m == nil || m[1] != h || m[2] != role:
			return bad("its disk " + disk.Name + " isn't its own " + role)
		case disk.Format == nil || *disk.Format || disk.Mount == nil || *disk.Mount:
			return bad("Lima would format or mount " + disk.Name)
		}
		s.names[i] = disk.Name
	}
	key, ok := slimBaseOf(in)
	if !ok {
		return bad("it boots no slim base")
	}
	kdir := filepath.Dir(in.Config.Images[0].Kernel.Location)
	bundle := filepath.Base(kdir)
	if !image.IsKey(bundle) || kdir != d.Dirs.Kernel(bundle) {
		return bad("its kernel isn't a kernel bundle's in " + d.Dirs.Kernels())
	}
	mods := paths.KernelModulesFile
	if k.Bundle != "" {
		if !image.IsKey(k.Bundle) {
			return slimVM{}, true, fmt.Errorf("lima: %q isn't a kernel bundle's key", k.Bundle)
		}
		bundle = k.Bundle
		if k.Full {
			mods = paths.KernelFullFile
		}
	}
	s.sources[0], s.sources[1] = d.Dirs.SlimRoot(key), d.Dirs.KernelFile(bundle, mods)
	s.kernel, s.initrd = d.Dirs.KernelFile(bundle, paths.KernelImageFile), d.Dirs.KernelFile(bundle, paths.KernelInitrdFile)
	return s, true, nil
}

// format is the format of a slim image's disk, src's, on Linux, where
// the guest of a VM made from it reaches its data and never a header:
// raw for a slim base's, the template, which Lima's QEMU keeps raw, and
// qcow2 for a slim layer's, which is devvm's overlay of its parent
// image's disk (imageDisk). Any other is refused, as then a guest would
// reach a header devvm didn't write.
func (d slimDisks) format(ctx context.Context, src vmname.VM) (string, error) {
	info, err := d.diskInfo(ctx, d.disk(src))
	if err != nil {
		return "", err
	}
	switch {
	case info.Format == "raw" && info.Backing == "":
		return info.Format, nil
	case info.Format == "qcow2" && d.imageDisk(info.Backing):
		return info.Format, nil
	}
	return "", fmt.Errorf("lima: %s's disk is %s, backed by %q, not a slim base's raw disk or a slim layer's overlay of its image's", src, info.Format, info.Backing)
}

// imageDisk reports whether path is the disk of an image's instance in
// devvm's Lima home.
func (d slimDisks) imageDisk(path string) bool {
	if path == "" || filepath.Base(path) != "disk" || filepath.Dir(filepath.Dir(path)) != filepath.Clean(d.Dirs.Lima) {
		return false
	}
	vm, err := vmname.ParseListed(filepath.Base(filepath.Dir(path)))
	if err != nil {
		return false
	}
	_, ok := vm.ImageKey()
	return ok
}

// disksDir is the folder of Lima's disks in its home, lima.
func disksDir(lima string) string { return filepath.Join(lima, "_disks") }

// dir is a Lima disk's folder, in Lima's home.
func (d slimDisks) dir(name string) string { return filepath.Join(disksDir(d.Dirs.Lima), name) }

// file is a Lima disk's file, which the VM writes.
func (d slimDisks) file(name string) string { return filepath.Join(d.dir(name), "datadisk") }

// remake makes a slim VM's root and modules disks again, as in, stopped,
// has them, from the kernel bundle k names (of): nothing for any other
// VM. Only once it's stopped, as Lima has them in use otherwise. On macOS
// it checks the VM's main disk first (checkHead). It puts the bundle's
// kernel and initrd, checked, in the VM's Lima folder (placeKernel), so
// a VM moves to another kernel with no edit, then on macOS zeroes the
// first bytes of the copies the VM wrote, so Lima reads nothing the VM
// put there, then deletes both in one call and imports each from its
// file, checked (backend.CheckDiskSource). A start cut short between the delete and
// the imports finds them gone, and the next start makes them.
func (d slimDisks) remake(ctx context.Context, in instance, stopped bool, k backend.Kernel) error {
	s, ok, err := d.of(in, k)
	if err != nil || !ok {
		return err
	}
	vm := in.Name
	if !stopped {
		return msg.SlimVMBusy(vm)
	}
	if err := backend.CheckDiskSource(s.sources[0]); err != nil {
		return msg.SlimDiskSourceRefused(s.sources[0], vm, err.Error()).Because(err)
	}
	same := d.SameVolume
	if same == nil {
		same = sameVolume
	}
	if d.OS == "darwin" && !same(s.sources[0], d.Dirs.Lima) {
		d.Warn(msg.SlimDisksCopied(d.Dirs.Lima, d.Dirs.Images(), vm))
	}
	// The kernel bundle's files: one that's damaged is built again by
	// devvm update once its folder is gone.
	for src, check := range map[string]func(string) error{
		s.sources[1]: backend.CheckDiskSource,
		s.kernel:     func(p string) error { return backend.CheckKernel(p, d.Arch) },
		s.initrd:     backend.CheckInitrd,
	} {
		if err := check(src); err != nil {
			return msg.SlimBundleDamaged(src, filepath.Dir(src), vm, err.Error()).Because(err)
		}
	}
	if d.OS == "darwin" {
		if err := d.checkHead(vm); err != nil {
			return err
		}
	}
	if err := d.placeKernel(vm, s); err != nil {
		return err
	}
	if err := d.drop(ctx, msg.SlimDisks(vm), msg.SlimDisksFailed(vm), s.names); err != nil {
		return err
	}
	for i, name := range s.names {
		if err := d.importDisk(ctx, vm, name, s.sources[i]); err != nil {
			return err
		}
	}
	return nil
}

// placeKernel puts s's kernel and initrd in vm's Lima folder, which Lima
// boots (Lima's kernel and initrd, as its create copied them in): each a
// clone of its bundle's on a file system that makes one, renamed into
// place, the kernel first. Each file is whole, the old or the new, but a
// start cut short between them can leave the new kernel with the old
// initrd: the next start, which this one's failure precedes, places both.
func (d slimDisks) placeKernel(vm vmname.VM, s slimVM) error {
	dir := d.Dirs.LimaVM(vm)
	for _, f := range []struct{ name, src string }{{paths.KernelImageFile, s.kernel}, {paths.KernelInitrdFile, s.initrd}} {
		name, src := f.name, f.src
		// A start killed between a clone and its rename left the clone:
		// the folder is the stopped VM's own, so nothing else writes there.
		if entries, err := os.ReadDir(dir); err == nil {
			for _, en := range entries {
				if strings.HasPrefix(en.Name(), "."+name+".devvm-") {
					_ = os.Remove(filepath.Join(dir, en.Name()))
				}
			}
		}
		tmp := filepath.Join(dir, "."+name+".devvm-"+rand.Text())
		if err := platform.CloneFile(src, tmp, 0o644); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

// sameVolume reports whether a and b are on one volume, as far as stat
// tells: an import from another volume is a full copy.
func sameVolume(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return true
	}
	fb, err := os.Stat(b)
	if err != nil {
		return true
	}
	return platform.SameDevice(fa, fb)
}

// checkHead checks the first bytes of vm's main disk, stopped, before
// Lima parses it: when they aren't zero, which only something in the VM
// writing past its file system does, devvm says why and asks to zero
// them. Only a terminal answers (--force never does), and a VM whose
// bytes stay doesn't start. A missing disk is Lima's to report.
func (d slimDisks) checkHead(vm vmname.VM) error {
	head, _, err := backend.ReadHead(d.disk(vm), backend.DiskHeadLen)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if backend.ZeroHead(head) == nil {
		return nil
	}
	yes, err := d.Ask(msg.SlimDiskHead(vm).RefusedWith(msg.SlimDiskHeadRefused(vm)).About(msg.SlimDiskHeadWhy(vm)))
	if err != nil {
		return err
	}
	if !yes {
		return msg.SlimDiskHeadKept(vm)
	}
	return zeroHead(d.disk(vm))
}

// zeroHead writes zeros over the first bytes of path, a regular file
// that isn't a link, which a VM wrote as its disk. A missing one is left
// so.
func zeroHead(path string) error {
	f, err := openWritable(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	_, err = f.WriteAt(make([]byte, min(int64(backend.DiskHeadLen), f.Info.Size())), 0)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// openWritable opens path, a regular file that isn't a link, for writing.
// A copy still 0444, its import's chmod cut short, is made the user's
// first: devvm's own file in its Lima home, which no VM writes.
func openWritable(path string) (*safefile.File, error) {
	f, err := safefile.Open(path, safefile.Opts{Write: true})
	if !errors.Is(err, fs.ErrPermission) {
		return f, err
	}
	fi, lerr := os.Lstat(path)
	if lerr != nil || !fi.Mode().IsRegular() {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	return safefile.Open(path, safefile.Opts{Write: true})
}

// drop deletes slim disks, names, in one limactl disk delete, under step's
// status line, failing with failed: --force makes it delete a disk a
// VM's config names or a stale lock holds (a start that was killed), each
// one's first bytes zeroed first on macOS, where Lima parses it as it
// deletes it. Nothing for none. A missing one is skipped.
func (d slimDisks) drop(ctx context.Context, step, failed msg.M, names []string) error {
	if len(names) == 0 {
		return nil
	}
	if err := d.zeroHeads(names); err != nil {
		return err
	}
	args := slices.Concat([]string{"disk", "delete", "--tty=false", "--force"}, names)
	if err := d.Runner.Run(ctx, step, d.limactl(ctx, args...)); err != nil {
		return backend.Logged(failed)
	}
	return nil
}

// dropOf deletes vm's slim disks, names (drop), saying so: a VM's or a
// build VM's that's deleted, or whose disks go.
func (d slimDisks) dropOf(ctx context.Context, vm vmname.VM, names []string) error {
	return d.drop(ctx, msg.SlimDisksDeleting(vm), msg.SlimDisksDeleteFailed(vm), names)
}

// zeroHeads writes zeros over the first bytes of each of the disks names,
// which a stopped VM wrote, on macOS, where Lima parses a raw disk the VM
// writes as it deletes it; on Linux each is devvm's overlay, its header
// devvm's own.
func (d slimDisks) zeroHeads(names []string) error {
	if d.OS != "darwin" {
		return nil
	}
	for _, n := range names {
		if err := zeroHead(d.file(n)); err != nil {
			return err
		}
	}
	return nil
}

// stopVM stops in, a slim VM on macOS that isn't stopped: with --force
// when force is set, as for a broken VM, else as Lima stops a VM and then
// with --force when that fails, as stopped at all is what counts. Lima's
// hostagent and limactl stop --force parse each of its disks as they stop
// it, and a header the VM wrote there can fail that parse (a backing file
// that names itself takes every descriptor) or hold it for good (one that
// names a FIFO), so every stop after it would fail. So each forced stop
// gets ForceWait, and when it fails leaving neither the hostagent nor the
// driver, so nothing the VM runs can write its disks, devvm zeroes its
// copies' first bytes and stops it with --force once more, which then
// parses nothing the VM wrote.
func (d slimDisks) stopVM(ctx context.Context, in instance, force bool) error {
	vm := in.Name
	if !force {
		if err := d.stop(ctx, vm); err == nil {
			return nil
		}
	}
	err := d.forced(ctx, vm)
	if err == nil || ctx.Err() != nil {
		return err
	}
	now, ierr := d.inspect(ctx, vm)
	if ierr != nil || now.HostAgentPID != 0 || now.DriverPID != 0 {
		return err
	}
	if err := d.zeroHeads(slimNamed(in)); err != nil {
		return err
	}
	return d.forced(ctx, vm)
}

// forced stops vm with --force, for ForceWait at most.
func (d slimDisks) forced(ctx context.Context, vm vmname.VM) error {
	fctx, cancel := context.WithTimeout(ctx, d.ForceWait)
	defer cancel()
	if err := d.stop(fctx, vm, "--force"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

// importDisk makes vm's Lima disk name from src: on macOS the file
// itself, which Lima clones on APFS, and on Linux a qcow2 overlay of it
// that devvm writes, with its backing format named (raw), as a copy there
// would be a full one. The copy is the user's alone (0600), as a clone
// keeps its source's 0444, which vz can't open for writing.
func (d slimDisks) importDisk(ctx context.Context, vm vmname.VM, name, src string) error {
	file := src
	if d.overlays() {
		dir, err := os.MkdirTemp("", "devvm-disk.")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		file = filepath.Join(dir, "disk.qcow2")
		if err := d.Runner.Run(ctx, msg.SlimDisks(vm), qemuImg(ctx, "create", "-q", "-f", "qcow2", "-b", src, "-F", "raw", file)); err != nil {
			return backend.Logged(msg.SlimDisksFailed(vm))
		}
	}
	if err := d.Runner.Run(ctx, msg.SlimDisks(vm), d.limactl(ctx, "disk", "import", "--tty=false", name, file)); err != nil {
		return backend.Logged(msg.SlimDisksFailed(vm))
	}
	return os.Chmod(d.file(name), 0o600)
}

// console is the console log a slim VM's boot writes why it stopped to,
// as Lima keeps it for in's driver: vz's virtio console, or QEMU's serial
// port.
func (d slimDisks) console(in instance) string {
	name := serialLog
	if in.VMType == "vz" || in.VMType == "" && d.OS == "darwin" {
		name = serialvLog
	}
	return filepath.Join(d.Dirs.LimaVM(in.Name), name)
}

// Forget deletes the slim disks of vm, which Lima no longer has, that no
// instance names: those a VM's start, killed, or a Lima delete outside
// devvm left (devvm gc --orphans). It reads Lima's disks' folder, so a
// VM with none runs no command. A VM Lima has is refused.
func (l *housekeeping) Forget(ctx context.Context, vm vmname.VM) error {
	h, ok := vm.Hash()
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(disksDir(l.Dirs.Lima))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var mine []string
	for _, e := range entries {
		if m := slimDiskRE.FindStringSubmatch(e.Name()); m != nil && m[1] == h {
			mine = append(mine, e.Name())
		}
	}
	if len(mine) == 0 {
		return nil
	}
	ins, err := l.list(ctx)
	if err != nil {
		return err
	}
	for _, in := range ins {
		if in.Name == vm {
			// Not a message, as Leftovers.Forget's "its backend has it"
			// isn't: every caller has just deleted vm, or found Lima
			// without it under the creation lock, so only a limactl
			// that broke its word gets here.
			return fmt.Errorf("lima: %s is still there", vm)
		}
		mine = slices.DeleteFunc(mine, func(n string) bool { return slices.Contains(slimNamed(in), n) })
	}
	return slimDisks{l.Lima}.dropOf(ctx, vm, mine)
}
