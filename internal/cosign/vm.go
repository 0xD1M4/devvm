package cosign

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/devvmhq/devvm/internal/baseindex"
)

// BaseBuild is the co-signer's BaseBuilder: each root's recipe built from
// its release tag in a throwaway KVM VM of its own, made for the build
// and deleted after it, with the tag's devvm-basebuild and its pinned
// builder container inside. A base build runs some 300 Ubuntu packages'
// maintainer scripts as root, in a --privileged container, so the VM, not
// the container, is what keeps them from the co-signer's keys: it has no
// shares, only disks of its own; its network is passt's, which doesn't
// map the host's loopback into it (--no-map-gw); its system is a kernel,
// initrd and root pinned by their SHA-256 (packaging/cosign/build-vm.sh
// makes them), the root never written (QEMU's snapshot=on); and all that
// comes back is one tar on a disk the VM writes, read with caps on its
// files and their total, within a time limit. The build's identity, the
// root's key and its kernel bundle's, is worked out outside the VM by the
// tag's own devvm-basebuild, built in the release container from the tag
// (release.sh --basebuild) and run in a container of the builder image
// with no network (key).
type BaseBuild struct {
	ReleaseBuild
	VM VMConfig
	// Images is the folder, in the state folder, of the builder images it
	// keeps, each the pinned digest's whole index as an OCI archive, so a
	// tag's recipe still builds should the registry drop it.
	Images string
	// Disks is the folder, in the state folder, that each VM's disks and
	// QEMU's temporary files go in, which no build's container can reach.
	Disks string

	// childEnv is more of passt's and QEMU's environment: the tests', whose
	// stand-ins for them are the test binary.
	childEnv [2][]string
	// keyLimit and imageLimit, when set, are key's and keepImage's time
	// limits in place of keyTime and imageTime: the tests'.
	keyLimit, imageLimit time.Duration
}

// The bounds of what a build's VM gives back: each published file, as
// devvm-basebuild's own; all of it; and its log, of which the end is
// kept.
const (
	maxVMFile  = baseindex.MaxFileSize
	maxVMOut   = 4 << 30
	maxVMLog   = 64 << 20
	maxKeyLine = 4 << 10
	// maxSocketPath is the longest path a unix socket can have: macOS's
	// 103, the shorter of its and Linux's 107, so the tests run on both.
	maxSocketPath = 103
	// keyTime bounds a run of devvm-basebuild key, with its container, and
	// imageTime skopeo's copy of a builder image from its registry.
	keyTime   = 10 * time.Minute
	imageTime = 30 * time.Minute
	// maxChildLog bounds what of passt's and QEMU's own output goes to the
	// log, which a VM can make QEMU write as often as it likes.
	maxChildLog = 1 << 20
	// vmHeadroom is the space a build VM leaves free on the state folder's
	// file system, beyond the most its disks can take, for the state and
	// releases.
	vmHeadroom = 5 << 30
	// maxBundle bounds what's read of a kernel bundle the VM gave back
	// before its SHA-256 is compared, unpacked.
	maxBundle = 1 << 30
)

// builderImage is a builder image as scripts/base-builder.digest names
// it, by its index's digest.
var builderImage = regexp.MustCompile(`^([a-z0-9][a-z0-9./_-]*)(:[A-Za-z0-9_.-]+)?@(sha256:[0-9a-f]{64})$`)

