package assets

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// files.sh, fed to bash on its standard input as a build feeds it, with
// a base64 tar stream after it, unpacks that stream and nothing more: bash
// reads a script from a pipe a byte at a time, so base64 gets the rest.
func TestSlimFilesUnpacks(t *testing.T) {
	script, err := FS.ReadFile("slim/files.sh")
	must(t, err)
	var stream bytes.Buffer
	tw := tar.NewWriter(&stream)
	for name, data := range map[string]string{"build.sh": "#!/bin/bash\necho build\n", "packages.txt": "apt\n"} {
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(data))
		must(t, err)
	}
	must(t, tw.Close())
	encoded := base64.StdEncoding.EncodeToString(stream.Bytes())
	var lines strings.Builder
	for len(encoded) > 76 {
		lines.WriteString(encoded[:76] + "\n")
		encoded = encoded[76:]
	}
	lines.WriteString(encoded + "\n")
	for _, bash := range bashes(t) {
		dir := t.TempDir()
		cmd := exec.CommandContext(t.Context(), bash, "-s") //nolint:gosec // G204: a bash of this machine's
		cmd.Env = []string{"DEVVM_SLIM_TEST=" + dir, "PATH=/usr/bin:/bin"}
		// A pipe, as limactl shell's input is, not a file bash could seek.
		cmd.Stdin = strings.NewReader(string(script) + lines.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", bash, err, out)
		}
		for name, want := range map[string]string{"build.sh": "#!/bin/bash\necho build\n", "packages.txt": "apt\n"} {
			got, err := os.ReadFile(filepath.Join(dir, "files", name)) //nolint:gosec // G304: the test's own folder
			if err != nil || string(got) != want {
				t.Errorf("%s: %s: %q, %v", bash, name, got, err)
			}
			if fi, err := os.Stat(filepath.Join(dir, "files", name)); err != nil || fi.Mode().Perm() != 0o644 {
				t.Errorf("%s: %s's mode: %v", bash, name, fi.Mode())
			}
		}
	}
}

// snapshotIn puts the snapshot's files that devvm gives the build into the
// harness's packages' input, snapshot/: each of suites' InRelease and its
// main list for arm64, each holding its own name.
func snapshotIn(t *testing.T, h *slimHarness, suites ...string) {
	t.Helper()
	for _, s := range suites {
		for _, f := range []string{"InRelease", "main/binary-arm64/Packages"} {
			p := filepath.Join(h.dir, "vm/var/cache/devvm/packages/snapshot/dists", s, f)
			must(t, os.MkdirAll(filepath.Dir(p), 0o750))
			must(t, os.WriteFile(p, []byte(s+"/"+f+"\n"), 0o600))
		}
	}
}

// build.sh sources adds the snapshot as a source at priority 900, last of
// the sources, and gives apt its InRelease files and lists from those
// devvm sent the build, under the names apt gives the snapshot's, so apt
// reads none of them from the snapshot service: it runs no update. A
// suite devvm didn't send fails it before it adds anything, and a replay,
// whose packages are only the recorded ones, adds nothing.
func TestSlimSources(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	const lists = "vm/var/lib/apt/lists/snapshot.ubuntu.com_ubuntu_20261128T000000Z_dists_"
	all := []string{"resolute", "resolute-updates", "resolute-security"}
	for name, c := range map[string]struct {
		sent   []string // the suites devvm sent
		replay bool
		code   int
		says   string
	}{
		"from devvm":        {all, false, 0, ""},
		"-security missing": {all[:2], false, 1, "devvm gave the build no InRelease of the snapshot's resolute-security"},
		"none sent":         {nil, false, 1, "of the snapshot's resolute"},
		"a replay":          {nil, true, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSlimHarness(t)
			h.lend(t, "cp", "mkdir")
			h.fake(t, "apt-get", "exit 0")
			for _, d := range []string{"vm/etc/apt/sources.list.d", "vm/etc/apt/preferences.d", "vm/var/lib/apt/lists"} {
				must(t, os.MkdirAll(filepath.Join(h.dir, d), 0o750))
			}
			// Ubuntu's archive, as apt.sh begin writes it under the cloud image's name.
			must(t, os.WriteFile(filepath.Join(h.dir, "vm/etc/apt/sources.list.d/ubuntu.sources"), []byte("URIs: mirror+file:/x\n"), 0o600))
			snapshotIn(t, h, c.sent...)
			if c.replay {
				must(t, os.MkdirAll(filepath.Join(h.dir, "vm/var/cache/devvm/packages/in"), 0o750))
				must(t, os.WriteFile(filepath.Join(h.dir, "vm/var/cache/devvm/packages/in/Packages"), nil, 0o600))
			}
			out, code := h.exit(t, slimBash(t), "build.sh", "sources", url)
			if code != c.code || !strings.Contains(out, c.says) {
				t.Fatalf("exit %d, want %d: %s", code, c.code, out)
			}
			if hasCall(h.calls(t), "apt-get") {
				t.Errorf("apt ran: %q", h.calls(t))
			}
			names, err := filepath.Glob(filepath.Join(h.dir, "vm/etc/apt/sources.list.d/*"))
			must(t, err)
			slices.Sort(names)
			if c.code != 0 || c.replay {
				if len(names) != 1 {
					t.Errorf("added a source: %q", names)
				}
				return
			}
			// apt downloads a package from the first source, in the files' C
			// order, that has it: the snapshot's comes last, after Ubuntu's archive.
			if len(names) != 2 || filepath.Base(names[0]) != "ubuntu.sources" {
				t.Fatalf("the sources: %q", names)
			}
			src, err := os.ReadFile(names[1])
			if err != nil || !strings.Contains(string(src), "URIs: "+url+"\n") {
				t.Errorf("the snapshot's source, last of the sources: %s: %q, %v", names[1], src, err)
			}
			for _, s := range all {
				for f, name := range map[string]string{"InRelease": "_InRelease", "main/binary-arm64/Packages": "_main_binary-arm64_Packages"} {
					got, err := os.ReadFile(filepath.Join(h.dir, lists+s+name)) //nolint:gosec // the harness's own
					if err != nil || string(got) != s+"/"+f+"\n" {
						t.Errorf("%s's %s as apt names the snapshot's: %q, %v", s, f, got, err)
					}
				}
			}
		})
	}
}

