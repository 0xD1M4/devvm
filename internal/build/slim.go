package build

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// What a slim base's build gives back (assets/slim/build.sh out), each
// file by its name in out/ and the most of it devvm takes: the root and
// the template, which go in the image's folder, and the kernel bundle,
// which goes in a folder of its own named by its key (paths.Dirs'
// Kernel), as other bases from the same snapshot share it.
const (
	slimRootFile     = "root.erofs"
	slimTemplateFile = "template.raw"
	slimKernel       = paths.KernelImageFile
	slimInitrd       = paths.KernelInitrdFile
	slimModules      = paths.KernelModulesFile
	slimFull         = paths.KernelFullFile
	slimConfig       = paths.KernelConfigFile
	slimModMap       = paths.KernelMapFile
	slimBundle       = paths.KernelRecordFile
)

// caps is the most of each file s's build may give back, the template
// aside, which must be its size: a slim base's root and template, unless
// it builds a bundle alone, its bundle's files, and the full set's image
// when it asks for one.
func (s *slimTake) caps() map[string]int64 {
	c := map[string]int64{}
	if !s.rootOnly {
		c = map[string]int64{
			slimKernel: 256 << 20, slimInitrd: 64 << 20, slimModules: 512 << 20, slimConfig: 4 << 20, slimModMap: 4 << 20, slimBundle: 1 << 20,
		}
	}
	if !s.bundleOnly {
		c[slimRootFile], c[slimTemplateFile] = 2<<30, 0
	}
	if s.full {
		c[slimFull] = 2 << 30
	}
	return c
}

// bundleFiles are the files of the kernel bundle, in its folder, with the
// full set's image when full is set.
func bundleFiles(full bool) []string {
	files := []string{slimKernel, slimInitrd, slimModules, slimConfig, slimModMap, slimBundle}
	if full {
		files = append(files, slimFull)
	}
	return files
}

// slimTake is how a slim base's build with key gives back its files
// (backend.Slim's Take): each checked, then the root and the template
// kept in the image's folder and the bundle in its own, whose key
// (bundle) it sets. A kernel bundle's build alone (bundleOnly) gives back
// the bundle, which the full set's image joins when full is set.
//
// A published base's download is taken the same way, from its files'
// tars, a file at a time: its bundle alone (bundleOnly), then its root
// and template alone (rootOnly), on the bundle kept, whose key bundle
// holds then. Each of its files must be one contents lists, with its
// SHA-256 and size, and its file systems' UUIDs those of their keys
// (image.RootUUID and the rest), so a file that two signatures put under
// one key can't be another key's.
type slimTake struct {
	dirs     paths.Dirs
	assets   fs.FS
	key      string // base's; "" for a bundle alone
	root     string // its root's key; "" for a bundle alone
	arch     string // the build VM's: arm64, amd64
	snapshot string // the pinned snapshot's time
	// packages is base's packages as this build recorded or replayed
	// them, which the bundle's .deb files must be among.
	packages func() state.PackageSet
	// templateSize is the template's size, in bytes
	// (backend.SlimTemplateGiB's).
	templateSize               int64
	bundleOnly, rootOnly, full bool
	bundle                     string // the bundle's key, once kept; a root alone's, kept already
	rootSHA                    string // root.erofs's SHA-256, once kept
	// contents is a download's files by name, as its signed index lists
	// them; nil for a build's. wantBundle is the key its bundle must have.
	contents   map[string]baseindex.Inner
	wantBundle string
}

