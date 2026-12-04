package assets

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// kmodHarness is devvm-kmod's machine at a boot on a modules image whose
// folder the shim made new: DKMS with the hello module registered,
// headers not yet installed (their build link dangles), the proxy's
// settings in cidata, the cloud image's apt sources (ports.ubuntu.com, as
// on arm64), and fakes for apt, dpkg and DKMS. dkms.status is what dkms
// status prints, dkms.status.before what it prints before dkms
// autoinstall runs (an earlier kernel's module, by default), dkms.rc what
// dkms autoinstall exits with, dkms.install.rc what dkms install exits
// with, and apt.out what apt-get install prints; apt's sources are kept as
// sources, and the folder they're in, with the mirror list, as src.
func kmodHarness(t *testing.T) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "rm", "mv", "mkdir", "mktemp", "chmod")
	rel := modsRelease
	h.fake(t, "uname", "echo "+rel)
	h.fake(t, "dkms", `case $1 in
status) [ ! -f "$T/dkms.status.rc" ] || { echo "dkms: broken" >&2; exit 1; }
  [ ! -f "$T/dkms.status.after" ] || [ ! -f "$T/autoinstalled" ] || exit 1
  if [ -f "$T/dkms.status.before" ] && [ ! -f "$T/autoinstalled" ]; then /bin/cat "$T/dkms.status.before"
  elif [ -f "$T/dkms.status" ]; then /bin/cat "$T/dkms.status"; fi ;;
autoinstall) : > "$T/autoinstalled"; [ ! -f "$T/dkms.rc" ] || exit "$(/bin/cat "$T/dkms.rc")" ;;
uninstall) [ ! -f "$T/dkms.uninstall.rc" ] || exit "$(/bin/cat "$T/dkms.uninstall.rc")" ;;
# dkms status says what dkms.status does from here: installed, or for one whose install fails,
# which dkms uninstall took out first, built only.
install) /bin/rm -f "$T/dkms.status.before"
  [ ! -f "$T/dkms.install.rc" ] || exit "$(/bin/cat "$T/dkms.install.rc")" ;;
esac`)
	h.fake(t, "apt-get", `echo "http_proxy=$http_proxy" > "$T/apt.env"
for a; do case $a in Dir::Etc::SourceList=*) s=${a#*=}; /bin/cp "$s" "$T/sources"; /bin/rm -rf "$T/src"; /bin/cp -Rp "${s%/*}" "$T/src" ;; esac; done
case " $* " in *" install "*) [ ! -f "$T/apt.out" ] || /bin/cat "$T/apt.out"; [ ! -f "$T/apt.killed" ] || kill -TERM "$PPID" ;; esac
[ ! -f "$T/apt.rc" ] || exit "$(/bin/cat "$T/apt.rc")"
case " $* " in *" install "*) /bin/mkdir -p "$R/usr/src/linux-headers-`+rel+`" && : > "$R/usr/src/linux-headers-`+rel+`/Makefile" ;; esac`)
	h.fake(t, "dpkg-query", `[ -f "$T/headers.installed" ] && echo "install ok installed"`)
	h.fake(t, "dpkg", "echo arm64")
	h.fake(t, "timeout", `shift; exec "$@"`)
	h.fake(t, "ip", `echo "default via 192.168.5.2 dev eth0 proto dhcp metric 200"`)
	h.fake(t, "sleep", "")
	mods := "usr/lib/modules/" + rel
	h.put(t, mods+"/.devvm-kmod-new", "")
	h.put(t, mods+"/devvm/snapshot", "20261128T000000Z\n")
	h.put(t, mods+"/devvm/key", modsKey+"-full\n")
	// The snapshot's InRelease files and main lists, which the bundle's
	// modules image carries.
	for _, s := range []string{"resolute", "resolute-updates", "resolute-security"} {
		h.put(t, mods+"/devvm/archive/dists/"+s+"/InRelease", s+"\n")
		h.put(t, mods+"/devvm/archive/dists/"+s+"/main/binary-arm64/Packages", s+"\n")
	}
	must(t, os.Symlink(filepath.Join(h.root, "usr/src/linux-headers-"+rel), filepath.Join(h.root, mods, "build")))
	h.put(t, "etc/os-release", "NAME=\"Ubuntu\"\nVERSION_CODENAME=resolute\nID=ubuntu\n")
	h.put(t, "etc/apt/sources.list.d/ubuntu.sources", kmodUbuntuSources)
	h.put(t, "mnt/lima-cidata/etc_environment", "#LIMA-START\nhttp_proxy=http://devvm:pw@192.168.5.2:3128\nEVIL=1\n#LIMA-END\n")
	// A move to a new kernel: DKMS has hello installed for the one before.
	must(t, os.WriteFile(filepath.Join(h.dir, "dkms.status.before"), []byte("hello/1.0, 6.0.0-1-generic, aarch64: installed\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(h.dir, "dkms.status"), []byte("hello/1.0, "+rel+", aarch64: installed\n"), 0o600))
	return h
}

// noDKMS takes the harness's DKMS modules out, before the build and after.
func noDKMS(t *testing.T, h *slimHarness) {
	t.Helper()
	for _, f := range []string{"dkms.status", "dkms.status.before"} {
		must(t, os.Remove(filepath.Join(h.dir, f)))
	}
}

// kmodUbuntuSources is the cloud image's apt sources on arm64, as build.sh
// leave gives them to the root: Ubuntu's archive, then its security
// pocket, a disabled stanza with a URI of its own, and comments.
const kmodUbuntuSources = `## Ubuntu's archive
Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: resolute resolute-updates resolute-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

# URIs: http://commented.example/ubuntu/
Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: resolute-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://disabled.example/ubuntu
Suites: resolute
Enabled: no`

// kmodSources is the sources.list devvm-kmod gives apt: the snapshot's
// suites, each through the mirror list beside it, by their files' own
// names, which a folder of files serves (by-hash=no), and their package
// lists alone (target=Packages), which the modules image carries: no
// translations, AppStream, command-not-found or contents indexes, nor any
// other list apt's config in the VM names, which only the snapshot
// service would give.
var kmodSources = regexp.MustCompile(`^deb \[by-hash=no target=Packages signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg\] mirror\+file:(/\S+)/mirrors resolute main
deb \[by-hash=no target=Packages signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg\] mirror\+file:(/\S+)/mirrors resolute-updates main
deb \[by-hash=no target=Packages signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg\] mirror\+file:(/\S+)/mirrors resolute-security main
$`)

// devvm-kmod installs the kernel's headers by the snapshot of the bundle's
// time, through a source of its own and the proxy in cidata: the
// snapshot's lists alone, so apt checks every file against them, read
// from the modules image's copy of them first and from the snapshot
// service only for one the image lacks, and the files from the VM's own
// archive first, the snapshot service last. It reinstalls them when dpkg
// has them but their build link is hidden, skips them when the link is
// there, and builds the VM's DKMS modules, then clears the new folder's
// mark; with no mark, or no DKMS modules, it does nothing more. A modules
// image without the snapshot's lists has apt read them all from the
// snapshot service.
func TestDevvmKmod(t *testing.T) {
	mods := "usr/lib/modules/" + modsRelease
	for name, tc := range map[string]struct {
		change  func(h *slimHarness)
		install string // the apt-get install's flags, or "" for none
		builds  bool
	}{
		"headers to install": {func(*slimHarness) {}, "install -y --no-install-recommends linux-headers-" + modsRelease, true},
		"no lists in the modules image": {
			func(h *slimHarness) { must(t, os.RemoveAll(filepath.Join(h.root, mods, "devvm/archive"))) },
			"install -y --no-install-recommends linux-headers-" + modsRelease, true,
		},
		"headers hidden":        {func(h *slimHarness) { h.put(t, "../headers.installed", "") }, "install -y --no-install-recommends --reinstall linux-headers-" + modsRelease, true},
		"headers there":         {func(h *slimHarness) { h.put(t, "usr/src/linux-headers-"+modsRelease+"/Makefile", "") }, "", true},
		"no DKMS modules":       {func(h *slimHarness) { noDKMS(t, h) }, "", false},
		"no new modules folder": {func(h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, mods, ".devvm-kmod-new"))) }, "", false},
	} {
		h := kmodHarness(t)
		tc.change(h)
		// An earlier kernel's report, which a build that runs replaces and
		// a folder with no DKMS modules takes out.
		h.put(t, "var/lib/devvm/kmod-failed", "old/1.0, 6.0.0-1-generic, aarch64: added\n")
		out, ok := h.run(t, slimBash(t), "devvm-kmod")
		calls := strings.Join(h.calls(t), "\n")
		installed := strings.Contains(calls, " install ")
		if !ok || installed != (tc.install != "") || (tc.install != "" && !strings.Contains(calls, tc.install)) ||
			strings.Contains(calls, "dkms autoinstall -k "+modsRelease) != tc.builds {
			t.Errorf("%s: ok %v, want install %q and builds %v:\n%s\n%s", name, ok, tc.install, tc.builds, calls, out)
		}
		if tc.install != "" {
			b, _ := os.ReadFile(filepath.Join(h.dir, "sources"))
			env, _ := os.ReadFile(filepath.Join(h.dir, "apt.env"))
			if !kmodSources.Match(b) || string(env) != "http_proxy=http://devvm:pw@192.168.5.2:3128\n" { //nolint:gosec // G101: a stand-in password
				t.Errorf("%s: apt's sources:\n%s\nits proxy: %s", name, b, env)
			}
			mirrors := "http://ports.ubuntu.com/ubuntu-ports/\tpriority:1\ttype:deb\n" +
				"file:" + filepath.Join(h.root, mods, "devvm/archive") + "/\tpriority:2\ttype:index\n" +
				"http://snapshot.ubuntu.com/ubuntu/20261128T000000Z/\tpriority:3\n"
			if name == "no lists in the modules image" {
				mirrors = "http://ports.ubuntu.com/ubuntu-ports/\tpriority:1\ttype:deb\nhttp://snapshot.ubuntu.com/ubuntu/20261128T000000Z/\tpriority:2\n"
			}
			if m := h.read(t, "../src/mirrors"); m != mirrors {
				t.Errorf("%s: the mirror list:\n%q\nwant\n%q", name, m, mirrors)
			}
			// apt reads the mirror list as its own user, _apt.
			for f, want := range map[string]fs.FileMode{"src": 0o755, "src/mirrors": 0o644} {
				if fi, err := os.Stat(filepath.Join(h.dir, f)); err != nil || fi.Mode().Perm() != want {
					t.Errorf("%s: %s's mode: %v, %v", name, f, fi, err)
				}
			}
			if strings.Contains(out, "snapshot service") {
				t.Errorf("%s: names the snapshot service, which gave nothing:\n%s", name, out)
			}
		}
		// With no new folder, devvm-kmod leaves everything as it was.
		wantFailed := map[bool]string{true: "", false: "old/1.0, 6.0.0-1-generic, aarch64: added\n"}[name != "no new modules folder"]
		if h.read(t, mods+"/.devvm-kmod-new") != "" || fileExists(filepath.Join(h.root, mods, ".devvm-kmod-new")) || h.read(t, "var/lib/devvm/kmod-failed") != wantFailed {
			t.Errorf("%s: the mark stayed, or the report is %q:\n%s", name, h.read(t, "var/lib/devvm/kmod-failed"), out)
		}
	}
}