// The snapshot's pins name its host as apt names a source's origin, with
// no port, so an address with one, as a test's is, still pins it: the
// snapshot's at 900 (sources), and the tools' at 1001 while they install.
func TestSlimSnapshotOrigin(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "cp", "mkdir", "rm", "awk", "sed")
	h.fake(t, "apt-get", "exit 0")
	h.fake(t, "apt-cache", `case $1 in policy) cat "$T/prefs" > /dev/null; echo "  Candidate: 1"; echo " *** 1 1001"; echo "        1001 http://127.0.0.1:9/ubuntu/20261128T000000Z resolute/main arm64 Packages" ;; esac`)
	h.fake(t, "dpkg-query", "echo 1")
	snapshotIn(t, h, "resolute", "resolute-updates", "resolute-security")
	for _, d := range []string{"vm/etc/apt/sources.list.d", "vm/etc/apt/preferences.d", "vm/var/lib/apt/lists"} {
		must(t, os.MkdirAll(filepath.Join(h.dir, d), 0o750))
	}
	const url = "http://127.0.0.1:9/ubuntu/20261128T000000Z"
	if out, code := h.exit(t, slimBash(t), "build.sh", "sources", url); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	pin, err := os.ReadFile(filepath.Join(h.dir, "vm/etc/apt/preferences.d/devvm-snapshot"))
	if err != nil || !strings.Contains(string(pin), "Pin: origin \"127.0.0.1\"\n") {
		t.Errorf("the snapshot's pin: %q, %v", pin, err)
	}
	// The tools' pin, as pin_tools writes it while tools runs.
	must(t, os.WriteFile(filepath.Join(h.dir, "prefs"), nil, 0o600))
	h.fake(t, "apt-cache", `case $1 in policy) [ -f "$T/vm/etc/apt/preferences.d/00devvm-tools" ] && cp "$T/vm/etc/apt/preferences.d/00devvm-tools" "$T/tools-pin"; echo "  Candidate: 1" ;; depends) ;; esac`)
	_, _ = h.exit(t, slimBash(t), "build.sh", "tools")
	tools, err := os.ReadFile(filepath.Join(h.dir, "tools-pin"))
	if err != nil || !strings.Contains(string(tools), "Pin: origin \"127.0.0.1\"\n") {
		t.Errorf("the tools' pin: %q, %v", tools, err)
	}
}

// build.sh sources refuses to add the snapshot when apt would read a
// source after it, as apt would then download from the snapshot first.
func TestSlimSourcesLast(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "cp", "mkdir")
	h.fake(t, "apt-get", "exit 0")
	snapshotIn(t, h, "resolute", "resolute-updates", "resolute-security")
	for _, d := range []string{"vm/etc/apt/sources.list.d", "vm/etc/apt/preferences.d", "vm/var/lib/apt/lists"} {
		must(t, os.MkdirAll(filepath.Join(h.dir, d), 0o750))
	}
	must(t, os.WriteFile(filepath.Join(h.dir, "vm/etc/apt/sources.list.d/zzz.sources"), nil, 0o600))
	out, code := h.exit(t, slimBash(t), "build.sh", "sources", "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z")
	if code == 0 || !strings.Contains(out, "apt reads zzz.sources after the snapshot's source") {
		t.Errorf("exit %d: %s", code, out)
	}
	if hasCall(h.calls(t), "apt-get") {
		t.Errorf("apt ran: %q", h.calls(t))
	}
	// A file apt doesn't read, such as a backup, sorts where it likes.
	must(t, os.Rename(filepath.Join(h.dir, "vm/etc/apt/sources.list.d/zzz.sources"), filepath.Join(h.dir, "vm/etc/apt/sources.list.d/zzz.sources.save")))
	if out, code := h.exit(t, slimBash(t), "build.sh", "sources", "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"); code != 0 {
		t.Errorf("with a backup after it: exit %d: %s", code, out)
	}
}

