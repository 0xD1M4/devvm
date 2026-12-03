package cosign

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain runs the test binary as a stand-in for QEMU or passt when
// DEVVM_COSIGN_FAKE names one, so VMConfig.runWith runs real processes.
func TestMain(m *testing.M) {
	switch os.Getenv("DEVVM_COSIGN_FAKE") {
	case "passt":
		os.Exit(fakePasst(os.Args[1:])) //nolint:forbidigo // the test binary as a helper process
	case "qemu":
		os.Exit(fakeQEMU(os.Args[1:])) //nolint:forbidigo // the test binary as a helper process
	}
	os.Exit(m.Run()) //nolint:forbidigo // the test binary
}

// fakePasst listens on --socket's path, as passt does, and quits once its
// one client goes (--one-off), or with DEVVM_COSIGN_PASST_STAY stays, as
// a passt that hasn't quit yet when QEMU has gone, which is then killed.
func fakePasst(args []string) int {
	i := slices.Index(args, "--socket")
	if i < 0 || !slices.Contains(args, "--no-map-gw") || !slices.Contains(args, "--one-off") {
		return 2
	}
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", args[i+1]) //nolint:forbidigo // a helper process, whose main has no ctx
	if err != nil {
		return 1
	}
	c, err := l.Accept()
	if err != nil {
		return 1
	}
	_, _ = io.Copy(io.Discard, c)
	if os.Getenv("DEVVM_COSIGN_PASST_STAY") != "" {
		time.Sleep(time.Minute)
	}
	return 0
}

// fakeQEMU is a build VM: it connects to passt's socket, reads run.sh
// from its input disk, and writes its output disk's tar: status 0, a log
// that's run.sh, and the files DEVVM_COSIGN_OUT names, each holding its
// name; or what DEVVM_COSIGN_STATUS says.
func fakeQEMU(args []string) int {
	drives := map[string]string{}
	sock := ""
	for i, a := range args {
		if i == 0 || args[i-1] != "-drive" && args[i-1] != "-netdev" {
			continue
		}
		kvs := map[string]string{}
		for _, kv := range strings.Split(a, ",") {
			k, v, _ := strings.Cut(kv, "=")
			kvs[k] = v
		}
		if args[i-1] == "-drive" && kvs["format"] != "raw" {
			return 2
		}
		drives[kvs["id"]] = kvs["file"]
		if p, ok := kvs["addr.path"]; ok {
			sock = p
		}
	}
	if slices.Contains(args, "-virtfs") || slices.Contains(args, "-fsdev") || sock == "" {
		return 3
	}
	c, err := (&net.Dialer{}).DialContext(context.Background(), "unix", sock) //nolint:forbidigo // a helper process, whose main has no ctx
	if err != nil {
		return 4
	}
	defer c.Close()
	in, err := os.Open(drives["in"])
	if err != nil {
		return 5
	}
	tr := tar.NewReader(in)
	var script []byte
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Name == "run.sh" {
			script, _ = io.ReadAll(tr)
		}
	}
	out, err := os.OpenFile(drives["out"], os.O_WRONLY, 0)
	if err != nil {
		return 6
	}
	defer out.Close()
	tw := tar.NewWriter(out)
	put := func(name, data string) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(data))
	}
	if os.Getenv("DEVVM_COSIGN_HANG") != "" {
		time.Sleep(time.Minute) // a VM that runs past its limit, which kills it
	}
	if os.Getenv("DEVVM_COSIGN_STDERR") != "" {
		// A guest that makes QEMU warn, with a terminal's escapes, over and over.
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("\x1b[2Jvirtio: misuse\n"), 2<<20/18)) //nolint:forbidigo // the test binary as QEMU, whose stderr the co-signer reads
	}
	put("status", os.Getenv("DEVVM_COSIGN_STATUS")+"\n")
	put("log", string(script))
	_ = tw.WriteHeader(&tar.Header{Name: "out/", Mode: 0o755, Typeflag: tar.TypeDir})
	for _, n := range strings.Fields(os.Getenv("DEVVM_COSIGN_OUT")) {
		put("out/"+n, n)
	}
	if dir := os.Getenv("DEVVM_COSIGN_OUTDIR"); dir != "" {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			data, _ := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // the test's own folder
			put("out/"+e.Name(), string(data))
		}
	}
	_ = tw.Close()
	if os.Getenv("DEVVM_COSIGN_SWAP") != "" {
		// An escape from QEMU that puts a link at the output disk's path:
		// the co-signer reads the disk QEMU had, not the link.
		_ = os.Remove(drives["out"])
		_ = os.Symlink("/dev/null", drives["out"])
	}
	return 0
}

