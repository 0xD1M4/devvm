package assets

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// erofsDisk is a disk's first 4 KiB as the initrd reads them: EROFS's
// magic at 1024 and its volume label at 1088.
func erofsDisk(label string) string {
	b := make([]byte, 4096)
	copy(b[1024:], []byte{0xe2, 0xe1, 0xf5, 0xe0})
	copy(b[1088:], label)
	return string(b)
}

// initrdHarness is the initrd's machine: busybox's applets that the
// initrd holds (mkinitrd.sh's list), the ones that only read lent from
// this machine and the rest fakes, the command line with base's key
// abc123, the two modules, and four disks: the VM's own (ext4), a root
// of another base, the root of this base and the modules.
func initrdHarness(t *testing.T) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "dd", "od", "tr", "cat")
	h.fake(t, "mount", mountFake)
	h.fake(t, "umount", mountFake)
	h.fake(t, "insmod", "")
	h.fake(t, "sleep", "")
	h.fake(t, "switch_root", "")
	h.fake(t, "poweroff", poweroffFake)
	for _, d := range []string{"dev", "proc", "sys", "root"} {
		must(t, os.MkdirAll(filepath.Join(h.root, d), 0o750))
	}
	h.put(t, "proc/cmdline", "console=hvc0 quiet systemd.show_status=0 devvm.base=abc123 net.ifnames=0\n")
	h.put(t, "modules", "dep.ko\nerofs.ko\noverlay.ko\n")
	h.put(t, "dev/vda", strings.Repeat("\x00", 4096))
	h.put(t, "dev/vdb", erofsDisk("devvm-root"))
	h.put(t, "dev/vdb.tree/devvm/base-key", "fed987\n")
	h.put(t, "dev/vdc", erofsDisk("devvm-root"))
	h.put(t, "dev/vdc.tree/devvm/base-key", "abc123\n")
	h.put(t, "dev/vdc.tree/usr/lib/devvm/overlay-init", "#!/bin/bash\n")
	must(t, os.Chmod(filepath.Join(h.root, "dev/vdc.tree/usr/lib/devvm/overlay-init"), 0o700)) //nolint:gosec // G302: the shim must be executable
	h.put(t, "dev/vdd", erofsDisk("devvm-mods"))
	return h
}

// napped returns the seconds the fake sleep was asked for, in all.
func napped(t *testing.T, calls []string) float64 {
	t.Helper()
	var s float64
	for _, c := range calls {
		if d, ok := strings.CutPrefix(c, "sleep "); ok {
			f, err := strconv.ParseFloat(d, 64)
			must(t, err)
			s += f
		}
	}
	return s
}

// The initrd loads its modules in the order its list gives, mounts the
// root whose base key is the command line's, skipping another base's,
// and hands over to the shim on it, never powering the VM off. It runs
// on busybox's applets alone: the harness's PATH has only those.
func TestInitrdFindsItsBase(t *testing.T) {
	h := initrdHarness(t)
	out, ok := h.run(t, "/bin/sh", "initrd-init")
	if !ok {
		t.Fatalf("initrd-init failed:\n%s", out)
	}
	calls := h.calls(t)
	var insmods []string
	for _, c := range calls {
		if strings.HasPrefix(c, "insmod ") {
			insmods = append(insmods, filepath.Base(c))
		}
	}
	if want := []string{"dep.ko", "erofs.ko", "overlay.ko"}; !slices.Equal(insmods, want) {
		t.Errorf("insmod: %v, want %v", insmods, want)
	}
	r := h.root
	for _, want := range []string{
		"mount -t erofs -o ro " + r + "/dev/vdb " + r + "/root",
		"umount " + r + "/root",
		"mount -t erofs -o ro " + r + "/dev/vdc " + r + "/root",
		"mount --move " + r + "/dev " + r + "/root/dev",
		"switch_root " + r + "/root /usr/lib/devvm/overlay-init",
	} {
		if !slices.Contains(calls, want) {
			t.Errorf("no %q in:\n%s", want, strings.Join(calls, "\n"))
		}
	}
	if hasCall(calls, "poweroff") || hasCall(calls, "mount -t erofs -o ro "+r+"/dev/vdd") {
		t.Errorf("powered off, or mounted the modules as root:\n%s", strings.Join(calls, "\n"))
	}
}

