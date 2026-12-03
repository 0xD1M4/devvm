package build

import (
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
)

// A kernel bundle comes from the published base too, when downloading is
// on: devvm update downloads the newest published bundle for this
// machine's architecture rather than building one (PublishedKernels'
// Newest and Download), checked against the record of a root that boots
// it, as a base's bundle is; and a bundle's full set of modules comes
// from the newest index that still lists that bundle with one (fullSet).
// When downloading isn't possible, devvm says why
// (kernel_download_fallback) and builds as before.

// PublishedKernels are the kernel bundles of devvm's published bases, on
// the Builds that would build them.
type PublishedKernels struct{ Builds }

// A PublishedKernel is the newest published base's newest kernel bundle
// for this machine (PublishedBases.Kernel): OK is false when the index
// has none devvm can check.
type PublishedKernel struct {
	Published
	Kernel baseindex.Kernel
	OK     bool
	record baseindex.File
}

// Newest is the newest published kernel bundle, when this devvm
// downloads kernels at all (wanted is false otherwise, as for a --from
// base or with no BaseURL): its index checked, its serial recorded. A
// failure is a PublishedError, which SayFallback says.
func (b PublishedKernels) Newest(ctx context.Context) (k PublishedKernel, wanted bool, err error) {
	d := downloads(b)
	if !d.wanted() {
		return PublishedKernel{}, false, nil
	}
	if err := d.on(); err != nil {
		return PublishedKernel{}, true, err
	}
	p, err := PublishedBases(b.Builds).Index(ctx)
	if err != nil {
		return PublishedKernel{}, true, err
	}
	k = PublishedKernel{Published: p}
	k.Kernel, k.record, k.OK = PublishedBases(b.Builds).Kernel(p)
	return k, true, nil
}

// On reports whether devvm takes its kernels from the published base: it
// would download base, downloading is on, and it has base keys to check
// an index with. The daily kernel check then reads the index too, and
// says a newer kernel once it's published.
func (b PublishedKernels) On() bool {
	d := downloads(b)
	return d.wanted() && len(b.BaseKeys) > 0 && d.on() == nil
}

// version is the package version of the newest published kernel bundle
// for this machine, "" for none, its index checked and its serial
// recorded, with nothing shown: the daily kernel check runs it beside a
// launch.
func (b PublishedKernels) version(ctx context.Context) (string, error) {
	k, _, err := PublishedKernels{Builds{withReporter(b.Env, unshown{b.Reporter})}}.Newest(ctx)
	if err != nil || !k.OK {
		return "", err
	}
	return k.Kernel.PackageVersion, nil
}

// unshown is a Reporter that shows nothing: no message, no status line,
// no logo; it asks what the one it wraps asks, which an index's look-up
// never does.
type unshown struct{ msg.Reporter }

func (unshown) Info(msg.M)                                      {}
func (unshown) Say(msg.M)                                       {}
func (unshown) Note(msg.M)                                      {}
func (unshown) Warn(msg.M)                                      {}
func (unshown) Logo()                                           {}
func (unshown) LogNote()                                        {}
func (unshown) Status(msg.M) (stop func())                      { return func() {} }
func (unshown) StepStatus(context.Context, msg.M) (stop func()) { return func() {} }

// SayFallback is err, the end of a published kernel's look-up or
// download, as its caller goes on: nil once it says why devvm builds the
// kernel on this machine instead (kernel_download_fallback), for a
// PublishedError, and err as it is for anything else, a stall among them.
func (b PublishedKernels) SayFallback(ctx context.Context, err error) error {
	pe, ok := errors.AsType[*PublishedError](err)
	if err == nil || ctx.Err() != nil || !ok {
		return cmp.Or(ctx.Err(), err)
	}
	b.Info(msg.KernelDownloadFallback(pe.Err.Error()))
	_, _ = fmt.Fprintf(b.LogWriter(), "the published kernel: not taken: %v\n", pe.Err)
	return nil
}

// Download downloads k's bundle and keeps it, unless it's kept already,
// holding its lock, and returns its key: the record of a root that boots
// it, then the bundle's tar, taken as a base's bundle is (slimTake,
// bundleOnly), its .deb files among the record's packages. The downloads
// go once it's kept, or refused; a stall keeps them.
func (b PublishedKernels) Download(ctx context.Context, k PublishedKernel) (string, error) {
	key := k.Kernel.Key
	unlock, err := b.lockBuild(ctx, bundleImage, key)
	if err != nil {
		return "", err
	}
	defer unlock()
	if _, err := kernel.ReadRecord(b.Dirs, key); err == nil {
		return key, nil
	}
	files := []baseindex.File{k.record, baseindex.FileOf(k.Kernel.Files, baseindex.RoleKernel)}
	f := fetched{Builds: b.Builds, p: k.Published, kernel: true}
	at, unlockFiles, err := f.fetchLocked(ctx, files)
	defer unlockFiles()
	if err != nil {
		return "", err
	}
	err = f.takeKernel(ctx, at, files, key)
	if pe, ok := errors.AsType[*PublishedError](err); err == nil || ok && pe.Reason == PublishedRefused {
		removeAll(at)
	}
	return key, err
}

