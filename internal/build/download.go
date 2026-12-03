package build

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/state"
)

// When a slim base is to be made, devvm downloads its newest published
// base instead of building one, if it can (tryDownload): the index
// PublishedBases.Newest found and checked names this devvm's root and its
// kernel bundle, whose files come with fetch.Resumable under base's and
// the bundle's image locks, each checked against the index's SHA-256
// before anything reads it. The record's checks come first (checkRecord),
// then the bundle's and the root's files go through the take step a local
// build's go through (slimTake), each inner file checked against the
// index and each file system's UUID against its key, and the backend
// makes the image from them (ImportBase). It's recorded as a build's is,
// so layers and VMs take it as one. When downloading isn't possible,
// devvm says why and builds base on this machine; a download that stalls
// keeps what came for the next run, and fails.

// A download's bounds: how long a try may read nothing, how many tries in
// a row may bring nothing, the wait after the first failure, a whole
// try's time on the slowest link, and how often its progress is logged.
const (
	downloadStall   = 60 * time.Second
	downloadTries   = 5
	downloadDelay   = 2 * time.Second
	downloadTimeout = 6 * time.Hour
	downloadEvery   = 2 * time.Second
)

// recordDirPrefix starts the name of the folder in Downloads that a
// downloaded record is unpacked into, then the record's SHA-256, while
// it's checked.
const recordDirPrefix = ".record-"

// PublishedURL is devvmhq/base's address, whose latest release is
// devvm's newest published base, unless a test build's DEVVM_BASE_URL
// says otherwise. GitHub redirects a renamed repository, so it stays.
const PublishedURL = "https://github.com/devvmhq/base"

// downloads makes base from devvm's published base, on the Builds that
// would build it.
type downloads struct{ Builds }

// try makes base from devvm's newest published base, when base, a slim
// base of Ubuntu's own, is to be made: it isn't built at its key now
// (none before a snapshot is pinned), once a run (lookUp). Nothing when
// it's built, for a --from base, for a rebuild's --local (Local), in
// another layout, and with no BaseURL, as the tests' Env has. When
// downloading isn't possible, it says why (fallBackFrom) and returns
// nil, and base is built on this machine; a download that stalled fails
// with base_download_stalled, keeping what came. made is whether base was
// made from the published base, by this devvm or one it waited for.
func (b downloads) try(ctx context.Context) (made bool, err error) {
	if !b.wanted() || b.Local {
		return false, nil
	}
	if done, err := b.baseBuilt(ctx); err != nil || done {
		return false, err
	}
	p, err := b.newest(ctx)
	if err == nil {
		if err = b.download(ctx, p); err == nil {
			return true, nil
		}
	}
	return false, b.fallBackFrom(ctx, err)
}

// wanted reports whether base could come from the published base: a slim
// base of Ubuntu's own, with a BaseURL, which the tests' Env has none of.
func (b downloads) wanted() bool {
	return b.BaseURL != "" && b.From == "" && b.ImageLayout() == state.SlimLayout
}

// newest is the newest published base for this devvm, checked
// (PublishedBases.Newest), when downloading is on: a PublishedError of
// PublishedOff when config.toml's base-download is false, and of
// PublishedBackend for a backend without the base-download feature.
func (b downloads) newest(ctx context.Context) (Published, error) {
	if err := b.on(); err != nil {
		return Published{}, err
	}
	return PublishedBases(b.Builds).Newest(ctx)
}

// on is nil when downloading is on, and otherwise why not: a
// PublishedError of PublishedOff when config.toml's base-download is
// false, and of PublishedBackend for a backend without the base-download
// feature.
func (b downloads) on() error {
	on, err := settings.BaseDownload(b.Dirs)
	switch {
	case err != nil:
		return err
	case !on:
		return &PublishedError{Reason: PublishedOff, Err: errors.New("config.toml's base-download is false")}
	case !b.Review.Allowed(b.Backend, backend.FeatureBaseDownload):
		return &PublishedError{
			Reason: PublishedBackend, backend: b.Backend.Name(),
			Err: fmt.Errorf("the %s backend lacks the %s feature", b.Backend.Name(), backend.FeatureBaseDownload),
		}
	}
	return nil
}

