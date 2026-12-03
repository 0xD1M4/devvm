package build

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/devvmhq/devvm/internal/backend"
)

// The checks of each file a slim base's build gives back, before devvm
// keeps it: every one of them comes from the build VM, and Lima reads the
// disks as disk images at every start, so a disk with a header in its
// first 1024 bytes could lead Lima to read a file on this machine
// (design.md's "The disks Lima attaches"). Each check opens the file by
// devvm's own path, in a folder of its own, refusing anything but a
// regular file.

// checkErofs checks that name is a raw EROFS image labelled label, its
// first backend.DiskHeadLen bytes zero and its block count within the
// file, with the UUID uuid unless that's nil (image.SeedUUID's: a
// download's, which names the key it's for).
func checkErofs(name, label string, uuid []byte) error {
	head, size, err := backend.ReadHead(name, backend.DiskHeadLen+128)
	if err != nil {
		return err
	}
	if err := backend.ZeroHead(head); err != nil {
		return err
	}
	if len(head) < backend.DiskHeadLen+128 {
		return errors.New("shorter than an EROFS superblock")
	}
	sb := head[backend.DiskHeadLen:]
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
	return checkUUID(sb[48:64], uuid)
}

// checkUUID checks that got, a file system's UUID, is want, unless want
// is nil.
func checkUUID(got, want []byte) error {
	if want != nil && !bytes.Equal(got, want) {
		return errors.New("its UUID is " + hex.EncodeToString(got) + ", not " + hex.EncodeToString(want) + ", its key's")
	}
	return nil
}

// checkExt4 checks that name is a raw ext4 file system of exactly size
// bytes, on the whole file, labelled label, its first backend.DiskHeadLen
// bytes zero, with the UUID uuid unless that's nil.
func checkExt4(name, label string, size int64, uuid []byte) error {
	head, got, err := backend.ReadHead(name, backend.DiskHeadLen+1024)
	if err != nil {
		return err
	}
	if err := backend.ZeroHead(head); err != nil {
		return err
	}
	if got != size {
		return errors.New("it's " + strconv.FormatInt(got, 10) + " bytes, not " + strconv.FormatInt(size, 10))
	}
	if len(head) < backend.DiskHeadLen+1024 {
		return errors.New("shorter than an ext4 superblock")
	}
	sb := head[backend.DiskHeadLen:]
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
	return checkUUID(sb[0x68:0x78], uuid)
}
