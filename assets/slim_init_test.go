package assets

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// cidataGolden is Lima 2.3.0's cidata, captured from a sandboxed Lima
// home for each devvm setting that changes it: virtiofs mounts, a
// confined VM (DNS on the guest's loopback, the proxy's environment and
// two additional disks), 9p mounts with cache modes, no mounts and no
// user comment, and a trusted CA.
const cidataGolden = "testdata/cidata/lima-2.3.0"

// copyCidata copies a golden into a folder of the test's own, with
// replace's old strings replaced in their files, each once.
func copyCidata(t *testing.T, variant string, replace map[string][2]string) string {
	t.Helper()
	src := filepath.Join(cidataGolden, variant)
	dst := filepath.Join(t.TempDir(), "cidata")
	must(t, os.CopyFS(dst, os.DirFS(src)))
	for file, r := range replace {
		p := filepath.Join(dst, file)
		b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own copy
		must(t, err)
		if !strings.Contains(string(b), r[0]) {
			t.Fatalf("%s has no %q", file, r[0])
		}
		must(t, os.WriteFile(p, []byte(strings.Replace(string(b), r[0], r[1], 1)), 0o600))
	}
	return dst
}

// devvm-init's parser reads each golden into exactly what the boot
// applies, with builtins alone: the harness's PATH is empty.
func TestDevvmInitParsesLimaCidata(t *testing.T) {
	entries, err := os.ReadDir(cidataGolden)
	must(t, err)
	wd, err := os.Getwd()
	must(t, err)
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n++
		want, err := os.ReadFile(filepath.Join(cidataGolden, e.Name()+".want"))
		must(t, err)
		for _, bash := range bashes(t) {
			h := newSlimHarness(t)
			out, ok := h.run(t, bash, "devvm-init", "parse", filepath.Join(wd, cidataGolden, e.Name()))
			if !ok || out != string(want) {
				t.Errorf("%s with %s: ok %v:\n%s\nwant:\n%s", e.Name(), bash, ok, out, want)
			}
		}
	}
	if n < 5 {
		t.Errorf("%d goldens, want 5", n)
	}
}