// fakeVM is a VMConfig of the test binary as QEMU and passt, and pinned
// files of its own, in dir.
func fakeVM(t *testing.T, dir string) VMConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	v := VMConfig{QEMU: exe, Passt: exe, Skopeo: "/usr/bin/skopeo", Bwrap: fakeBwrap(t, dir), CPUs: 2, MemoryGiB: 4, DiskGiB: 40, Hours: 1}
	v.freeSpace = func(string) (uint64, error) { return 1 << 50, nil }
	for _, f := range []struct{ path, sum *string }{{&v.Kernel, &v.KernelSHA256}, {&v.Initrd, &v.InitrdSHA256}, {&v.Root, &v.RootSHA256}} {
		p := filepath.Join(dir, "pinned-"+strings.Repeat("x", len(*f.path)+1))
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
		*f.path, *f.sum = p, sha256Hex([]byte(p))
	}
	return v
}

// fakeBwrap is a bwrap, in dir, that records its arguments in
// dir/bwrap-args and runs the program after its "--" as it is.
func fakeBwrap(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "bwrap")
	body := "#!/bin/sh\necho \"$*\" > '" + dir + "/bwrap-args'\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	return p
}

// A build VM runs with real processes: passt on a socket of its own
// with the host's loopback unmapped, QEMU with raw disks, no shares,
// and a tar on its output disk, whose wanted files come back; a status
// that isn't 0 fails it, with its log; a file nobody wants is refused;
// and a pinned file that isn't its SHA-256 never starts it.
func TestVMRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	// A short path, as passt's socket goes in it.
	dir, err := os.MkdirTemp("", "vm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	v := fakeVM(t, dir)
	run := func(status, files string, env ...string) (string, error) {
		out := t.TempDir()
		var log bytes.Buffer
		// The test binary is passt or QEMU by its environment.
		err := v.runWith(t.Context(), filepath.Join(dir, "vm"), nil, []byte("echo build\n"), out, func(n string) bool { return strings.HasPrefix(n, "base-") }, &log,
			[]string{"DEVVM_COSIGN_FAKE=passt", "DEVVM_COSIGN_PASST_STAY=1"}, append([]string{"DEVVM_COSIGN_FAKE=qemu", "DEVVM_COSIGN_STATUS=" + status, "DEVVM_COSIGN_OUT=" + files}, env...))
		entries, _ := os.ReadDir(out)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ") + "|" + log.String(), err
	}
	got, err := run("0", "base-1a2b3c4d5e6f-arm64.tar.gz out/index-arm64.json")
	if err == nil {
		t.Errorf("a file nobody wants came back: %s", got)
	}
	got, err = run("0", "base-1a2b3c4d5e6f-arm64.tar.gz index-arm64.json")
	if err != nil || !strings.HasPrefix(got, "base-1a2b3c4d5e6f-arm64.tar.gz|") || !strings.Contains(got, "echo build") {
		t.Errorf("a build: %v, %s", err, got)
	}
	// passt, killed once QEMU has gone, isn't a failure to log.
	if strings.Contains(got, "passt:") {
		t.Errorf("passt's kill logged: %s", got)
	}
	// QEMU ran in bwrap's sandbox, with the pinned files and nothing else
	// of the host's but /usr and /dev/kvm.
	if args, err := os.ReadFile(filepath.Join(dir, "bwrap-args")); err != nil || !strings.Contains(string(args), "--unshare-net") || //nolint:gosec // the test's own file
		!strings.Contains(string(args), "--ro-bind "+v.Root+" "+v.Root) || !strings.Contains(string(args), "-- "+v.QEMU+" -machine") {
		t.Errorf("QEMU's sandbox: %s, %v", args, err)
	}
	// A link put at the output disk's path while QEMU ran isn't followed:
	// the disk is read as it was opened before QEMU started.
	if got, err := run("0", "base-1a2b3c4d5e6f-arm64.tar.gz", "DEVVM_COSIGN_SWAP=1"); err != nil || !strings.HasPrefix(got, "base-1a2b3c4d5e6f-arm64.tar.gz|") {
		t.Errorf("the output disk swapped for a link: %v, %s", err, got)
	}
	// What QEMU writes is bounded, and printable, however much the guest
	// makes it write.
	got, err = run("0", "", "DEVVM_COSIGN_STDERR=1")
	if err != nil || strings.Contains(got, "\x1b") || !strings.Contains(got, "?[2Jvirtio: misuse") || !strings.Contains(got, "isn't logged") || len(got) > maxChildLog+64<<10 {
		t.Errorf("QEMU's own output: %v, %d bytes", err, len(got))
	}
	// A VM whose disks might fill the state folder's file system doesn't
	// start.
	small := v
	small.freeSpace = func(string) (uint64, error) { return 40 << 30, nil }
	if err := small.runWith(t.Context(), filepath.Join(dir, "vm"), nil, nil, t.TempDir(), func(string) bool { return false }, io.Discard,
		[]string{"DEVVM_COSIGN_FAKE=passt"}, []string{"DEVVM_COSIGN_FAKE=qemu", "DEVVM_COSIGN_STATUS=0"}); err == nil || !strings.Contains(err.Error(), "GiB free") {
		t.Errorf("no room: %v", err)
	}
	if _, err := run("1", ""); err == nil || !strings.Contains(err.Error(), `exited "1"`) {
		t.Errorf("a failed build: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "vm")); len(entries) != 0 {
		t.Errorf("the VMs' disks stayed: %v", entries)
	}
	// A VM past its limit is stopped, and says so; one whose run is
	// stopped says that instead.
	hang := func(ctx context.Context) error {
		return v.runWith(ctx, filepath.Join(dir, "vm"), nil, []byte("sleep\n"), t.TempDir(), func(string) bool { return false }, io.Discard,
			[]string{"DEVVM_COSIGN_FAKE=passt"}, []string{"DEVVM_COSIGN_FAKE=qemu", "DEVVM_COSIGN_HANG=1"})
	}
	v.limit = 500 * time.Millisecond
	if err := hang(t.Context()); err == nil || !strings.Contains(err.Error(), "ran for its limit of 1 hours") {
		t.Errorf("past its limit: %v", err)
	}
	v.limit = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := hang(ctx); err == nil || !strings.Contains(err.Error(), "stopped with its run") {
		t.Errorf("its run stopped: %v", err)
	}
	v.limit = 0
	if err := os.WriteFile(v.Root, []byte("another root"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("0", ""); err == nil || !strings.Contains(err.Error(), "isn't the one pinned") {
		t.Errorf("another root: %v", err)
	}
}

// QEMU's command line: KVM, every disk raw, the root never written, the
// input read-only, passt's socket for the network, no shares, no default
// devices, and QEMU's sandbox.
func TestQEMUArgs(t *testing.T) {
	v := VMConfig{Kernel: "/k", Initrd: "/i", Root: "/r", CPUs: 8, MemoryGiB: 12}
	args := strings.Join(v.qemuArgs(map[string]string{"in": "/w/in.raw", "scratch": "/w/s.raw", "out": "/w/out.raw"}, "/w/sock"), " ")
	for _, want := range []string{
		"accel=kvm", "-nodefaults", "-no-user-config", "-sandbox on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
		"format=raw,snapshot=on,file=/r", "format=raw,file=/w/in.raw,readonly=on", "format=raw,file=/w/s.raw", "format=raw,file=/w/out.raw",
		"stream,id=net,server=off,addr.type=unix,addr.path=/w/sock", "-smp 8", "-m 12G", "-serial stdio",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("no %q in %s", want, args)
		}
	}
	for _, never := range []string{"virtfs", "fsdev", "9p", "-netdev user", "hostfwd", "qcow2"} {
		if strings.Contains(args, never) {
			t.Errorf("%q in %s", never, args)
		}
	}
	if p := strings.Join(v.passtArgs("/w/sock"), " "); p != "--foreground --quiet --one-off --no-map-gw --socket /w/sock" {
		t.Errorf("passt: %s", p)
	}
	v.DNS = "10.0.0.1"
	if p := strings.Join(v.passtArgs("/w/sock"), " "); !strings.HasSuffix(p, "--no-map-gw --socket /w/sock --dns 10.0.0.1") {
		t.Errorf("passt with a resolver: %s", p)
	}
	// QEMU's sandbox: namespaces of its own, no capabilities, and a root
	// of /usr, /dev with KVM, a /tmp of its own, and what it's given.
	sb := " " + strings.Join(v.sandbox([]string{"/r"}, []string{"/w"}, "/usr/bin/qemu-system-x86_64", "-machine", "q35"), " ") + " "
	for _, want := range []string{
		" --unshare-user --unshare-pid --unshare-ipc --unshare-uts --unshare-net ", " --die-with-parent ", " --new-session ", " --cap-drop ALL ",
		" --ro-bind /usr /usr ", " --dev /dev --dev-bind /dev/kvm /dev/kvm --tmpfs /tmp ", " --ro-bind /r /r ", " --bind /w /w ",
		" -- /usr/bin/qemu-system-x86_64 -machine q35 ",
	} {
		if !strings.Contains(sb, want) {
			t.Errorf("no %q in the sandbox: %s", want, sb)
		}
	}
	// A program /usr holds isn't bound again, as bwrap can't mount onto a
	// link there; one elsewhere is.
	if strings.Contains(sb, "--ro-bind /usr/bin/qemu-system-x86_64") ||
		!strings.Contains(strings.Join(v.sandbox(nil, nil, "/opt/qemu"), " "), "--ro-bind /opt/qemu /opt/qemu") {
		t.Errorf("the program's bind: %s", sb)
	}
	// Nor --disable-userns, which writes /proc/sys, read-only in the unit.
	for _, never := range []string{"/etc/devvm-cosign", "/var/lib", "/run", "/home", "--proc", "--share-net", "--bind / ", "--disable-userns"} {
		if strings.Contains(sb, never) {
			t.Errorf("%q in the sandbox: %s", never, sb)
		}
	}
}

// QEMU's sandbox, with the real bwrap where there is one: it reads what
// it's given, and no other file of its user's, which the keys' files are
// to it, nor sees another process.
func TestSandbox(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("no bwrap")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skip("no /dev/kvm")
	}
	dir := t.TempDir()
	given, secret := filepath.Join(dir, "given"), filepath.Join(dir, "secret")
	for _, p := range []string{given, secret} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	v := VMConfig{Bwrap: bwrap}
	sh := func(script string) error {
		return exec.CommandContext(t.Context(), bwrap, v.sandbox([]string{given}, nil, "/usr/bin/sh", "-c", script)...).Run() //nolint:gosec // the test's own
	}
	if err := sh("cat " + given + " && test -c /dev/kvm"); err != nil {
		t.Errorf("what it's given: %v", err)
	}
	for _, script := range []string{"cat " + secret, "ls /proc/1", "ls /etc/passwd", "ls " + os.Getenv("HOME")} {
		if err := sh(script); err == nil {
			t.Errorf("the sandbox ran %q", script)
		}
	}
	// SIGTERM to bwrap, as a run's QEMU gets at its limit, stops what runs
	// in it too: its output, which only it holds, closes.
	cmd := exec.CommandContext(t.Context(), bwrap, v.sandbox(nil, nil, "/usr/bin/sh", "-c", "echo ready; exec sleep 60")...) //nolint:gosec // the test's own
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, 6)
	if _, err := io.ReadFull(out, ready); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := out.(*os.File).SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(out); err != nil {
		t.Errorf("what ran in the sandbox outlived bwrap: %v", err)
	}
	_ = cmd.Wait()
}