// fetchFailed is apt's summary of a fetch that failed as a whole, as
// apt-get prints it, and mmdebstrap passes it on.
const fetchFailed = "E: Failed to fetch http://ports.ubuntu.com/ubuntu-ports/pool/main/l/linux/x.deb  Not Found\nE: Unable to fetch some archives, maybe run apt-get update or try with --fix-missing?"

// build.sh bundle downloads the kernel's packages with apt, from Ubuntu's
// archive where it has them, and names each that the snapshot service
// gave instead. When apt gets one from neither, and its summary says a
// fetch failed, an archive it couldn't reach fails it as the archive's
// (75), whichever source it tried last; otherwise the source apt tried
// last says which failed: the snapshot service (76) or the archive (75).
func TestSlimBundleDownloads(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	const live = "http://ports.ubuntu.com/ubuntu-ports resolute-updates/main arm64 "
	for name, c := range map[string]struct {
		apt   string // what the fake apt-get prints
		exit  string // and its exit code
		code  int    // build.sh's, 0 for any but 75 and 76 (dpkg-deb fails after a download)
		says  string
		never string
	}{
		"from the archive": {
			"Get:1 " + live + "linux-image-generic arm64 7.0.0-44.44 [2482 B]", "0", 0, "", "snapshot service",
		},
		"the snapshot's, as the archive failed": {
			"Ign:1 " + live + "linux-image-generic arm64 7.0.0-44.44\nGet:1 " + url + " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44 [2482 B]",
			"0", 0, "devvm: linux-image-generic 7.0.0-44.44 came from Ubuntu's snapshot service, as Ubuntu's archive didn't give it", "",
		},
		"neither, the snapshot last": {
			"Ign:1 " + live + "linux-image-generic arm64 7.0.0-44.44\nErr:1 " + url + " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44\n  404  Not Found [IP: 1.2.3.4 80]\n  503  Service Unavailable [IP: 5.6.7.8 443]\n" + fetchFailed,
			"100", 76, "Ubuntu's snapshot service didn't give the kernel's packages", "",
		},
		"neither, the snapshot unreachable": {
			"Ign:1 " + live + "linux-image-generic arm64 7.0.0-44.44\nErr:1 " + url + " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44\n  404  Not Found [IP: 1.2.3.4 80]\n  Temporary failure resolving 'snapshot.ubuntu.com'\n" + fetchFailed,
			"100", 76, "Ubuntu's snapshot service didn't give the kernel's packages", "",
		},
		"neither, the archive last": {
			"Err:1 " + live + "linux-image-generic arm64 7.0.0-44.44\n  404  Not Found [IP: 1.2.3.4 80]\n" + fetchFailed, "100", 75, "Ubuntu's archive didn't give the kernel's packages", "",
		},
		// Offline, apt's reasons name the archive it couldn't resolve,
		// whichever source it tried last.
		"offline": {
			"Ign:1 " + live + "linux-image-generic arm64 7.0.0-44.44\nErr:1 " + url + " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44\n  Temporary failure resolving 'ports.ubuntu.com'\n  Temporary failure resolving 'snapshot.ubuntu.com'\n" + fetchFailed,
			"100", 75, "Ubuntu's archive didn't give the kernel's packages", "snapshot service",
		},
		// The mirror method itself failed, on this machine: no server was tried.
		"apt.sh's mirror list failed": {
			"Err:1 mirror+file:/var/cache/devvm/packages/mirrors-1 resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44\n  Failed to read mirrorlist\n" + fetchFailed, "100", 1,
			"apt didn't download the kernel's packages", "Ubuntu's archive didn't",
		},
		// An Err: line without apt's summary isn't a fetch that failed.
		"no summary": {
			"Err:1 " + live + "linux-image-generic arm64 7.0.0-44.44\n  Could not connect to ports.ubuntu.com:80 (1.2.3.4), connection timed out", "100", 1,
			"apt didn't download the kernel's packages", "Ubuntu's archive didn't",
		},
		// The snapshot by another scheme, as a redirect gives it, is still the snapshot.
		"the snapshot's, by another scheme": {
			"Ign:1 " + live + "linux-image-generic arm64 7.0.0-44.44\nGet:1 http" + strings.TrimPrefix(url, "https") + " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44 [2482 B]",
			"0", 0, "devvm: linux-image-generic 7.0.0-44.44 came from Ubuntu's snapshot service", "",
		},
		"neither, the snapshot last by another scheme": {
			"Ign:1 " + live + "linux-image-generic arm64 7.0.0-44.44\nErr:1 http" + strings.TrimPrefix(url, "https") + " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44\n  503  Service Unavailable [IP: 5.6.7.8 80]\n" + fetchFailed,
			"100", 76, "Ubuntu's snapshot service didn't give the kernel's packages", "Ubuntu's archive didn't",
		},
		"no source tried": {
			"E: Unable to locate package linux-image-generic", "100", 1, "apt didn't download the kernel's packages", "snapshot service",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSlimHarness(t)
			h.lend(t, "rm", "mkdir", "chmod", "sed", "tee", "awk", "cat")
			h.fake(t, "id", "exit 1")
			h.fake(t, "apt-get", "cat <<'EOF'\n"+c.apt+"\nEOF\nexit "+c.exit)
			h.fake(t, "dpkg-deb", "exit 1")
			src := filepath.Join(h.dir, "vm/etc/apt/sources.list.d/zz-devvm-snapshot.sources")
			must(t, os.MkdirAll(filepath.Dir(src), 0o750))
			must(t, os.WriteFile(src, []byte("Types: deb\nURIs: "+url+"\nSuites: resolute\n"), 0o600))
			out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z")
			switch {
			case c.code != 0 && code != c.code, c.code == 0 && (code == 75 || code == 76):
				t.Errorf("exit %d, want %d: %s", code, c.code, out)
			case !strings.Contains(out, c.says):
				t.Errorf("doesn't say %q: %s", c.says, out)
			case c.never != "" && strings.Contains(out, c.never):
				t.Errorf("says %q: %s", c.never, out)
			case !hasCall(h.calls(t), "apt-get download linux-image-generic"):
				t.Errorf("no download: %q", h.calls(t))
			}
		})
	}
}