// baseBuilt reports whether base is built at its key now: never before a
// snapshot is pinned.
func (b downloads) baseBuilt(ctx context.Context) (bool, error) {
	in, err := b.inputs()
	if err != nil || in.pin == nil {
		return false, err
	}
	c, err := b.chain(in, image.Base)
	if err != nil {
		return false, err
	}
	done, _, err := b.built(ctx, c.Key())
	return done, err
}

// fallBackFrom is err, a download's end, as try returns it: nil once it
// says why base is built on this machine instead, for a PublishedError;
// err as it is for anything else, a stall among them.
func (b downloads) fallBackFrom(ctx context.Context, err error) error {
	pe, ok := errors.AsType[*PublishedError](err)
	if err == nil || ctx.Err() != nil || !ok {
		return cmp.Or(ctx.Err(), err)
	}
	b.Info(pe.fallBack())
	_, _ = fmt.Fprintf(b.LogWriter(), "the published base: not taken: %v\n", pe.Err)
	return nil
}

// fallBack is the message that says why base is built on this machine
// rather than downloaded, for e's reason.
func (e *PublishedError) fallBack() msg.M {
	switch e.Reason {
	case PublishedOff:
		return msg.BaseDownloadOff()
	case PublishedBackend:
		return msg.BaseDownloadBackend(e.backend)
	case PublishedUnreachable:
		return msg.BaseDownloadUnreachable(e.Err.Error())
	case PublishedNone:
		return msg.BaseDownloadNone(e.Err.Error())
	case PublishedOlder:
		return msg.BaseDownloadOlder(e.pinned, e.published)
	case PublishedRefused:
	}
	return msg.BaseDownloadRefused(e.Err.Error())
}

// download makes base from p, the newest published base, checked, which
// has this devvm's root: at p's snapshot, base's key is the one devvm
// works out, under whose lock it downloads (fetched), unless another
// devvm made it meanwhile.
func (b downloads) download(ctx context.Context, p Published) error {
	in, err := b.inputs()
	if err != nil {
		return err
	}
	in.snapshot = p.Index.Snapshot
	plans, err := b.plan(in, image.Base)
	if err != nil {
		return err
	}
	chain, base := chainOf(plans), plans[0]
	if base.Root != p.Root.Key {
		return pubRefused(fmt.Errorf("its root is %s, not this devvm's %s", p.Root.Key, base.Root))
	}
	key := chain.Key()
	unlock, err := b.lockBuild(ctx, image.Base, key)
	if err != nil {
		return err
	}
	defer unlock()
	done, leftover, err := b.built(ctx, key)
	switch {
	case err != nil || done:
		return err
	case leftover:
		b.Info(msg.ImageLeftover(image.Base, key))
		if err := b.deleteLocked(ctx, key, false); err != nil {
			return err
		}
	}
	return fetched{Builds: b.Builds, p: p, key: key, chain: chain, recipe: base.Recipe}.make(ctx)
}

// fetched is a published base's download into base's image of key, its
// lock held: the root's files and its bundle's in p, base's chain and
// recipe at p's snapshot.
type fetched struct {
	Builds
	p      Published
	key    string
	chain  image.Chain
	recipe image.Recipe
	// kernel is set for a kernel's files alone, which fetchAll's status
	// line says.
	kernel bool
}

// make downloads the record, the root and the bundle, unless it's kept
// already, holding the bundle's lock either way, so devvm gc never
// deletes the bundle base is made on meanwhile, and each file's own lock
// (lockFiles). It checks and takes them, makes the image, then records it
// as a build's: the record's packages in its folder, the snapshot pinned
// (never moved back), its record, the snapshot this machine accepted
// raised, and its bundle the current kernel when none is. What it
// downloaded goes once it's taken, and once it's refused; any other
// failure, such as the backend's, keeps it for the next run.
func (f fetched) make(ctx context.Context) error {
	unlock, err := f.lockBuild(ctx, bundleImage, f.p.Kernel.Key)
	if err != nil {
		return err
	}
	defer unlock()
	files := []baseindex.File{baseindex.FileOf(f.p.Root.Files, baseindex.RoleRecord), baseindex.FileOf(f.p.Root.Files, baseindex.RoleBase)}
	_, err = kernel.ReadRecord(f.Dirs, f.p.Kernel.Key)
	kept := err == nil
	if !kept {
		files = append(files, baseindex.FileOf(f.p.Kernel.Files, baseindex.RoleKernel))
	}
	at, unlockFiles, err := f.fetchLocked(ctx, files)
	defer unlockFiles()
	if err != nil {
		return err
	}
	err = f.takeAll(ctx, at, files, kept)
	if pe, ok := errors.AsType[*PublishedError](err); err == nil || ok && pe.Reason == PublishedRefused {
		removeAll(at)
	}
	return err
}

