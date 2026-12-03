//go:build e2e

package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devvmhq/devvm/internal/shell"
)

// slimSection: slim VMs, devvm's own layout, on real Lima, against the
// guarantees of design.md's "The disks Lima attaches" and its threat
// check. A VM boots its own copies of base's root and modules, which a
// start makes again: root in it overwriting them leaves the host's files
// as they were and a second VM boots clean, and a disk header it plants
// naming a file on this machine brings nothing of it in (on macOS the
// start with one in its main disk asks, or is refused without a
// terminal). Its stop replays no journal, a link at ~/.ssh/authorized_keys
// leads devvm-init nowhere, its disk takes little of the host's at 100
// GiB and 200 GiB, every device it presents has a driver, the kernel
// features VMs use work, and a port it publishes reaches this machine. A
// VM on the docker layer runs a container and passes Docker's check of
// the kernel's config, a port its container publishes reaches this
// machine, and bubblewrap runs beside it. A
// VM whose disk's superblock is gone powers off at once, its disk as it
// was, and the start names its console log. It notes the first boot, the
// cold start and what making the disks again costs.
func slimSection(s *S) {
	s.Section("slim")
	sv := &slimVMs{s: s, env: []string{"DEVVM_MESSAGES=names"}}
	dir, err := s.NewProject("slim-a")
	var vm string
	var first time.Duration
	s.Check("a slim VM is made and boots on its own disks", func() error {
		if err != nil {
			return err
		}
		// base first, so the first boot's time is the VM's alone.
		if _, err := sv.devvm(dir, "build", "base"); err != nil {
			return err
		}
		start := time.Now()
		var res Res
		vm, res, err = s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open"}, Dir: dir, Stdin: "exit\n", Env: sv.env})
		first = time.Since(start)
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if !strings.Contains(readText(filepath.Join(s.Paths.VMDir(vm), "vm.json")), `"layout": "slim"`) {
			return errors.New(vm + " isn't slim")
		}
		r, err := s.InVM(vm, `grep -o 'devvm\.base=[0-9a-f]*' /proc/cmdline; findmnt -no FSTYPE /; findmnt -no FSTYPE /usr/lib/modules/$(uname -r)`)
		if err != nil || !Matches(r.Stdout, `^devvm\.base=[0-9a-f]{12}$`) || !Matches(r.Stdout, `^overlay$`) {
			return fmt.Errorf("its root: %q: %w", r.Stdout, err)
		}
		return nil
	}, Builds())
	if vm != "" {
		s.Note(fmt.Sprintf("slim: a new VM's first launch, made and booted, in %s", first.Round(100*time.Millisecond)))
	}
	sv.files(vm)
	sv.coldStart(dir, vm)
	sv.kernelChecks(vm)
	sv.port(vm)
	sv.docker()
	sv.ownCopies(vm)
	sv.plantedHeader(dir, vm)
	sv.fifoHeader(dir, vm)
	sv.authorizedKeysLink(dir, vm)
	sv.cleanStop(dir, vm)
	sv.allocated(vm, 100)
	big := sv.second()
	sv.allocated(big, 200)
	kernelRun{sv}.kernelUpdates(dir, vm, sv.bigDir, big)
	sv.damagedDisk(dir, vm)
	for _, d := range []string{dir, sv.bigDir} {
		if d != "" {
			_, _ = s.Devvm(d, "rm", "--force", "--no-export")
		}
	}
	s.Check("devvm rm deleted every disk of theirs", func() error {
		// Theirs alone: other sections' VMs are slim too, and some still run.
		var left []string
		for _, v := range []string{vm, big} {
			if v == "" {
				continue
			}
			ds, _ := filepath.Glob(filepath.Join(s.sb.lima, "_disks", "devvm-"+v[strings.LastIndex(v, "-")+1:]+"-*"))
			left = append(left, ds...)
		}
		if len(left) > 0 {
			return fmt.Errorf("left %q", left)
		}
		return nil
	})
}

// slimVMs is the slim section's state: its environment and its second
// VM's folder.
type slimVMs struct {
	s      *S
	env    []string
	bigDir string
	// key and bundle are the slim base's and its kernel bundle's.
	key, bundle string
}

// devvm runs devvm in dir with the section's environment.
func (sv *slimVMs) devvm(dir string, args ...string) (Res, error) {
	return sv.s.Run(Cmd{Args: append([]string{sv.s.sb.devvm}, args...), Dir: dir, Env: sv.env})
}

