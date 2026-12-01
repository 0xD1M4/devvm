package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/msg"
)

// Each check refuses what isn't a regular file, a link to a good one
// included, and a FIFO, without blocking on it: one that blocks fails
// after a deadline, and is let go by a writer opening the FIFO.
func TestSlimChecksRefuseOtherKinds(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "root.erofs")
	write(t, good, string(buildtest.Erofs("devvm-root", 4)))
	if err := checkErofs(good, "devvm-root"); err != nil {
		t.Fatalf("a good image: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, fifo, dir} {
		for name, check := range map[string]func(string) error{
			"erofs":  func(p string) error { return checkErofs(p, "devvm-root") },
			"ext4":   func(p string) error { return checkExt4(p, "devvm-disk", 4096) },
			"kernel": func(p string) error { return checkKernel(p, "arm64") },
			"initrd": checkInitrd,
		} {
			done := make(chan error, 1)
			go func() { done <- check(p) }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s took %s", name, filepath.Base(p))
				}
			case <-time.After(5 * time.Second):
				t.Errorf("%s blocked on %s", name, filepath.Base(p))
				unblock(t, fifo, done)
			}
		}
	}
}

// unblock lets go a check blocked on the FIFO at fifo, then waits for its
// end on done: a writer, which O_RDWR opens without blocking, ends the
// check's wait to open it, and closing it ends a read with nothing.
func unblock(t *testing.T, fifo string, done <-chan error) {
	t.Helper()
	w, err := os.OpenFile(fifo, os.O_RDWR, 0) //nolint:gosec // G304: the test's own FIFO
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		_ = w.Close()
		t.Logf("let go, it returned %v", err)
		return
	case <-time.After(time.Second): // opened, now reading
	}
	_ = w.Close()
	select {
	case err := <-done:
		t.Logf("let go, it returned %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("still blocked")
	}
}

// Each disk's check, against what it refuses.
func TestSlimDiskChecks(t *testing.T) {
	dir := t.TempDir()
	at := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		write(t, p, string(b))
		return p
	}
	header := func(b []byte, h string) []byte { b = slices.Clone(b); copy(b, h); return b }
	erofs := buildtest.Erofs("devvm-mods", 2)
	for name, c := range map[string]struct {
		data []byte
		want string // in the error; "" for none
	}{
		"good":            {erofs, ""},
		"qcow2":           {header(erofs, "QFI\xfb"), "first 1024"},
		"VHD":             {header(erofs, "conectix"), "first 1024"},
		"VMDK":            {header(erofs, "KDMV"), "first 1024"},
		"a byte at 1023":  {func() []byte { b := slices.Clone(erofs); b[1023] = 1; return b }(), "first 1024"},
		"short":           {erofs[:1000], "shorter"},
		"too few bytes":   {erofs[:4096], "doesn't fit"},
		"another label":   {buildtest.Erofs("devvm-root", 2), "label"},
		"not EROFS":       {make([]byte, 8192), "not an EROFS"},
		"a block size of": {func() []byte { b := slices.Clone(erofs); b[1024+12] = 30; return b }(), "doesn't fit"},
	} {
		err := checkErofs(at(strings.ReplaceAll(name, " ", "-"), c.data), "devvm-mods")
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("EROFS, %s: %v, want %q", name, err, c.want)
		}
	}
	tpl := template(1 << 20)
	// A count that would wrap when shifted: 2^48 more blocks of 64 KiB.
	wraps := slices.Clone(tpl)
	copy(wraps[1024:], buildtest.Ext4Super("devvm-disk", 1<<20))
	wraps[1024+0x18] = 6                                // 64 KiB blocks
	binary.LittleEndian.PutUint32(wraps[1024+0x4:], 16) // 16 of them: 1 MiB
	wraps[1024+0x60] |= 0x80
	binary.LittleEndian.PutUint32(wraps[1024+0x150:], 1<<16)
	sixtyFour := slices.Clone(tpl)
	sixtyFour[1024+0x60] |= 0x80 // 64bit, with a high half of 1
	sixtyFour[1024+0x150] = 1
	for name, c := range map[string]struct {
		data []byte
		want string
	}{
		"good":                 {tpl, ""},
		"qcow2 with a backing": {header(tpl, "QFI\xfb\x00\x00\x00\x03\x00\x00\x00\x00\x00\x00\x00\x68"), "first 1024"},
		"another size":         {tpl[:1<<19], "bytes, not"},
		"a file system short": {func() []byte {
			b := slices.Clone(tpl)
			copy(b[1024:], buildtest.Ext4Super("devvm-disk", 1<<19))
			return b
		}(), "whole file"},
		"64bit, larger":   {sixtyFour, "whole file"},
		"64bit, wrapping": {wraps, "whole file"},
		"another label":   {func() []byte { b := slices.Clone(tpl); copy(b[1024+0x78:], "other\x00"); return b }(), "label"},
		"not ext4":        {make([]byte, 1<<20), "not an ext4"},
	} {
		err := checkExt4(at(strings.ReplaceAll(name, " ", "-"), c.data), "devvm-disk", 1<<20)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("ext4, %s: %v, want %q", name, err, c.want)
		}
	}
}