// A switch between the subset and the full set keeps the kernel's
// release, so DKMS's records still have its modules installed for it,
// which dkms autoinstall skips, though the new set's folder has none of
// them. devvm-kmod takes each one out of the records and installs it
// again from DKMS's built copy, before the headers, which the copy doesn't
// need, and the build; a module another kernel has, one built but not
// installed, or one weak-installed (DKMS's own form of its line), it
// leaves to dkms autoinstall. What's installed after the build decides: a
// copy that doesn't install is named, unless dkms autoinstall installed it
// after all, and so is one that can't be taken out of the records, which
// dkms status marks as differing from its built copy; a boot whose folder
// isn't new does nothing.
func TestDevvmKmodSetSwitch(t *testing.T) {
	putback := []string{"dkms uninstall -m hello -v 1.0 -k " + modsRelease, "dkms install -m hello -v 1.0 -k " + modsRelease}
	differs := "hello/1.0, " + modsRelease + ", aarch64: installed (Differences between built and installed modules)\n"
	switched := differs + "zfs/2.3, " + modsRelease + ", aarch64: built\nweak, 1.0, " + modsRelease + ", aarch64: installed-weak from 7.0.0-43-generic\n" +
		"old/1.0, 6.0.0-1-generic, aarch64: installed\n"
	for name, c := range map[string]struct {
		change func(h *slimHarness)
		calls  []string // dkms's uninstall and install calls
		failed []string // what kmod-failed says, or nil when there's none
	}{
		"a switch of set": {func(h *slimHarness) { h.put(t, "../dkms.status.before", switched) }, putback, nil},
		"a copy that dkms autoinstall installs after all": {func(h *slimHarness) {
			h.put(t, "../dkms.status.before", switched)
			h.put(t, "../dkms.install.rc", "6")
		}, putback, nil},
		"a move to a new kernel": {func(*slimHarness) {}, nil, nil},
		"a boot whose folder isn't new": {func(h *slimHarness) {
			h.put(t, "../dkms.status.before", switched)
			must(t, os.Remove(filepath.Join(h.root, "usr/lib/modules", modsRelease, ".devvm-kmod-new")))
		}, nil, nil},
		"a copy that doesn't install": {func(h *slimHarness) {
			h.put(t, "../dkms.status.before", switched)
			h.put(t, "../dkms.install.rc", "6")
			h.put(t, "../dkms.status", "hello/1.0, "+modsRelease+", aarch64: built\n")
		}, putback, []string{"hello/1.0, " + modsRelease + ", aarch64: built\n", "devvm-kmod: dkms couldn't install hello/1.0 again for " + modsRelease}},
		"a module that can't be taken out of the records": {func(h *slimHarness) {
			h.put(t, "../dkms.status.before", switched)
			h.put(t, "../dkms.uninstall.rc", "1")
			h.put(t, "../dkms.status", differs)
		}, putback[:1], []string{differs, "devvm-kmod: dkms couldn't take hello/1.0 out of its records for " + modsRelease}},
		// The copies go in first, so headers that can't be installed leave
		// them installed.
		"headers that can't be installed": {func(h *slimHarness) {
			h.put(t, "../dkms.status.before", switched)
			h.put(t, "../apt.rc", "100")
		}, putback, []string{"can't install linux-headers-" + modsRelease}},
	} {
		t.Run(name, func(t *testing.T) {
			h := kmodHarness(t)
			c.change(h)
			out, ok := h.run(t, slimBash(t), "devvm-kmod")
			calls := h.calls(t)
			at := func(prefix string) int {
				return slices.IndexFunc(calls, func(s string) bool { return strings.HasPrefix(s, prefix) })
			}
			installs := slices.DeleteFunc(slices.Clone(calls), func(s string) bool {
				return !strings.HasPrefix(s, "dkms install") && !strings.HasPrefix(s, "dkms uninstall")
			})
			if !ok || !slices.Equal(installs, c.calls) {
				t.Fatalf("ok %v, dkms's calls %q, want %q:\n%s\n%s", ok, installs, c.calls, strings.Join(calls, "\n"), out)
			}
			if last := len(c.calls) - 1; last >= 0 && (at("apt-get") < at(c.calls[last]) ||
				at("dkms autoinstall") >= 0 && at("dkms autoinstall") < at(c.calls[last])) {
				t.Errorf("the copies don't go in first:\n%s", strings.Join(calls, "\n"))
			}
			failed := h.read(t, "var/lib/devvm/kmod-failed")
			if (c.failed == nil) != (failed == "") {
				t.Errorf("kmod-failed: %q\n%s", failed, out)
			}
			for _, s := range c.failed {
				if !strings.Contains(failed, s) {
					t.Errorf("kmod-failed lacks %q:\n%s\n%s", s, failed, out)
				}
			}
		})
	}
}

