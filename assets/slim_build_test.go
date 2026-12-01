package assets

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// slimFiles writes the slim folder's files into a folder of the test's
// own, as a build gets them, and returns it.
func slimFiles(t *testing.T) string {
	t.Helper()
	sub, err := fs.Sub(FS, "slim")
	must(t, err)
	dir := filepath.Join(t.TempDir(), "slim")
	must(t, os.CopyFS(dir, sub))
	return dir
}

// install.sh puts each of the guest's files at its path in the root,
// with its mode, makes the shim's mount points and devvm's folders,
// and enables devvm's units as systemctl would; the initrd's files and
// the build's own scripts stay out of the root.
func TestSlimInstall(t *testing.T) {
	src := slimFiles(t)
	root := filepath.Join(t.TempDir(), "root")
	h := newSlimHarness(t)
	h.lend(t, "mkdir", "cp", "chmod", "ln")
	cmd := exec.CommandContext(t.Context(), slimBash(t), filepath.Join(src, "install.sh"), src, root) //nolint:gosec // G204: devvm's own embedded script, on the test's folders
	cmd.Env = []string{"PATH=" + h.bin}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	want := map[string]fs.FileMode{
		"usr/lib/devvm/overlay-init":                                         0o755,
		"usr/lib/devvm/devvm-init":                                           0o755,
		"usr/lib/devvm/devvm-kmod":                                           0o755,
		"usr/lib/systemd/system-shutdown/devvm-ro.shutdown":                  0o755,
		"usr/lib/systemd/system/devvm-init.service":                          0o644,
		"usr/lib/systemd/system/devvm-lima-boot.service":                     0o644,
		"usr/lib/systemd/system/devvm-kmod.service":                          0o644,
		"etc/ssh/sshd_config.d/00-devvm-keys.conf":                           0o644,
		"etc/systemd/network/10-eth0.network":                                0o644,
		"etc/modprobe.d/devvm-vsock.conf":                                    0o644,
		"etc/apt/preferences.d/devvm-kernel":                                 0o644,
		"etc/systemd/journald.conf.d/devvm.conf":                             0o644,
		"usr/lib/devvm/mnt/disk":                                             fs.ModeDir | 0o755,
		"usr/lib/devvm/mnt/root":                                             fs.ModeDir | 0o755,
		"usr/lib/devvm/mnt/mods":                                             fs.ModeDir | 0o755,
		"var/lib/devvm":                                                      fs.ModeDir | 0o755,
		"etc/ssh/devvm":                                                      fs.ModeDir | 0o755,
		"etc/systemd/system/sysinit.target.wants/devvm-init.service":         fs.ModeSymlink | 0o777,
		"etc/systemd/system/multi-user.target.wants/devvm-lima-boot.service": fs.ModeSymlink | 0o777,
		"etc/systemd/system/multi-user.target.wants/devvm-kmod.service":      fs.ModeSymlink | 0o777,
	}
	got := map[string]fs.FileMode{}
	must(t, filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if _, listed := want[rel]; listed || !fi.IsDir() {
			got[rel] = fi.Mode()
		}
		return nil
	}))
	for p, m := range want {
		if m&fs.ModeSymlink != 0 {
			// A link's own mode is the umask's on macOS, and means nothing.
			got[p] = got[p]&fs.ModeType | 0o777
		}
		if got[p] != m {
			t.Errorf("%s: %v, want %v", p, got[p], m)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("installed %s, which isn't the guest's", p)
		}
	}
	for link, to := range map[string]string{
		"etc/systemd/system/sysinit.target.wants/devvm-init.service":         "/usr/lib/systemd/system/devvm-init.service",
		"etc/systemd/system/multi-user.target.wants/devvm-kmod.service":      "/usr/lib/systemd/system/devvm-kmod.service",
		"etc/systemd/system/multi-user.target.wants/devvm-lima-boot.service": "/usr/lib/systemd/system/devvm-lima-boot.service",
	} {
		if l, _ := os.Readlink(filepath.Join(root, link)); l != to {
			t.Errorf("%s links to %q, want %q", link, l, to)
		}
	}
	for _, f := range []string{"overlay-init", "devvm-init", "devvm-kmod"} {
		a, _ := os.ReadFile(filepath.Join(src, f))                   //nolint:gosec // G304: the test's own folder
		b, _ := os.ReadFile(filepath.Join(root, "usr/lib/devvm", f)) //nolint:gosec // G304: the test's own folder
		if !bytes.Equal(a, b) {
			t.Errorf("%s isn't the embedded one", f)
		}
	}
}

// gnuTools skips the test unless GNU cpio (with --reproducible), gzip
// and GNU touch (-d @SECONDS) are here, as in the build VM.
func gnuTools(t *testing.T) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "cpio", "--help").CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("--reproducible")) {
		t.Skip("no GNU cpio with --reproducible")
	}
	if err := exec.CommandContext(t.Context(), "touch", "-d", "@0", filepath.Join(t.TempDir(), "x")).Run(); err != nil { //nolint:gosec // G204: touch on the test's own file
		t.Skip("no GNU touch")
	}
	if _, err := exec.LookPath("gzip"); err != nil {
		t.Skip("no gzip")
	}
}