// take reads the build's tar stream of out/ and keeps what it gives back,
// once every file checks out; anything else is slim_refused and nothing
// is kept.
func (s *slimTake) take(r io.Reader) (backend.SlimFiles, error) {
	if err := state.PrivateDir(s.dirs.Images()); err != nil {
		return backend.SlimFiles{}, err
	}
	dir, err := os.MkdirTemp(s.dirs.Images(), ".slim-")
	if err != nil {
		return backend.SlimFiles{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := s.read(r, dir); err != nil {
		return backend.SlimFiles{}, err
	}
	rec, err := s.check(dir)
	if err != nil {
		return backend.SlimFiles{}, err
	}
	return s.keep(dir, rec)
}

// read writes each file of the tar stream into dir: only the files a
// build gives back, each once, regular, within its cap.
func (s *slimTake) read(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	seen, caps := map[string]bool{}, s.caps()
	for n := 0; ; n++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return slimRefused(err.Error())
		}
		// Its files and a folder or two: a stream of endless entries ends.
		if n >= 2*len(caps) {
			return slimRefused("more than " + strconv.Itoa(2*len(caps)) + " entries")
		}
		name := path.Clean(h.Name)
		limit, ok := caps[name]
		if name == slimTemplateFile {
			limit = s.templateSize
		}
		switch {
		case name == "." && h.Typeflag == tar.TypeDir:
			continue
		case !ok:
			return slimRefused("not a file a build gives back: " + strconv.Quote(h.Name))
		case h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse:
			return slimRefused("not a file: " + strconv.Quote(h.Name))
		case seen[name]:
			return slimRefused("twice: " + name)
		case h.Size > limit:
			return slimRefused(name + " is over " + strconv.FormatInt(limit>>20, 10) + " MiB")
		}
		seen[name] = true
		if err := s.write(filepath.Join(dir, name), tr, h.Size, limit); err != nil {
			return err
		}
	}
	for name := range caps {
		if !seen[name] {
			return slimRefused("no " + name)
		}
	}
	for name := range s.contents {
		if !seen[name] {
			return slimRefused("no " + name)
		}
	}
	return nil
}

// write writes one file of the stream, of size bytes, at most limit, into
// its place at to: a download's hashed as it's written, and refused
// unless it's the file contents lists.
func (s *slimTake) write(to string, r io.Reader, size, limit int64) error {
	name, sum := filepath.Base(to), sha256.New()
	want, listed := s.contents[name]
	if s.contents != nil {
		if !listed || want.Size != size {
			return slimRefused(name + " isn't a file the published base's index lists, of its size")
		}
		r = io.TeeReader(r, sum)
	}
	if err := writeSparse(to, r, limit); err != nil {
		return err
	}
	// An entry cut short is refused here, not only at the next one.
	if fi, err := os.Stat(to); err != nil || fi.Size() != size {
		return slimRefused(name + " is cut short")
	}
	if s.contents != nil && hex.EncodeToString(sum.Sum(nil)) != want.SHA256 {
		return slimRefused(name + " isn't the file the published base's index lists: its SHA-256 differs")
	}
	return nil
}

// writeSparse writes r into a new file at name, at most limit bytes,
// seeking over each 64 KiB block of zeros rather than writing it, so a
// sparse file stays sparse.
func writeSparse(name string, r io.Reader, limit int64) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the build's own folder, a checked name
	if err != nil {
		return err
	}
	buf, zero := make([]byte, 64<<10), make([]byte, 64<<10)
	var n int64
	for {
		got, rerr := io.ReadFull(r, buf)
		if n += int64(got); n > limit {
			_ = f.Close()
			return slimRefused(filepath.Base(name) + " is over its cap")
		}
		if got == len(buf) && bytes.Equal(buf, zero) {
			if _, err := f.Seek(int64(got), io.SeekCurrent); err != nil {
				_ = f.Close()
				return err
			}
		} else if _, err := f.Write(buf[:got]); err != nil {
			_ = f.Close()
			return err
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			_ = f.Close()
			return slimRefused(rerr.Error())
		}
	}
	if err := f.Truncate(n); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// check checks each file in dir that s's build gives back: the root and
// the modules images as EROFS images, the template as ext4 of
// SlimTemplateGiB, each with a zero head, the kernel and the initrd as
// Lima boots them, and the bundle's record (checkBundle).
func (s *slimTake) check(dir string) (kernel.Record, error) {
	at := func(name string) string { return filepath.Join(dir, name) }
	checks := map[string]func() error{
		slimRootFile:     func() error { return checkErofs(at(slimRootFile), "devvm-root", nil) },
		slimModules:      func() error { return checkErofs(at(slimModules), "devvm-mods", nil) },
		slimFull:         func() error { return checkErofs(at(slimFull), "devvm-mods", nil) },
		slimTemplateFile: func() error { return checkExt4(at(slimTemplateFile), "devvm-disk", s.templateSize, nil) },
		slimKernel:       func() error { return backend.CheckKernel(at(slimKernel), s.arch) },
		slimInitrd:       func() error { return backend.CheckInitrd(at(slimInitrd)) },
	}
	if err := runChecks(checks, s.caps()); err != nil {
		return kernel.Record{}, err
	}
	if s.rootOnly {
		return kernel.Record{}, s.bound(dir, "")
	}
	data, err := os.ReadFile(at(slimBundle))
	if err != nil {
		return kernel.Record{}, err
	}
	rec, err := s.checkBundle(data)
	if err != nil {
		return kernel.Record{}, err
	}
	return rec, s.bound(dir, rec.Key)
}