// The VM's console and log are kept to their ends, however much the VM
// writes.
func TestTailBuffer(t *testing.T) {
	var b tailBuffer
	for range 100 {
		_, _ = b.Write(bytes.Repeat([]byte("x"), 1<<10))
	}
	_, _ = b.Write([]byte("the\x1b[2J\tend\n"))
	if len(b.buf) > consoleTail || !strings.HasSuffix(b.String(), "the?[2J\tend\n") || len(b.String()) != 4096 {
		t.Errorf("kept %d bytes, shows %d ending %q", len(b.buf), len(b.String()), b.String()[len(b.String())-12:])
	}
}

// A file the config pins is hashed whole, past the 2 GiB a release's
// files are read to: the VM's root is larger.
func TestHashPinned(t *testing.T) {
	p := filepath.Join(t.TempDir(), "root")
	if err := os.WriteFile(p, []byte("root"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY, 0) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	// Sparse, past the cap, with a byte at the end.
	if _, err := f.WriteAt([]byte("x"), maxAsset+1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	whole, err := hashPinned(p)
	capped, _ := hashFile(p)
	if err != nil || whole == capped {
		t.Errorf("hashPinned %s, hashFile %s, %v", whole, capped, err)
	}
	if err := os.Symlink(p, p+"-link"); err != nil {
		t.Fatal(err)
	}
	if _, err := hashPinned(p + "-link"); err == nil {
		t.Error("a link hashed")
	}
}

// What a build VM gives back is bounded: a published file's name for its
// root and architecture, or a kernel's of any key; a bundle's record
// names the key, architecture and snapshot it's for.
func TestBuildOutput(t *testing.T) {
	take := publishedName(testRoot, "arm64")
	for name, want := range map[string]bool{
		baseName: true, recordName: true, kernelName: true, "modules-full-9f8e7d6c5b4a-arm64.erofs.gz": true,
		"base-0000000000aa-arm64.tar.gz": false, "base-1a2b3c4d5e6f-amd64.tar.gz": false, "kernel-x-arm64.tar.gz": false,
		"kernel-9f8e7d6c5b4a-arm64.tar.gz.extra": false, "../" + baseName: false,
	} {
		if take(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
	dir := t.TempDir()
	record := "key " + testBundle + "\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\nsnapshot 20261201T000000Z\nbusybox-static 1:1.37.0-6ubuntu1\ndeb x 1 aa\n"
	if err := os.WriteFile(filepath.Join(dir, kernelName), tgz([2]string{"kernel", "k"}, [2]string{"bundle.txt", record}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bundleOf(dir, "arm64", "20261201T000000Z"); err == nil {
		t.Error("a bundle with no full set")
	}
	if err := os.WriteFile(filepath.Join(dir, "modules-full-"+testBundle+"-arm64.erofs.gz"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := bundleOf(dir, "arm64", "20261201T000000Z")
	if err != nil || k.Key != testBundle || k.PackageVersion != "7.0.0-44.44" || k.Release != "7.0.0-44-generic" || k.Busybox != "1:1.37.0-6ubuntu1" {
		t.Errorf("the bundle: %+v, %v", k, err)
	}
	if _, err := bundleOf(dir, "arm64", "20261202T000000Z"); err == nil {
		t.Error("a bundle of another snapshot")
	}
	script := string(runScript(BaseJob{Arch: "arm64", Snapshot: "20261201T000000Z"}, "docker.io/library/ubuntu:26.04@sha256:"+strings.Repeat("a", 64)))
	for _, want := range []string{"--snapshot \"$snapshot\"", "arch='arm64'", "containers-storage:docker.io/library/ubuntu@sha256:" + strings.Repeat("a", 64), "flags: [A-Z]*F[A-Z]*"} {
		if !strings.Contains(script, want) {
			t.Errorf("run.sh has no %q:\n%s", want, script)
		}
	}
	if _, err := (BaseBuild{}).keepImage(t.Context(), "ubuntu:26.04"); err == nil {
		t.Error("an image by its tag")
	}
	if !builderImage.MatchString("docker.io/library/ubuntu:26.04@sha256:"+strings.Repeat("a", 64)) || builderImage.MatchString("ubuntu:26.04") {
		t.Error("builderImage")
	}
	if _, err := (NoBaseBuild{}).RootKeys(t.Context(), "v0.2.1", "20261201T000000Z"); !errors.Is(err, errNoBaseBuild) {
		t.Errorf("NoBaseBuild's keys: %v", err)
	}
}

// sparsePAX is a tar of one sparse file, name, of size bytes, as GNU tar's
// --format=pax --sparse writes it: a PAX header with GNU.sparse's 1.0
// records, which Go's writer leaves out, so written by hand, then the
// sparse map and 10 bytes of data. Go's reader gives it as a regular file.
func sparsePAX(t *testing.T, name string, size int64) []byte {
	t.Helper()
	rec := func(k, v string) string {
		s := " " + k + "=" + v + "\n"
		n := len(s) + 1
		for len(strconv.Itoa(n))+len(s) != n {
			n++
		}
		return strconv.Itoa(n) + s
	}
	pax := rec("GNU.sparse.major", "1") + rec("GNU.sparse.minor", "0") + rec("GNU.sparse.name", name) + rec("GNU.sparse.realsize", strconv.FormatInt(size, 10))
	data := append(append(make([]byte, 0, 522), "1\n0\n10\n"...), make([]byte, 512-7)...)
	data = append(data, "0123456789"...)
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range []struct {
		name string
		data []byte
	}{{"PaxHeaders/x", []byte(pax)}, {"GNUSparseFile.0/x", data}} {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Size: int64(len(e.data)), Mode: 0o644, Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return typeflag(b.Bytes(), 'x')
}

// sparseGNU is a tar of one sparse file, name, of size bytes, in GNU's
// old form: a header of type 'S', with no data.
func sparseGNU(t *testing.T, name string, size int64) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, Format: tar.FormatGNU}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := b.Bytes()
	copy(raw[483:495], fmt.Sprintf("%011o\x00", size)) // its real size
	return typeflag(raw, 'S')
}

// typeflag is raw, a tar, with its first header's type flag set to flag
// and its checksum made again.
func typeflag(raw []byte, flag byte) []byte {
	raw[156] = flag
	copy(raw[148:156], "        ")
	sum := 0
	for _, c := range raw[:512] {
		sum += int(c)
	}
	copy(raw[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return raw
}

// fakeRuntime is a container runtime, in dir, that records its arguments
// in dir/runtime-args and runs the program on its input with the
// arguments after sh -c's script and $0, as key's container does. As
// podman's and Docker's, a --tmpfs for /tmp is noexec unless its options
// say exec, and then the program can't run from it.
func fakeRuntime(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "runtime")
	body := `#!/bin/sh
echo "$*" > '` + dir + `/runtime-args'
noexec=yes
while [ "$1" != "-c" ]; do
  if [ "$1" = --tmpfs ]; then case ",${2#/tmp:}," in *,exec,*) noexec=no ;; esac; fi
  shift
done
shift 3
if [ $noexec = yes ]; then echo "sh: 1: exec: /tmp/devvm-basebuild: Permission denied" >&2; exit 126; fi
p=$(mktemp)
cat > "$p"
chmod 755 "$p"
exec "$p" "$@"
`
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	return p
}

// The host's commands of a base's build: the tag's devvm-basebuild key,
// whose failure or output that isn't a key fails the build, and skopeo,
// whose failure keeps no image; a bundle the VM gave back with no
// kernel, two, or no bundle.txt is refused.
func TestBaseBuildHostTools(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil { //nolint:gosec // a test's script
			t.Fatal(err)
		}
		return p
	}
	b := BaseBuild{Images: filepath.Join(dir, "images"), VM: VMConfig{Skopeo: script("skopeo", "echo no registry >&2; exit 1")}}
	b.Runtime = fakeRuntime(t, dir)
	for name, body := range map[string]string{"failing": "echo broken >&2; exit 2", "not a key": "echo hello"} {
		if _, err := b.key(t.Context(), script(name, body), testImage, "--snapshot", "x"); err == nil {
			t.Errorf("%s: a key", name)
		}
	}
	if k, err := b.key(t.Context(), script("good", `[ "$*" = "key --snapshot x" ] && echo 0123456789ab`), testImage, "--snapshot", "x"); err != nil || k != "0123456789ab" {
		t.Errorf("a key: %q, %v", k, err)
	}
	// It ran in a container of the builder image, with no network, no
	// capabilities and nothing of the host's mounted.
	ran, err := os.ReadFile(filepath.Join(dir, "runtime-args")) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"run --rm -i --network none --cap-drop ALL --security-opt no-new-privileges --pids-limit 256 --memory 2g --read-only --tmpfs /tmp:rw,exec,nosuid,nodev,size=256m --entrypoint sh " + testImage + " -c "} {
		if !strings.Contains(string(ran), want) || strings.Contains(string(ran), " -v ") || strings.Contains(string(ran), "--volume") {
			t.Errorf("the container: %s", ran)
		}
	}
	// key and skopeo's copy each stop at their time limits.
	slow := b
	slow.Runtime, slow.keyLimit, slow.imageLimit = script("slow-runtime", "exec sleep 10"), 200*time.Millisecond, 200*time.Millisecond
	slow.VM.Skopeo = script("slow-skopeo", "exec sleep 10")
	start := time.Now()
	if _, err := slow.key(t.Context(), script("unused", "true"), testImage, "--snapshot", "x"); err == nil || !strings.Contains(err.Error(), "ran for its limit of 200ms") {
		t.Errorf("key past its limit: %v", err)
	}
	if _, err := slow.keepImage(t.Context(), testImage); err == nil || !strings.Contains(err.Error(), "ran for its limit of 200ms") {
		t.Errorf("skopeo past its limit: %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the limits took %s", took)
	}
	// skopeo runs with only the environment cleanEnv keeps, so none of the
	// co-signer's own, such as a token's, reaches it.
	t.Setenv("DEVVM_COSIGN_TEST_SECRET", "x")
	b.VM.Skopeo = script("env-skopeo", "env > '"+dir+"/skopeo-env'; exit 1")
	_, _ = b.keepImage(t.Context(), testImage)
	env, err := os.ReadFile(filepath.Join(dir, "skopeo-env")) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(env)), "\n") {
		if k, _, _ := strings.Cut(line, "="); len(cleanEnv([]string{line})) == 0 && k != "PWD" && k != "SHLVL" && k != "_" {
			t.Errorf("skopeo's environment has %s", k)
		}
	}
	b.VM.Skopeo = script("skopeo", "echo no registry >&2; exit 1")
	if _, err := b.keepImage(t.Context(), testImage); err == nil || !strings.Contains(err.Error(), "no registry") {
		t.Errorf("skopeo failing: %v", err)
	}
	if left, _ := os.ReadDir(b.Images); len(left) != 0 {
		t.Errorf("a failed copy left %v", left)
	}
	out := t.TempDir()
	if _, err := bundleOf(out, "arm64", "20261201T000000Z"); err == nil {
		t.Error("no kernel")
	}
	for _, k := range []string{testBundle, "000000000bad"} {
		if err := os.WriteFile(filepath.Join(out, "kernel-"+k+"-arm64.tar.gz"), tgz([2]string{"kernel", "k"}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, "modules-full-"+k+"-arm64.erofs.gz"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bundleOf(out, "arm64", "20261201T000000Z"); err == nil || !strings.Contains(err.Error(), "two") {
		t.Errorf("two kernels: %v", err)
	}
	if err := os.Remove(filepath.Join(out, "kernel-000000000bad-arm64.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if _, err := bundleOf(out, "arm64", "20261201T000000Z"); err == nil || !strings.Contains(err.Error(), "no bundle.txt") {
		t.Errorf("no bundle.txt: %v", err)
	}
}

// What the VM gives back is read within its bounds: no status is a
// failure, and a link, a file past its size, a file cut short or a name
// no build makes are refused.
func TestReadOutput(t *testing.T) {
	take := func(n string) bool { return n == baseName }
	disk := func(t *testing.T, hs ...tar.Header) io.Reader {
		t.Helper()
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, h := range hs {
			_ = tw.WriteHeader(&h)
			// Files past their bounds have no data, which they're refused
			// before, but a log, which is read to its end first.
			if h.Typeflag == tar.TypeReg && (h.Size < 1<<20 || h.Name == "log") {
				_, _ = tw.Write(bytes.Repeat([]byte("0"), int(h.Size)))
			}
		}
		_ = tw.Close()
		data := b.Bytes()
		if hs[len(hs)-1].Name == "cut" {
			data = data[:len(data)-1024-512+3]
		}
		return bytes.NewReader(data)
	}
	reg := func(name string, size int64) tar.Header {
		return tar.Header{Name: name, Size: size, Mode: 0o644, Typeflag: tar.TypeReg}
	}
	for name, tc := range map[string]struct {
		hs   []tar.Header
		want string
	}{
		"no status":   {[]tar.Header{reg("log", 1)}, `exited ""`},
		"a link":      {[]tar.Header{reg("status", 1), {Name: "out/" + baseName, Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink}}, "isn't one of"},
		"a large one": {[]tar.Header{reg("status", 1), reg("out/"+baseName, maxVMFile+1)}, "past its bounds"},
		"another":     {[]tar.Header{reg("status", 1), reg("out/other.tar.gz", 1)}, "isn't one of"},
		"a large log": {[]tar.Header{reg("status", 1), reg("log", maxVMLog+1)}, "over the 67108864 that its build keeps"},
		"cut":         {[]tar.Header{reg("status", 1), reg("out/"+baseName, 600), reg("cut", 0)}, ""},
	} {
		var log bytes.Buffer
		err := readOutput(disk(t, tc.hs...), t.TempDir(), take, &log)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if name == "a large log" && !strings.Contains(log.String(), "log ends") {
			t.Errorf("a large log's end isn't shown: %q", log.String())
		}
	}
	// A sparse file, which would unpack far past what's on the disk, is
	// refused, a file the VM may give back or not: in PAX's form, which
	// reads as a regular file, and in GNU's.
	for name, entry := range map[string][]byte{"PAX's": sparsePAX(t, "out/"+baseName, 1<<20), "GNU's": sparseGNU(t, "out/"+baseName, 1<<20)} {
		if err := readOutput(bytes.NewReader(entry), t.TempDir(), take, io.Discard); err == nil || !strings.Contains(err.Error(), "as a sparse file") {
			t.Errorf("%s sparse file: %v", name, err)
		}
	}
	if err := readOutput(bytes.NewReader(nil), t.TempDir(), take, io.Discard); err == nil {
		t.Error("an empty disk read")
	}
}