// relaunch launches dir's VM with the section's environment, its shell
// ending at once.
func (sv *slimVMs) relaunch(dir string) (Res, error) {
	return sv.s.Run(Cmd{Args: []string{sv.s.sb.devvm}, Dir: dir, Stdin: "exit\n", Env: sv.env})
}

// files finds the slim base's image key and kernel bundle from vm's
// command line (devvm.image=) and the base's record, and checks that the
// command line's root key (devvm.base=) is the record's, which the root
// the VM booted holds.
func (sv *slimVMs) files(vm string) {
	if vm == "" {
		return
	}
	r, _ := sv.s.InVM(vm, `tr ' ' '\n' < /proc/cmdline | grep -E '^devvm\.(base|image)=[0-9a-f]*$'`)
	root := CaptureLine(r.Stdout, `devvm\.base=([0-9a-f]{12})`)
	sv.key = CaptureLine(r.Stdout, `devvm\.image=([0-9a-f]{12})`)
	rec := readText(filepath.Join(sv.s.Paths.Images, sv.key, "record.json"))
	sv.bundle = CaptureLine(rec, `"kernel": "([0-9a-f]{12})"`)
	sv.s.Check("a slim VM boots its base's root by the root's key", func() error {
		if want := CaptureLine(rec, `"root": "([0-9a-f]{12})"`); root == "" || root != want {
			return fmt.Errorf("the command line's root key %q, the record's %q:\n%s", root, want, r.Stdout)
		}
		return nil
	})
}

// hostFiles are the slim base's files on this machine that a VM's disks
// are made from, or start as.
func (sv *slimVMs) hostFiles() []string {
	im := sv.s.Paths.Images
	return []string{
		filepath.Join(im, sv.key, "root.erofs"), filepath.Join(im, sv.key, "template.raw"),
		filepath.Join(im, "kernels", sv.bundle, "modules.erofs"),
	}
}

// coldStart notes a stopped VM's launch, its disks made again, against
// what making them again takes on its own and the guest's own boot.
func (sv *slimVMs) coldStart(dir, vm string) {
	s := sv.s
	s.Check("a stopped slim VM starts again, its disks made again", func() error {
		if vm == "" || sv.key == "" || sv.bundle == "" {
			return errNo
		}
		if _, err := s.Devvm(dir, "stop"); err != nil {
			return err
		}
		disks := diskNames(s, vm)
		if len(disks) != 2 {
			return fmt.Errorf("its disks: %q", disks)
		}
		// What a start's delete and imports take, alone.
		t := time.Now()
		if err := remakeByHand(s, disks, sv.hostFiles()[0], sv.hostFiles()[2]); err != nil {
			return err
		}
		remake := time.Since(t)
		t = time.Now()
		if _, err := sv.relaunch(dir); err != nil {
			return err
		}
		cold := time.Since(t)
		r, _ := s.InVM(vm, "systemd-analyze 2>/dev/null | head -1")
		s.Note(fmt.Sprintf("slim: a cold start's launch %s, of it making both disks again %s; the guest: %s",
			cold.Round(100*time.Millisecond), remake.Round(10*time.Millisecond), strings.TrimSpace(r.Stdout)))
		return nil
	})
}

// diskNames is vm's root and modules disks, as its Lima config names them.
func diskNames(s *S, vm string) []string {
	return regexp.MustCompile(`devvm-[0-9a-f]{14}-[0-9a-f]{8}-(?:root|mods)`).FindAllString(readText(filepath.Join(s.sb.lima, vm, "lima.yaml")), -1)
}

