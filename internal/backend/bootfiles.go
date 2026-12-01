package backend

import (
	"bytes"
	"compress/gzip"
	"errors"

	"github.com/devvmhq/devvm/internal/safefile"
)

// The kernel and initrd a slim VM boots, which a backend boots directly:
// checked when a build gives them back, and again each time a backend
// puts them where it boots them, so what isn't a kernel and initrd Lima
// boots as they are never boots. Their headers are checked, not every
// byte: a file damaged past them boots and fails, and the start falls
// back to the kernel the VM had when the boot writes why on its console
// or hangs until the wait for ssh ends; one that dies before it writes
// anything fails its start as any start fails, with no fallback.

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

// CheckKernel checks that path, a regular file that isn't a link, is a
// kernel Lima boots as it is for arch: arm64's uncompressed Image (MZ,
// and ARMd at 0x38) or amd64's bzImage (MZ, 0x55AA at 0x1fe and HdrS at
// 0x202), and not compressed.
func CheckKernel(path, arch string) error {
	head, _, err := ReadHead(path, 0x240)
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

// CheckDiskSource checks that path, a file a slim VM's disk is made from
// (base's root, a kernel bundle's modules image), is a regular file, not
// a link, whose first bytes are zero (ZeroHead), as its build checked it:
// so a header a backend would read never comes from it. A missing one is
// an error that matches fs.ErrNotExist.
func CheckDiskSource(path string) error {
	head, _, err := ReadHead(path, DiskHeadLen)
	if err != nil {
		return err
	}
	return ZeroHead(head)
}

// CheckInitrd checks that path, a regular file that isn't a link, is a
// gzip stream, as the initrd is.
func CheckInitrd(path string) error {
	f, err := safefile.Open(path, safefile.Opts{})
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := gzip.NewReader(f); err != nil {
		return errors.New("the initrd isn't gzip")
	}
	return nil
}