// devvm-kmod's mirror list takes the VM's own archive from the cloud
// image's sources, as root in the VM left them: each enabled stanza's
// http or https URIs, once each, in order, then the snapshot service. A
// URI of another kind, or none, leaves the snapshot service alone.
func TestDevvmKmodMirrors(t *testing.T) {
	const snap = "http://snapshot.ubuntu.com/ubuntu/20261128T000000Z/\tpriority:"
	for name, c := range map[string]struct {
		sources string // the VM's ubuntu.sources, "" for none
		want    string
	}{
		"amd64's archive and security pocket": {
			"Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: resolute\n\nTypes: deb\nURIs: http://security.ubuntu.com/ubuntu/\nSuites: resolute-security\n",
			"http://archive.ubuntu.com/ubuntu/\tpriority:1\ttype:deb\nhttp://security.ubuntu.com/ubuntu/\tpriority:2\ttype:deb\n" + snap + "3\n",
		},
		"a mirror of your own, two to a line, no slash": {
			"Types: deb\nURIs:  https://mirror.example/ubuntu   http://ports.ubuntu.com/ubuntu-ports/\nSuites: resolute\n",
			"https://mirror.example/ubuntu/\tpriority:1\ttype:deb\nhttp://ports.ubuntu.com/ubuntu-ports/\tpriority:2\ttype:deb\n" + snap + "3\n",
		},
		"no sources":    {"", snap + "1\n"},
		"only disabled": {"Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nEnabled: no\n\nuris: http://b.example/\nENABLED: False\n", snap + "1\n"},
		"fields in another case": {
			"types: deb\nuris: http://archive.ubuntu.com/ubuntu/\nenabled: yes\n",
			"http://archive.ubuntu.com/ubuntu/\tpriority:1\ttype:deb\n" + snap + "2\n",
		},
		"other kinds of URI": {
			"Types: deb\nURIs: mirror+file:/etc/apt/mirrors file:/srv/ubuntu cdrom:[x]/ ftp://ftp.example/ubuntu/ http://ok.example/u\\ http://u:p@ok.example/u\n",
			snap + "1\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := kmodHarness(t)
			// The VM's archive alone: a modules image without the snapshot's lists.
			must(t, os.RemoveAll(filepath.Join(h.root, "usr/lib/modules", modsRelease, "devvm/archive")))
			must(t, os.Remove(filepath.Join(h.root, "etc/apt/sources.list.d/ubuntu.sources")))
			if c.sources != "" {
				h.put(t, "etc/apt/sources.list.d/ubuntu.sources", c.sources)
			}
			out, ok := h.run(t, slimBash(t), "devvm-kmod")
			if m := h.read(t, "../src/mirrors"); !ok || m != c.want {
				t.Errorf("ok %v, the mirror list:\n%q\nwant\n%q\n%s", ok, m, c.want, out)
			}
		})
	}
}

