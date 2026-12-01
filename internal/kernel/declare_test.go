package kernel

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
)

// A layer's devvm-kernel lines name its options, in order, each once;
// any other comment is the script's own. A line that names none, or a
// word that isn't an option, is refused with its number, and so are more
// than 64 options.
func TestDeclarations(t *testing.T) {
	script := "#!/bin/bash\n# devvm-kernel: CONFIG_WIREGUARD CONFIG_IP_VS\n# devvm: not a declaration\n" +
		"set -e\n  # devvm-kernel: CONFIG_NOT_AT_THE_START\n# devvm-kernel:  CONFIG_TUN CONFIG_WIREGUARD \t\n"
	got, err := Declarations([]byte(script))
	if want := []string{"CONFIG_WIREGUARD", "CONFIG_IP_VS", "CONFIG_TUN"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Declarations = %q, %v; want %q", got, err, want)
	}
	if got, err := Declarations([]byte("#!/bin/sh\napt-get install -y wireguard\n")); err != nil || got != nil {
		t.Errorf("none: %q, %v", got, err)
	}
	many := "# devvm-kernel:"
	for i := range 65 {
		many += " CONFIG_X" + strings.Repeat("A", i+1)
	}
	for name, c := range map[string]struct {
		script string
		line   int
	}{
		"empty":       {"#!/bin/sh\n# devvm-kernel:\n", 2},
		"lower case":  {"# devvm-kernel: CONFIG_wireguard\n", 1},
		"not CONFIG_": {"x\ny\n# devvm-kernel: WIREGUARD\n", 3},
		"a path":      {"# devvm-kernel: CONFIG_A ../x\n", 1},
		"=y":          {"# devvm-kernel: CONFIG_A=y\n", 1},
		"too many":    {many + "\n", 1},
	} {
		_, err := Declarations([]byte(c.script))
		var d *DeclarationError
		if !errors.As(err, &d) || d.Line != c.line {
			t.Errorf("%s: %v, want line %d", name, err, c.line)
		}
	}
}

// A bundle's features are its config's options at y or m and its map's
// modules: an option at y needs nothing, one whose modules are in the
// subset nothing more, and one with a module outside it, or none the map
// names, the full set; one the config lacks or sets to n is missing.
func TestFeaturesNeed(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	key := "0123456789ab"
	if err := os.MkdirAll(d.Kernel(key), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "CONFIG_TUN=y\nCONFIG_WIREGUARD=m\nCONFIG_SND_DUMMY=m\nCONFIG_TWO=m\nCONFIG_NOMAP=m\n# CONFIG_BTRFS is not set\nCONFIG_OFF=n\n"
	mods := "CONFIG_WIREGUARD wireguard subset\nCONFIG_SND_DUMMY snd-dummy full\nCONFIG_TWO a subset\nCONFIG_TWO b full\nnot a line\n"
	for name, data := range map[string]string{paths.KernelConfigFile: config, paths.KernelMapFile: mods} {
		if err := os.WriteFile(d.KernelFile(key, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := ReadFeatures(d, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		opts    []string
		missing string
		full    bool
	}{
		{nil, "", false},
		{[]string{"CONFIG_TUN", "CONFIG_WIREGUARD"}, "", false},
		{[]string{"CONFIG_WIREGUARD", "CONFIG_SND_DUMMY"}, "", true},
		{[]string{"CONFIG_TWO"}, "", true},
		{[]string{"CONFIG_NOMAP"}, "", true},
		{[]string{"CONFIG_TUN", "CONFIG_BTRFS"}, "CONFIG_BTRFS", false},
		{[]string{"CONFIG_OFF"}, "CONFIG_OFF", false},
	} {
		missing, full := f.Need(c.opts)
		if missing != c.missing || full != c.full {
			t.Errorf("Need(%q) = %q, %v; want %q, %v", c.opts, missing, full, c.missing, c.full)
		}
	}
	// A map whose lines have no set: none in the subset.
	if err := os.WriteFile(d.KernelFile(key, paths.KernelMapFile), []byte("CONFIG_WIREGUARD wireguard\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := ReadFeatures(d, key); err != nil {
		t.Fatal(err)
	} else if _, full := f.Need([]string{"CONFIG_WIREGUARD"}); !full {
		t.Error("an old map's module is in the subset")
	}
	// Over its cap, or gone: refused.
	if err := os.WriteFile(d.KernelFile(key, paths.KernelConfigFile), []byte(strings.Repeat("#\n", featuresMax)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFeatures(d, key); err == nil {
		t.Error("read a config over its cap")
	}
	if _, err := ReadFeatures(d, "cccccccccccc"); err == nil {
		t.Error("read a bundle that isn't there")
	}
}