// A line devvm-init doesn't expect, or values that don't agree, fail the
// parse with the file and line, before the boot changes anything: Lima's
// changes to cidata's shape show at once, and nothing Lima would format,
// mount or write goes by unread.
func TestDevvmInitRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		variant string
		replace map[string][2]string
		says    string
	}{
		"a key it doesn't know":     {"", map[string][2]string{"user-data": {"timezone: Europe/Dublin\n", "timezone: Europe/Dublin\npackage_update: true\n"}}, "user-data:11"},
		"a name it doesn't know":    {"", map[string][2]string{"lima.env": {"LIMA_CIDATA_DEBUG=false\n", "LIMA_CIDATA_DEBUG=false\nLIMA_CIDATA_NEW=1\n"}}, "lima.env:2"},
		"a disk Lima would format":  {"confined", map[string][2]string{"lima.env": {"LIMA_CIDATA_DISK_1_FORMAT=false", "LIMA_CIDATA_DISK_1_FORMAT=true"}}, "lima.env:24"},
		"a disk Lima would mount":   {"confined", map[string][2]string{"lima.env": {"LIMA_CIDATA_DISK_0_MOUNT=false", "LIMA_CIDATA_DISK_0_MOUNT=true"}}, "lima.env:20"},
		"a yq provision":            {"", map[string][2]string{"lima.env": {"LIMA_CIDATA_DISKS=0\n", "LIMA_CIDATA_DISKS=0\nLIMA_CIDATA_YQ_PROVISION_00000001_PATH=/etc/x\n"}}, "lima.env:15"},
		"a data file elsewhere":     {"", map[string][2]string{"lima.env": {"_PATH=/run/devvm/vm-id", "_PATH=/etc/sudoers.d/x"}}, "lima.env:17"},
		"a data file of another ID": {"", map[string][2]string{"provision.data/00000000": {"0123", "4567"}}, "provision.data/00000000"},
		"a malformed VM ID":         {"", map[string][2]string{"param.env": {"PARAM_devvm_vm_id=0123456789abcdef0123456789abcdef", "PARAM_devvm_vm_id=xyz"}}, "param.env:1"},
		"no VM ID":                  {"", map[string][2]string{"param.env": {"PARAM_devvm_vm_id=0123456789abcdef0123456789abcdef\n", ""}}, "no PARAM_devvm_vm_id"},
		"another mount point":       {"", map[string][2]string{"user-data": {"/tmp/slimcid/proj/my project, virtiofs", "/tmp/other, virtiofs"}}, "user-data:8"},
		"another mount type":        {"", map[string][2]string{"user-data": {"/opt/devvm/tools, virtiofs", "/opt/devvm/tools, 9p"}}, "user-data:9"},
		"a mount lima.env lacks":    {"", map[string][2]string{"lima.env": {"LIMA_CIDATA_MOUNTS=2", "LIMA_CIDATA_MOUNTS=3"}}, "3 mounts"},
		"another user":              {"", map[string][2]string{"user-data": {`  - name: "devvm"`, `  - name: "root"`}}, "user-data:13"},
		"a user name sudoers can't": {"", map[string][2]string{"lima.env": {"LIMA_CIDATA_USER=devvm", "LIMA_CIDATA_USER=dev,vm"}, "user-data": {`  - name: "devvm"`, `  - name: "dev,vm"`}}, "lima.env:4"},
		"a quoting it doesn't know": {"", map[string][2]string{"user-data": {`gecos: "devvm's user"`, `gecos: "devvm\tuser"`}}, "user-data:15"},
		"a colon in the comment":    {"", map[string][2]string{"lima.env": {"LIMA_CIDATA_COMMENT=devvm's user", "LIMA_CIDATA_COMMENT=a:b"}, "user-data": {`gecos: "devvm's user"`, `gecos: "a:b"`}}, "lima.env:6"},
		"sudo with a password":      {"", map[string][2]string{"user-data": {"sudo: ALL=(ALL) NOPASSWD:ALL", "sudo: ALL=(ALL) ALL"}}, "user-data:18"},
		"a file it doesn't know":    {"", map[string][2]string{"user-data": {"path: /etc/cloud/cloud.cfg.d/99_lima_ssh_keep_host_keys.cfg", "path: /etc/sudoers.d/lima"}}, "user-data:60"},
		"a second boot command":     {"", map[string][2]string{"user-data": {"bootcmd:\n", "bootcmd:\n- |\n  echo hi\n"}}, "user-data:72"},
		"CAs without the system's":  {"cacerts", map[string][2]string{"user-data": {"remove_defaults: false", "remove_defaults: true"}}, "user-data:68"},
		"another name server":       {"", map[string][2]string{"network-config": {"      - 192.168.5.2", "      - 192.168.5.9"}}, "name servers"},
		"a second interface":        {"", map[string][2]string{"network-config": {"      - 192.168.5.2\n", "      - 192.168.5.2\n  eth1:\n"}}, "network-config:15"},
		"another route metric":      {"", map[string][2]string{"network-config": {"route-metric: 200", "route-metric: 100"}}, "network-config:10"},
		"a meta-data line":          {"", map[string][2]string{"meta-data": {"local-hostname: lima-vz1\n", "local-hostname: lima-vz1\npublic-keys: x\n"}}, "meta-data:3"},
		"a hostname it won't set":   {"", map[string][2]string{"meta-data": {"local-hostname: lima-vz1", "local-hostname: lima_vz1"}}, "meta-data:2"},
		"a time zone that's a path": {"", map[string][2]string{"user-data": {"timezone: Europe/Dublin", "timezone: ../../etc/shadow"}}, "user-data:10"},
		"no cloud-config header":    {"", map[string][2]string{"user-data": {"#cloud-config\n", "#!/bin/sh\n"}}, "user-data:1"},
		"a second data file":        {"", map[string][2]string{"lima.env": {"_PERMISSIONS=644\n", "_PERMISSIONS=644\nLIMA_CIDATA_DATAFILE_00000001_PATH=/run/devvm/vm-id\n"}}, "lima.env:19"},
	} {
		variant := tc.variant
		if variant == "" {
			variant = "virtiofs"
		}
		dir := copyCidata(t, variant, tc.replace)
		for _, bash := range bashes(t) {
			h := newSlimHarness(t)
			out, ok := h.run(t, bash, "devvm-init", "parse", dir)
			if ok || !strings.Contains(out, tc.says) || strings.Count(out, "\n") != 1 {
				t.Errorf("%s with %s: ok %v, want one line saying %q:\n%s", name, bash, ok, tc.says, out)
			}
		}
	}
}