// devvm-kmod's apt goes through this start's proxy, as cidata names it,
// whatever the VM's apt config says: devvm writes the proxy's address into
// apt's config (95devvm-proxy) once the VM boots, after devvm-kmod, so
// there it's the last start's, which on a Linux host differs between the
// open tier and a confined one, and apt's config wins over the
// environment. With no proxy in cidata, apt goes direct.
func TestDevvmKmodProxy(t *testing.T) {
	const pw = "http://devvm:pw@192.168.5.4:3128" //nolint:gosec // G101: a stand-in password
	for name, c := range map[string]struct {
		env         string // cidata's etc_environment, "" for none
		http, https string // apt's proxies
	}{
		"both, lowercase first": {"HTTP_PROXY=http://old.example:1\nhttp_proxy=" + pw + "\nhttps_proxy=" + pw + "\n", pw, pw},
		"uppercase alone":       {"HTTP_PROXY=" + pw + "\nHTTPS_PROXY=http://devvm:pw@192.168.5.4:3129\n", pw, "http://devvm:pw@192.168.5.4:3129"},
		"none":                  {"", "DIRECT", "DIRECT"},
	} {
		t.Run(name, func(t *testing.T) {
			h := kmodHarness(t)
			must(t, os.Remove(filepath.Join(h.root, "mnt/lima-cidata/etc_environment")))
			if c.env != "" {
				h.put(t, "mnt/lima-cidata/etc_environment", c.env)
			}
			out, ok := h.run(t, slimBash(t), "devvm-kmod")
			var apt []string
			for _, l := range h.calls(t) {
				if strings.HasPrefix(l, "apt-get ") {
					apt = append(apt, l)
				}
			}
			want := " -o Acquire::http::Proxy=" + c.http + " -o Acquire::https::Proxy=" + c.https + " "
			if !ok || len(apt) != 2 {
				t.Fatalf("ok %v, apt's calls %q:\n%s", ok, apt, out)
			}
			for _, l := range apt {
				if !strings.Contains(l, want) {
					t.Errorf("apt's call lacks %q:\n%s", want, l)
				}
			}
		})
	}
}