// Build builds job's root, checked first: its tag signed by a pinned
// signer and on main (fetchTag), at the commit CI's index names. It
// returns the root's key and the kernel bundle's, worked out outside the
// VM, in a container of the builder image with no network (key).
func (b BaseBuild) Build(ctx context.Context, job BaseJob) (BaseBuilt, error) {
	ct, err := b.fetchTag(ctx, job.Tag)
	if err != nil {
		return BaseBuilt{}, err
	}
	defer ct.done()
	if ct.Commit != job.Commit {
		return BaseBuilt{}, fmt.Errorf("CI's index names %s at %s, but the tag is at %s", job.Tag, job.Commit, ct.Commit)
	}
	bin, image, err := b.recipe(ctx, ct)
	if err != nil {
		return BaseBuilt{}, err
	}
	root, err := b.key(ctx, bin, image, "--snapshot", job.Snapshot, "--arch", job.Arch)
	if err != nil {
		return BaseBuilt{}, err
	}
	archive, err := b.keepImage(ctx, image)
	if err != nil {
		return BaseBuilt{}, err
	}
	fmt.Fprintf(b.Log, "%s: signed by %s %s, at %s on main; building its root on %s at %s in a throwaway VM\n",
		job.Tag, ct.Signer.Fingerprint(), ct.Signer.Comment, ct.Commit, job.Arch, job.Snapshot)
	in := []vmFile{{"devvm-basebuild", bin, 0o755}, {"builder.tar", archive, 0o644}}
	if err := b.VM.runWith(ctx, b.Disks, in, runScript(job, image), job.Out, publishedName(root, job.Arch), b.Log, b.childEnv[0], b.childEnv[1]); err != nil {
		return BaseBuilt{}, err
	}
	k, err := bundleOf(job.Out, job.Arch, job.Snapshot)
	if err != nil {
		return BaseBuilt{}, err
	}
	key, err := b.key(ctx, bin, image, "--snapshot", job.Snapshot, "--arch", job.Arch, "--kernel", k.PackageVersion, "--busybox", k.Busybox)
	if err != nil {
		return BaseBuilt{}, err
	}
	if key != k.Key {
		return BaseBuilt{}, fmt.Errorf("the build's kernel bundle says its key is %s, but its fields make %s", k.Key, key)
	}
	return BaseBuilt{Root: root, Kernel: k}, nil
}

// RootKeys is tag's roots' keys on each architecture at the snapshot at,
// worked out by its own devvm-basebuild.
func (b BaseBuild) RootKeys(ctx context.Context, tag, at string) (map[string]string, error) {
	ct, err := b.fetchTag(ctx, tag)
	if err != nil {
		return nil, err
	}
	defer ct.done()
	bin, image, err := b.recipe(ctx, ct)
	if err != nil {
		return nil, err
	}
	keys := map[string]string{}
	for _, arch := range baseindex.Arches() {
		if keys[arch], err = b.key(ctx, bin, image, "--snapshot", at, "--arch", arch); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// recipe is ct's tag's devvm-basebuild, built in the release container,
// and its builder image, read from its commit: errNoRecipe when it has
// no devvm-basebuild.
func (b BaseBuild) recipe(ctx context.Context, ct checkedTag) (string, string, error) {
	if _, err := b.git(ctx, ct.src, "cat-file", "-e", ct.Commit+":cmd/devvm-basebuild/main.go"); err != nil {
		return "", "", fmt.Errorf("%s: %w", ct.Name, errNoRecipe)
	}
	data, err := b.git(ctx, ct.src, "show", ct.Commit+":scripts/base-builder.digest")
	if err != nil {
		return "", "", fmt.Errorf("reading %s's builder image: %w", ct.Name, err)
	}
	image := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			image = line
		}
	}
	if !builderImage.MatchString(image) {
		return "", "", fmt.Errorf("%s's scripts/base-builder.digest names no image by its digest: %q", ct.Name, image)
	}
	bin, err := b.basebuild(ctx, ct, filepath.Join(ct.private, "bin"))
	return bin, image, err
}

