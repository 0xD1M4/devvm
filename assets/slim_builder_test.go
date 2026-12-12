package assets

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// build.sh leave gives the root devvm's own apt sources for its
// architecture, as ubuntu.sources and nothing else, whatever the builder's
// own sources are; an architecture devvm has none for fails.
func TestSlimLeaveSources(t *testing.T) {
	for _, arch := range []string{"arm64", "amd64", "riscv64"} {
		t.Run(arch, func(t *testing.T) {
			h := newSlimHarness(t)
			h.lend(t, "rm", "mkdir", "cp", "ln", "find")
			h.fake(t, "mountpoint", "exit 1")
			h.fake(t, "dpkg", "echo "+arch)
			must(t, os.MkdirAll(filepath.Join(h.root, "dev"), 0o750))
			for _, f := range []string{"ubuntu-arm64.sources", "ubuntu-amd64.sources"} {
				data, err := FS.ReadFile("slim/" + f)
				must(t, err)
				must(t, os.MkdirAll(filepath.Join(h.dir, "files"), 0o750))
				must(t, os.WriteFile(filepath.Join(h.dir, "files", f), data, 0o600))
			}
			// The builder's own, which the root mustn't get.
			must(t, os.MkdirAll(filepath.Join(h.dir, "vm/etc/apt/devvm-sources/sources.list.d"), 0o750))
			must(t, os.WriteFile(filepath.Join(h.dir, "vm/etc/apt/devvm-sources/sources.list.d/ubuntu.sources"), []byte("URIs: http://builder.example/\n"), 0o600))
			must(t, os.MkdirAll(filepath.Join(h.dir, "vm/var/lib/apt/lists"), 0o750))
			h.put(t, "etc/apt/sources.list.d/old.sources", "URIs: https://snapshot.ubuntu.com/ubuntu/20261128T000000Z\n")
			out, code := h.exit(t, slimBash(t), "build.sh", "leave", "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z")
			if arch == "riscv64" {
				if code == 0 || !strings.Contains(out, "no apt sources for riscv64") {
					t.Errorf("exit %d: %s", code, out)
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			want, err := FS.ReadFile("slim/ubuntu-" + arch + ".sources")
			must(t, err)
			if got := h.read(t, "etc/apt/sources.list.d/ubuntu.sources"); got != string(want) {
				t.Errorf("the root's sources:\n%s\nwant:\n%s", got, want)
			}
			entries, err := os.ReadDir(filepath.Join(h.root, "etc/apt/sources.list.d"))
			must(t, err)
			if len(entries) != 1 {
				t.Errorf("the root's sources.list.d holds %d files", len(entries))
			}
		})
	}
}

// build.sh leave empties the root's /dev, which mmdebstrap fills with
// device nodes where a builder may make them (a VM, rootful Docker) and
// not where it can't (rootless podman): devtmpfs is mounted there at
// boot. The seal refuses a root whose /dev holds anything.
func TestSlimLeaveEmptiesDev(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "cp", "ln", "find")
	h.fake(t, "mountpoint", "exit 1")
	h.fake(t, "dpkg", "echo arm64")
	data, err := FS.ReadFile("slim/ubuntu-arm64.sources")
	must(t, err)
	must(t, os.MkdirAll(filepath.Join(h.dir, "files"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, "files", "ubuntu-arm64.sources"), data, 0o600))
	must(t, os.MkdirAll(filepath.Join(h.dir, "vm/var/lib/apt/lists"), 0o750))
	h.put(t, "dev/console", "")
	h.put(t, "dev/pts/ptmx", "")
	must(t, os.Symlink("/proc/self/fd", filepath.Join(h.root, "dev/fd")))
	if out, code := h.exit(t, slimBash(t), "build.sh", "leave", "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if entries, err := os.ReadDir(filepath.Join(h.root, "dev")); err != nil || len(entries) != 0 {
		t.Errorf("the root's /dev: %v, %v", entries, err)
	}
	// A /dev still mounted is never emptied: it's the builder's own.
	h.put(t, "dev/console", "")
	h.fake(t, "mountpoint", `case $* in *"/root/dev") exit 0 ;; esac; exit 1`)
	h.fake(t, "umount", "exit 0")
	if out, code := h.exit(t, slimBash(t), "build.sh", "leave", "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"); code == 0 || !strings.Contains(out, "/dev is still mounted") {
		t.Errorf("a mounted /dev: exit %d: %s", code, out)
	}
	if h.read(t, "dev/console") != "" || !fileExists(filepath.Join(h.root, "dev/console")) {
		t.Error("a mounted /dev was emptied")
	}
	dir := sealRoot(t)
	p := filepath.Join(dir, "root", "dev", "null")
	must(t, os.MkdirAll(filepath.Dir(p), 0o750))
	must(t, os.WriteFile(p, nil, 0o600))
	if out, ok := runSeal(t, dir); ok || !strings.Contains(out, "/dev") {
		t.Errorf("a root with /dev/null: passed %v: %s", ok, out)
	}
}

// build.sh finish leaves nothing of oh-my-bash's install that differs
// from one build to the next: the backup of /etc/skel/.bashrc, named by
// the time of the build, and the clone's .git, whose index and logs hold
// the builder's times and host name.
func TestSlimFinishOmb(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "find", "awk", "sed")
	h.fake(t, "chroot", `case $* in
*"apt-cache policy"*) printf '  Candidate: 1.0\n  Version table:\n     1.0 -1\n' ;;
*"apt-get install -s"*) exit 1 ;;
esac`)
	must(t, os.MkdirAll(filepath.Join(h.dir, "files"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, "files", "install.sh"), []byte("exit 0\n"), 0o600))
	h.lend(t, "bash")
	must(t, os.MkdirAll(filepath.Join(h.dir, "out"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, "out", "bundle.txt"), []byte("release 7.0.0-44-generic\n"), 0o600))
	for _, p := range []string{
		"etc/skel/.bashrc", "etc/skel/.bashrc.omb-backup-20261203002553", "etc/skel/.oh-my-bash/oh-my-bash.sh",
		"etc/skel/.oh-my-bash/.git/index", "etc/skel/.oh-my-bash/.git/logs/HEAD", "var/log/apt/history.log",
	} {
		h.put(t, p, "x")
	}
	if out, code := h.exit(t, slimBash(t), "build.sh", "finish"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for p, want := range map[string]bool{
		"etc/skel/.bashrc": true, "etc/skel/.oh-my-bash/oh-my-bash.sh": true,
		"etc/skel/.bashrc.omb-backup-20261203002553": false, "etc/skel/.oh-my-bash/.git": false,
	} {
		if got := fileExists(filepath.Join(h.root, p)); got != want {
			t.Errorf("%s there %v, want %v", p, got, want)
		}
	}
}

// build.sh finish fails when apt has a version of a kernel at any
// priority but -1 in the root, a phased update's included, which apt-cache
// policy marks after its priority, even when apt-get wouldn't install it.
func TestSlimFinishPhasedKernel(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "find", "awk", "sed")
	h.fake(t, "chroot", `case $* in
*"apt-cache policy"*) printf '  Candidate: 1.0\n  Version table:\n     2.0 500 (phased 70%%)\n     1.0 -1\n' ;;
*"apt-get install -s"*) exit 1 ;;
esac`)
	must(t, os.MkdirAll(filepath.Join(h.dir, "files"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, "files", "install.sh"), []byte("exit 0\n"), 0o600))
	h.lend(t, "bash")
	must(t, os.MkdirAll(filepath.Join(h.dir, "out"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, "out", "bundle.txt"), []byte("release 7.0.0-44-generic\n"), 0o600))
	if out, code := h.exit(t, slimBash(t), "build.sh", "finish"); code == 0 || !strings.Contains(out, "linux-image-generic 2.0 has priority 500 in the root, not -1") {
		t.Errorf("a phased kernel at 500: exit %d: %s", code, out)
	}
}