// runChecks runs the check of each file of caps that has one, in name
// order: the first that fails is slim_refused, naming its file.
func runChecks(checks map[string]func() error, caps map[string]int64) error {
	for _, name := range slices.Sorted(maps.Keys(caps)) {
		if check, ok := checks[name]; ok {
			if err := check(); err != nil {
				return slimRefused(name + ": " + err.Error())
			}
		}
	}
	return nil
}

// bound checks, for a download, that each file system in dir has the
// UUID of its key: the root's and the template's of the root's, the
// modules images' of bundle, the bundle's. Nothing for a build's.
func (s *slimTake) bound(dir, bundle string) error {
	if s.contents == nil {
		return nil
	}
	at := func(name string) string { return filepath.Join(dir, name) }
	root, disk := image.RootUUID(s.root), image.DiskUUID(s.root)
	subset, full := image.ModulesUUID(bundle, "subset"), image.ModulesUUID(bundle, "full")
	return runChecks(map[string]func() error{
		slimRootFile:     func() error { return checkErofs(at(slimRootFile), "devvm-root", root[:]) },
		slimTemplateFile: func() error { return checkExt4(at(slimTemplateFile), "devvm-disk", s.templateSize, disk[:]) },
		slimModules:      func() error { return checkErofs(at(slimModules), "devvm-mods", subset[:]) },
		slimFull:         func() error { return checkErofs(at(slimFull), "devvm-mods", full[:]) },
	}, s.caps())
}

// checkBundle reads a bundle's record (kernel.ParseRecord) and checks it:
// made from the snapshot pinned, for the build VM's architecture, with the
// key devvm works out from its own copies of the recipe's files, and of
// .deb files that base's packages hold, the kernel's image, modules and
// headers at its package version and busybox-static at its version among
// them.
func (s *slimTake) checkBundle(data []byte) (kernel.Record, error) {
	rec, err := kernel.ParseRecord(data)
	if re, ok := errors.AsType[*kernel.RecordError](err); ok {
		return kernel.Record{}, slimRefused("bundle.txt: " + re.Why)
	} else if err != nil {
		return kernel.Record{}, err
	}
	switch {
	case rec.Arch != s.arch:
		return kernel.Record{}, slimRefused("the bundle is for " + rec.Arch + ", not " + s.arch)
	case rec.Snapshot != s.snapshot:
		return kernel.Record{}, slimRefused("the bundle is from the snapshot " + rec.Snapshot + ", not " + s.snapshot)
	}
	b, err := image.NewBundle(s.assets, rec.PackageVersion, rec.Arch, rec.Snapshot, rec.Busybox)
	if err != nil {
		return kernel.Record{}, err
	}
	if b.Key() != rec.Key {
		return kernel.Record{}, slimRefused("the bundle's key is " + rec.Key + ", not " + b.Key())
	}
	if s.wantBundle != "" && rec.Key != s.wantBundle {
		return kernel.Record{}, slimRefused("the bundle is " + rec.Key + ", not the published base's " + s.wantBundle)
	}
	rec.Bundle = b
	return rec, s.checkDebs(rec)
}

