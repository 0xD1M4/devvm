package image

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"strings"
)

// Bundle is what a slim base's kernel bundle is made of, which its key
// hashes: the kernel's package version, the architecture, the snapshot
// its packages came from, busybox-static's version and the files of its
// recipe (BundleFiles). Its key is the first 12 hex digits of the SHA-256
// of its manifest, which assets/slim/bundle.sh writes the same way in the
// build VM, so devvm checks the key the build gives back by working it out
// again from its own copies of the files. The kernel isn't in any image's
// key, and an image's key isn't in the bundle's.
type Bundle struct {
	PackageVersion string // linux-image-unsigned's: 7.0.0-44.44
	Arch           string // arm64, amd64
	Snapshot       string // the snapshot's time: 20261128T000000Z
	Busybox        string // busybox-static's version
	Files          []BundleFile
}

// BundleFile is one of a bundle's recipe's files: its name in
// assets/slim/ and its content's SHA-256.
type BundleFile struct{ Name, Sum string }

// BundleFiles are the files of a kernel bundle's recipe, in assets/slim/:
// the script, the subset's list and the initrd's init and builder.
func BundleFiles() []string {
	return []string{"bundle.sh", "subset.txt", "initrd-init", "mkinitrd.sh"}
}

// NewBundle is a bundle of the kernel at version for arch, from the
// snapshot at its time, with busybox-static's version, with its recipe's
// files read from own (devvm's files).
func NewBundle(own fs.FS, version, arch, snapshot, busybox string) (Bundle, error) {
	b := Bundle{PackageVersion: version, Arch: arch, Snapshot: snapshot, Busybox: busybox}
	for _, name := range BundleFiles() {
		data, err := fs.ReadFile(own, "slim/"+name)
		if err != nil {
			return Bundle{}, fmt.Errorf("reading devvm's slim/%s: %w", name, err)
		}
		s := sha256.Sum256(data)
		b.Files = append(b.Files, BundleFile{Name: name, Sum: hex.EncodeToString(s[:])})
	}
	return b, nil
}

// Manifest is what the bundle's key hashes, a line each: its package
// version, architecture, snapshot and busybox-static's version, then
// "file NAME SHA256" for each of its recipe's files.
func (b Bundle) Manifest() string {
	var m strings.Builder
	m.WriteString("package-version " + b.PackageVersion + "\narch " + b.Arch + "\nsnapshot " + b.Snapshot +
		"\nbusybox-static " + b.Busybox + "\n")
	for _, f := range b.Files {
		m.WriteString("file " + f.Name + " " + f.Sum + "\n")
	}
	return m.String()
}

// Key is the bundle's key: the first 12 hex digits of its manifest's
// SHA-256, which names its folder (paths.Dirs' Kernel).
func (b Bundle) Key() string {
	s := sha256.Sum256([]byte(b.Manifest()))
	return hex.EncodeToString(s[:])[:keyLen]
}
