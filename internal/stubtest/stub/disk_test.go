package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// limactl disk: import copies a file (its mode kept on macOS) and fails
// on a name that's there or with disk-import-fails; list --json lists
// the disks; delete skips one an instance names without --force, and a
// missing one, and fails with disk-delete-fails; unlock does nothing.
func TestStubDisk(t *testing.T) {
	s := newSandbox(t)
	src := filepath.Join(s.dir, "src.raw")
	if err := os.WriteFile(src, []byte("disk"), 0o444); err != nil { //nolint:gosec // read-only, as devvm keeps a slim base's files
		t.Fatal(err)
	}
	data := func(n string) string { return filepath.Join(s.dir, "lima", "_disks", n, "datadisk") }
	s.ok("", "limactl", "disk", "import", "--tty=false", "named", src)
	s.ok("", "limactl", "disk", "import", "--tty=false", "loose", src)
	s.fails(1, "limactl", "disk", "import", "--tty=false", "loose", src)
	s.touch("disk-import-fails")
	s.fails(1, "limactl", "disk", "import", "--tty=false", "other", src)
	s.rm("disk-import-fails")
	fi, err := os.Stat(data("named"))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[bool]os.FileMode{true: 0o444, false: 0o644}[runtime.GOOS == "darwin"]; fi.Mode().Perm() != want {
		t.Errorf("mode %v, want %v", fi.Mode().Perm(), want)
	}
	if out := s.ok("", "limactl", "disk", "list", "--json"); strings.Count(out, `"name"`) != 2 || !strings.Contains(out, `"name":"loose","size":4`) {
		t.Errorf("list: %s", out)
	}
	s.ok("", "limactl", "create", "--tty=false", "--name=vm", "--set", `.additionalDisks = [{"name":"named"}]`)
	s.ok("", "limactl", "disk", "unlock", "--tty=false", "named")
	s.touch("disk-delete-fails")
	s.fails(1, "limactl", "disk", "delete", "--tty=false", "--force", "loose")
	s.rm("disk-delete-fails")
	s.ok("", "limactl", "disk", "delete", "--tty=false", "named", "loose", "gone")
	if _, err := os.Stat(data("named")); err != nil {
		t.Errorf("a named disk without --force: %v", err)
	}
	if _, err := os.Stat(data("loose")); err == nil {
		t.Error("loose is still there")
	}
	s.ok("", "limactl", "disk", "delete", "--tty=false", "--force", "named")
	if _, err := os.Stat(data("named")); err == nil {
		t.Error("--force left named")
	}
}

// A slim base's instance gets its template's head as its disk, a clone a
// copy of its source's, and qemu-img info says raw for it; stop-fails
// fails a stop without --force alone.
func TestStubSlimDisks(t *testing.T) {
	s := newSandbox(t)
	tpl := filepath.Join(s.dir, "template.raw")
	if err := os.WriteFile(tpl, make([]byte, 128<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	images := `.images = [{"location":"` + tpl + `","kernel":{"location":"/k","cmdline":"quiet devvm.base=0123456789ab"}}]`
	s.ok("", "limactl", "create", "--tty=false", "--name=img", "--set", images, "-")
	s.ok("", "limactl", "clone", "--tty=false", "img", "vm")
	disk := filepath.Join(s.dir, "lima", "vm", "disk")
	if fi, err := os.Stat(disk); err != nil || fi.Size() != 64<<10 {
		t.Fatalf("the clone's disk: %v", err)
	}
	if out := s.ok("", "qemu-img", "info", "-U", "--output=json", disk); out != `{"format":"raw"}`+"\n" {
		t.Errorf("info: %s", out)
	}
	s.ok("", "limactl", "create", "--tty=false", "--name=legacy", "--set", `.images = [{"location":"`+tpl+`"}]`, "-")
	if _, err := os.Stat(filepath.Join(s.dir, "lima", "legacy", "disk")); err == nil {
		t.Error("a legacy instance got a disk")
	}
	s.touch("stop-fails")
	s.fails(1, "limactl", "stop", "vm")
	s.ok("", "limactl", "stop", "--force", "vm")
}