// devvm-kmod names each package that came from the snapshot service, as
// Ubuntu's archive didn't give it, and none that the archive gave, on
// success and in the report of a failure, a build stopped while apt still
// runs, as a timeout stops it, included.
func TestDevvmKmodFromSnapshot(t *testing.T) {
	const got = "Ign:1 http://ports.ubuntu.com/ubuntu-ports resolute-updates/main arm64 linux-headers-7.0.0-44 all 7.0.0-44.44\n" +
		"Get:1 https://snapshot.ubuntu.com/ubuntu/20261128T000000Z resolute-updates/main arm64 linux-headers-7.0.0-44 all 7.0.0-44.44 [15.1 MB]\n" +
		"Get:2 http://ports.ubuntu.com/ubuntu-ports resolute/main arm64 libelf1t64 arm64 0.194-4 [57.4 kB]\n" +
		"Get:3 http://snapshot.ubuntu.com/ubuntu/20261128T000000Z resolute-updates/main arm64 linux-headers-7.0.0-44-generic arm64 7.0.0-44.44 [42.2 MB]\n" +
		"Get:4 https://snapshot.ubuntu.com/ubuntu/20261127T000000Z resolute/main arm64 other arm64 1.0 [1 kB]\n"
	const line = "devvm-kmod: %s came from Ubuntu's snapshot service, as Ubuntu's archive didn't give it"
	for _, how := range []string{"installed", "a build that fails", "stopped during apt"} {
		h := kmodHarness(t)
		h.put(t, "../apt.out", got)
		switch how {
		case "a build that fails":
			h.put(t, "../dkms.rc", "1")
		case "stopped during apt":
			h.put(t, "../apt.killed", "")
		}
		out, ok := h.run(t, slimBash(t), "devvm-kmod")
		where := out
		if how != "installed" {
			where = h.read(t, "var/lib/devvm/kmod-failed")
		}
		for _, p := range []string{"linux-headers-7.0.0-44 7.0.0-44.44", "linux-headers-7.0.0-44-generic 7.0.0-44.44"} {
			if !ok || !strings.Contains(where, fmt.Sprintf(line, p)) {
				t.Errorf("%s: doesn't name %s:\n%s\n%s", how, p, where, out)
			}
		}
		if strings.Contains(where, "devvm-kmod: libelf1t64") || strings.Contains(where, "devvm-kmod: other") {
			t.Errorf("%s: names a package the snapshot of the bundle's time didn't give:\n%s", how, where)
		}
	}
}