// devvm's sources files name Ubuntu's archive for their architecture,
// each suite the build's, signed by the root's own keyring.
func TestSlimSourcesFiles(t *testing.T) {
	for arch, host := range map[string]string{"arm64": "http://ports.ubuntu.com/ubuntu-ports/", "amd64": "http://archive.ubuntu.com/ubuntu/"} {
		data, err := FS.ReadFile("slim/ubuntu-" + arch + ".sources")
		must(t, err)
		s := string(data)
		for _, want := range []string{
			"URIs: " + host, "Suites: resolute resolute-updates resolute-backports\n", "Suites: resolute-security\n",
			"Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: no %q", arch, want)
			}
		}
		if strings.Contains(s, "snapshot") {
			t.Errorf("%s names the snapshot", arch)
		}
	}
}

// toolsMachine is what build.sh tools finds on its machine: the packages
// installed, at their versions; those apt has no version of (none); those
// apt-get install won't move (stuck); those its source doesn't list
// (unlisted), which only what's installed has; the snapshot source's
// URIs ("" for a source without one); and whether it replays.
type toolsMachine struct {
	installed             map[string]string
	none, stuck, unlisted []string
	// phased are the packages whose source's version is a phased update,
	// which apt-cache policy marks after its priority.
	phased []string
	uris   string
	replay bool
	// fetchErr makes apt-get fail as apt does when the snapshot service
	// doesn't give a package's download.
	fetchErr bool
}