// Without its base's root, a key on the command line, or a module it
// needs, the initrd says why on the console and powers the VM off, and
// never hands over.
func TestInitrdPowersOff(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *slimHarness)
		says   string
	}{
		"another base's root only": {func(t *testing.T, h *slimHarness) { h.put(t, "dev/vdc.tree/devvm/base-key", "fed987\n") }, "no devvm-root disk for base abc123"},
		"no key":                   {func(t *testing.T, h *slimHarness) { h.put(t, "proc/cmdline", "console=hvc0 quiet\n") }, "no devvm.base="},
		"a bad key":                {func(t *testing.T, h *slimHarness) { h.put(t, "proc/cmdline", "devvm.base=../x\n") }, "no devvm.base="},
		"a hidden key":             {func(t *testing.T, h *slimHarness) { h.put(t, "proc/cmdline", "devvm.base=.x\n") }, "no devvm.base="},
		"a root without its shim": {func(t *testing.T, h *slimHarness) {
			must(t, os.Remove(filepath.Join(h.root, "dev/vdc.tree/usr/lib/devvm/overlay-init")))
		}, "no shim to run"},
		"a module that won't load": {func(t *testing.T, h *slimHarness) { h.fake(t, "insmod", `case $1 in *erofs.ko) exit 1 ;; esac`) }, "can't load erofs.ko"},
		"no modules list":          {func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "modules"))) }, "no modules list"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := initrdHarness(t)
			tc.change(t, h)
			out, _ := h.run(t, "/bin/sh", "initrd-init")
			calls := h.calls(t)
			if !hasCall(calls, "poweroff -f") || hasCall(calls, "switch_root") || !strings.Contains(out, tc.says) {
				t.Errorf("want a poweroff saying %q, got:\n%s\ncalls:\n%s", tc.says, out, strings.Join(calls, "\n"))
			}
			// Waiting for a disk that never comes takes 5 s, for virtio's late disks.
			if s := napped(t, calls); name == "another base's root only" && (s < 5 || s > 6) {
				t.Errorf("waited %.2f s for its root, want 5 to 6", s)
			}
		})
	}
}

// The modules image's metadata, as the build writes it.
const (
	modsRelease = "7.0.0-44-generic"
	modsVersion = "7.0.0-44.44"
	modsKey     = "0a1b2c3d4e5f"
)

// shimHarness is the shim's machine: four disks (the VM's own ext4
// disk, the root, the modules and cidata) as blkid reads them, the
// VM's disk as large as its file system, and fakes for every command
// that changes anything.
func shimHarness(t *testing.T) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "mkdir", "rm", "mv")
	h.fake(t, "blkid", `last=; for a; do last=$a; done; [ -f "$last.blkid" ] || exit 2; /bin/cat "$last.blkid"`)
	h.fake(t, "mount", mountFake)
	h.fake(t, "mountpoint", mountpointFake)
	h.fake(t, "e2fsck", `[ ! -f "$T/e2fsck.rc" ] || exit "$(/bin/cat "$T/e2fsck.rc")"`)
	h.fake(t, "blockdev", `/bin/cat "$2.size"`)
	h.fake(t, "dumpe2fs", `printf 'Filesystem volume name:   devvm-disk\nBlock count:              %s\nBlock size:               4096\n' "$(/bin/cat "$2.blocks")"`)
	h.fake(t, "resize2fs", "")
	h.fake(t, "modprobe", "")
	h.fake(t, "uname", `echo `+modsRelease)
	h.fake(t, "sync", "")
	h.fake(t, "sleep", "")
	h.fake(t, "chroot", "")
	h.fake(t, "poweroff", poweroffFake)
	for _, d := range []string{"dev", "proc", "sys", "usr/lib/devvm/mnt/disk", "usr/lib/devvm/mnt/root", "usr/lib/devvm/mnt/mods"} {
		must(t, os.MkdirAll(filepath.Join(h.root, d), 0o750))
	}
	h.put(t, "dev/vda", "")
	h.put(t, "dev/vda.blkid", "TYPE=ext4\nLABEL=devvm-disk\n")
	h.put(t, "dev/vda.size", strconv.Itoa(100<<30))
	h.put(t, "dev/vda.blocks", strconv.Itoa(100<<30/4096))
	h.put(t, "dev/vdb", "")
	h.put(t, "dev/vdb.blkid", "TYPE=erofs\nLABEL=devvm-root\n")
	h.put(t, "dev/vdc", "")
	h.put(t, "dev/vdc.blkid", "TYPE=erofs\nLABEL=devvm-mods\n")
	h.put(t, "dev/vdc.tree/devvm/release", modsRelease+"\n")
	h.put(t, "dev/vdc.tree/devvm/package-version", modsVersion+"\n")
	h.put(t, "dev/vdc.tree/devvm/key", modsKey+"\n")
	h.put(t, "dev/vdd", "")
	h.put(t, "dev/vdd.blkid", "TYPE=iso9660\nLABEL=cidata\n")
	h.put(t, "usr/lib/devvm/mnt/root/sbin/init", "")
	return h
}