// build.sh root's mmdebstrap fetches the root's packages with apt, as
// bundle's download does, and exits 25 on any failure (Perl's die, with
// ENOTTY left in errno): apt's lines it passes on say which source failed,
// the snapshot service (76) or the archive (75), so a build is tried again
// as for any other fetch; a failure that reached no source, or one with no
// summary of apt's that a fetch failed, fails as the script.
func TestSlimRootDownloads(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	const live = "http://ports.ubuntu.com/ubuntu-ports "
	for name, c := range map[string]struct {
		mm   string // what the fake mmdebstrap prints
		exit string // and its exit code
		code int
		says string
	}{
		"made": {"I: success in 77.0 seconds", "0", 0, ""},
		// mmdebstrap fetches no lists (--skip=update), only packages: apt
		// tries the archive, then the snapshot, and prints Err: for the
		// last it tried, then each one's reason.
		"a package from the snapshot": {
			"Ign:5 " + live + "resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3\nErr:5 " + url + " resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3\n  404  Not Found [IP: 1.2.3.4 80]\n  503  Service Unavailable\n" + fetchFailed + "\nE: mmdebstrap failed to run",
			"25", 76, "Ubuntu's snapshot service didn't give the root's packages",
		},
		"the archive": {
			"Err:5 " + live + "resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3\n  Could not connect to ports.ubuntu.com:80 (1.2.3.4), connection timed out\n" + fetchFailed + "\nE: mmdebstrap failed to run",
			"25", 75, "Ubuntu's archive didn't give the root's packages",
		},
		// Offline, both fail, and it's the archive that apt couldn't reach,
		// though the snapshot was the last it tried.
		"offline": {
			"Ign:5 " + live + "resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3\nErr:5 " + url + " resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3\n  Temporary failure resolving 'ports.ubuntu.com'\n  Temporary failure resolving 'snapshot.ubuntu.com'\n" + fetchFailed + "\nE: mmdebstrap failed to run",
			"25", 75, "Ubuntu's archive didn't give the root's packages",
		},
		// A package fetched from the snapshot after the archive failed, then
		// a failure of dpkg's: no summary of apt's, so not a fetch.
		"a fetch apt recovered from, then dpkg": {
			"Err:5 " + live + "resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3\n  Could not resolve 'ports.ubuntu.com'\nGet:5 " + url + " resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3 [3 MB]\ndpkg: error processing package libc6 (--configure)\nE: mmdebstrap failed to run",
			"25", 1, "mmdebstrap didn't make the root",
		},
		"no source": {"E: setup hook failed\nE: mmdebstrap failed to run", "25", 1, "mmdebstrap didn't make the root"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSlimHarness(t)
			// GNU xargs runs echo from the PATH; BSD's has its own.
			h.lend(t, "rm", "mkdir", "sed", "xargs", "echo", "tr", "tee", "awk", "cat")
			h.fake(t, "date", "echo 1764288000")
			h.fake(t, "dpkg", "echo arm64")
			h.fake(t, "mmdebstrap", "cat <<'EOF' >&2\n"+c.mm+"\nEOF\nexit "+c.exit)
			for p, body := range map[string]string{
				"files/packages.txt":                                  "apt\n",
				"vm/etc/apt/sources.list.d/ubuntu.sources":            "Types: deb\nURIs: " + strings.TrimSuffix(live, " ") + "\nSigned-By: /x\n",
				"vm/etc/apt/sources.list.d/zz-devvm-snapshot.sources": "Types: deb\nURIs: " + url + "\nSuites: resolute\nSigned-By: /x\n",
			} {
				must(t, os.MkdirAll(filepath.Join(h.dir, filepath.Dir(p)), 0o750))
				must(t, os.WriteFile(filepath.Join(h.dir, p), []byte(body), 0o600))
			}
			out, code := h.exit(t, slimBash(t), "build.sh", "root", "20261128T000000Z")
			if code != c.code || !strings.Contains(out, c.says) {
				t.Errorf("exit %d, want %d: %s", code, c.code, out)
			}
			if !hasCall(h.calls(t), "mmdebstrap --mode=root") {
				t.Errorf("no mmdebstrap: %q", h.calls(t))
			}
		})
	}
}