// initHarness is devvm-init's machine at a VM's first boot from the
// template: cidata mounted, the VM's disk under /home, an fstab with a
// line of its own and a block from an older boot, the template's host
// keys, and fakes for every command that changes anything.
func initHarness(t *testing.T, variant string) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "mkdir", "rm", "mv", "chmod", "ln", "mktemp")
	h.fake(t, "mount", mountFake)
	h.fake(t, "mountpoint", mountpointFake)
	h.fake(t, "modprobe", "")
	h.fake(t, "sleep", "")
	h.fake(t, "useradd", `last=; for a; do last=$a; done; echo "$last:x:501:501::/home/devvm.linux:/bin/bash" >> "$R/etc/passwd"`)
	h.fake(t, "ssh-keygen", `[ -e "$R/etc/ssh/ssh_host_ed25519_key" ] || echo new > "$R/etc/ssh/ssh_host_ed25519_key"`)
	h.fake(t, "tune2fs", "")
	h.fake(t, "update-ca-certificates", "")
	cidata := filepath.Join(h.root, "mnt/lima-cidata")
	must(t, os.CopyFS(cidata, os.DirFS(filepath.Join(cidataGolden, variant))))
	must(t, os.WriteFile(filepath.Join(h.dir, "mounted"), []byte(cidata+"\n"), 0o600))
	h.put(t, "proc/self/mountinfo", "23 1 0:21 / / rw,relatime - overlay overlay rw,lowerdir=/\n"+
		"36 23 252:0 /home /home rw,relatime shared:1 - ext4 /dev/vda rw\n")
	h.put(t, "proc/sys/kernel/hostname", "localhost\n")
	h.put(t, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\n")
	h.put(t, "etc/fstab", "# the root's own line\n# devvm-init begin\nold /old 9p ro 0 0\n# devvm-init end\n")
	h.put(t, "etc/ssh/ssh_host_ed25519_key", "the template's\n")
	h.put(t, "usr/share/zoneinfo/Europe/Dublin", "TZif")
	return h
}