// fetchLocked takes files' own locks (lockFiles), which unlock lets go
// of once the caller has taken them, and downloads them, once the images'
// volume has room for them, returning their paths. unlock is a no-op
// when it fails.
func (f fetched) fetchLocked(ctx context.Context, files []baseindex.File) (at []string, unlock func(), err error) {
	unlockFiles, err := lockFiles(ctx, f.Builds, files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := f.space(files); err != nil {
		unlockFiles()
		return nil, func() {}, err
	}
	if at, err = f.fetchAll(ctx, files); err != nil {
		unlockFiles()
		return nil, func() {}, err
	}
	return at, unlockFiles, nil
}

// takeKernel checks the record at at[0] and takes the bundle at at[1],
// files' in order, which must be the bundle of key; then the index's
// snapshot is accepted, as the record's dates bound it.
func (f fetched) takeKernel(ctx context.Context, at []string, files []baseindex.File, key string) error {
	recDir, _, set, err := f.record(at[0], files[0])
	if recDir != "" {
		defer func() { _ = os.RemoveAll(recDir) }()
	}
	if err != nil {
		return refusedBy(err)
	}
	if err := f.takeBundle(at[1], files[1], set, key); err != nil {
		return err
	}
	return PublishedBases(f.Builds).took(ctx, f.p.Index.Snapshot)
}

// fullSet downloads the full set of the modules of the kernel bundle
// with key, kept on this machine, its lock held, when the newest
// published base still lists that bundle with one: done reports whether
// it did. Its file is checked against the index, then as a build's full
// set is, its UUID that of key's full set, and kept read-only in the
// bundle's folder. Anything that keeps it from downloading is said
// (SayFallback) and done is false, so the caller builds it; a stall
// fails.
func (b PublishedKernels) fullSet(ctx context.Context, key string) (done bool, err error) {
	d := downloads(b)
	if !d.wanted() {
		return false, nil
	}
	file, p, err := b.fullSetFile(ctx, key)
	if err == nil && file.Name == "" {
		err = pubNone(errors.New("the newest published base doesn't list this kernel's full set of modules"))
	}
	if err != nil {
		return false, b.SayFallback(ctx, err)
	}
	f := fetched{Builds: b.Builds, p: p, kernel: true}
	files := []baseindex.File{file}
	at, unlockFiles, err := f.fetchLocked(ctx, files)
	defer unlockFiles()
	if err == nil {
		err = f.takeFullSet(at[0], file, key)
		if pe, ok := errors.AsType[*PublishedError](err); err == nil || ok && pe.Reason == PublishedRefused {
			removeAll(at)
		}
	}
	if err != nil {
		return false, b.SayFallback(ctx, err)
	}
	return true, nil
}

// fullSetFile is the full set's file of the bundle with key in the
// newest published base, with that base: a zero File when it lists none.
func (b PublishedKernels) fullSetFile(ctx context.Context, key string) (baseindex.File, Published, error) {
	if err := downloads(b).on(); err != nil {
		return baseindex.File{}, Published{}, err
	}
	p, err := PublishedBases(b.Builds).Index(ctx)
	if err != nil {
		return baseindex.File{}, Published{}, err
	}
	for _, k := range p.Index.Kernels {
		if k.Key == key && k.Arch == archOf(b.Arch) {
			return baseindex.FileOf(k.Files, baseindex.RoleModulesFull), p, nil
		}
	}
	return baseindex.File{}, p, nil
}

// takeFullSet unpacks the full set's gzip at name, the download of file,
// no further than its one file's size, into a folder of its own, checks
// it against the index and as a full set of key's, and keeps it
// read-only in the bundle's folder.
func (f fetched) takeFullSet(name string, file baseindex.File, key string) error {
	dir, err := os.MkdirTemp(f.Dirs.Images(), ".slim-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	r, err := os.Open(name) //nolint:gosec // a path from paths.Dirs: a download checked by its SHA-256
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	zr, err := gzip.NewReader(r)
	if err != nil {
		return refusedBy(slimRefused(file.Name + ": " + err.Error()))
	}
	zr.Multistream(false)
	inner := contentsOf(file)
	c, ok := inner[slimFull]
	take := &slimTake{contents: inner, full: true, bundleOnly: true}
	switch limit := take.caps()[slimFull]; {
	case !ok || len(inner) != 1:
		return refusedBy(slimRefused(file.Name + " doesn't hold " + slimFull + " alone"))
	case c.Size > limit:
		// A build's cap, whatever two keys signed.
		return refusedBy(slimRefused(slimFull + " is over " + strconv.FormatInt(limit>>20, 10) + " MiB"))
	}
	at := filepath.Join(dir, slimFull)
	if err := take.write(at, io.LimitReader(zr, c.Size+1), c.Size, c.Size); err != nil {
		return refusedBy(err)
	}
	full := image.ModulesUUID(key, "full")
	if err := checkErofs(at, "devvm-mods", full[:]); err != nil {
		return refusedBy(slimRefused(slimFull + ": " + err.Error()))
	}
	return readOnly(at, f.Dirs.KernelFile(key, paths.KernelFullFile))
}