// snapshotURIs is the snapshot's address in toolsMachine's source.
const snapshotURIs = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"

// toolsHarness is build.sh tools' machine m, its source's version of
// every package 2.0, as apt has them: apt-cache policy answers with the
// first pin in preferences.d's files, in C order, whose origin is the
// source's, snapshot.ubuntu.com's (the snapshot's own pin at 900 among
// them, as sources writes it), or a replay's local one, "": below 1000 a
// newer version installed stays the candidate; with each version's
// priority and its sources, in apt's form. apt-get install moves each
// package it's given to its version, and the closure is what's installed.
func toolsHarness(t *testing.T, m toolsMachine) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "sed", "sort", "rm", "awk", "tee", "mkdir")
	must(t, os.MkdirAll(filepath.Join(h.dir, "installed"), 0o750))
	for _, d := range []string{"vm/etc/apt/preferences.d", "vm/etc/apt/sources.list.d"} {
		must(t, os.MkdirAll(filepath.Join(h.dir, d), 0o750))
	}
	src, origin := "file:"+filepath.Join(h.dir, "vm/var/cache/devvm/packages/in"), ""
	if m.replay {
		must(t, os.MkdirAll(filepath.Join(h.dir, "vm/var/cache/devvm/packages/in"), 0o750))
		must(t, os.WriteFile(filepath.Join(h.dir, "vm/var/cache/devvm/packages/in/Packages"), nil, 0o600))
	} else {
		src, origin = m.uris, "snapshot.ubuntu.com"
		uris := ""
		if m.uris != "" {
			uris = "URIs: " + m.uris + "\n"
		}
		must(t, os.WriteFile(filepath.Join(h.dir, "vm/etc/apt/sources.list.d/zz-devvm-snapshot.sources"), []byte("Types: deb\n"+uris), 0o600))
		must(t, os.WriteFile(filepath.Join(h.dir, "vm/etc/apt/preferences.d/devvm-snapshot"),
			[]byte("Package: *\nPin: origin \"snapshot.ubuntu.com\"\nPin-Priority: 900\n"), 0o600))
	}
	for p, v := range m.installed {
		must(t, os.WriteFile(filepath.Join(h.dir, "installed", p), []byte(v), 0o600))
	}
	h.fake(t, "apt-cache", `case $1 in
depends) for f in "$T"/installed/*; do [ -e "$f" ] && echo "${f##*/}:any" && echo "  Depends: <virtual>"; done; echo "<virtual>" ;;
policy) echo "$2:"
  case " `+strings.Join(m.none, " ")+` " in *" $2 "*) echo "  Installed: (none)"; echo "  Candidate: (none)"; exit 0 ;; esac
  have=; [ -f "$T/installed/$2" ] && IFS= read -r have < "$T/installed/$2"
  pin=500
  for f in "$T"/vm/etc/apt/preferences.d/*; do
    [ -f "$f" ] || continue
    o=- p=
    while IFS= read -r l; do
      case $l in 'Pin: origin "'*) o=${l#Pin: origin \"}; o=${o%\"} ;; 'Pin-Priority: '*) p=${l#Pin-Priority: } ;; esac
    done < "$f"
    if [ "$o" = `+shellQuote(origin)+` ]; then pin=$p; break; fi
  done
  listed=2.0
  case " `+strings.Join(m.unlisted, " ")+` " in *" $2 "*) listed= ;; esac
  want=$listed
  if [ -z "$listed" ] || { [ "$have" = 3.0 ] && [ "$pin" -lt 1000 ]; }; then want=$have; fi
  echo "  Installed: ${have:-(none)}"; echo "  Candidate: $want"; echo "  Version table:"
  if [ -n "$have" ] && [ "$have" != "$listed" ]; then echo " *** $have 100"; echo "        100 /var/lib/dpkg/status"; fi
  if [ -n "$listed" ]; then
    mark="    "; [ "$have" = "$listed" ] && mark=" ***"
    ph=; case " `+strings.Join(m.phased, " ")+` " in *" $2 "*) ph=" (phased 70%)" ;; esac
    echo "$mark $listed $pin$ph"; printf '       %4s %s resolute/main amd64 Packages\n' "$pin" `+shellQuote(src)+`
  fi ;;
esac`)
	h.fake(t, "dpkg-query", `f=$T/installed/$3; [ -f "$f" ] || exit 1; IFS= read -r v < "$f"; printf %s "$v"`)
	fetchErr := ""
	if m.fetchErr {
		fetchErr = "printf 'Err:1 " + m.uris + " resolute-updates/main amd64 libexpat1 amd64 2.0\\n  Could not connect to snapshot.ubuntu.com:443 (185.125.189.36). - connect (111: Connection refused)\\n" +
			"E: Failed to fetch " + m.uris + "/pool/main/e/expat/libexpat1_2.0_amd64.deb  Could not connect to snapshot.ubuntu.com:443\\n'; exit 100\n"
	}
	h.fake(t, "apt-get", fetchErr+`printf '%s\n' "suspend=${NEEDRESTART_SUSPEND-}" >> "$T/env"
for a; do case $a in *=*) p=${a%%=*}; v=${a#*=}
case " `+strings.Join(m.stuck, " ")+` " in *" $p "*) ;; *) printf %s "$v" > "$T/installed/$p" ;; esac ;; esac; done`)
	return h
}