// key runs the tag's devvm-basebuild key with args and returns the key
// it prints. It runs in a container of the tag's builder image, image,
// through the release's container runtime, with no network, no
// capabilities and nothing of the host's mounted, the program given on
// its input: it was built in the build folder, which a process that
// escaped a container can write, so the co-signer never runs it on the
// host, where its keys are. One that was swapped can only print a wrong
// key, which a build's comparison then refuses.
func (b BaseBuild) key(ctx context.Context, bin, image string, args ...string) (string, error) {
	// A key is worked out in a second or so, but for the image's pull.
	limit := cmp.Or(b.keyLimit, keyTime)
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errToolTime)
	defer cancel()
	prog, err := os.Open(bin) //nolint:gosec // the tag's devvm-basebuild, as release.sh copied it
	if err != nil {
		return "", err
	}
	defer prog.Close()
	// The root is read-only, and the program runs from /tmp, a tmpfs that
	// a --tmpfs with no options would make noexec, so it says exec.
	argv := slices.Concat([]string{
		"run", "--rm", "-i", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--pids-limit", "256", "--memory", "2g", "--read-only", "--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=256m",
		"--entrypoint", "sh", image, "-c", `cat > /tmp/devvm-basebuild && chmod 755 /tmp/devvm-basebuild && exec /tmp/devvm-basebuild "$@"`,
		"devvm-basebuild", "key",
	}, args)
	cmd := exec.CommandContext(ctx, cmp.Or(b.Runtime, "podman"), argv...) //nolint:gosec // the release's container runtime, the tag's builder image by its digest, and arguments the co-signer checked
	cmd.Env = cleanEnv(os.Environ())
	cmd.Stdin = prog
	var out, errs limited
	out.max, errs.max = maxKeyLine, 4096
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		if errors.Is(context.Cause(ctx), errToolTime) {
			return "", fmt.Errorf("devvm-basebuild key %s ran for its limit of %s, so it was stopped", strings.Join(args, " "), limit)
		}
		return "", fmt.Errorf("devvm-basebuild key %s: %w: %s", strings.Join(args, " "), err, snippet(errs.Bytes()))
	}
	key := strings.TrimSpace(out.String())
	if !baseindex.IsKey(key) {
		return "", fmt.Errorf("devvm-basebuild key %s printed %q, not a key", strings.Join(args, " "), key)
	}
	return key, nil
}

// keepImage is the OCI archive of image, the builder's whole index by its
// digest, which the co-signer keeps in Images: copied from its registry
// the first time a tag names it, with skopeo, which checks the digest.
func (b BaseBuild) keepImage(ctx context.Context, image string) (string, error) {
	m := builderImage.FindStringSubmatch(image)
	if m == nil {
		return "", fmt.Errorf("not an image by its digest: %q", image)
	}
	kept := filepath.Join(b.Images, strings.Replace(m[3], ":", "-", 1)+".tar")
	if fi, err := os.Lstat(kept); err == nil && fi.Mode().IsRegular() {
		return kept, nil
	}
	if err := os.MkdirAll(b.Images, 0o700); err != nil {
		return "", err
	}
	part := kept + ".part"
	_ = os.Remove(part)
	// A registry that stalls would otherwise hold the base's build, and its
	// lock, for the unit's whole limit.
	limit := cmp.Or(b.imageLimit, imageTime)
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errToolTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.VM.Skopeo, "copy", "--quiet", "--all", "docker://"+m[1]+"@"+m[3], "oci-archive:"+part) //nolint:gosec // the configured skopeo, and an image the checked tag pins by its digest
	cmd.Env = cleanEnv(os.Environ())
	var errs limited
	errs.max = 4096
	cmd.Stderr = &errs
	if err := cmd.Run(); err != nil {
		_ = os.Remove(part)
		if errors.Is(context.Cause(ctx), errToolTime) {
			return "", fmt.Errorf("keeping the builder image %s ran for its limit of %s, so it was stopped", image, limit)
		}
		return "", fmt.Errorf("keeping the builder image %s: %w: %s", image, err, snippet(errs.Bytes()))
	}
	return kept, os.Rename(part, kept)
}

// runScript is the script the VM runs for job, as root, in /build: the
// builder image loaded from the kept archive, for the job's architecture
// alone, under the name and digest devvm-basebuild runs it by, then the
// build, tried three times, into /build/out. Every value in it was
// checked: a snapshot's time, an architecture, an image by its digest.
func runScript(job BaseJob, image string) []byte {
	m := builderImage.FindStringSubmatch(image)
	return []byte(`#!/bin/bash
# The co-signer's build of one root's recipe, in its throwaway VM, as root.
set -euo pipefail
arch='` + job.Arch + `' snapshot='` + job.Snapshot + `' image='` + image + `'
if [[ $arch != amd64 ]]; then
  grep -qx 'flags: [A-Z]*F[A-Z]*' /proc/sys/fs/binfmt_misc/qemu-aarch64 ||
    { echo "run.sh: no qemu-aarch64 registered with binfmt's F flag" >&2; exit 1; }
fi
skopeo copy --quiet --override-arch "$arch" oci-archive:/build/in/builder.tar 'containers-storage:` + m[1] + `@` + m[3] + `'
/build/in/devvm-basebuild build --snapshot "$snapshot" --arch "$arch" --runtime podman --image "$image" \
  --out /build/out --work /build/work --tries 3
`)
}

