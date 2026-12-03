package settings

import (
	"errors"
	"testing"

	"github.com/devvmhq/devvm/internal/state"
)

// Downloading devvm's published base: on unless config.toml's
// base-download is false, which must be true or false.
func TestBaseDownload(t *testing.T) {
	d := testDirs(t)
	for config, want := range map[string]bool{
		"":                        true,
		"base-download = true\n":  true,
		"base-download = false\n": false,
	} {
		write(t, d.ConfigFile(), config)
		if on, err := BaseDownload(d); err != nil || on != want {
			t.Errorf("%q: %v, %v; want %v", config, on, err, want)
		}
	}
	write(t, d.ConfigFile(), "# off\nbase-download = \"no\"\n")
	_, err := BaseDownload(d)
	if c, ok := errors.AsType[*state.CorruptError](err); !ok || c.Line != 2 {
		t.Errorf("a string: %v", err)
	}
}
