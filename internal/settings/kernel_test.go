package settings

import (
	"errors"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/state"
)

// config.toml's kernel-modules: subset or full, the subset when it sets
// none; anything else is refused at its line.
func TestKernelModules(t *testing.T) {
	d := testDirs(t)
	if m, err := KernelModules(d); err != nil || m != ModulesSubset {
		t.Fatalf("no config.toml: %q, %v", m, err)
	}
	for _, good := range []string{ModulesSubset, ModulesFull} {
		write(t, d.ConfigFile(), "kernel-modules = \""+good+"\"\n")
		if m, err := KernelModules(d); err != nil || m != good {
			t.Errorf("%s: %q, %v", good, m, err)
		}
	}
	for _, bad := range []string{`"all"`, `"Full"`, `""`, `true`} {
		write(t, d.ConfigFile(), "# the modules\nkernel-modules = "+bad+"\n")
		_, err := KernelModules(d)
		var c *state.CorruptError
		if !errors.As(err, &c) || c.Line != 2 || !strings.Contains(c.Error(), "config.toml:2") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