// publishedName is whether name is one of the files a build of root's
// recipe on arch publishes: its base and record, by root's key, and a
// kernel bundle and its full set of modules, by a bundle's key, which
// bundleOf checks.
func publishedName(root, arch string) func(string) bool {
	return func(name string) bool {
		for _, role := range []string{baseindex.RoleBase, baseindex.RoleRecord} {
			if name == baseindex.FileName(role, root, arch) {
				return true
			}
		}
		for _, role := range []string{baseindex.RoleKernel, baseindex.RoleModulesFull} {
			pre, suf, _ := strings.Cut(baseindex.FileName(role, "KEY", arch), "KEY")
			if k, ok := strings.CutPrefix(name, pre); ok && strings.HasSuffix(k, suf) && baseindex.IsKey(strings.TrimSuffix(k, suf)) {
				return true
			}
		}
		return false
	}
}

// bundleOf is the kernel bundle of the build in dir: its one kernel file,
// with a full set of modules of the same key, and its record, bundle.txt,
// read from it, which names that key, arch and the snapshot at.
func bundleOf(dir, arch, at string) (baseindex.Kernel, error) {
	pre, suf, _ := strings.Cut(baseindex.FileName(baseindex.RoleKernel, "KEY", arch), "KEY")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return baseindex.Kernel{}, err
	}
	var key string
	for _, e := range entries {
		if k, ok := strings.CutPrefix(e.Name(), pre); ok && strings.HasSuffix(k, suf) {
			if key != "" {
				return baseindex.Kernel{}, errors.New("the build made two kernel bundles")
			}
			key = strings.TrimSuffix(k, suf)
		}
	}
	if key == "" {
		return baseindex.Kernel{}, errors.New("the build made no kernel bundle")
	}
	if _, err := os.Lstat(filepath.Join(dir, baseindex.FileName(baseindex.RoleModulesFull, key, arch))); err != nil {
		return baseindex.Kernel{}, fmt.Errorf("the build made no full set of modules for its kernel bundle %s: %w", key, err)
	}
	rec, err := bundleRecord(filepath.Join(dir, baseindex.FileName(baseindex.RoleKernel, key, arch)))
	if err != nil {
		return baseindex.Kernel{}, err
	}
	if rec.Key != key || rec.Arch != arch || rec.Snapshot != at {
		return baseindex.Kernel{}, fmt.Errorf("the kernel bundle %s's bundle.txt names %q on %q at %q", key, rec.Key, rec.Arch, rec.Snapshot)
	}
	return baseindex.Kernel{Key: rec.Key, Arch: arch, PackageVersion: rec.PackageVersion, Release: rec.Release, Busybox: rec.Busybox}, nil
}

// bundleRecord is bundle.txt in the kernel bundle's published file at
// path, read as devvm reads it (baseindex.ParseBundleRecord), what's
// unpacked bounded by maxBundle.
func bundleRecord(path string) (baseindex.BundleRecord, error) {
	f, err := os.Open(path) //nolint:gosec // a file of the co-signer's own build
	if err != nil {
		return baseindex.BundleRecord{}, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return baseindex.BundleRecord{}, err
	}
	tr := tar.NewReader(io.LimitReader(zr, maxBundle))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return baseindex.BundleRecord{}, fmt.Errorf("%s holds no bundle.txt", filepath.Base(path))
		}
		if err != nil {
			return baseindex.BundleRecord{}, err
		}
		if h.Name != "bundle.txt" {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, baseindex.MaxBundleRecord+1))
		if err != nil {
			return baseindex.BundleRecord{}, err
		}
		rec, err := baseindex.ParseBundleRecord(data)
		if err != nil {
			return baseindex.BundleRecord{}, fmt.Errorf("%s's bundle.txt: %w", filepath.Base(path), err)
		}
		return rec, nil
	}
}

// A vmFile is a file the VM gets in its input: its name there, the path
// of the host's copy, and its mode.
type vmFile struct {
	name, path string
	mode       int64
}

