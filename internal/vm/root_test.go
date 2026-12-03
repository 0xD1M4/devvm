package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim VM's start checks base's root against the one it was made on: the
// same bytes start, other bytes are refused, naming the VM, and a base
// whose record is missing or damaged isn't checked, so the start's checks
// of base's files go on and name what's wrong.
func TestOnItsRoot(t *testing.T) {
	const key = "0123456789ab"
	made, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	vm := vmname.VM("devvm-app-0123456789abcd")
	cases := []struct {
		name   string
		record func(t *testing.T, d paths.Dirs)
		want   string
	}{
		{"the same bytes", func(t *testing.T, d paths.Dirs) { writeBase(t, d, key, made) }, ""},
		{"other bytes", func(t *testing.T, d paths.Dirs) { writeBase(t, d, key, other) }, "slim_vm_root_changed vm=" + string(vm)},
		{"a record keeping none", func(t *testing.T, d paths.Dirs) { writeBase(t, d, key, "") }, ""},
		{"no record", func(*testing.T, paths.Dirs) {}, ""},
		{"a damaged record", func(t *testing.T, d paths.Dirs) {
			if err := os.MkdirAll(d.Image(key), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(d.ImageRecord(key), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			d := paths.Dirs{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config")}
			c.record(t, d)
			st := &state.VM{Layout: state.SlimLayout, Chain: "base=" + key}
			if err := state.SetSection(st, rootSection, rootInVM{SHA256: made}); err != nil {
				t.Fatal(err)
			}
			if got := msg.NamesOf(onItsRoot(d, vm, st)); got != c.want {
				t.Errorf("onItsRoot: %q, want %q", got, c.want)
			}
		})
	}
}

// writeBase writes the record of a slim base keyed key whose root's
// SHA-256 is sum.
func writeBase(t *testing.T, d paths.Dirs, key, sum string) {
	t.Helper()
	rec := state.Image{Name: "base", Chain: "base=" + key, Layout: state.SlimLayout, Libc: "gnu", RootSHA256: sum}
	if err := state.WriteImage(d, key, rec); err != nil {
		t.Fatal(err)
	}
}
