package build

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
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
	slimKernel       = "kernel"
	slimInitrd       = "initrd"
	slimModules      = paths.KernelModulesFile
	slimConfig       = "config"
	slimModMap       = "modules.map"
	slimBundle       = "bundle.txt"
)

// slimCaps is the most of each file a build may give back, the template
// aside, which must be its size.
func slimCaps() map[string]int64 {
	return map[string]int64{
		slimRootFile: 2 << 30, slimTemplateFile: 0, slimKernel: 256 << 20, slimInitrd: 64 << 20,
		slimModules: 512 << 20, slimConfig: 4 << 20, slimModMap: 4 << 20, slimBundle: 1 << 20,
	}
}

// bundleFiles are the files of the kernel bundle, in its folder.
func bundleFiles() []string {
	return []string{slimKernel, slimInitrd, slimModules, slimConfig, slimModMap, slimBundle}
}

// slimTake is how a slim base's build with key gives back its files
// (backend.Slim's Take): each checked, then the root and the template
// kept in the image's folder and the bundle in its own, whose key
// (bundle) it sets.
type slimTake struct {
	dirs     paths.Dirs
	assets   fs.FS
	key      string // base's
	arch     string // the build VM's: arm64, amd64
	snapshot string // the pinned snapshot's time
	// packages is base's packages as this build recorded or replayed
	// them, which the bundle's .deb files must be among.
	packages func() state.PackageSet
	// templateSize is the template's size, in bytes
	// (backend.SlimTemplateGiB's).
	templateSize int64
	bundle       string // the bundle's key, once kept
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
	seen, caps := map[string]bool{}, slimCaps()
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
		if err := writeSparse(filepath.Join(dir, name), tr, limit); err != nil {
			return err
		}
		// An entry cut short is refused here, not only at the next one.
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Size() != h.Size {
			return slimRefused(name + " is cut short")
		}
	}
	for name := range caps {
		if !seen[name] {
			return slimRefused("no " + name)
		}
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

// bundleRecord is what a bundle's bundle.txt says.
type bundleRecord struct {
	image.Bundle
	key, release string
	debs         []bundleDeb
}

// bundleDeb is one of the .deb files a bundle was made of.
type bundleDeb struct{ name, version, sum string }

var (
	kernelRelease = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+-[0-9]+)-generic$`)
	bundleWord    = regexp.MustCompile(`^[A-Za-z0-9.+:~_-]+$`)
)

// check checks each file in dir: the root and the modules as EROFS
// images, the template as ext4 of SlimTemplateGiB, each with a zero head,
// the kernel and the initrd as Lima boots them, and the bundle's record
// (checkBundle).
func (s *slimTake) check(dir string) (bundleRecord, error) {
	at := func(name string) string { return filepath.Join(dir, name) }
	for _, c := range []struct {
		name  string
		check func() error
	}{
		{slimRootFile, func() error { return checkErofs(at(slimRootFile), "devvm-root") }},
		{slimModules, func() error { return checkErofs(at(slimModules), "devvm-mods") }},
		{slimTemplateFile, func() error { return checkExt4(at(slimTemplateFile), "devvm-disk", s.templateSize) }},
		{slimKernel, func() error { return checkKernel(at(slimKernel), s.arch) }},
		{slimInitrd, func() error { return checkInitrd(at(slimInitrd)) }},
	} {
		if err := c.check(); err != nil {
			return bundleRecord{}, slimRefused(c.name + ": " + err.Error())
		}
	}
	data, err := os.ReadFile(at(slimBundle))
	if err != nil {
		return bundleRecord{}, err
	}
	return s.checkBundle(data)
}

// checkBundle reads a bundle's record and checks it: made from the
// snapshot pinned, for the build VM's architecture, with the key devvm
// works out from its own copies of the recipe's files, and of .deb files
// that base's packages hold, the kernel's image, modules and headers at
// its package version and busybox-static at its version among them.
func (s *slimTake) checkBundle(data []byte) (bundleRecord, error) {
	var rec bundleRecord
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			return bundleRecord{}, slimRefused("a line of bundle.txt that isn't one: " + strconv.Quote(sc.Text()))
		}
		for _, w := range f[1:] {
			if !bundleWord.MatchString(w) {
				return bundleRecord{}, slimRefused("bundle.txt has " + strconv.Quote(w))
			}
		}
		if f[0] != "deb" && seen[f[0]] {
			return bundleRecord{}, slimRefused("bundle.txt has two " + f[0] + " lines")
		}
		seen[f[0]] = true
		switch {
		case f[0] == "deb" && len(f) == 4:
			rec.debs = append(rec.debs, bundleDeb{f[1], f[2], f[3]})
		case len(f) != 2:
			return bundleRecord{}, slimRefused("a line of bundle.txt that isn't one: " + strconv.Quote(sc.Text()))
		case f[0] == "key":
			rec.key = f[1]
		case f[0] == "package-version":
			rec.PackageVersion = f[1]
		case f[0] == "release":
			rec.release = f[1]
		case f[0] == "arch":
			rec.Arch = f[1]
		case f[0] == "snapshot":
			rec.Snapshot = f[1]
		case f[0] == "busybox-static":
			rec.Busybox = f[1]
		default:
			return bundleRecord{}, slimRefused("bundle.txt has " + strconv.Quote(f[0]))
		}
	}
	if err := sc.Err(); err != nil {
		return bundleRecord{}, slimRefused("bundle.txt: " + err.Error())
	}
	m := kernelRelease.FindStringSubmatch(rec.release)
	switch {
	case m == nil:
		return bundleRecord{}, slimRefused("the bundle's release isn't a kernel's: " + strconv.Quote(rec.release))
	case !strings.HasPrefix(rec.PackageVersion, m[1]+"."):
		return bundleRecord{}, slimRefused("the kernel's package version " + rec.PackageVersion + " isn't release " + rec.release + "'s")
	case rec.Arch != s.arch:
		return bundleRecord{}, slimRefused("the bundle is for " + rec.Arch + ", not " + s.arch)
	case rec.Snapshot != s.snapshot:
		return bundleRecord{}, slimRefused("the bundle is from the snapshot " + rec.Snapshot + ", not " + s.snapshot)
	}
	b, err := image.NewBundle(s.assets, rec.PackageVersion, rec.Arch, rec.Snapshot, rec.Busybox)
	if err != nil {
		return bundleRecord{}, err
	}
	rec.Bundle = b
	if b.Key() != rec.key {
		return bundleRecord{}, slimRefused("the bundle's key is " + rec.key + ", not " + b.Key())
	}
	return rec, s.checkDebs(rec, m[1])
}

// checkDebs checks that each of rec's .deb files is one of base's
// packages, by name, version and SHA-256, and that the kernel's are there
// at its package version, abi's headers too, and busybox-static at its.
func (s *slimTake) checkDebs(rec bundleRecord, abi string) error {
	set := s.packages()
	for _, d := range rec.debs {
		if !slices.ContainsFunc(set.Packages, func(p state.Package) bool {
			return p.Name == d.name && p.Version == d.version && p.SHA256 == d.sum
		}) {
			return slimRefused("the bundle's " + d.name + " " + d.version + " isn't one of base's packages")
		}
	}
	for name, version := range map[string]string{
		"linux-image-unsigned-" + rec.release: rec.PackageVersion, "linux-modules-" + rec.release: rec.PackageVersion,
		"linux-headers-" + rec.release: rec.PackageVersion, "linux-headers-" + abi: rec.PackageVersion,
		"busybox-static": rec.Busybox,
	} {
		if !slices.ContainsFunc(rec.debs, func(d bundleDeb) bool { return d.name == name && d.version == version }) {
			return slimRefused("the bundle wasn't made of " + name + " " + version)
		}
	}
	return nil
}

// keep moves the checked files from dir into place, each read-only: the
// root and the template into the image's folder, and the bundle, unless
// it's kept already, into its own.
func (s *slimTake) keep(dir string, rec bundleRecord) (backend.SlimFiles, error) {
	bdir := filepath.Join(dir, "bundle")
	if err := os.Mkdir(bdir, 0o700); err != nil {
		return backend.SlimFiles{}, err
	}
	for _, name := range bundleFiles() {
		if err := readOnly(filepath.Join(dir, name), filepath.Join(bdir, name)); err != nil {
			return backend.SlimFiles{}, err
		}
	}
	if err := os.MkdirAll(s.dirs.Kernels(), 0o700); err != nil {
		return backend.SlimFiles{}, err
	}
	kept := s.dirs.Kernel(rec.Key())
	// One kept already, whole, as its folder is renamed into place, stays
	// when it's this build's bytes: the same key must be the same bundle,
	// and one that isn't, or that lacks a file, is refused rather than
	// booted unchecked, naming its folder. Any other failure, a file in
	// its place among them, is the rename's own.
	if err := os.Rename(bdir, kept); err != nil {
		fi, serr := os.Lstat(kept)
		taken := errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY)
		if serr != nil || !fi.IsDir() || !taken {
			return backend.SlimFiles{}, err
		}
		for _, name := range bundleFiles() {
			a, _, aerr := hashFile(filepath.Join(bdir, name))
			b, _, berr := hashFile(filepath.Join(kept, name))
			if aerr != nil || berr != nil || a != b {
				return backend.SlimFiles{}, msg.SlimBundleDiffers(kept, name)
			}
		}
	}
	if err := os.MkdirAll(s.dirs.Image(s.key), 0o700); err != nil {
		return backend.SlimFiles{}, err
	}
	files := backend.SlimFiles{
		Template: s.dirs.SlimTemplate(s.key), Kernel: filepath.Join(kept, slimKernel), Initrd: filepath.Join(kept, slimInitrd), Key: s.key,
	}
	for from, to := range map[string]string{slimRootFile: s.dirs.SlimRoot(s.key), slimTemplateFile: files.Template} {
		if err := readOnly(filepath.Join(dir, from), to); err != nil {
			return backend.SlimFiles{}, err
		}
	}
	s.bundle = rec.Key()
	return files, nil
}

// readOnly makes a file read-only (0444), then renames it to to.
func readOnly(from, to string) error {
	if err := os.Chmod(from, 0o444); err != nil { //nolint:gosec // G302: read-only, as Lima and every VM's copies only read it
		return err
	}
	return os.Rename(from, to)
}

func slimRefused(why string) error { return msg.SlimRefused(why) }
