package platform

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A clone or copy has src's bytes and the mode asked for, and leaves src
// as it was when it's written; dst mustn't exist, and a link at src isn't
// followed.
func TestCloneFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	data := bytes.Repeat([]byte("kernel"), 50000)
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CloneFile(src, dst, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst) //nolint:gosec // the test's own file
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the clone: %v", err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("its mode: %v %v", fi.Mode(), err)
	}
	if err := os.WriteFile(dst, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(src); !bytes.Equal(got, data) { //nolint:gosec // the test's own file
		t.Error("writing the clone changed its source")
	}
	if err := CloneFile(src, dst, 0o644); err == nil {
		t.Error("replaced a file")
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if err := CloneFile(link, filepath.Join(dir, "through"), 0o644); err == nil {
		t.Error("followed a link")
	}
	if err := copyFile(link, filepath.Join(dir, "copied"), 0o644); err == nil {
		t.Error("copied through a link")
	}
	if err := copyFile(src, filepath.Join(dir, "copied"), 0o600); err != nil {
		t.Errorf("a copy: %v", err)
	}
}