// build.sh root's mmdebstrap runs no apt-get update of its own, which
// would read the snapshot's lists from the snapshot service: its setup
// hook gives its apt the build VM's lists, the archive's and the
// snapshot's that sources gave apt, but apt's lock.
func TestSlimRootLists(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "sed", "xargs", "echo", "tr", "tee", "awk", "cat", "cp", "sh")
	h.fake(t, "date", "echo 1764288000")
	h.fake(t, "dpkg", "echo arm64")
	// mmdebstrap's setup hooks, each run with the root it makes, as mmdebstrap runs them.
	h.fake(t, "mmdebstrap", `mkdir -p "$T/mm-root/var/lib/apt/lists"
for a in "$@"; do case $a in --setup-hook=*) sh -c "${a#--setup-hook=}" sh "$T/mm-root" || exit 1 ;; esac; done`)
	lists := []string{
		"ports.ubuntu.com_ubuntu-ports_dists_resolute_InRelease",
		"snapshot.ubuntu.com_ubuntu_20261128T000000Z_dists_resolute-updates_main_binary-arm64_Packages",
	}
	for p, body := range map[string]string{
		"files/packages.txt":                       "apt\n",
		"vm/etc/apt/sources.list.d/ubuntu.sources": "Types: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\nSigned-By: /x\n",
		"vm/var/lib/apt/lists/lock":                "",
		"vm/var/lib/apt/lists/" + lists[0]:         lists[0],
		"vm/var/lib/apt/lists/" + lists[1]:         lists[1],
	} {
		must(t, os.MkdirAll(filepath.Join(h.dir, filepath.Dir(p)), 0o750))
		must(t, os.WriteFile(filepath.Join(h.dir, p), []byte(body), 0o600))
	}
	if out, code := h.exit(t, slimBash(t), "build.sh", "root", "20261128T000000Z"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if !hasCall(h.calls(t), "mmdebstrap --mode=root") || !strings.Contains(strings.Join(h.calls(t), "\n"), " --skip=update ") {
		t.Errorf("mmdebstrap updates its lists: %q", h.calls(t))
	}
	for _, n := range lists {
		if b, err := os.ReadFile(filepath.Join(h.dir, "mm-root/var/lib/apt/lists", n)); err != nil || string(b) != n { //nolint:gosec // the harness's own
			t.Errorf("%s in mmdebstrap's lists: %q, %v", n, b, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(h.dir, "mm-root/var/lib/apt/lists/lock")); err == nil {
		t.Error("apt's lock copied")
	}
}

// build.sh lists leaves apt only the snapshot's lists, and its lock and
// partial folder, which apt.sh end then gives back; a replay's lists are
// left as they are. build.sh bundle takes the full set alone after its
// time.
func TestSlimLists(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	keep := []string{"snapshot.ubuntu.com_ubuntu_20261128T000000Z_dists_resolute_InRelease", "lock", "partial"}
	gone := []string{"ports.ubuntu.com_ubuntu-ports_dists_resolute_InRelease", "snapshot.ubuntu.com_ubuntu_20261127T000000Z_dists_resolute_InRelease"}
	for _, replay := range []bool{false, true} {
		h := newSlimHarness(t)
		h.lend(t, "rm")
		lists := filepath.Join(h.dir, "vm/var/lib/apt/lists")
		must(t, os.MkdirAll(lists, 0o750))
		for _, n := range slices.Concat(keep, gone) {
			must(t, os.WriteFile(filepath.Join(lists, n), nil, 0o600))
		}
		if replay {
			must(t, os.MkdirAll(filepath.Join(h.dir, "vm/var/cache/devvm/packages/in"), 0o750))
			must(t, os.WriteFile(filepath.Join(h.dir, "vm/var/cache/devvm/packages/in/Packages"), nil, 0o600))
		}
		if out, code := h.exit(t, slimBash(t), "build.sh", "lists", url); code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
		for _, n := range keep {
			if _, err := os.Lstat(filepath.Join(lists, n)); err != nil {
				t.Errorf("replay %v: %s gone", replay, n)
			}
		}
		for _, n := range gone {
			if _, err := os.Lstat(filepath.Join(lists, n)); (err == nil) != replay {
				t.Errorf("replay %v: %s: %v", replay, n, err)
			}
		}
	}
	h := newSlimHarness(t)
	if out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z", "subset"); code == 0 || !strings.Contains(out, "not a set of modules") {
		t.Errorf("another set: exit %d: %s", code, out)
	}
	if out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z", "full", "x"); code == 0 || !strings.Contains(out, "usage") {
		t.Errorf("one argument more: exit %d: %s", code, out)
	}
}

