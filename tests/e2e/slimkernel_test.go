//go:build e2e

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The slim section's checks of design.md's "Kernel updates" and "The
// kernel's modules", on real Lima and Ubuntu's real archive: a layer's
// devvm-kernel lines checked before it builds, the full set built for one
// that needs it; a VM with a DKMS module moved to the kernel of an older
// snapshot (oldSnapshot) and back, refused without a terminal, its module
// built again from the old kernel's snapshot as it boots, and a module
// that fails to build named; a VM without DKMS moved with no network; one
// whose new kernel doesn't boot started on the one it had, and asked at
// its next start; a move to a full set that can't be built kept on the
// kernel it has; a switch to the full set of modules and back.

// oldSnapshot is a snapshot of Ubuntu's archive a month or so before the
// run's own, whose kernel is older than the live archive's.
const oldSnapshot = "20261101T000000Z"

// kernelRun is the slim section's kernel checks, on its state.
type kernelRun struct{ *slimVMs }

// kernelUpdates runs the section's kernel checks on its two VMs: vm in
// dir, which gets DKMS modules, and big in bigDir, which has none. Each
// VM ends on the base's own bundle, which is current again. The pin they
// started from is put back whatever they did, as the image cache, and
// kernel.json with it, outlives a run: a check that failed before the
// update back would otherwise leave the older snapshot's kernel current,
// and the next run's checks would start from it.
func (sv kernelRun) kernelUpdates(dir, vm, bigDir, big string) {
	defer sv.keepPin()()
	sv.layerKernel()
	sv.dropLayers()
	sv.dkmsMove(dir, vm, bigDir, big)
	sv.fallBack(bigDir, big)
	sv.fullSet(dir, vm, bigDir, big)
}

// kernelPin is images/kernel.json, the current bundle.
type kernelPin struct {
	Current  string `json:"current"`
	Snapshot string `json:"snapshot"`
}

// pin reads the current bundle.
func (sv kernelRun) pin() kernelPin {
	var p kernelPin
	_ = json.Unmarshal([]byte(readText(filepath.Join(sv.s.Paths.Images, "kernel.json"))), &p)
	return p
}

// keepPin reads kernel.json and returns what writes it back when its
// bundle or snapshot has changed, noting that it did; nothing when there
// was none to read. The update back writes the same bundle again, with
// its own times, which stays.
func (sv kernelRun) keepPin() func() {
	file := filepath.Join(sv.s.Paths.Images, "kernel.json")
	saved, err := os.ReadFile(file)
	if err != nil {
		return func() {}
	}
	was := sv.pin()
	return func() {
		if sv.pin() == was {
			return
		}
		if err := os.WriteFile(file, saved, 0o600); err != nil {
			sv.s.Note("slim: the kernel pin wasn't put back: " + err.Error())
			return
		}
		sv.s.Note("slim: the kernel pin the checks started from was put back")
	}
}

// bundleRelease is the kernel release the bundle with key boots.
func (sv kernelRun) bundleRelease(key string) string {
	return CaptureLine(readText(filepath.Join(sv.s.Paths.Images, "kernels", key, "bundle.txt")), `^release (\S+)$`)
}

// update runs devvm update in dir, building the kernel of the snapshot at.
func (sv kernelRun) update(dir, at string) (Res, error) {
	return sv.s.Run(Cmd{Args: []string{sv.s.sb.devvm, "update", "--force"}, Dir: dir, Env: append(sv.env, "DEVVM_SNAPSHOT="+at)})
}

// relaunchStopped stops dir's VM and launches it again, without a
// terminal.
func (sv kernelRun) relaunchStopped(dir string) (Res, error) {
	if _, err := sv.s.Devvm(dir, "stop"); err != nil {
		return Res{}, err
	}
	return sv.relaunch(dir)
}

// yes stops dir's VM and launches it again in a terminal, answering yes.
func (sv kernelRun) yes(dir string) (Res, error) {
	if _, err := sv.s.Devvm(dir, "stop"); err != nil {
		return Res{}, err
	}
	return TTYRun(sv.s, dir, "y\nexit", append([]string{"env"}, append(sv.env, sv.s.sb.devvm)...)...)
}