// A first boot from the template gives the VM its own identity (new host
// keys and disk UUID, then its ID), makes Lima's user with passwordless
// sudo, writes its keys to a root-owned file outside its home, sets the
// hostname, time zone and name servers, and puts Lima's mounts in its
// own block of fstab, escaped, and mounts them. A second boot keeps all
// of it and changes nothing but what it rewrites each time.
func TestDevvmInitBoots(t *testing.T) {
	for _, bash := range bashes(t) {
		h := initHarness(t, "virtiofs")
		out, ok := h.run(t, bash, "devvm-init")
		if !ok {
			t.Fatalf("%s: devvm-init failed:\n%s", bash, out)
		}
		calls := h.calls(t)
		r := h.root
		for _, want := range []string{
			"ssh-keygen -A -f " + r,
			"tune2fs -U random /dev/vda",
			"useradd -m -U -u 501 -d /home/devvm.linux -s /bin/bash -c devvm's user devvm",
			"mount -t virtiofs -o rw,nofail lima-9cf5fa26c68f7d7c " + r + "/tmp/slimcid/proj/my project",
			"mount -t virtiofs -o ro,nofail lima-e3d0d7eefcc3d15d " + r + "/opt/devvm/tools",
		} {
			if !slices.Contains(calls, want) {
				t.Errorf("%s: no %q in:\n%s", bash, want, strings.Join(calls, "\n"))
			}
		}
		for path, want := range map[string]string{
			"var/lib/devvm/vm-id":                        "0123456789abcdef0123456789abcdef\n",
			"etc/ssh/ssh_host_ed25519_key":               "new\n",
			"etc/hostname":                               "lima-vz1\n",
			"proc/sys/kernel/hostname":                   "lima-vz1",
			"etc/timezone":                               "Europe/Dublin\n",
			"etc/sudoers.d/90-devvm-users":               "devvm ALL=(ALL) NOPASSWD:ALL\n",
			"etc/ssh/devvm/authorized_keys/devvm":        "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILq3Knxjal/oJbKUvPdJqYEsx0ByvAQBsdCslAohFF2c lima\n",
			"run/systemd/resolved.conf.d/devvm-dns.conf": "[Resolve]\nDNS=192.168.5.2\n",
			"etc/fstab": "# the root's own line\n# devvm-init begin\n" +
				"lima-9cf5fa26c68f7d7c /tmp/slimcid/proj/my\\040project virtiofs rw,nofail 0 0\n" +
				"lima-e3d0d7eefcc3d15d /opt/devvm/tools virtiofs ro,nofail 0 0\n# devvm-init end\n",
		} {
			if got := h.read(t, path); got != want {
				t.Errorf("%s: %s is %q, want %q", bash, path, got, want)
			}
		}
		if l, err := os.Readlink(filepath.Join(r, "etc/localtime")); err != nil || l != "/usr/share/zoneinfo/Europe/Dublin" {
			t.Errorf("%s: /etc/localtime: %q, %v", bash, l, err)
		}
		for path, mode := range map[string]fs.FileMode{"etc/sudoers.d/90-devvm-users": 0o440, "etc/ssh/devvm/authorized_keys/devvm": 0o644, "etc/ssh/devvm/authorized_keys": 0o755 | fs.ModeDir} {
			if fi, err := os.Stat(filepath.Join(r, path)); err != nil || fi.Mode() != mode {
				t.Errorf("%s: %s: %v, want %v (%v)", bash, path, fi.Mode(), mode, err)
			}
		}
		if _, err := os.Stat(filepath.Join(r, "home/devvm.linux/.ssh")); err == nil {
			t.Errorf("%s: wrote into the user's home", bash)
		}

		// The second boot.
		must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
		fstab := h.read(t, "etc/fstab")
		out, ok = h.run(t, bash, "devvm-init")
		calls = h.calls(t)
		if !ok || hasCall(calls, "tune2fs") || hasCall(calls, "useradd") || h.read(t, "etc/fstab") != fstab || h.read(t, "etc/ssh/ssh_host_ed25519_key") != "new\n" {
			t.Errorf("%s: the second boot changed the VM's identity, its user or fstab:\n%s\n%s", bash, strings.Join(calls, "\n"), out)
		}
	}
}

// A mount point with a backslash, a tab and a space goes into fstab with
// fstab's octal escapes, and is mounted at its own path.
func TestDevvmInitEscapesFstab(t *testing.T) {
	odd := "/tmp/a\\b\tc d"
	for _, bash := range bashes(t) {
		h := initHarness(t, "virtiofs")
		c := filepath.Join(h.root, "mnt/lima-cidata")
		for _, f := range []string{"lima.env", "user-data"} {
			b, err := os.ReadFile(filepath.Join(c, f)) //nolint:gosec // G304: the test's own copy
			must(t, err)
			must(t, os.WriteFile(filepath.Join(c, f), []byte(strings.Replace(string(b), "/tmp/slimcid/proj/my project", odd, 1)), 0o600))
		}
		out, ok := h.run(t, bash, "devvm-init")
		want := "lima-9cf5fa26c68f7d7c /tmp/a\\134b\\011c\\040d virtiofs rw,nofail 0 0\n"
		if !ok || !strings.Contains(h.read(t, "etc/fstab"), want) || !slices.Contains(h.calls(t), "mount -t virtiofs -o rw,nofail lima-9cf5fa26c68f7d7c "+h.root+odd) {
			t.Errorf("%s: ok %v, fstab:\n%s\nwant the line %q:\n%s", bash, ok, h.read(t, "etc/fstab"), want, out)
		}
	}
}