// build.sh tools installs the toolset at its candidates, the snapshot's,
// then moves each package of its closure that isn't at its candidate,
// downgrades too, until each is; one that won't move, or a package apt
// has no version of, fails the build, naming it.
func TestSlimTools(t *testing.T) {
	h := toolsHarness(t, toolsMachine{installed: map[string]string{"libfoo": "3.0", "tar": "2.0"}, uris: snapshotURIs})
	if out, code := h.exit(t, slimBash(t), "build.sh", "tools"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	calls := h.calls(t)
	var installs []string
	for _, c := range calls {
		if strings.HasPrefix(c, "apt-get ") {
			installs = append(installs, c)
		}
	}
	if len(installs) != 2 || !strings.Contains(installs[0], " mmdebstrap=2.0 apt=2.0 ") || !strings.Contains(installs[0], "--allow-downgrades") ||
		!strings.HasSuffix(installs[1], " libfoo=2.0") {
		t.Errorf("installs:\n%s", strings.Join(installs, "\n"))
	}
	for p := range strings.FieldsSeq("mmdebstrap tar libfoo erofs-utils") {
		if v, err := os.ReadFile(filepath.Join(h.dir, "installed", p)); err != nil || string(v) != "2.0" { //nolint:gosec // G304: the harness's own folder
			t.Errorf("%s at %q, %v", p, v, err)
		}
	}
	// The pin that lets apt go down to the snapshot's versions is the
	// tools' alone: it's gone once they're in place.
	if entries, err := os.ReadDir(filepath.Join(h.dir, "vm/etc/apt/preferences.d")); err != nil || len(entries) != 1 {
		t.Errorf("the tools' pin stayed: %v, %v", entries, err)
	}
	// needrestart restarts none of the build VM's services meanwhile.
	if env, err := os.ReadFile(filepath.Join(h.dir, "env")); err != nil || string(env) != "suspend=1\nsuspend=1\n" {
		t.Errorf("apt-get's environment: %q, %v", env, err)
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "virtual") }) {
		t.Errorf("a virtual package was asked about:\n%s", strings.Join(calls, "\n"))
	}

	for _, c := range []struct {
		name string
		m    toolsMachine
		want string
	}{
		{
			"a package that won't move",
			toolsMachine{installed: map[string]string{"libfoo": "3.0"}, stuck: []string{"libfoo"}, uris: snapshotURIs},
			"aren't the snapshot's: libfoo=2.0",
		},
		{"a tool apt has no version of", toolsMachine{none: []string{"cpio"}, uris: snapshotURIs}, "no version of cpio"},
		{
			"a package of the closure apt has no version of",
			toolsMachine{installed: map[string]string{"libgone": "1.0"}, none: []string{"libgone"}, uris: snapshotURIs},
			"no version of libgone",
		},
		// Fails closed: a source with no address to pin, and a package the
		// snapshot doesn't list, which apt would keep as the builder has it.
		{"no snapshot source", toolsMachine{installed: map[string]string{"libfoo": "3.0"}}, "have no snapshot to come from"},
		{
			"a package the snapshot doesn't list",
			toolsMachine{installed: map[string]string{"libbuilder": "2.0"}, unlisted: []string{"libbuilder"}, uris: snapshotURIs},
			"apt would install libbuilder 2.0, which isn't from the snapshot at " + snapshotURIs,
		},
	} {
		h := toolsHarness(t, c.m)
		if out, code := h.exit(t, slimBash(t), "build.sh", "tools"); code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit %d: %s", c.name, code, out)
		}
	}
}