// remakeByHand makes a stopped VM's disks again as its start does: one
// delete, then each imported (on Linux, an overlay of its file).
func remakeByHand(s *S, disks []string, root, mods string) error {
	if _, err := s.Limactl(append([]string{"disk", "delete", "--tty=false", "--force"}, disks...)...); err != nil {
		return err
	}
	for i, src := range []string{root, mods} {
		file := src
		if runtime.GOOS == "linux" {
			file = filepath.Join(s.sb.work, "disk.qcow2")
			_ = os.Remove(file)
			if _, err := s.Run(Cmd{Args: []string{"qemu-img", "create", "-q", "-f", "qcow2", "-b", src, "-F", "raw", file}}); err != nil {
				return err
			}
		}
		if _, err := s.Limactl("disk", "import", "--tty=false", disks[i], file); err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(s.sb.lima, "_disks", disks[i], "datadisk"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// kernelChecks are the kernel's features VMs use, the subset's modules
// loading on demand, and the device check: every virtio and PCI device
// the VM presents has a driver, so a device a new Lima or vz adds that
// the subset lacks fails it.
func (sv *slimVMs) kernelChecks(vm string) {
	s := sv.s
	for _, c := range []struct{ title, script string }{
		{"every virtio and PCI device but a bridge has its driver", `n=0; for d in /sys/bus/virtio/devices/* /sys/bus/pci/devices/*; do [ -e "$d" ] || continue; case $(cat "$d/class" 2>/dev/null) in 0x06*) continue ;; esac; [ -e "$d/driver" ] || { echo "no driver: $d $(cat "$d/modalias" 2>/dev/null)"; n=1; }; done; exit $n`},
		{"WireGuard", `sudo ip link add wg-e2e type wireguard && sudo ip link del wg-e2e`},
		{"tun", `sudo ip tuntap add tun-e2e mode tun && sudo ip tuntap del tun-e2e mode tun`},
		{"/dev/vhost-net", `sudo modprobe vhost_net && test -c /dev/vhost-net`},
		{"FUSE's device", `sudo modprobe fuse && test -c /dev/fuse && sudo python3 -c 'import os; os.close(os.open("/dev/fuse", os.O_RDWR))'`},
		{"nftables' tproxy", `sudo nft add table ip e2e && sudo nft add chain ip e2e pre '{ type filter hook prerouting priority mangle; }' && sudo nft add rule ip e2e pre meta l4proto tcp tproxy to :1 && sudo nft delete table ip e2e`},
		{"BTF", `test -s /sys/kernel/btf/vmlinux`},
		{"Landlock", `grep -qw landlock /sys/kernel/security/lsm`},
		{"an unprivileged user namespace, as bubblewrap makes one", `unshare -Ur true`},
	} {
		s.Check("slim: "+c.title, func() error {
			if vm == "" {
				return errNo
			}
			if r, err := s.InVM(vm, c.script); err != nil {
				return fmt.Errorf("%w: %s", err, lastLines(r.Out, 10))
			}
			return nil
		})
	}
}

// port checks a port a slim VM publishes reaches this machine.
func (sv *slimVMs) port(vm string) {
	s := sv.s
	p := s.Port(47190)
	s.Check("a port the VM publishes reaches this machine", func() error {
		if vm == "" {
			return errNo
		}
		LimaServe(s, vm, p)
		if !ReachesWithin(s, 30*time.Second, Local(p)) {
			return fmt.Errorf("%d isn't forwarded", p)
		}
		return nil
	})
}

// checkConfig is Docker's check-config.sh at the docker layer's engine's
// tag, and its SHA-256.
const (
	checkConfigURL = "https://raw.githubusercontent.com/moby/moby/docker-v29.10.0/contrib/check-config.sh"
	checkConfigSum = "07dd6666c6f1edb3c8f6e534aeb0926683967e4dca358c4e7df53582713f7f4d"
)

// docker: a slim VM on the docker layer, whose engine's data is on the
// VM's own disk: its /home is base's 100 GiB, as a layer's disk grows to
// its VMs' size, its boot finds no ordering cycle (devvm-init runs before
// systemd-random-seed), Docker's check-config.sh finds every feature it
// needs in the kernel's config, a real container runs, a port a container
// publishes reaches this machine, and bubblewrap runs a sandbox.
func (sv *slimVMs) docker() {
	s := sv.s
	var vm, dir string
	s.Check("slim: a VM on the docker layer runs a container", func() error {
		if sv.bundle == "" {
			return errNo
		}
		var err error
		if dir, err = s.NewProject("slim-docker"); err != nil {
			return err
		}
		var res Res
		vm, res, err = s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--agents", "none", "--layers", "docker"}, Dir: dir, Stdin: "exit\n", Env: sv.env})
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if r, err := s.InVM(vm, "findmnt -no FSTYPE /var/lib/docker && sudo docker run --rm "+curlImage+" --version"); err != nil ||
			!Matches(r.Stdout, `^ext4$`) || !Matches(r.Stdout, `^curl 8\.`) {
			return fmt.Errorf("%w: %s", err, lastLines(r.Out, 10))
		}
		return nil
	}, Builds())
	s.Check("slim: a VM on a layer has base's 100 GiB disk at /home, and its boot finds no ordering cycle", func() error {
		if vm == "" {
			return errNo
		}
		r, err := s.InVM(vm, `df -BG --output=size /home | tail -n 1; sudo journalctl -b --no-pager | grep -ci 'ordering cycle' || true`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		lines := strings.Fields(r.Stdout)
		if len(lines) != 2 {
			return fmt.Errorf("unexpected output: %q", r.Stdout)
		}
		if gib, err := strconv.Atoi(strings.TrimSuffix(lines[0], "G")); err != nil || gib < 95 || gib > 100 {
			return fmt.Errorf("/home is %s, not base's 100 GiB", lines[0])
		}
		if lines[1] != "0" {
			r, _ := s.InVM(vm, `sudo journalctl -b --no-pager | grep -i -A3 'ordering cycle'`)
			return fmt.Errorf("the boot found an ordering cycle:\n%s", lastLines(r.Out, 20))
		}
		return nil
	})
	s.Check("slim: Docker's check-config.sh finds every feature it needs in the kernel's config", func() error {
		if vm == "" {
			return errNo
		}
		config := readText(filepath.Join(s.Paths.Images, "kernels", sv.bundle, "config"))
		if config == "" {
			return errors.New("no kernel config")
		}
		if r, err := s.Run(Cmd{Args: []string{"limactl", "shell", "--workdir", "/", vm, "sh", "-c", "cat > /tmp/e2e-kconfig"}, Stdin: config}); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		r, err := s.InVM(vm, `set -e
curl -fsSL -o /tmp/check-config.sh `+checkConfigURL+`
echo "`+checkConfigSum+`  /tmp/check-config.sh" | sha256sum -c --quiet
sh /tmp/check-config.sh /tmp/e2e-kconfig`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, lastLines(r.Out, 30))
		}
		return nil
	})
	p := s.Port(47191)
	s.Check("slim: a port a container publishes reaches this machine", func() error {
		if vm == "" {
			return errNo
		}
		if r, err := s.InVM(vm, fmt.Sprintf(`sudo docker run -d --rm --name e2epub --user 0 -p %d:5000 --entrypoint sh %s -c 'while :; do echo e2epub | nc -l -p 5000; done' >/dev/null`, p, curlImage)); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if !ReachesWithin(s, 60*time.Second, Local(p)) {
			return fmt.Errorf("%d isn't forwarded", p)
		}
		return nil
	})
	s.Check("slim: bubblewrap runs a sandbox beside Docker", func() error {
		if vm == "" {
			return errNo
		}
		r, err := s.InVM(vm, `set -e
sudo apt-get update -q >/dev/null
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q bubblewrap >/dev/null
bwrap --ro-bind / / --dev /dev --proc /proc --unshare-all --die-with-parent sh -c 'echo bwrap-ok'`)
		if err != nil || !Matches(r.Stdout, `^bwrap-ok$`) {
			return fmt.Errorf("%w: %s", err, lastLines(r.Out, 10))
		}
		return nil
	})
	if dir != "" {
		_, _ = s.Devvm(dir, "rm", "--force", "--no-export")
	}
}

// sums are files' SHA-256s.
func sums(files []string) (string, error) {
	var all []string
	for _, f := range files {
		h, err := fileSum(f, -1)
		if err != nil {
			return "", err
		}
		all = append(all, h)
	}
	return strings.Join(all, " "), nil
}

// fileSum is the SHA-256 of path's first n bytes, all of it for -1.
func fileSum(path string, n int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	var r io.Reader = f
	if n >= 0 {
		r = io.LimitReader(f, n)
	}
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ownCopies: root in the VM overwrites the start of its root and modules
// devices; the host's files stay as they were, and a VM made after boots
// with copies that are the host's.
func (sv *slimVMs) ownCopies(vm string) {
	s := sv.s
	var before string
	s.Check("root in a VM overwrites its root and modules devices: the host's files stay as they were", func() error {
		if vm == "" || sv.key == "" {
			return errNo
		}
		var err error
		if before, err = sums(sv.hostFiles()); err != nil {
			return err
		}
		r, err := s.InVM(vm, `for l in devvm-root devvm-mods; do d=$(sudo blkid -t LABEL=$l -o device) && sudo dd if=/dev/urandom of="$d" bs=1M count=4 seek=1 conv=notrunc oflag=direct status=none || exit 1; done; sync`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		after, err := sums(sv.hostFiles())
		if err != nil || after != before {
			return fmt.Errorf("the host's files changed: %w", err)
		}
		return nil
	})
}

// canaryMark fills the canary file on this machine that a planted header
// names: none of it may reach a VM.
const canaryMark = "devvm-e2e-canary-"

// qcow2Naming is a qcow2 header, its L1 table and its refcount table (3
// clusters of 64 KiB) for a 1 MiB image that's all its backing file,
// backing: written over the start of a disk, it leads a reader that
// converts it to copy backing's bytes in.
func qcow2Naming(backing string) []byte {
	b := make([]byte, 3<<16)
	be := binary.BigEndian
	copy(b, "QFI\xfb")
	be.PutUint32(b[4:], 2)
	be.PutUint64(b[8:], 72)
	be.PutUint32(b[16:], uint32(len(backing))) //nolint:gosec // a path's length, a few hundred bytes
	be.PutUint32(b[20:], 16)
	be.PutUint64(b[24:], 1<<20)
	be.PutUint32(b[36:], 1)
	be.PutUint64(b[40:], 1<<16)
	be.PutUint64(b[48:], 2<<16)
	be.PutUint32(b[56:], 1)
	copy(b[72:], backing)
	return b
}

// plantedHeader: root in the VM writes a qcow2 header naming a canary
// file on this machine into its root and modules devices and the first
// bytes of its main disk. After a stop, on macOS the next start without a
// terminal is refused naming the VM and, in one, asks and zeroes the main
// disk's; on both hosts the canary's bytes are on none of its disks.
func (sv *slimVMs) plantedHeader(dir, vm string) {
	s := sv.s
	canary := filepath.Join(s.sb.work, "canary")
	mark := canaryMark + strconv.FormatInt(time.Now().UnixNano(), 36)
	hdr := filepath.Join(dir, "hdr.qcow2")
	s.Check("a planted disk header naming a file on this machine: the start refuses or asks on macOS", func() error {
		if vm == "" {
			return errNo
		}
		if err := os.WriteFile(canary, bytes.Repeat([]byte(mark+"\n"), (1<<20)/(len(mark)+1)), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(hdr, qcow2Naming(canary), 0o600); err != nil {
			return err
		}
		r, err := s.InVM(vm, `h=`+shell.Quote(hdr)+`; for l in devvm-root devvm-mods; do d=$(sudo blkid -t LABEL=$l -o device) && sudo dd if="$h" of="$d" conv=notrunc oflag=direct status=none || exit 1; done; d=$(sudo blkid -L devvm-disk) && sudo dd if="$h" of="$d" bs=512 count=1 conv=notrunc oflag=direct status=none && sync`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if _, err := s.Devvm(dir, "stop"); err != nil {
			return err
		}
		if runtime.GOOS != "darwin" {
			_, err := sv.relaunch(dir)
			return err
		}
		res, err := sv.relaunch(dir)
		if err == nil || !res.Has("devvm: slim_disk_head_refused vm="+vm) {
			return fmt.Errorf("without a terminal: %w\n%s", err, lastLines(res.Out, 10))
		}
		if s.Status(vm) != "Stopped" {
			return errors.New(vm + " started")
		}
		// y answers the question, and exit ends the shell the launch opens.
		res, err = TTYRun(s, dir, "y\nexit", append([]string{"env"}, append(sv.env, s.sb.devvm)...)...)
		if err != nil || !strings.Contains(res.Out, "slim_disk_head vm="+vm) {
			return fmt.Errorf("in a terminal: %w\n%s", err, lastLines(res.Out, 10))
		}
		return nil
	})
	s.Check("the canary's bytes are on none of the VM's disks", func() error {
		if vm == "" || s.Status(vm) != "Running" {
			return errNo
		}
		r, err := s.InVM(vm, `n=0; for l in devvm-root devvm-mods; do d=$(sudo blkid -t LABEL=$l -o device) && ! sudo grep -aq `+shell.Quote(mark)+` "$d" || n=1; done; d=$(sudo blkid -L devvm-disk) && ! sudo head -c 64M "$d" | grep -aq `+shell.Quote(mark)+` || n=1; exit $n`)
		if err != nil {
			return fmt.Errorf("the canary is in a disk: %w %s", err, r.Out)
		}
		for _, d := range diskNames(s, vm) {
			if b, _ := os.ReadFile(filepath.Join(s.sb.lima, "_disks", d, "datadisk")); bytes.Contains(b, []byte(mark)) {
				return errors.New("the canary is in " + d)
			}
		}
		return nil
	})
	_ = os.Remove(hdr)
}

// fifoHeader: on macOS, root in the VM writes a qcow2 header naming a FIFO
// on this machine into its root device, which holds Lima's parse of its
// disks as it stops: devvm stop still stops it, its copies' first bytes
// zeroed, with no process of its left, and it launches again. On Linux
// every disk's header is devvm's.
func (sv *slimVMs) fifoHeader(dir, vm string) {
	s := sv.s
	if runtime.GOOS != "darwin" {
		s.Skip("a header naming a FIFO holds no stop", "only macOS's Lima parses a header a VM wrote")
		return
	}
	fifo := filepath.Join(s.sb.work, "fifo")
	hdr := filepath.Join(dir, "fifo.qcow2")
	s.Check("a header naming a FIFO holds no stop", func() error {
		if vm == "" || s.Status(vm) != "Running" {
			return errNo
		}
		_ = os.Remove(fifo)
		if r, err := s.Run(Cmd{Args: []string{"mkfifo", fifo}}); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if err := os.WriteFile(hdr, qcow2Naming(fifo), 0o600); err != nil {
			return err
		}
		r, err := s.InVM(vm, `d=$(sudo blkid -t LABEL=devvm-root -o device) && sudo dd if=`+shell.Quote(hdr)+` of="$d" conv=notrunc oflag=direct status=none && sync`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if res, err := s.Devvm(dir, "stop"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
		}
		if st := s.Status(vm); st != "Stopped" {
			return errors.New(vm + " is " + st)
		}
		for _, d := range diskNames(s, vm) {
			if b, _ := os.ReadFile(filepath.Join(s.sb.lima, "_disks", d, "datadisk")); len(b) < 1024 || !bytes.Equal(b[:1024], make([]byte, 1024)) {
				return errors.New(d + "'s first bytes aren't zero")
			}
		}
		if r, _ := s.Run(Cmd{Args: []string{"pgrep", "-f", "[h]ostagent .*" + vm}}); strings.TrimSpace(r.Stdout) != "" {
			return errors.New("its hostagent runs on: " + r.Stdout)
		}
		_, err = sv.relaunch(dir)
		return err
	})
	// A reader still held on the FIFO, as when the stop failed, gets its
	// end, so the checks after this one aren't held by it.
	if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = f.Close()
	}
	_ = os.Remove(hdr)
	_ = os.Remove(fifo)
}

// authorizedKeysLink: a link at ~/.ssh/authorized_keys to /etc/shadow
// leaves /etc/shadow as it was across a restart, and ssh still works.
func (sv *slimVMs) authorizedKeysLink(dir, vm string) {
	s := sv.s
	s.Check("a link at ~/.ssh/authorized_keys leads devvm-init nowhere", func() error {
		if vm == "" {
			return errNo
		}
		before, err := s.InVM(vm, `mkdir -p ~/.ssh && ln -sfn /etc/shadow ~/.ssh/authorized_keys && sudo sha256sum /etc/shadow`)
		if err != nil {
			return err
		}
		if _, err := s.Devvm(dir, "stop"); err != nil {
			return err
		}
		if _, err := sv.relaunch(dir); err != nil {
			return err
		}
		after, err := s.InVM(vm, `sudo sha256sum /etc/shadow; test -L ~/.ssh/authorized_keys`)
		if err != nil || after.Stdout != before.Stdout {
			return fmt.Errorf("/etc/shadow: %q, then %q: %w", before.Stdout, after.Stdout, err)
		}
		return nil
	})
}

// cleanStop: a stopped VM's next boot replays no journal.
func (sv *slimVMs) cleanStop(dir, vm string) {
	s := sv.s
	s.Check("a stop replays no journal at the next boot", func() error {
		if vm == "" {
			return errNo
		}
		if _, err := s.Devvm(dir, "stop"); err != nil {
			return err
		}
		if _, err := sv.relaunch(dir); err != nil {
			return err
		}
		r, err := s.InVM(vm, `sudo dmesg | grep -c 'recovery complete' || true`)
		if err != nil || strings.TrimSpace(r.Stdout) != "0" {
			return fmt.Errorf("replayed: %q: %w", r.Stdout, err)
		}
		return nil
	})
}

// mainDisk is vm's main disk on this machine: the raw file on macOS, the
// overlay on Linux.
func (sv *slimVMs) mainDisk(vm string) string { return filepath.Join(sv.s.sb.lima, vm, "disk") }

// allocated: a minute after its first boot, a VM's disk, grown from the
// template to gib, takes under 100 MB of this machine's.
func (sv *slimVMs) allocated(vm string, gib int) {
	s := sv.s
	s.Check(fmt.Sprintf("a VM's %d GiB disk takes under 100 MB here a minute after its first boot", gib), func() error {
		if vm == "" {
			return errNo
		}
		time.Sleep(time.Minute) // what the kernel writes in the background, given its time
		used, err := allocated(sv.mainDisk(vm))
		s.Note(fmt.Sprintf("slim: a %d GiB VM's disk takes %d MB here", gib, used>>20))
		if err != nil || used > 100<<20 {
			return fmt.Errorf("%d bytes: %w", used, err)
		}
		return nil
	})
}

// second makes a second slim VM with a 200 GiB disk, after the first's
// copies were overwritten: its root and modules are the host's files.
func (sv *slimVMs) second() string {
	s := sv.s
	var vm string
	s.Check("a second VM boots with copies that are the host's files", func() error {
		if sv.key == "" {
			return errNo
		}
		dir, err := s.NewProject("slim-b")
		if err != nil {
			return err
		}
		sv.bigDir = dir
		var res Res
		if vm, res, err = s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--disk", "200"}, Dir: dir, Stdin: "exit\n", Env: sv.env}); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		for _, c := range []struct{ label, file string }{{"devvm-root", sv.hostFiles()[0]}, {"devvm-mods", sv.hostFiles()[2]}} {
			want, err := fileSum(c.file, 8<<20)
			if err != nil {
				return err
			}
			r, err := s.InVM(vm, `sudo head -c 8M "$(sudo blkid -t LABEL=`+c.label+` -o device)" | sha256sum`)
			if err != nil || !strings.HasPrefix(r.Stdout, want) {
				return fmt.Errorf("%s isn't the host's: %w", c.label, err)
			}
		}
		return nil
	})
	return vm
}

// damagedDisk: a VM whose disk's superblock is zeroed, then powered off
// at once, powers itself off at its next boot without writing its disk,
// and the start fails within a minute naming its console log.
func (sv *slimVMs) damagedDisk(dir, vm string) {
	s := sv.s
	s.Check("a zeroed superblock stops the boot within a minute, the disk as it was", func() error {
		if vm == "" {
			return errNo
		}
		// Stopped hard at once, so the running kernel never writes its
		// superblock back.
		if r, err := s.InVM(vm, `d=$(sudo blkid -L devvm-disk) && sudo dd if=/dev/zero of="$d" bs=1024 seek=1 count=1 conv=notrunc oflag=direct status=none`); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if _, err := s.Limactl("stop", "--force", vm); err != nil {
			return err
		}
		n := int64(64 << 20)
		if runtime.GOOS == "linux" {
			n = -1 // the overlay, whole
		}
		before, err := fileSum(sv.mainDisk(vm), n)
		if err != nil {
			return err
		}
		t := time.Now()
		res, err := sv.relaunch(dir)
		took := time.Since(t)
		console := "serialv.log"
		if runtime.GOOS == "linux" {
			console = "serial.log"
		}
		switch after, _ := fileSum(sv.mainDisk(vm), n); {
		case err == nil:
			return errors.New("it started")
		case !res.Has("devvm: slim_boot_failed console=" + filepath.Join(s.sb.lima, vm, console) + " vm=" + vm):
			return fmt.Errorf("the start said:\n%s", lastLines(res.Out, 10))
		case took > time.Minute:
			return fmt.Errorf("it took %s", took)
		case after != before:
			return errors.New("its disk changed")
		}
		s.Note(fmt.Sprintf("slim: a start on a damaged disk failed in %s", took.Round(time.Second)))
		return nil
	})
}

// lastLines is text's last n lines.
func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