// uname is the kernel release vm runs.
func (sv kernelRun) uname(vm string) string {
	r, _ := sv.s.InVM(vm, "uname -r")
	return strings.TrimSpace(r.Stdout)
}

// e2eLayers are the slim section's layers of its own: three that
// declare kernel options, and one that installs a DKMS module.
func e2eLayers() map[string]string {
	return map[string]string{
		"e2ewg":    "#!/bin/bash\n# devvm-kernel: CONFIG_WIREGUARD CONFIG_TUN\necho e2ewg\n",
		"e2esound": "#!/bin/bash\n# devvm-kernel: CONFIG_SND_DUMMY\necho e2esound\n",
		"e2ekasan": "#!/bin/bash\n# devvm-kernel: CONFIG_KASAN\necho e2ekasan\n",
		// zfs-dkms registers its module with DKMS, which has no headers
		// to build it with: the layer's check refuses what it left
		// either way.
		"e2ezfs": "#!/bin/bash\nsudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends zfs-dkms || true\n",
	}
}

// layerKernel: a layer's devvm-kernel lines are checked against the
// current kernel before anything of it builds, on this machine: WireGuard,
// which the subset has, passes and builds, and a VM on it makes a
// WireGuard link; an option only the full set builds has the full set
// built first, and builds; one the kernel doesn't build is refused,
// naming it. A layer that installs zfs-dkms, a DKMS module for the build
// VM's kernel, is refused by its check of the kernel's files, naming it.
func (sv kernelRun) layerKernel() {
	s := sv.s
	s.Check("slim: a layer's devvm-kernel lines, checked before it builds, and the layers that pass built", func() error {
		if sv.bundle == "" {
			return errNo
		}
		if err := os.MkdirAll(s.Paths.Layers, 0o700); err != nil {
			return err
		}
		for name, script := range e2eLayers() {
			if err := os.WriteFile(filepath.Join(s.Paths.Layers, name+".sh"), []byte(script), 0o600); err != nil {
				return err
			}
		}
		full := filepath.Join(s.Paths.Images, "kernels", sv.pin().Current, "modules-full.erofs")
		// The image cache outlives a run, and with it the full set an
		// earlier run built: this check builds its own.
		if r, err := s.Run(Cmd{Args: []string{"rm", "-f", full}}); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		res, err := sv.devvm(s.sb.work, "build", "e2ewg")
		if err != nil || strings.Contains(res.Out, "layer_kernel") || !res.Has("==> image_ready image=e2ewg") || Exists(full) {
			return fmt.Errorf("WireGuard: %w\n%s", err, lastLines(res.Out, 10))
		}
		t := time.Now()
		res, err = sv.devvm(s.sb.work, "build", "e2esound")
		if err != nil || strings.Contains(res.Out, "layer_kernel") || !Exists(full) {
			return fmt.Errorf("the full set: %w\n%s", err, lastLines(res.Out, 10))
		}
		s.Note(fmt.Sprintf("slim: the full set of modules and its layer built in %s, %d MB", time.Since(t).Round(time.Second), fileSize(full)>>20))
		res, err = sv.devvm(s.sb.work, "build", "e2ekasan")
		if err == nil || !res.Has("devvm: layer_kernel_feature_missing layer=e2ekasan option=CONFIG_KASAN version="+CaptureLine(readText(filepath.Join(s.Paths.Images, "kernels", sv.pin().Current, "bundle.txt")), `^package-version (\S+)$`)) {
			return fmt.Errorf("KASAN: %w\n%s", err, lastLines(res.Out, 10))
		}
		return nil
	}, Builds())
	s.Check("slim: a layer that installs zfs-dkms is refused, naming what it left", func() error {
		res, err := sv.devvm(s.sb.work, "build", "e2ezfs")
		// The refused build's VM stays, with no record, for the next build:
		// gone here, its disks with the run's.
		if key := CaptureLine(res.Out, `^==> building_image image=e2ezfs key=([0-9a-f]*)$`); key != "" {
			defer func() { _, _ = s.Devvm(s.sb.work, "images", "rm", "--force", key) }()
		}
		if err == nil || !strings.Contains(res.Out, "layer_kernel_output") {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
		}
		runlog := CaptureLine(res.Out, `^ *log_details file=(.*)$`)
		if b, _ := os.ReadFile(runlog); !Matches(string(b), `devvm-layer-check: the layer left /var/lib/dkms/zfs, a module registered with DKMS`) {
			return errors.New("the run log names no zfs module")
		}
		return nil
	}, Builds(), Tail(10))
	s.Check("slim: a VM on the WireGuard layer makes a WireGuard link", func() error {
		dir, err := s.NewProject("slim-wg")
		if err != nil {
			return err
		}
		vm, res, err := s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--agents", "none", "--layers", "e2ewg"}, Dir: dir, Stdin: "exit\n", Env: sv.env})
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		defer func() { _, _ = s.Devvm(dir, "rm", "--force", "--no-export") }()
		if r, err := s.InVM(vm, "sudo ip link add wg-e2e type wireguard && sudo ip link del wg-e2e && echo e2ewg-ok"); err != nil || !HasLine(strings.TrimSpace(r.Stdout), "e2ewg-ok") {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		return nil
	}, Builds())
}

// dropLayers deletes the section's layers' scripts, and the images of
// those that built.
func (sv kernelRun) dropLayers() {
	for name := range e2eLayers() {
		_ = os.Remove(filepath.Join(sv.s.Paths.Layers, name+".sh"))
	}
	m, _ := filepath.Glob(filepath.Join(sv.s.Paths.Images, "????????????", "record.json"))
	for _, f := range m {
		for name := range e2eLayers() {
			if strings.Contains(readText(f), `"name": "`+name+`"`) {
				key := filepath.Base(filepath.Dir(f))
				_, _ = sv.s.Limactl("delete", "-f", "devvm-img-"+key)
				_ = os.RemoveAll(filepath.Dir(f))
			}
		}
	}
}

// fileSize is path's size, 0 when it isn't there.
func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// dkmsMove: vm gets a DKMS module, and one that builds only for its
// kernel; devvm update builds the kernel of an older snapshot and makes
// it current. Without a terminal vm's move is refused and it boots the
// kernel it had; in one, yes moves it, on the allowlist tier, devvm-kmod
// builds its module for the old kernel from that kernel's snapshot as it
// boots, through devvm's built-in hosts alone, and the other's
// failure is named. big, with no DKMS module, moves to it with no
// network. devvm update back to the run's own snapshot builds the base's
// bundle again, the same bytes, and vm moves back, its module still there.
func (sv kernelRun) dkmsMove(dir, vm, bigDir, big string) {
	s := sv.s
	var own, newRel, oldRel string
	s.Check("slim: a VM with a DKMS module", func() error {
		if vm == "" || sv.bundle == "" {
			return errNo
		}
		own, newRel = sv.pin().Snapshot, sv.uname(vm)
		script := `set -e
sudo apt-get update -q >/dev/null
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends dkms "linux-headers-$(uname -r)" >/dev/null
mod() { # NAME MAKE: a module, its dkms.conf's MAKE
  sudo mkdir -p "/usr/src/$1-1.0"
  printf '#include <linux/module.h>\nMODULE_LICENSE("GPL");\nstatic int __init m_init(void) { return 0; }\nstatic void __exit m_exit(void) {}\nmodule_init(m_init);\nmodule_exit(m_exit);\n' | sudo tee "/usr/src/$1-1.0/$1.c" >/dev/null
  printf 'obj-m := %s.o\n' "$1" | sudo tee "/usr/src/$1-1.0/Makefile" >/dev/null
  printf 'PACKAGE_NAME="%s"\nPACKAGE_VERSION="1.0"\nBUILT_MODULE_NAME[0]="%s"\nDEST_MODULE_LOCATION[0]="/updates/dkms"\nAUTOINSTALL="yes"\n%s\n' "$1" "$1" "$2" | sudo tee "/usr/src/$1-1.0/dkms.conf" >/dev/null
  sudo dkms install "$1/1.0" >/dev/null
}
mod e2ehello ''
# dkms sources dkms.conf for the kernel it builds for: this one builds for this kernel alone.
mod e2eonce 'MAKE[0]="test ${kernelver} = '"$(uname -r)"' && make -C ${kernel_source_dir} M=${dkms_tree}/e2eonce/1.0/build"'
sudo modprobe e2ehello && sudo modprobe e2eonce`
		if r, err := s.InVM(vm, script); err != nil {
			return fmt.Errorf("%w: %s", err, lastLines(r.Out, 20))
		}
		if _, err := sv.relaunch(dir); err != nil {
			return err
		}
		if !strings.Contains(readText(filepath.Join(s.Paths.VMDir(vm), "vm.json")), `"dkms": true`) {
			return errors.New("its DKMS modules weren't recorded")
		}
		return nil
	})
	s.Check("slim: devvm update builds an older snapshot's kernel and makes it current", func() error {
		if own == "" {
			return errNo
		}
		t := time.Now()
		res, err := sv.update(dir, oldSnapshot)
		if err != nil || !res.Has("==> kernel_building time="+oldSnapshot) || !Matches(res.Out, `^==> kernel_current version=\S+$`) {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		oldRel = sv.bundleRelease(sv.pin().Current)
		s.Note(fmt.Sprintf("slim: the kernel of %s, %s, built in %s (the run's own: %s)", oldSnapshot, oldRel, time.Since(t).Round(time.Second), newRel))
		return nil
	}, Builds())
	s.Check("slim: without a terminal, a VM with DKMS modules keeps its kernel", func() error {
		if oldRel == "" {
			return errNo
		}
		res, err := sv.relaunchStopped(dir)
		if err != nil || !Matches(res.Out, `^devvm: kernel_move_refused version=\S+ vm=`+regexp.QuoteMeta(vm)+`$`) {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
		}
		if got := sv.uname(vm); got != newRel {
			return fmt.Errorf("it runs %s", got)
		}
		return nil
	})
	s.Check("slim: yes moves it, on the allowlist tier, its DKMS module built again for the old kernel as it boots, the failing one named", func() error {
		if oldRel == "" {
			return errNo
		}
		// devvm's built-in hosts alone: the snapshot service, whose lists
		// devvm-kmod's apt reads, is one of them.
		if r, err := s.Devvm(dir, "network", "allowlist"); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		defer func() { _, _ = s.Devvm(dir, "network", "open") }()
		t := time.Now()
		res, err := sv.yes(dir)
		took := time.Since(t)
		if err != nil || !strings.Contains(res.Out, "kernel_move ") {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if got := sv.uname(vm); got != oldRel {
			return fmt.Errorf("it runs %s, not %s", got, oldRel)
		}
		if r, _ := s.Devvm(dir, "network"); FirstLine(r.Stdout) != "allowlist" {
			return fmt.Errorf("it isn't on the allowlist tier: %s", lastLines(r.Out, 5))
		}
		// inVM: for a failure, what devvm-kmod left, its report and its
		// journal, and the proxy cidata gave it, its password hidden.
		inVM := func() string {
			r, _ := s.InVM(vm, "echo '== kmod-failed'; sudo cat /var/lib/devvm/kmod-failed; echo '== dkms status'; dkms status; echo '== devvm-kmod'; sudo journalctl -b -u devvm-kmod --no-pager -o cat | tail -60; echo '== cidata proxy'; sudo grep -i '^https\\?_proxy=' /mnt/lima-cidata/etc_environment | sed 's/:[^:@]*@/:***@/'")
			return r.Out
		}
		if r, err := s.InVM(vm, "sudo modprobe e2ehello && lsmod | grep -q '^e2ehello '"); err != nil {
			return fmt.Errorf("its module doesn't load: %w: %s\n%s\nin the VM:\n%s", err, r.Out, lastLines(res.Out, 20), inVM())
		}
		if oldRel != newRel && !strings.Contains(res.Out, "kernel_dkms_failed modules=e2eonce/1.0") {
			return fmt.Errorf("the module that doesn't build wasn't named\n%s\nin the VM:\n%s", lastLines(res.Out, 20), inVM())
		}
		s.Note(fmt.Sprintf("slim: a move with a DKMS module, its rebuild included, in %s", took.Round(time.Second)))
		// apt names each file's real server, Ubuntu's archive or the snapshot
		// service at the bundle's time, which devvm-kmod reads to name the
		// snapshot's; where the old kernel's headers came from is a note, as the
		// archive drops an old kernel's files in time and the snapshot gives them.
		r, err := s.InVM(vm, "sudo journalctl -b -u devvm-kmod --no-pager -o cat")
		if err != nil {
			return fmt.Errorf("devvm-kmod's journal: %w: %s", err, r.Out)
		}
		gets := regexp.MustCompile(`(?m)^Get:[0-9]+ (\S+) \S+ \S+ (linux-headers-\S+) `).FindAllStringSubmatch(r.Out, -1)
		if len(gets) == 0 {
			return fmt.Errorf("apt got no headers package:\n%s", lastLines(r.Out, 30))
		}
		server := regexp.MustCompile(`^(http://(ports|archive|security)\.ubuntu\.com/ubuntu(-ports)?|https?://snapshot\.ubuntu\.com/ubuntu/` + oldSnapshot + `)$`)
		for _, g := range gets {
			if !server.MatchString(g[1]) {
				return fmt.Errorf("apt got %s from %s, neither Ubuntu's archive nor the snapshot of %s", g[2], g[1], oldSnapshot)
			}
		}
		var snap []string
		for _, f := range regexp.MustCompile(`(?m)^devvm-kmod: (\S+ \S+) came from Ubuntu's snapshot service`).FindAllStringSubmatch(r.Out, -1) {
			snap = append(snap, f[1])
		}
		where := "all from Ubuntu's archive"
		if len(snap) > 0 {
			where = "from the snapshot service: " + strings.Join(snap, ", ")
		}
		s.Note("slim: devvm-kmod's packages for " + oldRel + ": " + where)
		return nil
	}, Builds())
	s.Check("slim: a VM without DKMS modules moves with no network", func() error {
		if oldRel == "" || big == "" {
			return errNo
		}
		if _, err := s.Devvm(bigDir, "network", "none"); err != nil {
			return err
		}
		defer func() { _, _ = s.Devvm(bigDir, "network", "open") }()
		res, err := sv.relaunchStopped(bigDir)
		if err != nil || !Matches(res.Out, `^==> kernel_moving version=\S+ vm=`+regexp.QuoteMeta(big)+`$`) {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
		}
		if got := sv.uname(big); got != oldRel {
			return fmt.Errorf("it runs %s, not %s", got, oldRel)
		}
		return nil
	})
	s.Check("slim: devvm update back to the run's own snapshot builds the base's bundle again, and the VM moves back", func() error {
		if oldRel == "" {
			return errNo
		}
		res, err := sv.update(dir, own)
		if err != nil || sv.pin().Current != sv.bundle {
			return fmt.Errorf("current %s, not %s: %w\n%s", sv.pin().Current, sv.bundle, err, lastLines(res.Out, 20))
		}
		if res, err = sv.yes(dir); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if got := sv.uname(vm); got != newRel {
			return fmt.Errorf("it runs %s, not %s", got, newRel)
		}
		if r, err := s.InVM(vm, "sudo modprobe e2ehello && sudo modprobe e2eonce"); err != nil {
			return fmt.Errorf("its modules don't load: %w: %s", err, r.Out)
		}
		_, err = sv.relaunchStopped(bigDir)
		return err
	}, Builds())
}

// fallBack: a current bundle whose modules image is no EROFS image makes
// the shim power the VM off at once: the start says why, starts the VM on
// the bundle it had, and records the failure, so the next start asks
// first, and is refused without a terminal.
func (sv kernelRun) fallBack(bigDir, big string) {
	s := sv.s
	s.Check("slim: a VM whose new kernel doesn't boot starts on the one it had, and its next start asks", func() error {
		if big == "" || sv.bundle == "" {
			return errNo
		}
		const broken = "e2e0fa11ed00"
		own := sv.pin()
		kernels := filepath.Join(s.Paths.Images, "kernels")
		src, dst := filepath.Join(kernels, sv.bundle), filepath.Join(kernels, broken)
		if r, err := s.Run(Cmd{Args: []string{"sh", "-c", `cp -R "$1" "$2" && chmod -R u+w "$2" && sed -i.x "s/^key .*/key $3/" "$2/bundle.txt" && rm "$2/bundle.txt.x" && rm "$2/modules.erofs" && truncate -s 64M "$2/modules.erofs"`, "sh", src, dst, broken}}); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		pinFile := filepath.Join(s.Paths.Images, "kernel.json")
		saved, err := os.ReadFile(pinFile)
		if err != nil {
			return err
		}
		defer func() {
			_ = os.WriteFile(pinFile, saved, 0o600)
			_, _ = s.Run(Cmd{Args: []string{"sh", "-c", `chmod -R u+w "$1"; rm -rf "$1"`, "sh", dst}})
		}()
		if err := os.WriteFile(pinFile, []byte(`{"current": "`+broken+`", "snapshot": "`+own.Snapshot+`"}`), 0o600); err != nil {
			return err
		}
		t := time.Now()
		res, err := sv.relaunchStopped(bigDir)
		if err != nil || !strings.Contains(res.Out, "kernel_fell_back ") || !strings.Contains(res.Out, "slim_boot_failed ") {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		s.Note(fmt.Sprintf("slim: a start that fell back, in %s", time.Since(t).Round(time.Second)))
		if s.Status(big) != "Running" || !strings.Contains(readText(filepath.Join(s.Paths.VMDir(big), "vm.json")), `"failed": {`) {
			return errors.New("it didn't start on the kernel it had, or its failure wasn't recorded")
		}
		res, err = sv.relaunchStopped(bigDir)
		// The broken bundle is a copy, so it names the same kernel version.
		if err != nil {
			return fmt.Errorf("its next start: %w\n%s", err, lastLines(res.Out, 10))
		}
		if !Matches(res.Out, `^devvm: kernel_move_refused version=\S+ vm=`+regexp.QuoteMeta(big)+`$`) ||
			!strings.Contains(readText(filepath.Join(s.Paths.VMDir(big), "vm.json")), `"failed": {`) {
			return errors.New("its next start didn't refuse the kernel that failed:\n" + lastLines(res.Out, 10))
		}
		return nil
	})
}

// snapshotDown: with Ubuntu's snapshot service unreachable from devvm, at
// a port nothing listens on (DEVVM_SNAPSHOT_URL), and denied to vm on the
// allowlist tier, vm, whose kernel's headers are purged, switches to its
// kernel's full set of modules, which devvm builds from its own copies of
// the snapshot's files; devvm-kmod installs the headers by the lists in
// the modules image, from Ubuntu's archive, asking the snapshot service
// nothing, as the VM boots, and installs the DKMS module again, whose
// records DKMS keeps for the release across a switch of set, so it loads.
// Then vm switches back to its subset.
func (sv kernelRun) snapshotDown(dir, vm string) {
	s := sv.s
	s.Check("slim: with Ubuntu's snapshot service unreachable, a VM with a DKMS module switches to its kernel's full set, built from devvm's copies of the snapshot's files, and devvm-kmod installs its kernel's headers by the modules image's lists and its DKMS module again", func() error {
		if vm == "" || sv.bundle == "" {
			return errNo
		}
		config := filepath.Join(filepath.Dir(s.Paths.Layers), "config.toml")
		saved, _ := os.ReadFile(config)
		defer func() { _ = os.WriteFile(config, saved, 0o600) }()
		if err := os.WriteFile(config, append(append([]byte{}, saved...), []byte("\nkernel-modules = \"full\"\n")...), 0o600); err != nil {
			return err
		}
		full := filepath.Join(s.Paths.Images, "kernels", sv.bundle, "modules-full.erofs")
		if r, err := s.Run(Cmd{Args: []string{"rm", "-f", full}}); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		// Its kernel's headers gone, so devvm-kmod installs them again.
		if r, err := s.InVM(vm, `sudo DEBIAN_FRONTEND=noninteractive dpkg --purge "linux-headers-$(uname -r)"`); err != nil {
			return fmt.Errorf("the headers' purge: %w: %s", err, r.Out)
		}
		// devvm's built-in hosts but the snapshot service.
		for _, args := range [][]string{{"network", "allowlist"}, {"network", "deny", "snapshot.ubuntu.com"}} {
			if r, err := s.Devvm(dir, args...); err != nil {
				return fmt.Errorf("%w: %s", err, r.Out)
			}
		}
		defer func() {
			_, _ = s.Devvm(dir, "network", "rm", "!snapshot.ubuntu.com")
			_, _ = s.Devvm(dir, "network", "open")
		}()
		if _, err := s.Devvm(dir, "stop"); err != nil {
			return err
		}
		env := append(append([]string{}, sv.env...), "DEVVM_SNAPSHOT_URL=http://127.0.0.1:9")
		res, err := TTYRun(s, dir, "y\nexit", append([]string{"env"}, append(env, s.sb.devvm)...)...)
		if err != nil || !strings.Contains(res.Out, "kernel_modules_moving") {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if !Exists(full) {
			return errors.New("the full set wasn't built")
		}
		journal := func() string {
			r, _ := s.InVM(vm, "sudo journalctl -b -u devvm-kmod --no-pager -o cat")
			return r.Out
		}
		if r, err := s.InVM(vm, `grep -q -- '-full$' "/usr/lib/modules/$(uname -r)/devvm/key"`); err != nil {
			return fmt.Errorf("it isn't on the full set: %w: %s", err, r.Out)
		}
		j := journal()
		switch {
		case !Matches(j, `^Get:[0-9]+ file:/usr/lib/modules/\S+/devvm/archive \S+ InRelease`):
			return fmt.Errorf("apt didn't read the lists from the modules image:\n%s", lastLines(j, 30))
		case !Matches(j, `^Setting up linux-headers-\S+-generic `):
			return fmt.Errorf("the kernel's headers weren't installed:\n%s", lastLines(j, 30))
		case Matches(j, `^(Get|Err|Ign):[0-9]+ https?://snapshot\.ubuntu\.com/`) || strings.Contains(j, "came from Ubuntu's snapshot service"):
			return fmt.Errorf("apt asked the snapshot service:\n%s", lastLines(j, 30))
		}
		// DKMS's own records keep the module installed for this kernel
		// release across the switch, so devvm-kmod installs it again into
		// the new set's folder, which dkms autoinstall would skip.
		if r, err := s.InVM(vm, `sudo modprobe e2ehello && lsmod | grep -q '^e2ehello '`); err != nil {
			return fmt.Errorf("the DKMS module isn't on the full set after the switch: %w: %s\n%s", err, r.Out, lastLines(j, 30))
		}
		if err := os.WriteFile(config, saved, 0o600); err != nil {
			return err
		}
		if res, err = sv.yes(dir); err != nil || !strings.Contains(res.Out, "kernel_modules_moving") {
			return fmt.Errorf("back to its subset: %w\n%s", err, lastLines(res.Out, 20))
		}
		if r, _ := s.InVM(vm, `cat "/usr/lib/modules/$(uname -r)/devvm/key"`); !strings.HasSuffix(strings.TrimSpace(r.Stdout), "-subset") {
			return fmt.Errorf("back on %q", r.Stdout)
		}
		// The subset's folder, which the VM kept, still has the module.
		if r, err := s.InVM(vm, `sudo modprobe e2ehello && lsmod | grep -q '^e2ehello '`); err != nil {
			return fmt.Errorf("the DKMS module isn't on the subset back: %w: %s", err, r.Out)
		}
		return nil
	}, Builds())
}

// fullSet: kernel-modules = "full" in config.toml, with the full set gone,
// the snapshot service unreachable and devvm's copies of the snapshot's
// files moved aside, keeps big on its subset with a warning that says
// why, as offline. With the service unreachable but devvm's copies there,
// vm, with a DKMS module whose kernel's headers are gone, switches to the
// full set, built from those copies, and its module is installed again as it
// boots, with snapshot.ubuntu.com denied to it, the headers' lists from
// its modules image and the headers from Ubuntu's archive. big then moves
// to its kernel's full set at its next start, where a module outside the
// subset loads; "subset" moves it back.
func (sv kernelRun) fullSet(dir, vm, bigDir, big string) {
	s := sv.s
	s.Check("slim: a move to a full set that can't be built keeps the VM on its kernel", func() error {
		if big == "" || sv.bundle == "" {
			return errNo
		}
		config := filepath.Join(filepath.Dir(s.Paths.Layers), "config.toml")
		saved, _ := os.ReadFile(config)
		defer func() { _ = os.WriteFile(config, saved, 0o600) }()
		if err := os.WriteFile(config, append(append([]byte{}, saved...), []byte("\nkernel-modules = \"full\"\n")...), 0o600); err != nil {
			return err
		}
		full := filepath.Join(s.Paths.Images, "kernels", sv.bundle, "modules-full.erofs")
		if r, err := s.Run(Cmd{Args: []string{"rm", "-f", full}}); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if _, err := s.Devvm(bigDir, "stop"); err != nil {
			return err
		}
		// devvm's copies of the snapshot's files aside, so the build needs
		// the snapshot service for them.
		store := filepath.Join(s.Paths.Images, "snapshots")
		if err := os.Rename(store, store+".aside"); err != nil {
			return err
		}
		defer func() { _ = os.Rename(store+".aside", store) }()
		// Nothing listens on the discard port: the snapshot service is
		// out of reach, as offline.
		env := append(append([]string{}, sv.env...), "DEVVM_SNAPSHOT_URL=http://127.0.0.1:9")
		res, err := s.Run(Cmd{Args: []string{s.sb.devvm}, Dir: bigDir, Stdin: "exit\n", Env: env})
		if err != nil || !strings.Contains(res.Out, "kernel_full_set_failed_kept ") || s.Status(big) != "Running" {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if r, _ := s.InVM(big, `cat "/usr/lib/modules/$(uname -r)/devvm/key"`); !strings.HasSuffix(strings.TrimSpace(r.Stdout), "-subset") {
			return fmt.Errorf("on %q", r.Stdout)
		}
		return nil
	})
	sv.snapshotDown(dir, vm)
	s.Check("slim: kernel-modules = \"full\" moves a VM to the full set, and back", func() error {
		if big == "" || sv.bundle == "" {
			return errNo
		}
		config := filepath.Join(filepath.Dir(s.Paths.Layers), "config.toml")
		saved, _ := os.ReadFile(config)
		defer func() { _ = os.WriteFile(config, saved, 0o600) }()
		if err := os.WriteFile(config, append(append([]byte{}, saved...), []byte("\nkernel-modules = \"full\"\n")...), 0o600); err != nil {
			return err
		}
		res, err := sv.relaunchStopped(bigDir)
		if err != nil || !Matches(res.Out, `^==> kernel_modules_moving `) {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if r, err := s.InVM(big, `grep -q -- '-full$' "/usr/lib/modules/$(uname -r)/devvm/key" && sudo modprobe snd-dummy && lsmod | grep -q '^snd_dummy '`); err != nil {
			return fmt.Errorf("the full set's module: %w: %s", err, r.Out)
		}
		if err := os.WriteFile(config, saved, 0o600); err != nil {
			return err
		}
		res, err = sv.relaunchStopped(bigDir)
		if err != nil || !Matches(res.Out, `^==> kernel_modules_moving `) {
			return fmt.Errorf("back: %w\n%s", err, lastLines(res.Out, 20))
		}
		if r, _ := s.InVM(big, `cat "/usr/lib/modules/$(uname -r)/devvm/key"`); !strings.HasSuffix(strings.TrimSpace(r.Stdout), "-subset") {
			return fmt.Errorf("back on %q", r.Stdout)
		}
		return nil
	})
}