// sealRoot is a root that passes the seal: system users only, every
// folder the seal looks in empty, an empty machine ID, Ubuntu's archive in
// its apt sources.
func sealRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sealTree(t, filepath.Join(dir, "root"))
	return dir
}

// sealTree is sealRoot's root, at r.
func sealTree(t *testing.T, r string) {
	t.Helper()
	for _, d := range []string{
		"home", "root/.ssh", "etc/ssh/devvm", "var/log/journal", "etc/apt/apt.conf.d", "etc/apt/sources.list.d",
		"usr/local/share/ca-certificates", "var/lib/dbus",
	} {
		must(t, os.MkdirAll(filepath.Join(r, d), 0o750))
	}
	for name, data := range map[string]string{ //nolint:gosec // G101: /etc/passwd's lines, which hold no password
		"etc/passwd":                            "root:x:0:0:root:/root:/bin/bash\nmessagebus:x:100:102::/nonexistent:/usr/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n",
		"etc/machine-id":                        "",
		"etc/environment":                       "PATH=\"/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin\"\nBASH_ENV=/etc/profile.d/devvm-tools.sh\n",
		"etc/apt/sources.list.d/ubuntu.sources": "Types: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\n",
		"etc/apt/apt.conf.d/70debconf":          "DPkg::Pre-Install-Pkgs {\"/usr/sbin/dpkg-preconfigure --apt || true\";};\n",
	} {
		must(t, os.WriteFile(filepath.Join(r, name), []byte(data), 0o600))
	}
}

// runSeal runs build.sh seal on the root in dir, and returns its output
// and whether it passed.
func runSeal(t *testing.T, dir string) (string, bool) {
	t.Helper()
	return runBuildSh(t, dir, "seal")
}

// runBuildSh runs build.sh step in the harness dir, and returns its
// output and whether it passed.
func runBuildSh(t *testing.T, dir, step string) (string, bool) {
	t.Helper()
	script, err := FS.ReadFile("slim/build.sh")
	must(t, err)
	p := filepath.Join(dir, "build.sh")
	must(t, os.WriteFile(p, script, 0o600))
	cmd := exec.CommandContext(t.Context(), slimBash(t), p, step) //nolint:gosec // G204: devvm's own embedded script
	cmd.Env = []string{"DEVVM_SLIM_TEST=" + dir, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// layerVM is a slim layer's build VM as its build leaves it, in the
// harness's vm/: a root that passes the seal, with the build's user and
// home folder, which a layer keeps, and what the VM's boot made of its
// identity, which the seal takes out: ssh host keys, devvm-init's keys
// and its record of the VM's ID, a machine ID, a journal and systemd's
// credentials key.
func layerVM(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	r := filepath.Join(dir, "vm")
	sealTree(t, r)
	for name, data := range map[string]string{ //nolint:gosec // G101: /etc/passwd's lines, which hold no password
		"etc/passwd":                               "root:x:0:0:root:/root:/bin/bash\ncj:x:1000:1000::/home/cj:/bin/bash\n",
		"home/cj/.bashrc":                          "echo hi\n",
		"etc/ssh/ssh_host_ed25519_key":             "x",
		"etc/ssh/ssh_host_ed25519_key.pub":         "x",
		"etc/ssh/devvm/authorized_keys/cj":         "ssh-ed25519 x",
		"var/lib/devvm/vm-id":                      "0123456789abcdef0123456789abcdef\n",
		"etc/machine-id":                           "0123456789abcdef0123456789abcdef\n",
		"var/lib/dbus/machine-id":                  "0123456789abcdef0123456789abcdef\n",
		"var/log/journal/0123/system.journal":      "x",
		"var/lib/systemd/credential.secret":        "x",
		"var/lib/systemd/random-seed":              "x",
		"usr/share/ca-certificates/mozilla/P.crt":  "-----BEGIN CERTIFICATE-----\nPUBLIC\n-----END CERTIFICATE-----\n",
		"usr/local/share/ca-certificates/corp.crt": "-----BEGIN CERTIFICATE-----\nCORP\n-----END CERTIFICATE-----\n",
		"etc/ssl/certs/ca-certificates.crt":        "-----BEGIN CERTIFICATE-----\nPUBLIC\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nCORP\n-----END CERTIFICATE-----\n",
	} {
		p := filepath.Join(r, name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(data), 0o600))
	}
	return dir
}

// A slim layer's seal takes out of its disk what the build VM's boot
// made of its identity, keeps the build's user and home folder, and
// passes; it refuses what it doesn't take out: the build's proxy or CAs
// left, or a CA in the system's bundle that no file of the root's ships,
// as one of yours would be.
func TestSlimSealLayer(t *testing.T) {
	dir := layerVM(t)
	if out, ok := runBuildSh(t, dir, "seal-layer"); !ok {
		t.Fatalf("a layer: %s", out)
	}
	r := filepath.Join(dir, "vm")
	for _, gone := range []string{
		"etc/ssh/ssh_host_ed25519_key", "etc/ssh/ssh_host_ed25519_key.pub", "etc/ssh/devvm/authorized_keys",
		"var/lib/devvm/vm-id", "var/log/journal/0123", "var/lib/systemd/credential.secret", "var/lib/systemd/random-seed",
	} {
		if _, err := os.Lstat(filepath.Join(r, gone)); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, empty := range []string{"etc/machine-id", "var/lib/dbus/machine-id"} {
		if fi, err := os.Stat(filepath.Join(r, empty)); err != nil || fi.Size() != 0 {
			t.Errorf("%s: %v", empty, err)
		}
	}
	for _, kept := range []string{"home/cj/.bashrc", "var/log/journal"} {
		if _, err := os.Stat(filepath.Join(r, kept)); err != nil {
			t.Errorf("%s: %v", kept, err)
		}
	}
	for name, c := range map[string]struct{ path, data, want string }{
		"a proxy":      {"etc/environment", "https_proxy=http://10.0.0.1:3128\n", "/etc/environment"},
		"sudo's proxy": {"etc/sudoers.d/devvm-build-proxy", "Defaults env_keep", "devvm-build-proxy"},
		"a CA":         {"usr/local/share/ca-certificates/devvm-extra-1.crt", "x", "CA"},
		"devvm's CAs":  {"etc/ssl/devvm.pem", "x", "devvm.pem"},
		"root's keys":  {"root/.ssh/authorized_keys", "ssh-ed25519 x", "/root/.ssh"},
		"an unshipped CA": {
			"etc/ssl/certs/ca-certificates.crt",
			"-----BEGIN CERTIFICATE-----\nPUBLIC\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nYOURS\n-----END CERTIFICATE-----\n",
			"ca-certificates.crt",
		},
	} {
		dir := layerVM(t)
		p := filepath.Join(dir, "vm", c.path)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(c.data), 0o600))
		if out, ok := runBuildSh(t, dir, "seal-layer"); ok || !strings.Contains(out, c.want) || !strings.Contains(out, "the layer's disk holds") {
			t.Errorf("%s: passed %v: %s", name, ok, out)
		}
	}
}