// runShim runs the shim with each bash, a fresh harness from setup for
// each, and calls check with the harness, its output and whether it
// succeeded.
func runShim(t *testing.T, setup func() *slimHarness, check func(h *slimHarness, out string, ok bool)) {
	t.Helper()
	for _, bash := range bashes(t) {
		h := setup()
		out, ok := h.run(t, bash, "overlay-init")
		check(h, out+"(bash "+bash+")", ok)
	}
}

// The shim checks the VM's disk, mounts it, puts the root overlay on it,
// binds the data folders from it and checks each bind, mounts the
// modules under an overlay whose upper folder is keyed by the image's
// package version and key and marked new for devvm-kmod, loads
// virtio_rng, and hands over to systemd, in that order. It never formats
// a disk, and never grows a file system that fills its disk.
func TestShimBoots(t *testing.T) {
	runShim(t, func() *slimHarness { return shimHarness(t) }, func(h *slimHarness, out string, ok bool) {
		if !ok {
			t.Fatalf("overlay-init failed:\n%s", out)
		}
		r := h.root
		m := r + "/usr/lib/devvm/mnt"
		k := m + "/disk/kmod/" + modsVersion + "-" + modsKey
		want := []string{
			"e2fsck -p " + r + "/dev/vda",
			"mount -t ext4 -o noinit_itable,discard " + r + "/dev/vda " + m + "/disk",
			"mount -t overlay overlay -o lowerdir=" + r + "/,upperdir=" + m + "/disk/system/upper,workdir=" + m + "/disk/system/work,redirect_dir=on,index=off,metacopy=off " + m + "/root",
			"mountpoint -q " + m + "/root",
			"mount --bind " + m + "/disk/home " + m + "/root/home",
			"mountpoint -q " + m + "/root/home",
			"mount --bind " + m + "/disk/docker " + m + "/root/var/lib/docker",
			"mountpoint -q " + m + "/root/var/lib/docker",
			"mount --bind " + m + "/disk/containerd " + m + "/root/var/lib/containerd",
			"mountpoint -q " + m + "/root/var/lib/containerd",
			"mount --bind " + m + "/disk/nix " + m + "/root/nix",
			"mountpoint -q " + m + "/root/nix",
			"mount -t erofs -o ro " + r + "/dev/vdc " + m + "/mods",
			"mount -t overlay overlay -o lowerdir=" + m + "/mods,upperdir=" + k + "/upper,workdir=" + k + "/work " + m + "/root/usr/lib/modules/" + modsRelease,
			"mountpoint -q " + m + "/root/usr/lib/modules/" + modsRelease,
			"modprobe -d " + m + "/root virtio_rng",
			"mount --move " + r + "/dev " + m + "/root/dev",
			"mount --move " + r + "/proc " + m + "/root/proc",
			"mount --move " + r + "/sys " + m + "/root/sys",
			"mount --move . /",
			"chroot . /sbin/init",
		}
		var got []string
		for _, c := range h.calls(t) {
			if !strings.HasPrefix(c, "blkid ") && !strings.HasPrefix(c, "blockdev ") && !strings.HasPrefix(c, "dumpe2fs ") && c != "uname -r" {
				got = append(got, strings.TrimSpace(c))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("calls:\n%s\nwant:\n%s\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), out)
		}
		if _, err := os.Stat(k + "/upper/.devvm-kmod-new"); err != nil {
			t.Errorf("no mark of a new modules folder: %v", err)
		}
		if strings.Contains(out, "mkfs") || strings.Contains(out, "not found") {
			t.Errorf("ran a command it doesn't have:\n%s", out)
		}
	})
}

// A disk larger than its file system, as after Lima grows a template or
// a VM's size, is checked in full and grown offline before it's mounted.
func TestShimGrowsTheFileSystem(t *testing.T) {
	runShim(t, func() *slimHarness {
		h := shimHarness(t)
		h.put(t, "dev/vda.blocks", strconv.Itoa(1<<30/4096))
		return h
	}, func(h *slimHarness, out string, ok bool) {
		calls := h.calls(t)
		r := h.root
		i := slices.Index(calls, "e2fsck -f -p "+r+"/dev/vda")
		j := slices.Index(calls, "resize2fs "+r+"/dev/vda")
		k := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "mount -t ext4 ") })
		if !ok || i < 0 || j < i || k < j {
			t.Errorf("want e2fsck -f, then resize2fs, then the mount:\n%s\n%s", strings.Join(calls, "\n"), out)
		}
	})
}