// A VM whose disk holds its own ID keeps its host keys and UUID; one
// whose disk holds another's, as a copy of a layer's does, gets new ones.
func TestDevvmInitIdentity(t *testing.T) {
	for name, tc := range map[string]struct {
		id  string
		new bool
	}{
		"its own":   {"0123456789abcdef0123456789abcdef\n", false},
		"another's": {"fedcba9876543210fedcba9876543210\n", true},
		"none":      {"", true},
	} {
		h := initHarness(t, "virtiofs")
		h.put(t, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\ndevvm:x:501:501::/home/devvm.linux:/bin/bash\n")
		if tc.id != "" {
			h.put(t, "var/lib/devvm/vm-id", tc.id)
		}
		// What a layer's build VM's stop may leave on the disk.
		for _, f := range []string{"var/lib/systemd/random-seed", "var/lib/systemd/credential.secret"} {
			h.put(t, f, "the build's\n")
		}
		out, ok := h.run(t, slimBash(t), "devvm-init")
		calls := h.calls(t)
		renewed := h.read(t, "etc/ssh/ssh_host_ed25519_key") == "new\n"
		if !ok || hasCall(calls, "tune2fs -U random /dev/vda") != tc.new || renewed != tc.new || h.read(t, "var/lib/devvm/vm-id") != "0123456789abcdef0123456789abcdef\n" {
			t.Errorf("%s: ok %v, renewed %v, want %v:\n%s\n%s", name, ok, renewed, tc.new, strings.Join(calls, "\n"), out)
		}
		for _, f := range []string{"var/lib/systemd/random-seed", "var/lib/systemd/credential.secret"} {
			if kept := h.read(t, f) == "the build's\n"; kept == tc.new {
				t.Errorf("%s: %s kept %v", name, f, kept)
			}
		}
	}
}

// devvm-init refuses a user whose existing account isn't Lima's (another
// uid or home), never giving its keys or sudo to a system account, and a
// disk it can't find under /home, rather than give a VM the template's
// identity.
func TestDevvmInitRefusesItsMachine(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(h *slimHarness)
		says   string
	}{
		"a system user's name": {func(h *slimHarness) {
			h.put(t, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\ndevvm:x:2:2::/usr/sbin:/usr/sbin/nologin\n")
		}, "isn't Lima's"},
		"no disk under /home": {func(h *slimHarness) {
			h.put(t, "proc/self/mountinfo", "23 1 0:21 / / rw,relatime - overlay overlay rw,lowerdir=/\n")
		}, "no ext4 disk at /home"},
		"cidata it can't parse": {func(h *slimHarness) {
			h.put(t, "mnt/lima-cidata/meta-data", "instance-id: iid-1\nlocal-hostname: lima-vz1\nextra: 1\n")
		}, "meta-data:3"},
	} {
		h := initHarness(t, "virtiofs")
		tc.change(h)
		fstab := h.read(t, "etc/fstab")
		out, ok := h.run(t, slimBash(t), "devvm-init")
		calls := h.calls(t)
		if ok || !strings.Contains(out, tc.says) || h.read(t, "etc/sudoers.d/90-devvm-users") != "" || h.read(t, "etc/ssh/devvm/authorized_keys/devvm") != "" ||
			h.read(t, "etc/fstab") != fstab || hasCall(calls, "mount ") {
			t.Errorf("%s: ok %v, want a failure saying %q, with no sudo, keys or mounts:\n%s\n%s", name, ok, tc.says, out, strings.Join(calls, "\n"))
		}
		if name == "cidata it can't parse" && (hasCall(calls, "ssh-keygen") || hasCall(calls, "tune2fs") || h.read(t, "etc/hostname") != "") {
			t.Errorf("%s: changed the VM before the parse failed:\n%s", name, strings.Join(calls, "\n"))
		}
	}
}

// Keys only for Lima's user: a file an older boot left for another user
// goes, so a name Lima no longer gives keeps no ssh access.
func TestDevvmInitKeysOnlyLimasUser(t *testing.T) {
	h := initHarness(t, "virtiofs")
	h.put(t, "etc/ssh/devvm/authorized_keys/olduser", "ssh-ed25519 AAAA old\n")
	if out, ok := h.run(t, slimBash(t), "devvm-init"); !ok || fileExists(filepath.Join(h.root, "etc/ssh/devvm/authorized_keys/olduser")) ||
		h.read(t, "etc/ssh/devvm/authorized_keys/devvm") == "" {
		t.Errorf("ok %v, olduser's keys stayed or devvm's are missing:\n%s", ok, out)
	}
}

// A link the VM's user put at ~/.ssh/authorized_keys leads devvm-init
// nowhere: the file it points at is unchanged across a boot.
func TestDevvmInitIgnoresTheHomesKeys(t *testing.T) {
	h := initHarness(t, "virtiofs")
	h.put(t, "etc/shadow", "root:*:1::::::\n")
	must(t, os.MkdirAll(filepath.Join(h.root, "home/devvm.linux/.ssh"), 0o700))
	must(t, os.Symlink(filepath.Join(h.root, "etc/shadow"), filepath.Join(h.root, "home/devvm.linux/.ssh/authorized_keys")))
	out, ok := h.run(t, slimBash(t), "devvm-init")
	if !ok || h.read(t, "etc/shadow") != "root:*:1::::::\n" {
		t.Errorf("ok %v, /etc/shadow %q:\n%s", ok, h.read(t, "etc/shadow"), out)
	}
	// The control: the keys went where sshd reads them.
	if !strings.HasPrefix(h.read(t, "etc/ssh/devvm/authorized_keys/devvm"), "ssh-ed25519 ") {
		t.Errorf("no keys in /etc/ssh/devvm:\n%s", out)
	}
}

// Lima's trusted CAs are installed once, and again only when they
// change; a stale one goes, and a VM whose CAs are all gone has them
// taken out of the system's.
func TestDevvmInitCAs(t *testing.T) {
	h := initHarness(t, "cacerts")
	h.put(t, "usr/share/zoneinfo/Etc/UTC", "TZif")
	h.put(t, "usr/local/share/ca-certificates/devvm-lima-2.crt", "a CA Lima no longer gives\n")
	for i := range 2 {
		out, ok := h.run(t, slimBash(t), "devvm-init")
		calls := h.calls(t)
		ca := h.read(t, "usr/local/share/ca-certificates/devvm-lima-1.crt")
		if !ok || !strings.HasPrefix(ca, "-----BEGIN CERTIFICATE-----\nMIIBkzCC") || !strings.HasSuffix(ca, "-----END CERTIFICATE-----\n") {
			t.Fatalf("boot %d: ok %v, the CA %q:\n%s", i, ok, ca, out)
		}
		if n := strings.Count(strings.Join(calls, "\n"), "update-ca-certificates"); n != 1 {
			t.Errorf("boot %d: update-ca-certificates ran %d times in all, want once", i, n)
		}
		if fileExists(filepath.Join(h.root, "usr/local/share/ca-certificates/devvm-lima-2.crt")) {
			t.Errorf("boot %d: the stale CA stayed", i)
		}
	}

	// Lima's CAs gone: the next boot takes devvm-init's out.
	h2 := initHarness(t, "nomounts")
	h2.put(t, "usr/local/share/ca-certificates/devvm-lima-1.crt", "a CA Lima no longer gives\n")
	out, ok := h2.run(t, slimBash(t), "devvm-init")
	if !ok || fileExists(filepath.Join(h2.root, "usr/local/share/ca-certificates/devvm-lima-1.crt")) || !hasCall(h2.calls(t), "update-ca-certificates") {
		t.Errorf("ok %v, want the CA gone and update-ca-certificates run:\n%s", ok, out)
	}
}