// The seal passes a root that holds nothing of the build's or anyone's,
// and refuses each thing that would be: a user, a home folder, root's or
// devvm's ssh keys, ssh host keys, a machine ID, a journal, a proxy in
// /etc/environment or apt's settings, mmdebstrap's or the build's apt
// settings, a CA of the build's, and the snapshot in the root's sources.
func TestSlimSeal(t *testing.T) {
	if out, ok := runSeal(t, sealRoot(t)); !ok {
		t.Fatalf("a clean root: %s", out)
	}
	for name, c := range map[string]struct{ path, data, want string }{
		"a user":           {"etc/passwd", "root:x:0:0::/root:/bin/bash\ncj:x:1000:1000::/home/cj:/bin/bash\n", "the user cj"},
		"a home":           {"home/cj/.bashrc", "", "/home"},
		"root's keys":      {"root/.ssh/authorized_keys", "ssh-ed25519 x", "/root/.ssh"},
		"devvm's keys":     {"etc/ssh/devvm/cj", "ssh-ed25519 x", "/etc/ssh/devvm"},
		"host keys":        {"etc/ssh/ssh_host_ed25519_key", "x", "host keys"},
		"a machine ID":     {"etc/machine-id", "0123456789abcdef0123456789abcdef\n", "machine ID"},
		"dbus's ID":        {"var/lib/dbus/machine-id", "0123\n", "machine ID"},
		"a journal":        {"var/log/journal/0123/system.journal", "x", "journal"},
		"a proxy":          {"etc/environment", "https_proxy=http://10.0.0.1:3128\n", "/etc/environment"},
		"an apt proxy":     {"etc/apt/apt.conf.d/90proxy", "Acquire::http::Proxy \"http://p:3128\";\n", "apt's settings"},
		"mmdebstrap's":     {"etc/apt/apt.conf.d/99mmdebstrap", "x", "99mmdebstrap"},
		"the build's apt":  {"etc/apt/apt.conf.d/50devvm-build", "x", "apt settings"},
		"the snapshot pin": {"etc/apt/preferences.d/devvm-snapshot", "x", "devvm-snapshot"},
		"a CA":             {"usr/local/share/ca-certificates/devvm-extra-1.crt", "x", "CA"},
		"devvm's CAs":      {"etc/ssl/devvm.pem", "x", "devvm.pem"},
		"the snapshot":     {"etc/apt/sources.list.d/snapshot.sources", "URIs: https://snapshot.ubuntu.com/ubuntu/20261128T000000Z\n", "snapshot"},
		"policy-rc.d":      {"usr/sbin/policy-rc.d", "exit 101", "policy-rc.d"},
		"sudo's proxy":     {"etc/sudoers.d/devvm-build-proxy", "Defaults env_keep", "devvm-build-proxy"},
		"skel's keys":      {"etc/skel/.ssh/authorized_keys", "ssh-ed25519 x", "/etc/skel/.ssh"},
		"a CA's link":      {"etc/ssl/certs/devvm-extra-1.pem", "x", "/etc/ssl/certs"},
		"ca.sh's copy":     {"var/lib/devvm-ca/bundle", "x", "/var/lib/devvm-ca"},
		"a VM's ID":        {"var/lib/devvm/vm-id", "0123\n", "VM's ID"},
	} {
		dir := sealRoot(t)
		p := filepath.Join(dir, "root", c.path)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(c.data), 0o600))
		if out, ok := runSeal(t, dir); ok || !strings.Contains(out, c.want) {
			t.Errorf("%s: passed %v: %s", name, ok, out)
		}
	}
}