// A modules folder that a boot already made keeps its upper layer, and
// isn't marked new again.
func TestShimKeepsItsModulesFolder(t *testing.T) {
	runShim(t, func() *slimHarness {
		h := shimHarness(t)
		h.put(t, "dev/vda.tree/kmod/"+modsVersion+"-"+modsKey+"/upper/updates/dkms/hello.ko", "")
		must(t, os.MkdirAll(filepath.Join(h.root, "dev/vda.tree/kmod", modsVersion+"-"+modsKey, "work"), 0o750))
		return h
	}, func(h *slimHarness, out string, ok bool) {
		k := filepath.Join(h.root, "usr/lib/devvm/mnt/disk/kmod", modsVersion+"-"+modsKey, "upper")
		if _, err := os.Stat(filepath.Join(k, ".devvm-kmod-new")); !ok || err == nil {
			t.Errorf("marked a kept modules folder new:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(k, "updates/dkms/hello.ko")); err != nil {
			t.Errorf("the kept module is gone: %v", err)
		}
	})
}

// The shim keeps the modules folder this boot uses and the one the boot
// before a move used, recorded with their kernels' releases in
// kmod/.booted, and deletes every other kernel's, and a half-made one;
// it writes the kernels whose headers stay for devvm-kmod. A boot on the
// same folder keeps the previous one it had, and a fallback to the
// previous kernel keeps the one it fell back from.
func TestShimKeepsTwoModulesFolders(t *testing.T) {
	cur := modsVersion + "-" + modsKey
	for _, c := range []struct {
		name, booted string
		folders      []string
		kept         []string
		wantBooted   string
		wantKept     string
		unwritable   bool // the record can't be written
	}{
		{
			name: "a move", booted: "7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n7.0.0-42.42-bbbbbbbbbbbb 7.0.0-42-generic\n",
			folders: []string{"7.0.0-43.43-aaaaaaaaaaaa", "7.0.0-42.42-bbbbbbbbbbbb", "7.0.0-41.41-cccccccccccc.new"},
			kept:    []string{"7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n",
			wantKept: modsRelease + "\n7.0.0-43-generic\n",
		},
		{
			name: "the same kernel again", booted: cur + " " + modsRelease + "\n7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n",
			folders: []string{cur, "7.0.0-43.43-aaaaaaaaaaaa", "7.0.0-42.42-bbbbbbbbbbbb"},
			kept:    []string{"7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n",
			wantKept: modsRelease + "\n7.0.0-43-generic\n",
		},
		{
			name: "a first boot", folders: nil, kept: []string{cur},
			wantBooted: cur + " " + modsRelease + "\n", wantKept: "",
		},
		// No record of the boot before, or one that isn't one: every
		// folder, and every kernel's headers, stay, and the record says the
		// previous folder is unknown, so the boots after keep them too,
		// until one that moves.
		{
			name: "a record that isn't one", booted: "../x y\n", folders: []string{"7.0.0-43.43-aaaaaaaaaaaa"},
			kept: []string{"7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n? ?\n", wantKept: "",
		},
		{
			name: "no record", folders: []string{"7.0.0-43.43-aaaaaaaaaaaa", "7.0.0-42.42-bbbbbbbbbbbb"},
			kept: []string{"7.0.0-42.42-bbbbbbbbbbbb", "7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n? ?\n", wantKept: "",
		},
		{
			name: "the same kernel after no record", booted: cur + " " + modsRelease + "\n? ?\n",
			folders: []string{cur, "7.0.0-43.43-aaaaaaaaaaaa", "7.0.0-42.42-bbbbbbbbbbbb"},
			kept:    []string{"7.0.0-42.42-bbbbbbbbbbbb", "7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n? ?\n", wantKept: "",
		},
		{
			name: "a move after no record", booted: "7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n? ?\n",
			folders: []string{"7.0.0-43.43-aaaaaaaaaaaa", "7.0.0-42.42-bbbbbbbbbbbb"},
			kept:    []string{"7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n",
			wantKept: modsRelease + "\n7.0.0-43-generic\n",
		},
		// A record it can't write: every folder stays, as the next boot
		// reads the old one.
		{
			name: "a record it can't write", booted: cur + " " + modsRelease + "\n7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n", unwritable: true,
			folders: []string{cur, "7.0.0-43.43-aaaaaaaaaaaa", "7.0.0-42.42-bbbbbbbbbbbb"},
			kept:    []string{".booted.new", "7.0.0-42.42-bbbbbbbbbbbb", "7.0.0-43.43-aaaaaaaaaaaa", cur}, wantBooted: cur + " " + modsRelease + "\n7.0.0-43.43-aaaaaaaaaaaa 7.0.0-43-generic\n",
			wantKept: "",
		},
	} {
		runShim(t, func() *slimHarness {
			h := shimHarness(t)
			for _, f := range c.folders {
				h.put(t, "dev/vda.tree/kmod/"+f+"/upper/x", "")
			}
			if c.booted != "" {
				h.put(t, "dev/vda.tree/kmod/.booted", c.booted)
			}
			if c.unwritable {
				// A folder where the new record goes: writing it fails.
				h.put(t, "dev/vda.tree/kmod/.booted.new/x", "")
			}
			return h
		}, func(h *slimHarness, out string, ok bool) {
			if !ok {
				t.Fatalf("%s: overlay-init failed:\n%s", c.name, out)
			}
			entries, err := os.ReadDir(filepath.Join(h.root, "usr/lib/devvm/mnt/disk/kmod"))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				if e.IsDir() {
					got = append(got, e.Name())
				}
			}
			if !slices.Equal(got, c.kept) {
				t.Errorf("%s: folders %q, want %q:\n%s", c.name, got, c.kept, out)
			}
			if b := h.read(t, "usr/lib/devvm/mnt/disk/kmod/.booted"); b != c.wantBooted {
				t.Errorf("%s: .booted %q, want %q", c.name, b, c.wantBooted)
			}
			if b := h.read(t, "usr/lib/devvm/mnt/root/var/lib/devvm/kmod-kept"); b != c.wantKept {
				t.Errorf("%s: kmod-kept %q, want %q", c.name, b, c.wantKept)
			}
		})
	}
}

// The shim powers the VM off, saying why, whenever it can't boot it
// safely: no VM disk (it never formats one), a damaged disk e2fsck can't
// mend, two disks it could take, no modules disk or one for another
// kernel, metadata it won't put in a path, or a bind that didn't take.
// It never hands over to systemd then, and never formats anything.
func TestShimPowersOff(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *slimHarness)
		says   string
	}{
		"a blank disk":   {func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "dev/vda.blkid"))) }, "no ext4 file system labelled devvm-disk"},
		"a damaged disk": {func(t *testing.T, h *slimHarness) { h.put(t, "../e2fsck.rc", "4") }, "e2fsck -p couldn't mend"},
		"two VM disks": {func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vde", "")
			h.put(t, "dev/vde.blkid", "TYPE=ext4\nLABEL=devvm-disk\n")
		}, "two disks labelled devvm-disk"},
		"two modules disks": {func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vde", "")
			h.put(t, "dev/vde.blkid", "TYPE=erofs\nLABEL=devvm-mods\n")
		}, "two disks labelled devvm-mods"},
		"no modules disk":       {func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "dev/vdc.blkid"))) }, "no EROFS file system labelled devvm-mods"},
		"another kernel's":      {func(t *testing.T, h *slimHarness) { h.put(t, "dev/vdc.tree/devvm/release", "7.0.0-43-generic\n") }, "for kernel 7.0.0-43-generic"},
		"a path in its version": {func(t *testing.T, h *slimHarness) { h.put(t, "dev/vdc.tree/devvm/package-version", "../../x\n") }, "package-version"},
		"no key": {func(t *testing.T, h *slimHarness) {
			must(t, os.Remove(filepath.Join(h.root, "dev/vdc.tree/devvm/key")))
		}, "devvm/key"},
		"no systemd": {func(t *testing.T, h *slimHarness) {
			must(t, os.Remove(filepath.Join(h.root, "usr/lib/devvm/mnt/root/sbin/init")))
		}, "no /sbin/init"},
		"a bind that didn't take": {func(t *testing.T, h *slimHarness) {
			h.put(t, "../unbound", h.root+"/usr/lib/devvm/mnt/root/var/lib/docker\n")
		}, "/var/lib/docker isn't a mount point"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runShim(t, func() *slimHarness { h := shimHarness(t); tc.change(t, h); return h }, func(h *slimHarness, out string, _ bool) {
				calls := h.calls(t)
				if !hasCall(calls, "poweroff -f") || hasCall(calls, "chroot") || !strings.Contains(out, tc.says) || strings.Contains(out, "mkfs") {
					t.Errorf("want a poweroff saying %q, got:\n%s\ncalls:\n%s", tc.says, out, strings.Join(calls, "\n"))
				}
				if s := napped(t, calls); name == "no modules disk" && (s < 5 || s > 6) {
					t.Errorf("waited %.2f s for its disks, want 5 to 6", s)
				}
			})
		})
	}
}