// A package whose snapshot version is a phased update, which apt-cache
// policy prints as "2.0 1001 (phased 70%)", is the snapshot's all the
// same: the tools move to it, whatever the build VM's phase.
func TestSlimToolsPhased(t *testing.T) {
	h := toolsHarness(t, toolsMachine{installed: map[string]string{"libfoo": "3.0"}, phased: []string{"libfoo", "mmdebstrap"}, uris: snapshotURIs})
	if out, code := h.exit(t, slimBash(t), "build.sh", "tools"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, p := range []string{"libfoo", "mmdebstrap"} {
		if v, err := os.ReadFile(filepath.Join(h.dir, "installed", p)); err != nil || string(v) != "2.0" { //nolint:gosec // G304: the harness's own folder
			t.Errorf("%s at %q, %v", p, v, err)
		}
	}
}

// A tool's download that the snapshot service doesn't give, as when the
// pin is older than Ubuntu's archive's packages, exits 76, saying so, as
// the root's and the kernel's do, rather than failing as the script.
func TestSlimToolsSnapshotDown(t *testing.T) {
	h := toolsHarness(t, toolsMachine{uris: snapshotURIs, fetchErr: true})
	if out, code := h.exit(t, slimBash(t), "build.sh", "tools"); code != 76 || !strings.Contains(out, "Ubuntu's snapshot service didn't give the build's tools") {
		t.Errorf("exit %d: %s", code, out)
	}
}

// A replay's build.sh tools pins the recorded packages' local source, and
// moves each package to the version it recorded; one its recording didn't
// download, which the recording's builder had already, passes as it's
// installed.
func TestSlimToolsReplay(t *testing.T) {
	h := toolsHarness(t, toolsMachine{installed: map[string]string{"libfoo": "3.0", "libhad": "2.0"}, unlisted: []string{"libhad"}, replay: true})
	if out, code := h.exit(t, slimBash(t), "build.sh", "tools"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if v, err := os.ReadFile(filepath.Join(h.dir, "installed", "libfoo")); err != nil || string(v) != "2.0" {
		t.Errorf("libfoo at %q, %v", v, err)
	}
}

// build.sh image writes the root's key, DEVVM_ROOT_KEY, into the root's
// devvm/base-key and its file systems' UUIDs, and tars the root with
// every xattr but SELinux's labels; without a root key it fails.
func TestSlimImage(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "sed", "mkdir", "rm", "cut")
	h.fake(t, "date", "echo 1795824000")
	h.fake(t, "tar", "")
	h.fake(t, "mkfs.erofs", "")
	h.fake(t, "mkfs.ext4", "")
	h.fake(t, "truncate", "")
	h.fake(t, "sha256sum", `echo 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  -`)
	must(t, os.MkdirAll(filepath.Join(h.dir, "out"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, "out", "bundle.txt"), []byte("snapshot 20261128T000000Z\n"), 0o600))
	if out, code := h.exit(t, slimBash(t), "build.sh", "image", "4"); code == 0 || !strings.Contains(out, "no root key") {
		t.Errorf("no key: exit %d: %s", code, out)
	}
	h.env = []string{"DEVVM_ROOT_KEY=0123456789ab"}
	if out, code := h.exit(t, slimBash(t), "build.sh", "image", "4"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	// devvm/base-key holds it, the name every kernel bundle's initrd reads,
	// and no other file does.
	if got := h.read(t, "devvm/base-key"); got != "0123456789ab\n" {
		t.Errorf("devvm/base-key: %q", got)
	}
	if entries, err := os.ReadDir(filepath.Join(h.root, "devvm")); err != nil || len(entries) != 1 {
		t.Errorf("the root's devvm/: %v, %v", entries, err)
	}
	calls := h.calls(t)
	i := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "tar ") })
	if i < 0 || !strings.Contains(calls[i], " --xattrs --xattrs-include=* --xattrs-exclude=security.selinux ") {
		t.Errorf("the root's tar: %q", calls)
	}
	if !hasCall(calls, "mkfs.erofs") || !slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "mkfs.ext4 ") }) {
		t.Errorf("no file systems: %q", calls)
	}
}

