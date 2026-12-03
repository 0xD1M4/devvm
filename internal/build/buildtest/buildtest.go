// Package buildtest makes what a slim base's build is given and gives
// back, for the tests of what checks it: a snapshot of a made-up Ubuntu
// archive, signed by a test key standing in for Ubuntu's archive key, the
// packages a recording gives back from it, and the files of build.sh out.
// internal/build's tests use it, and the CLI tests' stubs.
package buildtest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// Slim is a made-up slim base's build: its archive key, the build VM's
// architecture, the snapshot's time, devvm's files (for the bundle's key)
// and the template's size.
type Slim struct {
	Key          ubuntutest.Key
	Arch, At     string
	Assets       fs.FS
	TemplateSize int64
}

// The kernel the made-up archive has.
const (
	Release        = "7.0.0-44-generic"
	PackageVersion = "7.0.0-44.44"
	Busybox        = "1:1.37.0-7ubuntu1"
)

// deb is one of the archive's packages, its file made up.
type deb struct{ name, version string }

func (d deb) file() []byte { return []byte("a made-up package: " + d.name + " " + d.version + "\n") }

func (d deb) sum() string {
	s := sha256.Sum256(d.file())
	return hex.EncodeToString(s[:])
}

func (s Slim) entry(d deb) string {
	return "Package: " + d.name + "\nArchitecture: " + s.Arch + "\nVersion: " + d.version + "\nFilename: pool/main/" +
		d.name + ".deb\nSize: " + strconv.Itoa(len(d.file())) + "\nSHA256: " + d.sum() + "\n"
}

// debs are the packages a recording gives back: linux-image-generic, the
// kernel's and busybox-static, the six the bundle is made of, and a
// package of the root's.
func debs() []deb {
	return []deb{
		{"linux-image-generic", PackageVersion},
		{"linux-image-unsigned-" + Release, PackageVersion},
		{"linux-modules-" + Release, PackageVersion},
		{"linux-headers-" + Release, PackageVersion},
		{"linux-headers-7.0.0-44", PackageVersion},
		{"busybox-static", Busybox},
		{"git", "1:2.51.0-1ubuntu1"},
	}
}

// when is the snapshot's time.
func (s Slim) when() time.Time {
	t, err := ubuntu.ParseSnapshotTime(s.At)
	if err != nil {
		panic(err)
	}
	return t
}

// lists is each suite's one package list: -updates' has every package,
// the others one older git each.
func (s Slim) lists() map[string][]byte {
	var updates bytes.Buffer
	for _, d := range debs() {
		updates.WriteString(s.entry(d) + "\n")
	}
	old := []byte(s.entry(deb{"git", "1:2.50.0-1"}) + "\n")
	return map[string][]byte{ubuntu.Series: old, ubuntu.Series + "-updates": updates.Bytes(), ubuntu.Series + "-security": old}
}

// List is the path of the one package list each suite has, under its
// suite's folder.
func (s Slim) List() string { return "main/binary-" + s.Arch + "/Packages" }

// ListGz is suite's package list in gzip, as the archive serves it, the
// same bytes each time.
func (s Slim) ListGz(suite string) []byte {
	b, err := gz(s.lists()[suite])
	if err != nil {
		panic(err)
	}
	return b
}

// inRelease is suite's InRelease, dated as the snapshot's must be, naming
// its list and the list's gzip.
func (s Slim) inRelease(suite string) []byte {
	date := s.when().Add(-2 * time.Hour)
	if suite == ubuntu.Series {
		d, err := time.Parse("20060102", ubuntu.Released)
		if err != nil {
			panic(err)
		}
		date = d.Add(18 * time.Hour)
	}
	return s.Key.InRelease(suite, date, map[string][]byte{s.List(): s.lists()[suite], s.List() + ".gz": s.ListGz(suite)})
}

// InReleases are the snapshot's InRelease files, by suite.
func (s Slim) InReleases() map[string][]byte {
	out := map[string][]byte{}
	for _, suite := range ubuntu.SnapshotSuites() {
		out[suite] = s.inRelease(suite)
	}
	return out
}

// Snapshot writes the snapshot into dir, as the snapshot service serves
// it (dir/<At>/dists/<suite>/InRelease, and its list's gzip beside it),
// and returns its pin.
func (s Slim) Snapshot(dir string) (state.SnapshotPin, error) {
	p := state.SnapshotPin{Time: s.At, InRelease: map[string]string{}, Pinned: s.when()}
	for _, suite := range ubuntu.SnapshotSuites() {
		b := s.inRelease(suite)
		at := filepath.Join(dir, s.At, "dists", suite)
		if err := os.MkdirAll(filepath.Join(at, filepath.Dir(s.List())), 0o750); err != nil {
			return state.SnapshotPin{}, err
		}
		for name, data := range map[string][]byte{"InRelease": b, s.List() + ".gz": s.ListGz(suite)} {
			if err := os.WriteFile(filepath.Join(at, name), data, 0o600); err != nil { //nolint:forbidigo // a test's made-up archive, written once into its own folder
				return state.SnapshotPin{}, err
			}
		}
		sum := sha256.Sum256(b)
		p.InRelease[suite] = hex.EncodeToString(sum[:])
	}
	return p, nil
}