// takeAll takes the downloaded files at at, files' in order (make's): the
// record, the bundle unless kept, then the root and the template, and
// makes and records the image.
func (f fetched) takeAll(ctx context.Context, at []string, files []baseindex.File, kept bool) error {
	recDir, pin, set, err := f.record(at[0], files[0])
	if recDir != "" {
		defer func() { _ = os.RemoveAll(recDir) }()
	}
	if err != nil {
		return refusedBy(err)
	}
	// The snapshot's files, checked, for a build at it, as the local
	// build that stands in when the rest is refused.
	if err := (snapshotPins{f.Builds}).keepRecord(pin, recDir); err != nil {
		return err
	}
	if !kept {
		if err := f.takeBundle(at[2], files[2], set, f.p.Kernel.Key); err != nil {
			return err
		}
	}
	take := &slimTake{
		dirs: f.Dirs, assets: f.Assets, key: f.key, root: f.p.Root.Key, arch: archOf(f.Arch), snapshot: f.p.Index.Snapshot,
		rootOnly: true, bundle: f.p.Kernel.Key, contents: contentsOf(files[1]), templateSize: f.template(),
	}
	slim, err := readTar(at[1], files[1], take.take)
	if err != nil {
		return refusedBy(err)
	}
	spec := backend.ImageSpec{
		Image: image.Base, Key: f.key, Root: f.p.Root.Key, Recipe: f.recipe, Layout: state.SlimLayout, Net: backend.NetInternet,
	}
	if err := f.Backend.ImportBase(ctx, spec, slim); err != nil {
		return err
	}
	if err := f.keepPackages(recDir, pin, set); err != nil {
		return err
	}
	return f.keep(ctx, pin, take.rootSHA)
}

// takeBundle takes the bundle's tar at name, the download of file, as a
// build's bundle is taken (slimTake, bundleOnly): its .deb files among
// set, the record's packages, and its key key. A check's refusal is
// refusedBy's.
func (f fetched) takeBundle(name string, file baseindex.File, set state.PackageSet, key string) error {
	take := &slimTake{
		dirs: f.Dirs, assets: f.Assets, arch: archOf(f.Arch), snapshot: f.p.Index.Snapshot, packages: func() state.PackageSet { return set },
		bundleOnly: true, contents: contentsOf(file), wantBundle: key,
	}
	if _, err := readTar(name, file, take.take); err != nil {
		return refusedBy(err)
	}
	return nil
}

// refusedBy is err, the end of a check of a download's files, as
// PublishedRefused when a check refused them (a message: slim_refused,
// packages_refused and their kin), in its own words, its why when it has
// one. Anything else, such as a file that can't be written, is this
// machine's failure, as it is.
func refusedBy(err error) error {
	m, ok := errors.AsType[msg.M](err)
	if !ok {
		return err
	}
	if why := m.Value("why"); why != "" {
		return pubRefused(errors.New(why))
	}
	return pubRefused(errors.New(m.Text()))
}

// keep records the image made: the snapshot pinned, its record, then its
// bundle the current kernel when none is.
func (f fetched) keep(ctx context.Context, pin state.SnapshotPin, rootSHA string) error {
	if err := (snapshotPins{f.Builds}).forward(ctx, pin); err != nil {
		return err
	}
	rec := state.Image{
		Name: image.Base, Chain: f.chain.String(), Libc: "gnu", Layout: state.SlimLayout,
		Kernel: f.p.Kernel.Key, Root: f.p.Root.Key, RootSHA256: rootSHA,
		Source: &state.ImageSource{Download: &state.DownloadSource{Serial: f.p.Index.Serial, Index: f.p.SHA256, Tag: baseindex.Tag(f.p.Index.Serial)}},
		Built:  time.Now().UTC().Truncate(time.Second), MadeBy: f.Version,
	}
	if err := state.WriteImage(f.Dirs, f.key, rec); err != nil {
		return err
	}
	if err := PublishedBases(f.Builds).took(ctx, f.p.Index.Snapshot); err != nil {
		return err
	}
	if err := f.firstKernel(ctx, f.p.Kernel.Key, pin.Time); err != nil {
		return err
	}
	f.Info(msg.BaseDownloaded(baseindex.Tag(f.p.Index.Serial)))
	f.Info(msg.ImageReady(image.Base))
	return nil
}