// runWith runs script in a throwaway VM, made in a new folder of dir and
// deleted after: its input disk a tar of in and the script, run.sh; a
// scratch disk the VM formats for its build; and an output disk it writes
// one tar on (status, log and out/), from which each file of out/ that
// take wants is copied into out, within maxVMFile each and maxVMOut in
// all. It fails when the VM's run.sh didn't exit 0, saying the end of its
// log, or when the VM ran past its hours.
// passtEnv and qemuEnv are more of passt's and QEMU's environment, which
// only the tests give, as their stand-ins for them are the test binary.
func (v VMConfig) runWith(ctx context.Context, dir string, in []vmFile, script []byte, out string, take func(string) bool, log io.Writer, passtEnv, qemuEnv []string) error {
	for _, p := range [][2]string{{v.Kernel, v.KernelSHA256}, {v.Initrd, v.InitrdSHA256}, {v.Root, v.RootSHA256}} {
		got, err := hashPinned(p[0])
		if err != nil {
			return fmt.Errorf("the build VM's %s: %w", p[0], err)
		}
		if got != p[1] {
			return fmt.Errorf("the build VM's %s isn't the one pinned: its SHA-256 is %s, not %s", p[0], orNone(got), p[1])
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(dir, "vm-")
	if err != nil {
		return err
	}
	// What can't be deleted now, emptyDir deletes at a later run's start.
	defer func() { _ = removeAll(work) }()
	disks := map[string]string{"in": filepath.Join(work, "in.raw"), "scratch": filepath.Join(work, "scratch.raw"), "out": filepath.Join(work, "out.raw")}
	if err := writeInput(disks["in"], in, script); err != nil {
		return err
	}
	sizes := map[string]int64{"scratch": int64(v.DiskGiB) << 30, "out": maxVMOut + maxVMLog + 64<<20}
	if err := v.room(work, sizes["scratch"]+sizes["out"]); err != nil {
		return err
	}
	for name, size := range sizes {
		if err := sparse(disks[name], size); err != nil {
			return err
		}
	}
	// The output disk is read through this, opened before QEMU starts: the
	// folder is QEMU's to write, so a process that escaped QEMU could put a
	// link or a FIFO at its path.
	outDisk, err := os.Open(disks["out"])
	if err != nil {
		return err
	}
	defer outDisk.Close()
	parent := ctx
	ctx, cancel := context.WithTimeoutCause(ctx, cmp.Or(v.limit, time.Duration(v.Hours)*time.Hour), errVMHours)
	defer cancel()
	// passt's socket is in a folder of its own in the temp folder, the run
	// unit's own (PrivateTmp=), which no build's container reaches: passt's
	// SELinux policy lets it make one only in a temp folder.
	sockDir, err := os.MkdirTemp("", "devvm-passt-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(sockDir)
	sock := filepath.Join(sockDir, "passt.sock")
	if len(sock) > maxSocketPath {
		return fmt.Errorf("passt's socket's path, %s, is over %d characters, which a socket's path can't be: give TMPDIR a shorter path", sock, maxSocketPath)
	}
	// passt isolates itself once it has started, in namespaces of its own
	// with an empty root and a seccomp filter; QEMU runs in bwrap's
	// sandbox (sandbox).
	passt := exec.CommandContext(ctx, v.Passt, v.passtArgs(sock)...) //nolint:gosec // the configured passt
	passt.Env = append([]string{"PATH=/usr/bin:/bin"}, passtEnv...)
	// passt and QEMU write the log at once, each from a goroutine of exec's,
	// and what they write is bounded and made printable, as a VM can make
	// QEMU warn as often as it likes.
	log = &lockedWriter{w: log}
	children := &childLog{w: log, left: maxChildLog}
	passt.Stdout, passt.Stderr = children, children
	if err := passt.Start(); err != nil {
		return fmt.Errorf("starting passt: %w", err)
	}
	defer func() {
		// passt quits once QEMU has gone (--one-off), and is killed when it
		// hasn't, as after QEMU failed to start.
		// Only a failure of its own is logged, not the kill.
		_ = passt.Process.Kill() //nolint:forbidigo // the co-signer's own child, which it waits for
		var exit *exec.ExitError
		if err := passt.Wait(); err != nil && (!errors.As(err, &exit) || exit.Exited()) {
			fmt.Fprintf(log, "passt: %v\n", err)
		}
	}()
	if err := waitSocket(ctx, sock); err != nil {
		return err
	}
	pinned := []string{v.Kernel, v.Initrd, v.Root}
	qemu := exec.CommandContext(ctx, v.Bwrap, v.sandbox(pinned, []string{work, sockDir}, v.QEMU, v.qemuArgs(disks, sock)...)...) //nolint:gosec // the configured bwrap and QEMU, and the co-signer's own arguments
	// QEMU's snapshot=on keeps the root's writes in a temp file: here.
	qemu.Env = append([]string{"TMPDIR=" + work, "PATH=/usr/bin:/bin"}, qemuEnv...)
	// The serial console is QEMU's output, which the VM writes as much of
	// as it likes: only its end is kept, in memory.
	var console tailBuffer
	qemu.Stdout, qemu.Stderr = &console, children
	// SIGTERM stops bwrap, and with it, as --die-with-parent says, QEMU.
	qemu.Cancel = func() error { return qemu.Process.Signal(syscall.SIGTERM) } //nolint:forbidigo // the co-signer's own child, which it waits for
	qemu.WaitDelay = 30 * time.Second
	start := time.Now()
	err = qemu.Run()
	switch {
	case parent.Err() != nil:
		return fmt.Errorf("the build VM was stopped with its run: %w", parent.Err())
	case errors.Is(context.Cause(ctx), errVMHours):
		return fmt.Errorf("the build VM ran for its limit of %d hours, so it was stopped; the end of its console:\n%s", v.Hours, console.String())
	case err != nil:
		return fmt.Errorf("QEMU: %w; the end of its console:\n%s", err, console.String())
	}
	fmt.Fprintf(log, "the build VM ran for %s\n", time.Since(start).Round(time.Second))
	return readOutput(outDisk, out, take, log)
}

// qemuArgs is QEMU's command line for a build VM: KVM, the pinned kernel
// and initrd, the pinned root as its first disk, never written
// (snapshot=on), then the input, scratch and output disks, each raw, as
// QEMU reads them never as another format, so nothing the VM writes on
// one can name a file of the host's; its network passt's socket; no
// display, no default devices, no shares; and QEMU's own seccomp sandbox.
func (v VMConfig) qemuArgs(disks map[string]string, sock string) []string {
	args := []string{
		"-machine", "q35,accel=kvm", "-cpu", "host", "-smp", strconv.Itoa(v.CPUs), "-m", strconv.Itoa(v.MemoryGiB) + "G",
		"-nodefaults", "-no-user-config", "-display", "none", "-no-reboot",
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
		"-serial", "stdio",
		"-kernel", v.Kernel, "-initrd", v.Initrd, "-append", "root=/dev/vda rw console=ttyS0 panic=-1",
		"-drive", "if=none,id=root,format=raw,snapshot=on,file=" + v.Root,
		"-device", "virtio-blk-pci,drive=root,serial=devvm-root",
	}
	for _, name := range []string{"in", "scratch", "out"} {
		ro := ""
		if name == "in" {
			ro = ",readonly=on"
		}
		args = append(args, "-drive", "if=none,id="+name+",format=raw,file="+disks[name]+ro,
			"-device", "virtio-blk-pci,drive="+name+",serial=devvm-"+name)
	}
	return append(args, "-netdev", "stream,id=net,server=off,addr.type=unix,addr.path="+sock, "-device", "virtio-net-pci,netdev=net")
}

// hashPinned is the SHA-256 of the whole of the build VM's file at path,
// a regular file, never a link's target: its root is larger than
// hashFile reads, which a release's files bound.
func hashPinned(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s isn't a regular file", path)
	}
	f, err := os.Open(path) //nolint:gosec // a file the co-signer's config pins
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// passtArgs is passt's command line for a build VM: on the socket sock,
// for one QEMU, which it quits after, with the gateway's address not
// mapped to the host, so nothing the VM sends reaches the host's
// loopback, and the resolver DNS names, when it names one.
func (v VMConfig) passtArgs(sock string) []string {
	args := []string{"--foreground", "--quiet", "--one-off", "--no-map-gw", "--socket", sock}
	if v.DNS != "" {
		args = append(args, "--dns", v.DNS)
	}
	return args
}

// sandbox is bwrap's command line that runs QEMU, prog, with args in a
// sandbox of its own, apart from the service that holds the keys: new
// user, PID, IPC, UTS and network namespaces, no capabilities, and a root
// of its own that holds only /usr, /dev with /dev/kvm, /tmp, the files in
// ro, read-only, and the folders in rw. The keys' credentials folder, the
// config, the state folder and the co-signer's processes aren't in it,
// nor is /proc, which a new PID namespace can't mount under the service's
// ProtectKernelTunables=, so a process that escaped QEMU has the kernel
// left to get past to reach them. Its network is passt's socket. It
// doesn't stop a user namespace below its own: bwrap's --disable-userns
// writes /proc/sys/user/max_user_namespaces, which the service's
// ProtectKernelTunables= makes read-only, so QEMU would never start.
func (v VMConfig) sandbox(ro, rw []string, prog string, args ...string) []string {
	argv := []string{
		"--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--unshare-net", "--unshare-cgroup-try",
		"--die-with-parent", "--new-session", "--cap-drop", "ALL",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/bin", "/bin", "--symlink", "usr/sbin", "/sbin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--ro-bind-try", "/etc/ld.so.cache", "/etc/ld.so.cache",
		"--dev", "/dev", "--dev-bind", "/dev/kvm", "/dev/kvm", "--tmpfs", "/tmp",
	}
	// The program, when /usr doesn't hold it already: bwrap can't mount
	// onto a link in /usr, such as /usr/bin/sh.
	if !within(prog, "/usr") {
		argv = append(argv, "--ro-bind", prog, prog)
	}
	for _, p := range ro {
		argv = append(argv, "--ro-bind", p, p)
	}
	for _, p := range rw {
		argv = append(argv, "--bind", p, p)
	}
	return slices.Concat(argv, []string{"--", prog}, args)
}

// room is whether the file system of dir, the state folder's, has room
// for a build VM's disks of size bytes in all, which it makes sparse, and
// the root's writes, which QEMU keeps beside them, at most the root's
// size, and vmHeadroom more: a VM that filled them would otherwise fill
// the state folder's file system, and every save and release would fail
// until the next base run emptied vm-work.
func (v VMConfig) room(dir string, size int64) error {
	fi, err := os.Stat(v.Root)
	if err != nil {
		return err
	}
	space := freeSpace
	if v.freeSpace != nil {
		space = v.freeSpace
	}
	free, err := space(dir)
	if err != nil {
		return err
	}
	if need := uint64(size) + uint64(fi.Size()) + vmHeadroom; free < need { //nolint:gosec // sizes of the co-signer's own, all positive
		return fmt.Errorf("%s has %d GiB free, and a build VM needs %d GiB: its disks, with disk_gib's scratch disk, the root's writes and 5 GiB to spare; free some, or lower disk_gib if it's above 40", dir, free>>30, need>>30)
	}
	return nil
}

// writeInput writes the VM's input disk at path: a tar of in's files and
// run.sh, script, which the VM unpacks into /build/in.
func writeInput(path string, in []vmFile, script []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the VM's own folder
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	add := func(name string, mode, size int64, r io.Reader) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: size, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err := io.Copy(tw, r)
		return err
	}
	err = add("run.sh", 0o755, int64(len(script)), strings.NewReader(string(script)))
	for _, file := range in {
		if err != nil {
			break
		}
		var src *os.File
		if src, err = os.Open(file.path); err != nil {
			break
		}
		var fi os.FileInfo
		if fi, err = src.Stat(); err == nil {
			err = add(file.name, file.mode, fi.Size(), src)
		}
		_ = src.Close()
	}
	if err == nil {
		err = tw.Close()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// sparse makes a file at path of size bytes, all holes.
func sparse(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the VM's own folder
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// waitSocket waits, up to 10 seconds, for passt's socket at path. passt's
// --one-off quits once its first client goes, so the socket's being
// there is looked at, never a connection.
func waitSocket(ctx context.Context, path string) error {
	for range 100 {
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("passt's socket didn't appear in 10 seconds")
}

// readOutput reads the tar the VM wrote on its output disk, f, opened
// before QEMU started: its status, which must be 0, its log, whose end
// goes to log, and each file of out/ that take wants, copied into dir,
// each a regular file within maxVMFile, all within maxVMOut; any other
// file is refused, but for the index's entries devvm-basebuild writes,
// which the co-signer works out itself.
func readOutput(f io.Reader, dir string, take func(string) bool, log io.Writer) error {
	tr := tar.NewReader(io.LimitReader(f, maxVMOut+maxVMLog+64<<20))
	status, total := "", int64(0)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the build VM's output: %w", err)
		}
		name := path.Clean(h.Name)
		switch {
		case name == "out" && h.Typeflag == tar.TypeDir:
		case name == "status" && h.Typeflag == tar.TypeReg && h.Size < 16:
			data, err := io.ReadAll(io.LimitReader(tr, 16))
			if err != nil {
				return err
			}
			status = strings.TrimSpace(string(data))
		case isSparse(h):
			return fmt.Errorf("the build VM gave back %q as a sparse file, which no build's file is", h.Name)
		case name == "log" && h.Typeflag == tar.TypeReg:
			// The VM keeps the log's last maxVMLog bytes, and only the end of
			// that is kept here; one that's longer is shown too, within the
			// disk's bounds, then refused for what it is.
			var end tailBuffer
			if _, err := io.Copy(&end, io.LimitReader(tr, h.Size)); err != nil {
				return err
			}
			fmt.Fprintf(log, "the build VM's log ends:\n%s\n", end.String())
			if h.Size > maxVMLog {
				return fmt.Errorf("the build VM's log is %d bytes, over the %d that its build keeps, so the VM isn't the one build-vm.sh made", h.Size, maxVMLog)
			}
		case strings.HasPrefix(name, "out/") && h.Typeflag == tar.TypeReg && take(strings.TrimPrefix(name, "out/")):
			if total += h.Size; h.Size > maxVMFile || total > maxVMOut {
				return fmt.Errorf("the build VM gave back %s, past its bounds", name)
			}
			if err := copyNew(tr, filepath.Join(dir, strings.TrimPrefix(name, "out/")), h.Size); err != nil {
				return err
			}
		case fragmentFile.MatchString(name) && h.Typeflag == tar.TypeReg:
		default:
			return fmt.Errorf("the build VM gave back %q, which isn't one of a build's files", h.Name)
		}
	}
	if status != "0" {
		return fmt.Errorf("the build in its VM failed: run.sh exited %q", status)
	}
	return nil
}

// isSparse is whether h is a sparse file's, as GNU tar or PAX write one,
// whose holes would unpack far past the bytes on the VM's disk: the
// published files are gzip, and the status and log text.
func isSparse(h *tar.Header) bool {
	if h.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// fragmentFile is the index's entries devvm-basebuild writes beside a
// build's files, which the VM gives back and the co-signer passes over,
// as it works them out itself.
var fragmentFile = regexp.MustCompile(`^out/index-(arm64|amd64)\.json$`)

// errVMHours is a build VM stopped at its time limit, and errToolTime a
// command of a base's build's on the host stopped at its own.
var (
	errVMHours  = errors.New("the build VM's time limit")
	errToolTime = errors.New("a host command's time limit")
)

// consoleTail is how much of the end of a build VM's console is kept.
const consoleTail = 64 << 10

// A tailBuffer keeps the last consoleTail bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - consoleTail; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// String is the end of what was written, its last 4 KiB, the VM's, so
// printable.
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return printable(t.buf[max(len(t.buf)-4096, 0):])
}

// printable is p, which a VM wrote or had written, with every control
// character but a newline or a tab, which would put a terminal's escapes
// in the journal and notify's message, as "?".
func printable(p []byte) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' { //nolint:forbidigo // the co-signer imports no msg: its log is the journal's, never a terminal of devvm's
			return '?'
		}
		return r
	}, string(p))
}

// A childLog is passt's and QEMU's own output on its way to the log, which
// a VM can make QEMU write as often as it likes: printable, and no more
// than left bytes of it, then a line saying the rest was dropped.
type childLog struct {
	mu   sync.Mutex
	w    io.Writer
	left int
}

func (c *childLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.left <= 0 {
		return len(p), nil
	}
	n := min(len(p), c.left)
	c.left -= n
	text := printable(p[:n])
	if c.left == 0 {
		text += "\n(the rest of passt's and QEMU's output isn't logged)\n"
	}
	if _, err := io.WriteString(c.w, text); err != nil {
		return 0, err
	}
	return len(p), nil
}

// A lockedWriter is a writer that two processes' output goes to at once.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// copyNew writes size bytes of r into a new file at to.
func copyNew(r io.Reader, to string, size int64) error {
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the build's own folder
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, size))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("%s was cut short", filepath.Base(to))
	}
	return err
}