// A kernel is one Lima boots for the architecture, uncompressed; an
// initrd is gzip.
func TestSlimKernelChecks(t *testing.T) {
	dir := t.TempDir()
	at := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		write(t, p, string(b))
		return p
	}
	for name, c := range map[string]struct {
		data []byte
		arch string
		ok   bool
	}{
		"arm64":           {buildtest.Kernel("arm64"), "arm64", true},
		"amd64":           {buildtest.Kernel("amd64"), "amd64", true},
		"arm64 on amd64":  {buildtest.Kernel("arm64"), "amd64", false},
		"amd64 on arm64":  {buildtest.Kernel("amd64"), "arm64", false},
		"zstd":            {append([]byte{0x28, 0xb5, 0x2f, 0xfd}, buildtest.Kernel("arm64")...), "arm64", false},
		"xz":              {append([]byte("\xfd7zXZ\x00"), buildtest.Kernel("arm64")...), "arm64", false},
		"bzip2":           {append([]byte("BZh9"), buildtest.Kernel("amd64")...), "amd64", false},
		"short":           {[]byte("MZ"), "arm64", false},
		"an architecture": {buildtest.Kernel("arm64"), "riscv64", false},
	} {
		if err := checkKernel(at(strings.ReplaceAll(name, " ", "-"), c.data), c.arch); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkInitrd(at("initrd", gz.Bytes())); err != nil {
		t.Errorf("a gzip initrd: %v", err)
	}
	if err := checkInitrd(at("cpio", []byte("070701"))); err == nil {
		t.Error("took a cpio initrd")
	}
}

// What a build gives back is refused when an entry is a link or a FIFO.
func TestSlimRefusesLinksInTheStream(t *testing.T) {
	for _, typ := range []byte{tar.TypeSymlink, tar.TypeLink, tar.TypeFifo, tar.TypeChar} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{Name: "./kernel", Typeflag: typ, Linkname: "/etc/passwd"}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		s := &slimTake{templateSize: 1 << 20}
		if err := s.read(&buf, dir); msg.IDOf(err) != "slim_refused" || !strings.Contains(msg.NamesOf(err), "not a file") {
			t.Errorf("type %c: %v", typ, err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("type %c: wrote %v", typ, entries)
		}
	}
}

// A file twice in the stream, or one cut short, is refused as such.
func TestSlimRefusesTwiceAndShort(t *testing.T) {
	var twice bytes.Buffer
	tw := tar.NewWriter(&twice)
	for range 2 {
		if err := tw.WriteHeader(&tar.Header{Name: "./kernel", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("k")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var short bytes.Buffer
	tw = tar.NewWriter(&short)
	if err := tw.WriteHeader(&tar.Header{Name: "./kernel", Typeflag: tar.TypeReg, Size: 4096, Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("only this")); err != nil {
		t.Fatal(err)
	}
	cut := short.Bytes()[:512+len("only this")]
	for name, c := range map[string]struct {
		stream []byte
		want   string
	}{
		"twice": {twice.Bytes(), "twice: kernel"},
		"short": {cut, "kernel is cut short"},
	} {
		s := &slimTake{templateSize: 1 << 20}
		if err := s.read(bytes.NewReader(c.stream), t.TempDir()); msg.IDOf(err) != "slim_refused" || !strings.Contains(msg.NamesOf(err), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A stream of endless folder entries is refused once it has more entries
// than a build gives back.
func TestSlimRefusesEndlessEntries(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for range 100 {
		if err := tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	s := &slimTake{templateSize: 1 << 20}
	if err := s.read(&buf, t.TempDir()); msg.IDOf(err) != "slim_refused" || !strings.Contains(msg.NamesOf(err), "entries") {
		t.Errorf("got %v", err)
	}
}

// writeSparse writes what it reads, zeros and all, at the size read, and
// refuses more than its cap.
func TestWriteSparse(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 300<<10)
	copy(data[70<<10:], "data")
	copy(data[len(data)-3:], "end")
	p := filepath.Join(dir, "f")
	if err := writeSparse(p, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p) //nolint:gosec // the test's own
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("read back %d bytes, %v", len(got), err)
	}
	zeros := filepath.Join(dir, "zeros")
	if err := writeSparse(zeros, bytes.NewReader(make([]byte, 1<<20)), 1<<20); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(zeros); err != nil || fi.Size() != 1<<20 {
		t.Errorf("zeros: %v, %v", fi, err)
	}
	if err := writeSparse(filepath.Join(dir, "big"), bytes.NewReader(data), 1<<10); msg.IDOf(err) != "slim_refused" {
		t.Errorf("over its cap: %v", err)
	}
}