// The shutdown hook syncs, remounts every file system read-only through
// sysrq, and waits until each ext4 file system's own options say ro, for
// at most 5 s, and lets the stop go on either way.
func TestShutdownHookWaitsForReadOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		roAfter string // the sleep after which the disk says ro, or "" for never
		sleeps  int
	}{
		"read-only at once": {"0", 0},
		"read-only later":   {"3", 3},
		"never read-only":   {"", 50},
	} {
		h := newSlimHarness(t)
		h.fake(t, "sync", "")
		flip := ""
		if tc.roAfter != "" {
			flip = `[ "$(/usr/bin/grep -c '^sleep' "$T/calls")" -lt ` + tc.roAfter + ` ] || printf 'ro\nerrors=remount-ro\n' > "$R/proc/fs/ext4/vda/options"`
		}
		h.fake(t, "sleep", flip)
		h.put(t, "proc/sysrq-trigger", "")
		h.put(t, "proc/fs/ext4/vda/options", "rw\nerrors=remount-ro\n")
		if tc.roAfter == "0" {
			h.put(t, "proc/fs/ext4/vda/options", "ro\nerrors=remount-ro\n")
		}
		out, ok := h.run(t, "/bin/sh", "devvm-ro.shutdown", "poweroff")
		calls := h.calls(t)
		sleeps := 0
		for _, c := range calls {
			if strings.HasPrefix(c, "sleep") {
				sleeps++
			}
		}
		if !ok || calls[0] != "sync " || h.read(t, "proc/sysrq-trigger") != "u\n" || sleeps != tc.sleeps {
			t.Errorf("%s: ok %v, calls %v, sysrq %q, %d sleeps, want %d:\n%s", name, ok, calls, h.read(t, "proc/sysrq-trigger"), sleeps, tc.sleeps, out)
		}
	}
}

// busyboxApplets reads the applets mkinitrd.sh gives the initrd.
func busyboxApplets(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("slim/mkinitrd.sh")
	must(t, err)
	_, rest, ok := strings.Cut(string(b), "\napplets=(")
	list, _, closed := strings.Cut(rest, ")")
	if !ok || !closed {
		t.Fatal("mkinitrd.sh has no applets=(…)")
	}
	return strings.Fields(list)
}

// The initrd harness's PATH is the initrd's: every command the initrd's
// init can run is an applet mkinitrd.sh links, so the tests above prove
// the init needs nothing else.
func TestInitrdHarnessIsTheInitrd(t *testing.T) {
	h := initrdHarness(t)
	entries, err := os.ReadDir(h.bin)
	must(t, err)
	applets := busyboxApplets(t)
	for _, e := range entries {
		if !slices.Contains(applets, e.Name()) {
			t.Errorf("the harness has %s, which the initrd doesn't", e.Name())
		}
	}
}