// checkDebs checks that each of rec's .deb files is one of base's
// packages, by name, version and SHA-256, and that the kernel's are there
// at its package version, its ABI's headers too, and busybox-static at
// its.
func (s *slimTake) checkDebs(rec kernel.Record) error {
	set := s.packages()
	for _, d := range rec.Debs {
		if !slices.ContainsFunc(set.Packages, func(p state.Package) bool {
			return p.Name == d.Name && p.Version == d.Version && p.SHA256 == d.Sum
		}) {
			return slimRefused("the bundle's " + d.Name + " " + d.Version + " isn't one of base's packages")
		}
	}
	for name, version := range map[string]string{
		"linux-image-unsigned-" + rec.Release: rec.PackageVersion, "linux-modules-" + rec.Release: rec.PackageVersion,
		"linux-headers-" + rec.Release: rec.PackageVersion, "linux-headers-" + rec.ABI(): rec.PackageVersion,
		"busybox-static": rec.Busybox,
	} {
		if !slices.ContainsFunc(rec.Debs, func(d kernel.Deb) bool { return d.Name == name && d.Version == version }) {
			return slimRefused("the bundle wasn't made of " + name + " " + version)
		}
	}
	return nil
}

// keep moves the checked files from dir into place, each read-only: the
// root and the template into the image's folder, and the bundle, unless
// it's kept already, into its own (keepBundle).
func (s *slimTake) keep(dir string, rec kernel.Record) (backend.SlimFiles, error) {
	kept := s.dirs.Kernel(s.bundle)
	if !s.rootOnly {
		var err error
		if kept, err = s.keepBundle(dir, rec); err != nil {
			return backend.SlimFiles{}, err
		}
		s.bundle = rec.Key
	}
	files := backend.SlimFiles{Kernel: filepath.Join(kept, slimKernel), Initrd: filepath.Join(kept, slimInitrd)}
	if s.bundleOnly {
		return files, nil
	}
	files.Template, files.Key, files.Root = s.dirs.SlimTemplate(s.key), s.key, s.root
	var err error
	if s.rootSHA, _, err = hashFile(filepath.Join(dir, slimRootFile)); err != nil {
		return backend.SlimFiles{}, err
	}
	if err := os.MkdirAll(s.dirs.Image(s.key), 0o700); err != nil {
		return backend.SlimFiles{}, err
	}
	for from, to := range map[string]string{slimRootFile: s.dirs.SlimRoot(s.key), slimTemplateFile: files.Template} {
		if err := readOnly(filepath.Join(dir, from), to); err != nil {
			return backend.SlimFiles{}, err
		}
	}
	return files, nil
}

// keepBundle moves the bundle's checked files from dir into its own
// folder, each read-only, and returns that folder. One kept already,
// whole, as its folder is renamed into place, stays when each file it has
// is this build's bytes: the same key must be the same bundle, and one
// that isn't, or that lacks a file but the full set's image, is refused
// rather than booted unchecked, naming its folder. The full set's image
// this build made joins one that lacks it. Any other failure, a file in
// its place among them, is the rename's own.
func (s *slimTake) keepBundle(dir string, rec kernel.Record) (string, error) {
	bdir := filepath.Join(dir, "bundle")
	if err := os.Mkdir(bdir, 0o700); err != nil {
		return "", err
	}
	for _, name := range bundleFiles(s.full) {
		if err := readOnly(filepath.Join(dir, name), filepath.Join(bdir, name)); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(s.dirs.Kernels(), 0o700); err != nil {
		return "", err
	}
	kept := s.dirs.Kernel(rec.Key)
	err := os.Rename(bdir, kept)
	if err == nil {
		return kept, nil
	}
	fi, serr := os.Lstat(kept)
	taken := errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY)
	if serr != nil || !fi.IsDir() || !taken {
		return "", err
	}
	for _, name := range bundleFiles(s.full) {
		b, _, berr := hashFile(filepath.Join(kept, name))
		if name == slimFull && errors.Is(berr, fs.ErrNotExist) {
			if err := os.Rename(filepath.Join(bdir, name), filepath.Join(kept, name)); err != nil {
				return "", err
			}
			continue
		}
		a, _, aerr := hashFile(filepath.Join(bdir, name))
		if aerr != nil || berr != nil || a != b {
			return "", msg.SlimBundleDiffers(kept, name)
		}
	}
	return kept, nil
}

// readOnly makes a file read-only (0444), then renames it to to.
func readOnly(from, to string) error {
	if err := os.Chmod(from, 0o444); err != nil { //nolint:gosec // G302: read-only, as Lima and every VM's copies only read it
		return err
	}
	return os.Rename(from, to)
}

func slimRefused(why string) error { return msg.SlimRefused(why) }
