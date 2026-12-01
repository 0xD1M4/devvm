package backend

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/safefile"
)

// A disk's head is refused unless its first DiskHeadLen bytes are there
// and zero.
func TestZeroHead(t *testing.T) {
	head := make([]byte, DiskHeadLen+8)
	if err := ZeroHead(head); err != nil {
		t.Errorf("zero: %v", err)
	}
	if err := ZeroHead(head[:DiskHeadLen-1]); err == nil {
		t.Error("short")
	}
	head[DiskHeadLen-1] = 1
	if err := ZeroHead(head); err == nil {
		t.Error("a byte within the head")
	}
	head[DiskHeadLen-1], head[DiskHeadLen] = 0, 1
	if err := ZeroHead(head); err != nil {
		t.Errorf("a byte past the head: %v", err)
	}
}

// ReadHead reads up to n bytes of a regular file and its size, and
// refuses a link and a FIFO.
func TestReadHead(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "disk")
	if err := os.WriteFile(f, []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, size, err := ReadHead(f, 4); err != nil || string(b) != "abcd" || size != 6 {
		t.Errorf("ReadHead = %q, %d, %v", b, size, err)
	}
	if b, _, err := ReadHead(f, 64); err != nil || string(b) != "abcdef" {
		t.Errorf("past the end: %q, %v", b, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(f, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadHead(link, 4); !errors.Is(err, safefile.ErrNotRegular) {
		t.Errorf("a link: %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadHead(fifo, 4); !errors.Is(err, safefile.ErrNotRegular) {
		t.Errorf("a FIFO: %v", err)
	}
	if _, _, err := ReadHead(filepath.Join(dir, "gone"), 4); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}
