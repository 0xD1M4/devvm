package buildtest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// A Publication is a made-up published base for one root on Slim's
// architecture, as devvm-basebuild publishes one: its files by name, and
// the index's entries for its root and its kernel bundle.
type Publication struct {
	Files  map[string][]byte
	Root   baseindex.Root
	Kernel baseindex.Kernel
}

// Publish is s's root, of the key root, and its bundle, published in
// tag's release: the base's tar in gzip (the root and the template, a
// sparse entry, each file system with its key's UUID), the bundle's, and
// the record's (the snapshot's InRelease files and lists, and
// packages.json). alter, unless nil, changes each published file's inner
// files, by role, before they're packed, as a builder that cheats would:
// the index lists what's packed.
func (s Slim) Publish(root, tag string, alter func(role string, inner map[string][]byte)) (Publication, error) {
	files, err := s.Files()
	if err != nil {
		return Publication{}, err
	}
	b, err := image.NewBundle(s.Assets, PackageVersion, s.Arch, s.At, Busybox)
	if err != nil {
		return Publication{}, err
	}
	bundle := b.Key()
	kernel := map[string][]byte{}
	for name, data := range files {
		if name != "root.erofs" {
			kernel[name] = data
		}
	}
	inner := map[string]map[string][]byte{
		baseindex.RoleBase:   {"root.erofs": ErofsUUID(files["root.erofs"], image.RootUUID(root))},
		baseindex.RoleKernel: kernel,
		baseindex.RoleRecord: s.record(),
	}
	if alter != nil {
		for role, in := range inner {
			alter(role, in)
		}
	}
	sb := Ext4UUID(Ext4Super("devvm-disk", s.TemplateSize), image.DiskUUID(root))
	p := Publication{Files: map[string][]byte{}}
	keys := map[string]string{baseindex.RoleBase: root, baseindex.RoleRecord: root, baseindex.RoleKernel: bundle}
	entries := map[string]baseindex.File{}
	for _, role := range slices.Sorted(maps.Keys(inner)) {
		sparse := ""
		if _, ok := inner[role]["template.raw"]; role == baseindex.RoleBase && !ok {
			sparse = "template.raw"
		}
		data, err := gz(tarWith(inner[role], sparse, s.TemplateSize, sb))
		if err != nil {
			return Publication{}, err
		}
		name := baseindex.FileName(role, keys[role], s.Arch)
		f := baseindex.File{Role: role, Name: name, Tag: tag, SHA256: sum(data), Size: int64(len(data))}
		if f.Contents, err = Contents(data); err != nil {
			return Publication{}, err
		}
		p.Files[name], entries[role] = data, f
	}
	p.Root = baseindex.Root{
		Key: root, Arch: s.Arch, Kernel: bundle, Tag: "v0.2.1", Commit: strings.Repeat("c", 40),
		Files: []baseindex.File{entries[baseindex.RoleBase], entries[baseindex.RoleRecord]},
	}
	p.Kernel = baseindex.Kernel{
		Key: bundle, Arch: s.Arch, PackageVersion: PackageVersion, Release: Release, Busybox: Busybox,
		Files: []baseindex.File{entries[baseindex.RoleKernel]},
	}
	return p, nil
}

// WithFullSet is p with its bundle's full set of modules published in
// tag's release, as devvm-basebuild publishes it: the full set's image,
// of the bundle's UUID, in gzip, listed in the kernel's entry. image,
// unless nil, is the image published in its place, as a builder that
// cheats would publish one.
func (p Publication) WithFullSet(tag string, img []byte) (Publication, error) {
	if img == nil {
		img = ErofsUUID(Erofs("devvm-mods", 8), image.ModulesUUID(p.Kernel.Key, "full"))
	}
	data, err := gz(img)
	if err != nil {
		return p, err
	}
	name := baseindex.FileName(baseindex.RoleModulesFull, p.Kernel.Key, p.Kernel.Arch)
	f := baseindex.File{
		Role: baseindex.RoleModulesFull, Name: name, Tag: tag, SHA256: sum(data), Size: int64(len(data)),
		Contents: []baseindex.Inner{{Name: "modules-full.erofs", SHA256: sum(img), Size: int64(len(img))}},
	}
	files := maps.Clone(p.Files)
	files[name] = data
	p.Files = files
	p.Kernel.Files = append(slices.Clone(p.Kernel.Files), f)
	return p, nil
}

// record is the files of s's build's record: each snapshot suite's
// InRelease and list, as apt.sh end numbers them, and packages.json, the
// set of every package of the archive's.
func (s Slim) record() map[string][]byte {
	files := map[string][]byte{}
	for i, suite := range ubuntu.SnapshotSuites() {
		files[strconv.Itoa(i+1)+".InRelease"] = s.inRelease(suite)
		files[strconv.Itoa(i+11)+".Packages"] = s.lists()[suite]
	}
	set := state.PackageSet{Recorded: s.when()}
	for _, d := range debs() {
		set.Packages = append(set.Packages, state.Package{
			Name: d.name, Version: d.version, Arch: s.Arch, SHA256: d.sum(), Size: int64(len(d.file())), Entry: s.entry(d),
		})
	}
	data, err := json.Marshal(set)
	if err != nil {
		panic(err) // a set of strings, numbers and a time Go wrote: it can't fail
	}
	files["packages.json"] = data
	return files
}

// Contents is each file in data, a tar in gzip, as an index lists it:
// its name, SHA-256 and size, in order, a sparse file's holes as zeros.
func Contents(data []byte) ([]baseindex.Inner, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var out []baseindex.Inner
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		s := sha256.New()
		n, err := io.Copy(s, tr) //nolint:gosec // G110: a test's own files, which it packed itself
		if err != nil {
			return nil, err
		}
		out = append(out, baseindex.Inner{Name: baseName(h.Name), SHA256: hex.EncodeToString(s.Sum(nil)), Size: n})
	}
}

// baseName is a tar entry's name without its leading ./.
func baseName(name string) string {
	if len(name) > 2 && name[:2] == "./" {
		return name[2:]
	}
	return name
}

// Index is an index of serial, which expires on expires, of the snapshot
// of s's time, with pubs' entries.
func (s Slim) Index(serial uint64, expires string, pubs ...Publication) baseindex.Index {
	i := baseindex.Index{Format: baseindex.Format, Serial: serial, Expires: expires, Snapshot: s.At}
	for _, p := range pubs {
		i.Roots = append(i.Roots, p.Root)
		if !slices.ContainsFunc(i.Kernels, func(k baseindex.Kernel) bool { return k.Key == p.Kernel.Key && k.Arch == p.Kernel.Arch }) {
			i.Kernels = append(i.Kernels, p.Kernel)
		}
	}
	return i
}

// Release is the files of i's release: its index, signed by roles (CI's
// and the co-signer's when none are given), and pubs' files.
func (s BaseSigners) Release(i baseindex.Index, pubs []Publication, roles ...minisign.Role) map[string][]byte {
	if len(roles) == 0 {
		roles = []minisign.Role{minisign.CI, minisign.Cosign}
	}
	data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
	files := s.Sign(data, i.Subject(), roles...)
	files[baseindex.Name] = data
	for _, p := range pubs {
		maps.Copy(files, p.Files)
	}
	return files
}

// gz is data in gzip.
func gz(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	err := zw.Close()
	return buf.Bytes(), err
}

// sum is data's SHA-256, in hex.
func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}
