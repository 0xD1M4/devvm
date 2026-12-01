package build

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strconv"

	"github.com/devvmhq/devvm/internal/safefile"
)

// The checks of each file a slim base's build gives back, before devvm
// keeps it: every one of them comes from the build VM, and Lima reads the
// disks as disk images at every start, so a disk with a header in its
// first 1024 bytes could lead Lima to read a file on this machine
// (design.md's "The disks Lima attaches"). Each check opens the file by
// devvm's own path, in a folder of its own, refusing anything but a
// regular file.

// headLen is how much of the start of a disk devvm hands Lima must be
// zero: where every format Lima's qcow2 reader and QEMU probe for puts its
// header. EROFS and ext4 on a whole disk leave it unused.
const headLen = 1024

// openRegular opens name, refusing anything but a regular file
// (safefile.ErrNotRegular): a link isn't followed, and a FIFO doesn't
// block.
func openRegular(name string) (*os.File, os.FileInfo, error) {
	f, err := safefile.Open(name, safefile.Opts{})
	if err != nil {
		return nil, nil, err
	}
	return f.File, f.Info, nil
}

// readHead reads the first n bytes of name, a regular file, and its size;
// fewer when it's shorter.
func readHead(name string, n int) ([]byte, int64, error) {
	f, fi, err := openRegular(name)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, n)
	got, err := io.ReadFull(f, b)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, 0, err
	}
	return b[:got], fi.Size(), nil
}

// zeroHead refuses a disk whose first headLen bytes aren't all zero.
func zeroHead(head []byte) error {
	if len(head) < headLen {
		return errors.New("shorter than a disk's header")
	}
	if !bytes.Equal(head[:headLen], make([]byte, headLen)) {
		return errors.New("its first " + strconv.Itoa(headLen) + " bytes aren't zero, where a disk image's header would be")
	}
	return nil
}

// checkErofs checks that name is a raw EROFS image labelled label, its
// first headLen bytes zero and its block count within the file.
func checkErofs(name, label string) error {
	head, size, err := readHead(name, headLen+128)
	if err != nil {
		return err
	}
	if err := zeroHead(head); err != nil {
		return err
	}
	if len(head) < headLen+128 {
		return errors.New("shorter than an EROFS superblock")
	}
	sb := head[headLen:]
	if binary.LittleEndian.Uint32(sb[0:4]) != 0xE0F5E1E2 {
		return errors.New("not an EROFS image")
	}
	bits := uint(sb[12])
	blocks := uint64(binary.LittleEndian.Uint32(sb[36:40]))
	if bits < 9 || bits > 16 || blocks == 0 || blocks<<bits > uint64(size) { //nolint:gosec // size is a file's, never negative
		return errors.New("its EROFS superblock doesn't fit the file")
	}
	if got := string(bytes.TrimRight(sb[64:80], "\x00")); got != label {
		return errors.New("its EROFS label is " + strconv.Quote(got) + ", not " + strconv.Quote(label))
	}
	return nil
}

// checkExt4 checks that name is a raw ext4 file system of exactly size
// bytes, on the whole file, labelled label, its first headLen bytes zero.
func checkExt4(name, label string, size int64) error {
	head, got, err := readHead(name, headLen+1024)
	if err != nil {
		return err
	}
	if err := zeroHead(head); err != nil {
		return err
	}
	if got != size {
		return errors.New("it's " + strconv.FormatInt(got, 10) + " bytes, not " + strconv.FormatInt(size, 10))
	}
	if len(head) < headLen+1024 {
		return errors.New("shorter than an ext4 superblock")
	}
	sb := head[headLen:]
	if binary.LittleEndian.Uint16(sb[0x38:0x3a]) != 0xEF53 {
		return errors.New("not an ext4 file system")
	}
	logBlock := binary.LittleEndian.Uint32(sb[0x18:0x1c])
	blocks := uint64(binary.LittleEndian.Uint32(sb[0x4:0x8]))
	if binary.LittleEndian.Uint32(sb[0x60:0x64])&0x80 != 0 { // 64bit: the count's high half
		blocks |= uint64(binary.LittleEndian.Uint32(sb[0x150:0x154])) << 32
	}
	// Divided, not shifted: a count with its high half set would wrap.
	shift := 10 + logBlock
	if logBlock > 6 || blocks != uint64(size)>>shift || uint64(size)&(1<<shift-1) != 0 { //nolint:gosec // size is checked positive above
		return errors.New("its file system isn't the whole file")
	}
	if l := string(bytes.TrimRight(sb[0x78:0x88], "\x00")); l != label {
		return errors.New("its ext4 label is " + strconv.Quote(l) + ", not " + strconv.Quote(label))
	}
	return nil
}

// compressed is each compressor's magic that Lima decompresses a kernel
// it finds it at the start of, on this machine, when it makes the VM.
func compressed() [][]byte {
	return [][]byte{
		{0x1f, 0x8b},                     // gzip
		{0x28, 0xb5, 0x2f, 0xfd},         // zstd
		{0xfd, '7', 'z', 'X', 'Z', 0x00}, // xz
		[]byte("BZh"),                    // bzip2
		{0x04, 0x22, 0x4d, 0x18},         // lz4
		{0x5d, 0x00, 0x00},               // lzma
	}
}

// checkKernel checks that name is a kernel Lima boots as it is for arch:
// arm64's uncompressed Image (MZ, and ARMd at 0x38) or amd64's bzImage
// (MZ, 0x55AA at 0x1fe and HdrS at 0x202), and not compressed.
func checkKernel(name, arch string) error {
	head, _, err := readHead(name, 0x240)
	if err != nil {
		return err
	}
	for _, m := range compressed() {
		if bytes.HasPrefix(head, m) {
			return errors.New("the kernel is compressed")
		}
	}
	ok := false
	switch arch {
	case "arm64":
		ok = len(head) >= 0x3c && string(head[:2]) == "MZ" && string(head[0x38:0x3c]) == "ARMd"
	case "amd64":
		ok = len(head) >= 0x206 && string(head[:2]) == "MZ" && head[0x1fe] == 0x55 && head[0x1ff] == 0xaa && string(head[0x202:0x206]) == "HdrS"
	}
	if !ok {
		return errors.New("not a kernel " + arch + " boots")
	}
	return nil
}

// checkInitrd checks that name is a gzip stream, as the initrd is.
func checkInitrd(name string) error {
	f, _, err := openRegular(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := gzip.NewReader(f); err != nil {
		return errors.New("the initrd isn't gzip")
	}
	return nil
}
