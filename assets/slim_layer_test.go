package assets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// layerHarness is a slim layer's build VM after a clean layer's script:
// its kernel's modules folder, every file of it as old as the modules
// image's, and the shim's mark of this boot; fake uname and dpkg-query
// (installed answers dpkg-query's linux-* packages, one a line).
func layerHarness(t *testing.T, installed string) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "find")
	h.fake(t, "uname", "echo 7.0.0-44-generic")
	h.fake(t, "dpkg-query", "printf '%s' "+shellQuote(installed))
	mods := "usr/lib/modules/7.0.0-44-generic/"
	for _, f := range []string{"devvm/release", "kernel/net/wireguard/wireguard.ko", "modules.dep"} {
		h.put(t, mods+f, "x\n")
	}
	old := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for _, f := range []string{"devvm/release", "devvm", "kernel/net/wireguard/wireguard.ko", "kernel/net/wireguard", "kernel/net", "kernel", "modules.dep"} {
		must(t, os.Chtimes(filepath.Join(h.root, mods+f), old, old))
	}
	h.put(t, mods+".devvm-kmod-new", "")
	must(t, os.MkdirAll(filepath.Join(h.root, "var/lib/dkms"), 0o750))
	h.put(t, "var/lib/dkms/dkms_dbversion", "3.0\n")
	return h
}

// A slim layer that left nothing of the kernel's passes the check, the
// dkms package's own files and a package that isn't installed included;
// one that wrote under the kernel's modules folder, made another kernel's,
// registered a module with DKMS or installed a kernel's package is
// refused with 77, naming each.
func TestLayerCheck(t *testing.T) {
	const mods = "usr/lib/modules/"
	for name, c := range map[string]struct {
		installed string
		change    func(h *slimHarness)
		says      string // "" for a pass
	}{
		"clean":                {"linux-headers-generic not-installed\n", func(*slimHarness) {}, ""},
		"a DKMS module":        {"", func(h *slimHarness) { h.put(t, mods+"7.0.0-44-generic/updates/dkms/hello.ko", "") }, "/usr/lib/modules/7.0.0-44-generic/updates/dkms/hello.ko"},
		"depmod":               {"", func(h *slimHarness) { h.put(t, mods+"7.0.0-44-generic/modules.dep", "y\n") }, "/usr/lib/modules/7.0.0-44-generic/modules.dep"},
		"another kernel's":     {"", func(h *slimHarness) { h.put(t, mods+"7.0.0-45-generic/modules.dep", "") }, "/usr/lib/modules/7.0.0-45-generic, another kernel's modules"},
		"registered with DKMS": {"", func(h *slimHarness) { h.put(t, "var/lib/dkms/hello/1.0/source/dkms.conf", "") }, "/var/lib/dkms/hello, a module registered with DKMS"},
		"a headers package":    {"linux-headers-7.0.0-44-generic installed\n", func(*slimHarness) {}, "the package linux-headers-7.0.0-44-generic"},
	} {
		t.Run(name, func(t *testing.T) {
			h := layerHarness(t, c.installed)
			c.change(h)
			out, code := h.exit(t, slimBash(t), "layer-check.sh")
			switch {
			case c.says == "" && code != 0:
				t.Errorf("refused a clean layer: %d: %s", code, out)
			case c.says != "" && (code != 77 || !strings.Contains(out, "devvm-layer-check: the layer left "+c.says+"\n")):
				t.Errorf("exit %d, want 77 naming %q: %s", code, c.says, out)
			}
		})
	}
}
