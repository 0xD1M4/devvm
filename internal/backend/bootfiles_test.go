package backend

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testKernel is the start of a kernel Lima boots for arch: arm64's Image
// or amd64's bzImage.
func testKernel(arch string) []byte {
	b := make([]byte, 0x240)
	copy(b, "MZ")
	if arch == "arm64" {
		copy(b[0x38:], "ARMd")
	} else {
		b[0x1fe], b[0x1ff] = 0x55, 0xaa
		copy(b[0x202:], "HdrS")
	}
	return b
}

// A kernel is one Lima boots for the architecture, uncompressed, and a
// regular file; an initrd is gzip.
func TestBootFileChecks(t *testing.T) {
	dir := t.TempDir()
	at := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, c := range map[string]struct {
		data []byte
		arch string
		ok   bool
	}{
		"arm64":           {testKernel("arm64"), "arm64", true},
		"amd64":           {testKernel("amd64"), "amd64", true},
		"arm64 on amd64":  {testKernel("arm64"), "amd64", false},
		"amd64 on arm64":  {testKernel("amd64"), "arm64", false},
		"zstd":            {append([]byte{0x28, 0xb5, 0x2f, 0xfd}, testKernel("arm64")...), "arm64", false},
		"xz":              {append([]byte("\xfd7zXZ\x00"), testKernel("arm64")...), "arm64", false},
		"bzip2":           {append([]byte("BZh9"), testKernel("amd64")...), "amd64", false},
		"short":           {[]byte("MZ"), "arm64", false},
		"empty":           {nil, "arm64", false},
		"an architecture": {testKernel("arm64"), "riscv64", false},
	} {
		if err := CheckKernel(at(strings.ReplaceAll(name, " ", "-"), c.data), c.arch); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	good := at("good", testKernel("arm64"))
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckKernel(link, "arm64"); err == nil {
		t.Error("took a link")
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := CheckInitrd(at("initrd", gz.Bytes())); err != nil {
		t.Errorf("a gzip initrd: %v", err)
	}
	if err := CheckInitrd(at("cpio", []byte("070701"))); err == nil {
		t.Error("took a cpio initrd")
	}
	if err := CheckInitrd(filepath.Join(dir, "missing")); err == nil {
		t.Error("took a missing initrd")
	}
}