// The seal refuses a CA of the build VM's (yours, which it trusts while
// it builds) left in the root's bundle, however its lines are wrapped,
// unless the root's own ca-certificates ships it too, and a link in
// /etc/ssl/certs that's dangling in the root or goes through one of
// devvm's CAs.
func TestSlimSealCABundle(t *testing.T) {
	const yours = "MIIBfakeCAbody0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ+/=="
	const public = "MIIBpublicCAbody9876543210zyxwvutsrqponmlkjihgfedcbaZYXWVUTSRQPONMLKJIHGFEDCBA//=="
	pem := func(body string, width int) string {
		s := "-----BEGIN CERTIFICATE-----\n"
		for len(body) > width {
			s, body = s+body[:width]+"\n", body[width:]
		}
		return s + body + "\n-----END CERTIFICATE-----\n"
	}
	link := func(t *testing.T, dir, at, to string) {
		t.Helper()
		p := filepath.Join(dir, "root", at)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.Symlink(to, p))
	}
	put := func(t *testing.T, dir, at, data string) {
		t.Helper()
		p := filepath.Join(dir, at)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(data), 0o600))
	}
	for name, c := range map[string]struct {
		set  func(t *testing.T, dir string)
		want string // "" for a root that passes
	}{
		"the root's own CAs": {func(t *testing.T, dir string) {
			put(t, dir, "root/usr/share/ca-certificates/mozilla/Public.crt", pem(public, 64))
			link(t, dir, "etc/ssl/certs/Public.pem", "/usr/share/ca-certificates/mozilla/Public.crt")
			link(t, dir, "etc/ssl/certs/0a1b2c3d.0", "Public.pem")
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(public, 64))
		}, ""},
		"yours gone from it": {func(t *testing.T, dir string) {
			put(t, dir, "vm/usr/local/share/ca-certificates/devvm-extra-1.crt", pem(yours, 76))
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(public, 64))
		}, ""},
		"yours in the bundle": {func(t *testing.T, dir string) {
			put(t, dir, "vm/usr/local/share/ca-certificates/devvm-extra-1.crt", pem(yours, 76))
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(public, 64)+pem(yours, 64))
		}, "ca-certificates.crt"},
		"yours, which the root ships too": {func(t *testing.T, dir string) {
			put(t, dir, "vm/usr/local/share/ca-certificates/devvm-extra-1.crt", pem(yours, 76))
			put(t, dir, "root/usr/share/ca-certificates/mozilla/Yours.crt", pem(yours, 64))
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(yours, 64))
		}, ""},
		"a dangling hash link": {func(t *testing.T, dir string) {
			link(t, dir, "etc/ssl/certs/0a1b2c3d.0", "Gone.pem")
		}, "0a1b2c3d.0"},
		"a link to a CA gone": {func(t *testing.T, dir string) {
			link(t, dir, "etc/ssl/certs/Gone.pem", "/usr/local/share/ca-certificates/Gone.crt")
		}, "Gone.pem"},
		"a link through yours": {func(t *testing.T, dir string) {
			put(t, dir, "root/usr/share/ca-certificates/x.crt", pem(public, 64))
			link(t, dir, "usr/share/ca-certificates/devvm-extra-1.crt", "x.crt")
			link(t, dir, "etc/ssl/certs/0a1b2c3d.0", "/usr/share/ca-certificates/devvm-extra-1.crt")
		}, "0a1b2c3d.0"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := sealRoot(t)
			c.set(t, dir)
			out, ok := runSeal(t, dir)
			if c.want == "" && !ok {
				t.Errorf("refused: %s", out)
			}
			if c.want != "" && (ok || !strings.Contains(out, c.want)) {
				t.Errorf("passed %v: %s", ok, out)
			}
		})
	}
}