// A build that fails, or headers that can't be installed (as on a tier
// without the archive), leave the boot going on, with the modules that
// aren't installed for this kernel and the reason in kmod-failed, for
// devvm to name.
func TestDevvmKmodFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(h *slimHarness)
		says   []string
	}{
		"a build that fails": {func(h *slimHarness) {
			h.put(t, "../dkms.rc", "1")
			must(t, os.WriteFile(filepath.Join(h.dir, "dkms.status"), []byte("hello/1.0, "+modsRelease+", aarch64: installed\nzfs/2.3, "+modsRelease+", aarch64: built\nzfs/2.3, 6.0.0-1-generic, aarch64: installed\n"), 0o600))
		}, []string{"zfs/2.3, " + modsRelease + ", aarch64: built", "dkms autoinstall failed"}},
		// A build that failed leaves no line for this kernel at all.
		"a build that left no line": {func(h *slimHarness) {
			h.put(t, "../dkms.rc", "11")
			must(t, os.WriteFile(filepath.Join(h.dir, "dkms.status"), []byte("hello/1.0, "+modsRelease+", aarch64: installed\nonce/1.0, 6.0.0-1-generic, aarch64: installed\nonce/1.0, 6.0.0-2-generic, aarch64: installed\n"), 0o600))
		}, []string{"once/1.0, " + modsRelease + ": not built\n", "dkms autoinstall failed"}},
		// dkms autoinstall that ends well with a module it didn't build.
		"a module missing after a build that ended well": {func(h *slimHarness) {
			must(t, os.WriteFile(filepath.Join(h.dir, "dkms.status"), []byte("hello/1.0, "+modsRelease+", aarch64: installed\nonce/1.0: added\n"), 0o600))
		}, []string{"once/1.0, " + modsRelease + ": not built\n"}},
		"no archive":          {func(h *slimHarness) { h.put(t, "../apt.rc", "100") }, []string{"can't install linux-headers-" + modsRelease}},
		"DKMS's list failing": {func(h *slimHarness) { h.put(t, "../dkms.status.rc", "1") }, []string{"dkms status failed: dkms: broken"}},
		// A build that ended well, then a list that fails: what's installed
		// is unknown, so it isn't taken as everything.
		"DKMS's list failing after the build": {func(h *slimHarness) { h.put(t, "../dkms.status.after", "") }, []string{"dkms status failed after the build"}},
	} {
		h := kmodHarness(t)
		// dkms status says the same before the build and after, hello
		// installed, so only what fails is named.
		must(t, os.Remove(filepath.Join(h.dir, "dkms.status.before")))
		tc.change(h)
		out, ok := h.run(t, slimBash(t), "devvm-kmod")
		failed := h.read(t, "var/lib/devvm/kmod-failed")
		// devvm reads it as the VM's user, not root.
		if fi, err := os.Stat(filepath.Join(h.root, "var/lib/devvm/kmod-failed")); err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: kmod-failed's mode: %v, %v", name, fi, err)
		}
		// The modules image it's for, first, as devvm names only that one's.
		if !strings.HasPrefix(failed, "devvm-kmod: for "+modsKey+"-full\n") {
			t.Errorf("%s: kmod-failed doesn't start with its image's key:\n%s", name, failed)
		}
		for _, s := range tc.says {
			if !ok || !strings.Contains(failed, s) || strings.Contains(failed, "6.0.0-1") || strings.Contains(failed, "hello") {
				t.Errorf("%s: ok %v, kmod-failed lacks %q:\n%s\n%s", name, ok, s, failed, out)
			}
		}
		if fileExists(filepath.Join(h.root, "usr/lib/modules", modsRelease, ".devvm-kmod-new")) {
			t.Errorf("%s: the mark stayed, so every boot would try again", name)
		}
	}
}