// keepPackages keeps what the root was made of in the image's folder
// (ImagePackages), read-only, apart from the package cache, whose sets
// have their package files: the record's InRelease files, from recDir,
// which anyone can check against Ubuntu's archive key again, the pin
// they make, and the package set. The lists, which these name by their
// SHA-256s, go.
func (f fetched) keepPackages(recDir string, pin state.SnapshotPin, set state.PackageSet) error {
	dir := f.Dirs.ImagePackages(f.key)
	files := map[string][]byte{}
	for name, v := range map[string]any{"packages.json": set, "snapshot.json": pin} {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		files[name] = append(data, '\n')
	}
	names, err := filepath.Glob(filepath.Join(recDir, "*.InRelease"))
	if err != nil {
		return err
	}
	for _, n := range names {
		data, err := os.ReadFile(n) //nolint:gosec // the record's own folder, a name its take checked
		if err != nil {
			return err
		}
		files[filepath.Base(n)] = data
	}
	for name, data := range files {
		if err := state.WriteFileMode(filepath.Join(dir, name), data, 0o444); err != nil {
			return err
		}
	}
	return nil
}

// template is the size a slim base's template must be.
func (f fetched) template() int64 {
	if f.templateSize > 0 {
		return f.templateSize
	}
	return backend.SlimTemplateGiB << 30
}

// space checks that the images' volume has room for files and what they
// hold, but the template, which is kept sparse.
func (f fetched) space(files []baseindex.File) error {
	var need uint64
	for _, file := range files {
		need += uint64(file.Size) //nolint:gosec // a size the index's form has checked is positive
		for _, c := range file.Contents {
			if c.Name != slimTemplateFile {
				need += uint64(c.Size) //nolint:gosec // as above
			}
		}
	}
	if err := os.MkdirAll(f.Dirs.Images(), 0o700); err != nil {
		return err
	}
	return backend.Space{Free: f.FreeSpace}.CheckDir(f.Dirs.Images(), image.Base, need)
}

// fetchAll downloads files at once into Downloads, each under its
// SHA-256, and returns their paths in files' order. A file the index
// lists that's gone (404, 410), over its size or not its SHA-256 is
// refused; one that can't be written is this machine's failure; and a
// run that brought something before it stalled or failed is
// base_download_stalled, its parts kept, but one that brought nothing is
// unreachable, as a network that refuses GitHub's files would be, its
// parts kept too.
func (f fetched) fetchAll(ctx context.Context, files []baseindex.File) ([]string, error) {
	c, err := PublishedBases(f.Builds).client(downloadTimeout)
	if err != nil {
		return nil, pubUnreachable(err)
	}
	if err := state.PrivateDir(f.Dirs.Downloads()); err != nil {
		return nil, err
	}
	at, total := make([]string, len(files)), int64(0)
	for i, file := range files {
		at[i], total = f.Dirs.Download(file.SHA256), total+file.Size
	}
	had := progress(at)
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	status := msg.BaseDownloading
	if f.kernel {
		status = msg.KernelDownloading
	}
	stop := f.Status(status(strconv.FormatInt(total>>20, 10), baseindex.Tag(f.p.Index.Serial)))
	done := f.logProgress(ctx, at, total)
	errs := make([]error, len(files))
	var wg sync.WaitGroup
	for i, file := range files {
		wg.Go(func() {
			// One an earlier run downloaded whole, its SHA-256 the index's.
			if sum, _, err := hashFile(at[i]); err == nil && sum == file.SHA256 {
				return
			}
			if errs[i] = f.resumable(file, at[i]).Download(ctx, c); errs[i] != nil {
				cancel()
			}
		})
	}
	wg.Wait()
	cancel()
	<-done
	stop()
	err = f.fetchFailed(parent, errs, had, progress(at))
	if pe, ok := errors.AsType[*PublishedError](err); ok && pe.Reason == PublishedRefused {
		removeAll(at) // a release that lost a file: none of it is of use
	}
	return at, err
}