// initrdInputs makes a busybox and a kernel's modules folder in a folder
// of their own: erofs.ko needs dep.ko, overlay.ko needs nothing, and
// x.ko is a module the initrd doesn't hold. Their times and modes
// differ with each call, as two builds' would.
func initrdInputs(t *testing.T, mode os.FileMode) (busybox, modules string) {
	t.Helper()
	dir := t.TempDir()
	busybox = filepath.Join(dir, "busybox")
	must(t, os.WriteFile(busybox, []byte("a static busybox\n"), mode))
	modules = filepath.Join(dir, "7.0.0-44-generic")
	for p, body := range map[string]string{
		"modules.dep":                    "kernel/fs/erofs/erofs.ko: kernel/lib/dep.ko\nkernel/fs/overlayfs/overlay.ko:\nkernel/lib/dep.ko:\nkernel/other/x.ko:\n",
		"kernel/fs/erofs/erofs.ko":       "erofs\n",
		"kernel/fs/overlayfs/overlay.ko": "overlay\n",
		"kernel/lib/dep.ko":              "dep\n",
		"kernel/other/x.ko":              "x\n",
	} {
		f := filepath.Join(modules, p)
		must(t, os.MkdirAll(filepath.Dir(f), 0o750))
		must(t, os.WriteFile(f, []byte(body), mode))
	}
	return busybox, modules
}

// buildInitrd runs mkinitrd.sh on the inputs and returns the initrd.
func buildInitrd(t *testing.T, src, busybox, modules string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "initrd")
	cmd := exec.CommandContext(t.Context(), slimBash(t), filepath.Join(src, "mkinitrd.sh"), filepath.Join(src, "initrd-init"), busybox, modules, out) //nolint:gosec // G204: devvm's own embedded script, on the test's folders
	cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH=1762392211")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mkinitrd.sh: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out) //nolint:gosec // G304: the test's own file
	must(t, err)
	return b
}

// newcEntry is one file of a newc cpio archive.
type newcEntry struct {
	name             string
	mode, uid, mtime uint64
	data             string
}

// readNewc reads a gzipped newc cpio archive.
func readNewc(t *testing.T, gz []byte) []newcEntry {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	must(t, err)
	b, err := io.ReadAll(zr)
	must(t, err)
	var out []newcEntry
	pad := func(n int) int { return (n + 3) &^ 3 }
	for off := 0; ; {
		if off+110 > len(b) || string(b[off:off+6]) != "070701" {
			t.Fatalf("no newc header at %d", off)
		}
		field := func(i int) uint64 {
			v, err := strconv.ParseUint(string(b[off+6+8*i:off+14+8*i]), 16, 64)
			must(t, err)
			return v
		}
		size, nameSize := int(field(6)), int(field(11)) //nolint:gosec // G115: 8 hex digits fit an int
		name := string(b[off+110 : off+110+nameSize-1])
		data := pad(off + 110 + nameSize)
		if name == "TRAILER!!!" {
			return out
		}
		out = append(out, newcEntry{name: name, mode: field(1), uid: field(2), mtime: field(5), data: string(b[data : data+size])})
		off = pad(data + size)
	}
}

// The initrd builds to the same bytes from the same inputs, whatever
// their times and modes and wherever they are: busybox, the applets'
// links, the init, the modules erofs and overlay need with what they
// need, listed deepest first, and nothing else, every file root's, at
// the source date.
func TestInitrdIsReproducible(t *testing.T) {
	gnuTools(t)
	src := slimFiles(t)
	busybox, modules := initrdInputs(t, 0o644)
	a := buildInitrd(t, src, busybox, modules)
	busybox, modules = initrdInputs(t, 0o600)
	b := buildInitrd(t, src, busybox, modules)
	if !bytes.Equal(a, b) {
		t.Fatal("two builds of the same initrd differ")
	}
	entries := readNewc(t, a)
	var names []string
	byName := map[string]newcEntry{}
	for _, e := range entries {
		names = append(names, e.name)
		byName[e.name] = e
		if e.uid != 0 || e.mtime != 1762392211 {
			t.Errorf("%s: uid %d, time %d", e.name, e.uid, e.mtime)
		}
	}
	if !slices.IsSorted(names) {
		t.Errorf("entries out of order: %v", names)
	}
	init, _ := os.ReadFile(filepath.Join(src, "initrd-init")) //nolint:gosec // G304: the test's own folder
	for name, want := range map[string]struct {
		mode uint64
		data string
	}{
		"init":                   {0o100755, string(init)},
		"bin/busybox":            {0o100755, "a static busybox\n"},
		"bin/sh":                 {0o120777, "busybox"},
		"bin/switch_root":        {0o120777, "busybox"},
		"modules":                {0o100644, "dep.ko\nerofs.ko\noverlay.ko\n"},
		"lib/modules/dep.ko":     {0o100644, "dep\n"},
		"lib/modules/erofs.ko":   {0o100644, "erofs\n"},
		"lib/modules/overlay.ko": {0o100644, "overlay\n"},
		"root":                   {0o40755, ""},
	} {
		if e, ok := byName[name]; !ok || e.mode != want.mode || e.data != want.data {
			t.Errorf("%s: %+v, want mode %o and %q", name, e, want.mode, want.data)
		}
	}
	if _, ok := byName["lib/modules/x.ko"]; ok {
		t.Error("the initrd holds a module nothing needs")
	}
	for _, a := range busyboxApplets(t) {
		if _, ok := byName["bin/"+a]; !ok {
			t.Errorf("no bin/%s", a)
		}
	}
}