// After a move, devvm-kmod purges the headers of kernels older than the
// VM's own that the shim no longer keeps a modules folder for, both of
// each kernel's packages in one dpkg --purge; the previous kernel's stay,
// and so do a newer kernel's, a meta package and one only configured.
// With no record of the kernels kept, or no DKMS modules, it purges
// nothing, and a purge that fails doesn't stop the boot.
func TestDevvmKmodPrunes(t *testing.T) {
	headers := "linux-headers-7.0.0-42 ii \nlinux-headers-7.0.0-42-generic ii \nlinux-headers-7.0.0-43 ii \nlinux-headers-7.0.0-43-generic ii \n" +
		"linux-headers-7.0.0-44 ii \nlinux-headers-7.0.0-44-generic ii \nlinux-headers-7.0.0-45-generic ii \nlinux-headers-7.0.0-41 rc \nlinux-headers-generic ii \n"
	for _, c := range []struct {
		name   string
		change func(h *slimHarness)
		purged string
	}{
		{"a move", func(*slimHarness) {}, "--purge linux-headers-7.0.0-42 linux-headers-7.0.0-42-generic"},
		{"no record of what's kept", func(h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "var/lib/devvm/kmod-kept"))) }, ""},
		{"no DKMS modules", func(h *slimHarness) { noDKMS(t, h) }, ""},
		{"a purge that fails", func(h *slimHarness) { h.put(t, "../purge.rc", "1") }, "--purge linux-headers-7.0.0-42 linux-headers-7.0.0-42-generic"},
	} {
		h := kmodHarness(t)
		h.put(t, "usr/src/linux-headers-"+modsRelease+"/Makefile", "")
		h.put(t, "var/lib/devvm/kmod-kept", modsRelease+"\n7.0.0-43-generic\n")
		h.put(t, "../headers", headers)
		h.fake(t, "dpkg-query", `case "$*" in *'${Package}'*) /bin/cat "$T/headers" ;; *) [ -f "$T/headers.installed" ] && echo "install ok installed" ;; esac`)
		h.fake(t, "dpkg", `case $1 in
--compare-versions) [ "${2##*-}" -lt "${4##*-}" ] ;;
--purge) echo "$@" > "$T/purged"; [ ! -f "$T/purge.rc" ] || exit "$(/bin/cat "$T/purge.rc")" ;;
*) echo arm64 ;;
esac`)
		c.change(h)
		out, ok := h.run(t, slimBash(t), "devvm-kmod")
		purged, _ := os.ReadFile(filepath.Join(h.dir, "purged"))
		if !ok || strings.TrimSpace(string(purged)) != c.purged {
			t.Errorf("%s: ok %v, purged %q, want %q:\n%s", c.name, ok, purged, c.purged, out)
		}
	}
}