// Packages is the tar stream of out/ a recording's apt.sh end gives back:
// apt's entries, each package's file and the snapshot's InRelease files
// and package lists.
func (s Slim) Packages() []byte {
	files := map[string][]byte{}
	var entries bytes.Buffer
	for _, d := range debs() {
		entries.WriteString(s.entry(d) + "\n")
		files[d.sum()+".deb"] = d.file()
	}
	files["Packages"] = entries.Bytes()
	for i, suite := range ubuntu.SnapshotSuites() {
		files[strconv.Itoa(i+1)+".InRelease"] = s.inRelease(suite)
		files[strconv.Itoa(i+11)+".Packages"] = s.lists()[suite]
	}
	return tarOf(files, "", 0)
}

// Files are the files of build.sh out, but the template (Out): an EROFS
// root and modules image, a kernel for Arch, a gzip initrd, the config
// (TUN built in, WIREGUARD and SND_DUMMY modules, BTRFS_FS not set), the
// module map (WIREGUARD's in the subset, SND_DUMMY's only in the full set)
// and the bundle's record with its key.
func (s Slim) Files() (map[string][]byte, error) {
	b, err := image.NewBundle(s.Assets, PackageVersion, s.Arch, s.At, Busybox)
	if err != nil {
		return nil, err
	}
	rec := "key " + b.Key() + "\npackage-version " + PackageVersion + "\nrelease " + Release + "\narch " + s.Arch +
		"\nsnapshot " + s.At + "\nbusybox-static " + Busybox + "\n"
	for _, d := range debs()[:6] {
		rec += "deb " + d.name + " " + d.version + " " + d.sum() + "\n"
	}
	var initrd bytes.Buffer
	zw := gzip.NewWriter(&initrd)
	if _, err := zw.Write([]byte("an initrd")); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return map[string][]byte{
		"root.erofs": Erofs("devvm-root", 4), "modules.erofs": ErofsUUID(Erofs("devvm-mods", 2), image.ModulesUUID(b.Key(), "subset")),
		"kernel": Kernel(s.Arch),
		"initrd": initrd.Bytes(), "config": []byte("CONFIG_TUN=y\nCONFIG_WIREGUARD=m\nCONFIG_SND_DUMMY=m\n# CONFIG_BTRFS_FS is not set\n"),
		"modules.map": []byte("CONFIG_SND_DUMMY snd-dummy full\nCONFIG_WIREGUARD wireguard subset\n"),
		"bundle.txt":  []byte(rec),
	}, nil
}

// Bundle are the files of a kernel bundle's build alone (Files' but the
// root), with the full set's image when full is set: the tar stream of
// build.sh out is BundleOut's.
func (s Slim) Bundle(full bool) (map[string][]byte, error) {
	files, err := s.Files()
	if err != nil {
		return nil, err
	}
	delete(files, "root.erofs")
	if full {
		b, err := image.NewBundle(s.Assets, PackageVersion, s.Arch, s.At, Busybox)
		if err != nil {
			return nil, err
		}
		files["modules-full.erofs"] = ErofsUUID(Erofs("devvm-mods", 8), image.ModulesUUID(b.Key(), "full"))
	}
	return files, nil
}

// BundleOut is the tar stream of a kernel bundle's build alone's build.sh
// out, with files (Bundle's), and no template.
func BundleOut(files map[string][]byte) []byte { return tarOf(files, "", 0) }

// Live writes a made-up live archive of Ubuntu's into dir, as the daily
// kernel check reads it: its updates and security pockets, each with its
// InRelease, signed with Key and dated date, and its main component's
// Packages.gz for Arch, whose linux-image-generic depends on the kernel at
// abi (7.0.0-45), its unsigned image at version.
func (s Slim) Live(dir, abi, version string, date time.Time) error {
	list := "Package: linux-image-generic\nArchitecture: " + s.Arch + "\nVersion: " + version + "\nDepends: linux-image-" + abi + "-generic\n\n" +
		"Package: linux-image-unsigned-" + abi + "-generic\nArchitecture: " + s.Arch + "\nVersion: " + version + "\n"
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write([]byte(list)); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	path := "main/binary-" + s.Arch + "/Packages.gz"
	for _, suite := range ubuntu.RequiredSuites() {
		at := filepath.Join(dir, "dists", suite)
		if err := os.MkdirAll(filepath.Join(at, "main", "binary-"+s.Arch), 0o750); err != nil {
			return err
		}
		for name, data := range map[string][]byte{"InRelease": s.Key.InRelease(suite, date, map[string][]byte{path: gz.Bytes()}), path: gz.Bytes()} {
			if err := os.WriteFile(filepath.Join(at, name), data, 0o600); err != nil { //nolint:forbidigo // a test's made-up archive, written once into its own folder
				return err
			}
		}
	}
	return nil
}