// resumable is the download of file into to.
func (f fetched) resumable(file baseindex.File, to string) fetch.Resumable {
	url := strings.TrimSuffix(f.BaseURL, "/") + "/releases/download/" + file.Tag + "/" + file.Name
	return fetch.Resumable{
		URL: url, Path: to, SHA256: file.SHA256, Limit: file.Size,
		Stall: cmp.Or(f.downloadStall, downloadStall), Tries: downloadTries, Delay: cmp.Or(f.downloadDelay, downloadDelay), Log: f.LogWriter(),
	}
}

// fetchFailed is fetchAll's end from each file's errs: nil when none
// failed; the first file that failed for itself decides, but a failure
// in a run that brought nothing (had, got: the bytes downloaded before
// and after) is unreachable, so a network that never lets the rest
// through falls back to a build rather than failing every run.
func (f fetched) fetchFailed(ctx context.Context, errs []error, had, got int64) error {
	var first error
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			first = err
			break
		}
	}
	m, isMsg := errors.AsType[msg.M](first)
	switch {
	case first == nil && ctx.Err() != nil && errs[0] != nil:
		return ctx.Err()
	case first == nil:
		return errors.Join(errs...)
	case fetch.Gone(first), errors.Is(first, fetch.ErrChecksum), errors.Is(first, fetch.ErrTooLarge):
		return pubRefused(fmt.Errorf("a file its index lists: %w", first))
	case errors.Is(first, fetch.ErrWrite):
		return fmt.Errorf("saving devvm's published base in %s: %w", f.Dirs.Downloads(), first)
	case errors.Is(first, fetch.ErrProxy) && isMsg:
		return m // the company proxy's own refusal, such as its password unsaved
	case got <= had:
		return pubUnreachable(first) // nothing came this run: a build stands in, the parts kept
	case f.kernel:
		return msg.KernelDownloadStalled(first.Error())
	}
	return msg.BaseDownloadStalled(first.Error())
}

// progress is how many bytes of the files at paths are here, whole or
// in their parts.
func progress(paths []string) int64 {
	var n int64
	for _, p := range paths {
		for _, name := range []string{p, p + ".part"} {
			if fi, err := os.Stat(name); err == nil {
				n += fi.Size()
			}
		}
	}
	return n
}

// logProgress writes a line to the run log every downloadEvery, of how
// much of total of the files at paths is here, which the status line
// shows, until ctx ends: done is closed then.
func (f fetched) logProgress(ctx context.Context, paths []string, total int64) (done <-chan struct{}) {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		t := time.NewTicker(downloadEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = fmt.Fprintf(f.LogWriter(), "downloaded %d of %d MB\n", progress(paths)>>20, total>>20)
			}
		}
	}()
	return ch
}

// lockFiles holds the lock of each of files (paths.Dirs' DownloadLock), in
// the order of their SHA-256s, so two devvms whose images share a file,
// as two releases' bases of one root may, never write or read it at once;
// one that waited then finds it whole. unlock deletes each lock's file
// before it lets go, which is safe while it's held (platform.LockFile).
func lockFiles(ctx context.Context, b Builds, files []baseindex.File) (unlock func(), err error) {
	if err := os.MkdirAll(b.Dirs.ImageLocks(), 0o700); err != nil {
		return nil, err
	}
	sums := make([]string, 0, len(files))
	for _, f := range files {
		sums = append(sums, f.SHA256)
	}
	slices.Sort(sums)
	sums = slices.Compact(sums)
	var held []func()
	unlock = func() {
		for i := len(held) - 1; i >= 0; i-- {
			_ = os.Remove(b.Dirs.DownloadLock(sums[i]))
			held[i]()
		}
	}
	for _, sum := range sums {
		u, err := platform.LockFile(ctx, b.Dirs.DownloadLock(sum), msg.Waiting(b.Status, msg.BaseDownloadWaiting()))
		if err != nil {
			unlock()
			return nil, err
		}
		held = append(held, u)
	}
	return unlock, nil
}