// Every host devvm-kmod's apt reaches by default is one base.policy
// allows, so DKMS after a move works on the allowlist tier as it is: the
// snapshot service, whose lists it reads, and the archives that the cloud
// image's sources name on arm64 (ports) and amd64 (archive, security).
func TestDevvmKmodHostsAllowed(t *testing.T) {
	kmod, err := fs.ReadFile(FS, "slim/devvm-kmod")
	must(t, err)
	policy, err := fs.ReadFile(FS, "layers/base.policy")
	must(t, err)
	allowed := map[string]bool{}
	for line := range strings.Lines(string(policy)) {
		allowed[strings.TrimSpace(line)] = true
	}
	hosts := []string{"ports.ubuntu.com", "archive.ubuntu.com", "security.ubuntu.com"}
	for _, m := range regexp.MustCompile(`https?://([A-Za-z0-9.-]+)/`).FindAllStringSubmatch(string(kmod), -1) {
		hosts = append(hosts, m[1])
	}
	slices.Sort(hosts)
	hosts = slices.Compact(hosts)
	if !slices.Contains(hosts, "snapshot.ubuntu.com") {
		t.Fatalf("devvm-kmod names no snapshot service: %q", hosts)
	}
	for _, h := range hosts {
		if !allowed[h] {
			t.Errorf("base.policy doesn't allow %s, which devvm-kmod's apt reaches", h)
		}
	}
}

// fileExists reports whether path names anything, a dangling link included.
func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