// Out is the tar stream of build.sh out with files, and the template:
// files' template.raw when it has one, else an ext4 superblock in a
// sparse file of TemplateSize, which the stream holds as a GNU sparse
// file, so a template of GiBs is a few KB.
func (s Slim) Out(files map[string][]byte) []byte {
	if _, ok := files["template.raw"]; ok {
		return tarOf(files, "", 0)
	}
	return tarOf(files, "template.raw", s.TemplateSize)
}

// Erofs is a raw EROFS image of blocks blocks of 4 KiB labelled label:
// its first 1024 bytes zero, then its superblock.
func Erofs(label string, blocks uint32) []byte {
	b := make([]byte, int(blocks)*4096)
	sb := b[1024:]
	binary.LittleEndian.PutUint32(sb[0:4], 0xE0F5E1E2)
	sb[12] = 12
	binary.LittleEndian.PutUint32(sb[36:40], blocks)
	copy(sb[64:80], label)
	return b
}

// ErofsUUID is img, a raw EROFS image (Erofs'), with the UUID u in its
// superblock.
func ErofsUUID(img []byte, u [16]byte) []byte {
	img = slices.Clone(img)
	copy(img[1024+48:1024+64], u[:])
	return img
}

// Ext4UUID is sb, an ext4 superblock (Ext4Super's), with the UUID u.
func Ext4UUID(sb []byte, u [16]byte) []byte {
	sb = slices.Clone(sb)
	copy(sb[0x68:0x78], u[:])
	return sb
}

// Ext4Super is an ext4 superblock, at 1024 of a disk, of a file system
// of size bytes in 4 KiB blocks, labelled label.
func Ext4Super(label string, size int64) []byte {
	sb := make([]byte, 1024)
	binary.LittleEndian.PutUint32(sb[0x4:0x8], uint32(size/4096)) //nolint:gosec // a test's size, under 16 TiB
	binary.LittleEndian.PutUint32(sb[0x18:0x1c], 2)
	binary.LittleEndian.PutUint16(sb[0x38:0x3a], 0xEF53)
	copy(sb[0x78:0x88], label)
	return sb
}

// Kernel is the start of a kernel Lima boots for arch.
func Kernel(arch string) []byte {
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

// tarOf is a tar stream of files, sorted, then of sparse, a template of
// size bytes holding only an ext4 superblock at 1024, unless it's "".
func tarOf(files map[string][]byte, sparse string, size int64) []byte {
	return tarWith(files, sparse, size, Ext4Super("devvm-disk", size))
}

// tarWith is tarOf with sb, the template's superblock.
func tarWith(files map[string][]byte, sparse string, size int64, sb []byte) []byte {
	var buf bytes.Buffer
	if sparse != "" {
		writeSparse(&buf, sparse, size, 1024, sb)
	}
	tw := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}); err != nil {
			panic(err)
		}
		if _, err := tw.Write(files[name]); err != nil {
			panic(err)
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// writeSparse writes an old GNU sparse entry, as GNU tar --sparse
// --format=gnu writes one, of a file of size bytes whose only data is
// data at off: a header whose sparse map has that one region, then the
// region's bytes, padded to a block.
func writeSparse(buf *bytes.Buffer, name string, size, off int64, data []byte) {
	h := make([]byte, 512)
	copy(h, "./"+name)
	octal := func(field []byte, n int64) {
		s := strconv.FormatInt(n, 8)
		for len(s) < len(field)-1 {
			s = "0" + s
		}
		copy(field, s)
	}
	octal(h[100:108], 0o644)
	octal(h[108:116], 0)
	octal(h[116:124], 0)
	octal(h[124:136], int64(len(data)))
	octal(h[136:148], 0)
	h[156] = 'S'
	copy(h[257:265], "ustar  \x00")
	octal(h[386:398], off) // the sparse map's first region: its offset
	octal(h[398:410], int64(len(data)))
	octal(h[483:495], size) // the file's real size
	copy(h[148:156], "        ")
	var sum int64
	for _, c := range h {
		sum += int64(c)
	}
	s := strconv.FormatInt(sum, 8)
	for len(s) < 6 {
		s = "0" + s
	}
	copy(h[148:156], s+"\x00 ")
	buf.Write(h)
	buf.Write(data)
	if pad := len(data) % 512; pad != 0 {
		buf.Write(make([]byte, 512-pad))
	}
}