// removeAll removes the downloaded files at paths, and their parts.
func removeAll(paths []string) {
	for _, p := range paths {
		_ = os.Remove(p)
		_ = os.Remove(p + ".part")
	}
}

// contentsOf is file's inner files, by name.
func contentsOf(file baseindex.File) map[string]baseindex.Inner {
	m := map[string]baseindex.Inner{}
	for _, c := range file.Contents {
		m[c.Name] = c
	}
	return m
}

// readTar hands take the tar stream in the gzip file at name, which
// downloaded file is, its SHA-256 the index's: at most as many bytes as
// the index says its files hold, with their headers, so a stream that
// unpacks past them is cut short and refused.
func readTar[T any](name string, file baseindex.File, take func(io.Reader) (T, error)) (T, error) {
	var zero T
	r, err := os.Open(name) //nolint:gosec // a path from paths.Dirs: a download checked by its SHA-256
	if err != nil {
		return zero, err
	}
	defer func() { _ = r.Close() }()
	zr, err := gzip.NewReader(r)
	if err != nil {
		return zero, slimRefused(file.Name + ": " + err.Error())
	}
	zr.Multistream(false)
	return take(io.LimitReader(zr, tarSize(file.Contents)))
}

// tarSize is the most a tar of contents may be: each file's size and a
// header of its own, padded, two blocks at its end and GNU tar's record
// of 10 KiB, and a header for a folder or a sparse map besides each.
func tarSize(contents []baseindex.Inner) int64 {
	n := int64(10 << 10)
	for _, c := range contents {
		n += c.Size + 512 + 3*512
	}
	return n
}

// record unpacks the record at name, the downloaded file, into a folder
// of its own in Downloads, each of its files one the index lists with
// its SHA-256 and size, and checks it (checkRecord): the snapshot's pin
// and the packages its root and bundle were made of. The folder (dir),
// which the caller deletes, holds its files.
func (f fetched) record(name string, file baseindex.File) (dir string, pin state.SnapshotPin, set state.PackageSet, err error) {
	// Named for the file, whose lock devvm gc takes before it deletes one
	// a killed run left (StaleDownloads).
	if dir, err = os.MkdirTemp(f.Dirs.Downloads(), recordDirPrefix+file.SHA256+"-"); err != nil {
		return "", pin, set, err
	}
	take := &slimTake{contents: contentsOf(file)}
	if _, err := readTar(name, file, func(r io.Reader) (struct{}, error) { return struct{}{}, take.readRecord(r, dir) }); err != nil {
		return dir, pin, set, err
	}
	pin, set, err = cache{f.Dirs, f.Assets}.checkRecord(dir, f.p.Index.Snapshot, PublishedBases(f.Builds).now())
	return dir, pin, set, err
}

// readRecord writes each file of the record's tar stream into dir: only
// the files contents lists, each once, regular, of its size and SHA-256,
// with a record's names.
func (s *slimTake) readRecord(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return slimRefused(err.Error())
		}
		name := path.Clean(h.Name)
		switch c, ok := s.contents[name]; {
		case name == "." && h.Typeflag == tar.TypeDir:
			continue
		case !ok || name != "packages.json" && !listName.MatchString(name):
			return slimRefused("not a file of a record's: " + strconv.Quote(h.Name))
		case h.Typeflag != tar.TypeReg:
			return slimRefused("not a file: " + strconv.Quote(h.Name))
		case seen[name]:
			return slimRefused("twice: " + name)
		default:
			seen[name] = true
			if err := s.write(filepath.Join(dir, name), tr, h.Size, c.Size); err != nil {
				return err
			}
		}
	}
	for name := range s.contents {
		if !seen[name] {
			return slimRefused("no " + name)
		}
	}
	return nil
}

// forward pins p unless the snapshot pinned is newer, under the pin's
// lock: a download never moves the pin back.
func (s snapshotPins) forward(ctx context.Context, p state.SnapshotPin) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	was, err := state.ReadSnapshotPin(s.Dirs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case was.Time >= p.Time:
		return nil
	}
	return s.write(p)
}