// build.sh pack makes the published files of out/: the root and the
// template, when there, and the bundle, each a tar of its files in a
// fixed order, root's, 0444, the snapshot's time, holes read raw, in gzip
// with no name or time; and the full set's image in gzip when there.
func TestSlimPack(t *testing.T) {
	for _, full := range []bool{false, true} {
		h := newSlimHarness(t)
		h.lend(t, "sed", "mkdir", "rm")
		h.fake(t, "date", "echo 1795824000")
		h.fake(t, "dpkg", "echo arm64")
		h.fake(t, "tar", "")
		h.fake(t, "gzip", "")
		h.env = []string{"DEVVM_ROOT_KEY=0123456789ab"}
		must(t, os.MkdirAll(filepath.Join(h.dir, "out"), 0o750))
		must(t, os.WriteFile(filepath.Join(h.dir, "out", "bundle.txt"), []byte("key ba9876543210\nsnapshot 20261128T000000Z\n"), 0o600))
		files := []string{"kernel-ba9876543210-arm64.tar.gz"}
		if !full {
			must(t, os.WriteFile(filepath.Join(h.dir, "out", "root.erofs"), nil, 0o600))
			files = append([]string{"base-0123456789ab-arm64.tar.gz"}, files...)
		} else {
			must(t, os.WriteFile(filepath.Join(h.dir, "out", "modules-full.erofs"), nil, 0o600))
			files = append(files, "modules-full-ba9876543210-arm64.erofs.gz")
		}
		if out, code := h.exit(t, slimBash(t), "build.sh", "pack"); code != 0 {
			t.Fatalf("full %v: exit %d: %s", full, code, out)
		}
		entries, err := os.ReadDir(filepath.Join(h.dir, "publish"))
		must(t, err)
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		slices.Sort(got)
		slices.Sort(files)
		if !slices.Equal(got, files) {
			t.Errorf("full %v: published %q, want %q", full, got, files)
		}
		const flags = " --format=gnu --sparse --hole-detection=raw --numeric-owner --owner=0 --group=0 --mode=0444 --mtime=@1795824000 -cf - "
		calls := h.calls(t)
		for _, want := range []string{
			"tar -C " + filepath.Join(h.dir, "out") + flags + "kernel initrd modules.erofs config modules.map bundle.txt",
			"gzip -9 -n",
		} {
			if !slices.Contains(calls, want) {
				t.Errorf("full %v: no %q in:\n%s", full, want, strings.Join(calls, "\n"))
			}
		}
		if root := "tar -C " + filepath.Join(h.dir, "out") + flags + "root.erofs template.raw"; slices.Contains(calls, root) == full {
			t.Errorf("full %v: the root's tar: %v", full, calls)
		}
	}
}
