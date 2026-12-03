// Package build builds images through a backend and keeps their records:
// base, and layers on it (devvm's built-in ones and the user's). An image is built once per key and
// reused while its key matches; rebuilding one bumps its rebuild counter,
// which changes its key.
//
// Env is what images are built with, and what the groups share: keys,
// layers, the features there are, base's C library. Builds builds and
// rebuilds images; Images lists and deletes them, with their records;
// Choice chooses base's features.
package build

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/from"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/tools"
	"github.com/devvmhq/devvm/internal/trust"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// Env is what images on one backend are built with, shared by Builds,
// Images and Choice; its methods are what they share: image keys and
// chains, the user's layers, the features there are and those chosen,
// base's C library and deleting an image.
type Env struct {
	Dirs    paths.Dirs
	Assets  fs.FS // devvm's own files (assets.FS): layers/, features/, guest/ca.sh
	Backend backend.Backend
	Review  backend.Review // what Backend's features are checked against
	Tools   *tools.Env     // the shared tools image names hold
	// From is the container image base starts from (--from); "" for the
	// backend's own Ubuntu. Its images are apart from other bases'.
	From string
	// Layout is the layout new images get (ImageLayout): the run's
	// (vm.Env.Layout), slim but for a test build's DEVVM_LAYOUT=legacy;
	// legacy when it's left unset.
	Layout state.ImageLayout
	// Snapshots pins the snapshot of Ubuntu's archive a slim base's
	// packages come from; nil for Ubuntu's snapshot service as this
	// machine reaches it (snapshots).
	Snapshots Snapshotter
	// SnapshotAt is the time a slim base's snapshot is pinned at: a test
	// build's DEVVM_SNAPSHOT, or "" for the start of the hour before now.
	SnapshotAt string
	// SnapshotURL is the snapshot service's archive, which a slim base's
	// build gets its packages from: a test build's DEVVM_SNAPSHOT_URL, or
	// "" for Ubuntu's (ubuntu.SnapshotURL).
	SnapshotURL string
	// ArchiveURL is Ubuntu's live archive, which the daily kernel check
	// reads (KernelChecker): a test build's DEVVM_ARCHIVE_URL, or "" for
	// your ubuntu-mirror or Ubuntu's own.
	ArchiveURL string
	// BaseURL is where devvm's published bases are, a repository's
	// releases laid out as GitHub's (PublishedBases): PublishedURL, or a
	// test build's DEVVM_BASE_URL.
	BaseURL string
	// Local is a rebuild's --local: base is built on this machine, never
	// downloaded (downloads).
	Local bool
	// BaseKeys are the base keys' public halves, by role, two of which
	// sign each published base's index: devvm's own (none until the real
	// keys are made), or a test build's DEVVM_BASE_KEYS; none checks
	// nothing out.
	BaseKeys map[minisign.Role]string
	// Now is the clock a published base's dates are checked against; nil
	// for time.Now.
	Now func() time.Time
	// Version is devvm's version, which each image's record keeps.
	Version string
	// Lookup looks up From's digest when building; nil for the internet's
	// (from.NewLookup).
	Lookup *from.Lookup
	// Reporter is where it prints and asks, its caller's, and the run
	// log, for lines that aren't messages.
	msg.Reporter
	// Pick asks which features base gets, each as chosen so far.
	Pick func([]Feature) []Feature
	// Force is a rebuild's --force: it replaces the images built on the
	// one it rebuilds without asking, the answer where it can't ask.
	Force bool
	// FreeSpace returns the free space on the volume holding a path
	// (platform.Host's), checked before each build; nil checks none.
	FreeSpace func(path string) (uint64, error)
	// Building, when set, is called as an image starts to build, once its
	// features are chosen and it's found unbuilt, and never when every
	// image is built: what runs beside a build (a new VM's tools'
	// resolve) starts then. It may be called for each image built.
	Building func()

	// Arch is the architecture a slim base's root is built for (arm64,
	// amd64): "" for this machine's. devvm-basebuild builds the other's
	// under emulation.
	Arch string

	// templateSize is the size a slim base's template must be, in bytes:
	// 0 for backend.SlimTemplateGiB's; tests give a smaller one.
	templateSize int64
	// publishedClient is the client the published base is read and
	// downloaded with: nil for one that reaches it as this machine does
	// (PublishedBases' client); tests give one on a network in memory.
	// downloadStall is how long a download's try may read nothing, and
	// downloadDelay the wait after its first failure: 0 for the
	// constants'.
	publishedClient              *fetch.Client
	downloadStall, downloadDelay time.Duration

	// looked is set once lookUp has run, which holds lookMu: builds on
	// one Env may run at once.
	lookMu sync.Mutex
	looked bool
	// fresh is what the backend pinned for base in this run, "" for
	// nothing; fellBack is set once a build that didn't boot from it
	// pinned an older one (fallBack), which happens once a run. mu
	// guards both.
	mu       sync.Mutex
	fresh    string
	fellBack bool
}

// withReporter is a copy of e's settings, with r as its Reporter, and
// none of a run's own state (lookUp's, and fallBack's), which the copy
// keeps for itself. TestWithReporter fails on a field it doesn't name.
func withReporter(e *Env, r msg.Reporter) *Env {
	return &Env{
		Dirs: e.Dirs, Assets: e.Assets, Backend: e.Backend, Review: e.Review, Tools: e.Tools, From: e.From, Layout: e.Layout,
		Snapshots: e.Snapshots, SnapshotAt: e.SnapshotAt, SnapshotURL: e.SnapshotURL, ArchiveURL: e.ArchiveURL, BaseURL: e.BaseURL,
		Local: e.Local, BaseKeys: e.BaseKeys, Now: e.Now, Version: e.Version, Lookup: e.Lookup, Reporter: r, Pick: e.Pick,
		Force: e.Force, FreeSpace: e.FreeSpace, Building: e.Building, Arch: e.Arch, templateSize: e.templateSize,
		publishedClient: e.publishedClient, downloadStall: e.downloadStall, downloadDelay: e.downloadDelay,
	}
}

// archOf is the architecture a slim base's root is built for: arch (an
// Env's Arch), or this machine's.
func archOf(arch string) string { return cmp.Or(arch, runtime.GOARCH) }

// Builds builds images, and builds them again.
type Builds struct{ *Env }

// Images is the backend's images and their records: listing and deleting
// them.
type Images struct{ *Env }

// Choice is base's features: asking which it gets, or setting them.
type Choice struct{ *Env }

// Names reads and checks images' names against the layers there are.
type Names struct{ *Env }

// ImageLayout is the layout of the images b builds, and of the VMs made
// from them (layoutOn).
func (b *Env) ImageLayout() state.ImageLayout { return layoutOn(b.Layout, b.From) }

// layoutOn is the layout of the images on the base that starts from ref
// (--from) when new images get layout: legacy for a --from base, which
// keeps its own kernel and cloud-init.
func layoutOn(layout state.ImageLayout, ref string) state.ImageLayout {
	if ref != "" {
		return state.LegacyLayout
	}
	return layout
}

// Key returns an image's key as it is now.
func (b *Env) Key(name image.Name) (string, error) {
	c, err := b.Chain(name)
	return c.Key(), err
}

// Chain returns an image's chain as it is now.
func (b *Env) Chain(name image.Name) (image.Chain, error) {
	in, err := b.inputs()
	if err != nil {
		return nil, err
	}
	return b.chain(in, name)
}

// lookUp looks up From's digest and has the backend pin what base starts
// from when nothing is pinned yet (PinOrigin), once a run, before any key
// that builds is worked out: every key holds base's.
func (b Builds) lookUp(ctx context.Context) error {
	b.lookMu.Lock()
	defer b.lookMu.Unlock()
	if b.looked {
		return nil
	}
	if b.From != "" {
		l := b.Lookup
		if l == nil {
			l = from.NewLookup(b.Dirs, b.Reporter, b.proxy())
		}
		if err := l.Refresh(ctx, b.From); err != nil {
			return err
		}
	}
	// A base downloaded needs no build VM, so nothing of Ubuntu's cloud
	// image is pinned for it.
	made, err := (downloads{b}).try(ctx)
	if err != nil {
		return err
	}
	if !made {
		if err := b.pin(ctx, backend.PinFirst); err != nil {
			return err
		}
	}
	if err := (snapshotPins{b}).first(ctx, backend.PinFirst); err != nil {
		return err
	}
	b.looked = true
	return nil
}

// Snapshotter fetches a snapshot of Ubuntu's archive (ubuntu.Finder).
type Snapshotter interface {
	// Snapshot is the snapshot at at (ubuntu.SnapshotTime's form), its
	// InRelease files fetched and checked, and the files, by suite.
	Snapshot(ctx context.Context, at string) (state.SnapshotPin, map[string][]byte, error)
	// SnapshotList is l, one of r's package lists at the snapshot of time
	// at, in gzip, checked: from archives first, by its SHA-256, then
	// from the snapshot service.
	SnapshotList(ctx context.Context, at string, r ubuntu.Release, l ubuntu.List, archives []string) ([]byte, error)
}

// snapshotPins pins the snapshot of Ubuntu's archive a slim base's
// packages come from (state.SnapshotPin). One devvm at a time pins,
// under SnapshotPinLock, so two first builds pin the same snapshot.
type snapshotPins struct{ Builds }

// first pins the snapshot when none is pinned (PinFirst), and says so;
// nothing for any other layout, or another Pin: a rebuild pins anew with
// newest and pin.
func (s snapshotPins) first(ctx context.Context, how backend.Pin) error {
	if s.ImageLayout() != state.SlimLayout || how != backend.PinFirst {
		return nil
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = state.ReadSnapshotPin(s.Dirs)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	p, err := s.newest(ctx)
	if msg.IDOf(err) == "snapshot_unreachable" {
		// The newest snapshot devvm has checked already, as a published
		// base's record leaves one, in its place, saying so.
		stored, ok := s.newestStored()
		if !ok {
			return err
		}
		s.Warn(msg.SnapshotPinnedStored(stored.Time))
		return state.WriteSnapshotPin(s.Dirs, stored)
	}
	if err != nil {
		return err
	}
	return s.write(p)
}

// newest is the snapshot devvm pins now, at SnapshotAt or the start of
// the hour before now, its InRelease files checked, from the store when
// it has them (at); it pins nothing.
func (s snapshotPins) newest(ctx context.Context) (state.SnapshotPin, error) {
	at := s.SnapshotAt
	if at == "" {
		at = ubuntu.SnapshotBefore(time.Now())
	}
	return s.at(ctx, at)
}

// pin pins p, under SnapshotPinLock, and says so.
func (s snapshotPins) pin(ctx context.Context, p state.SnapshotPin) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.write(p)
}

// write writes p, its lock held, and says so.
func (s snapshotPins) write(p state.SnapshotPin) error {
	if err := state.WriteSnapshotPin(s.Dirs, p); err != nil {
		return err
	}
	s.Info(msg.SnapshotPinned(p.Time))
	return nil
}

// lock holds SnapshotPinLock, showing the wait.
func (s snapshotPins) lock(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(s.Dirs.ImageLocks(), 0o700); err != nil {
		return nil, err
	}
	return platform.LockFile(ctx, s.Dirs.SnapshotPinLock(), msg.Waiting(s.Status, msg.SnapshotPinWaiting()))
}

// snapshots is Snapshots, or Ubuntu's snapshot service (SnapshotURL's) as
// this machine reaches it (archive).
func (b Builds) snapshots() (Snapshotter, error) {
	if b.Snapshots != nil {
		return b.Snapshots, nil
	}
	return Archive(b).finder()
}

// Archive is Ubuntu's archive as this machine reaches it, on the Env it
// builds with.
type Archive struct{ *Env }

// finder is Ubuntu's archive as this machine reaches it: through the
// company proxy, trusting your CAs as well as its own, as the cloud
// image's lookups do, with SnapshotURL's snapshot service.
func (b Archive) finder() (*ubuntu.Finder, error) {
	f := ubuntu.New(b.Assets, "")
	f.SnapshotURL, f.CAs = b.SnapshotURL, b.Dirs.TrustedCAs()
	for _, c := range []*fetch.Client{f.Client, f.Lists} {
		if err := onHost(b.Env, c); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// onHost has c reach the network as this machine does, as e has it:
// through the company proxy, trusting your CAs as well as its own.
func onHost(e *Env, c *fetch.Client) error {
	if t := c.Transport(); t != nil && e.proxy() != nil {
		t.Proxy = e.proxy().Route
	}
	pool, err := trust.Pool(e.Dirs.TrustedCAs())
	if err != nil {
		return err
	}
	c.Trust(pool) // nil keeps this machine's own CAs alone
	return nil
}

// KernelChecker is the daily check for a newer kernel, of Ubuntu's live
// archive as this machine reaches it (finder): ArchiveURL, else your
// ubuntu-mirror, else Ubuntu's own for this machine's architecture; and
// of the published base's index, when devvm takes its kernels from there
// (PublishedKernels' On).
func (b Archive) KernelChecker() (kernel.Checker, error) {
	f, err := b.finder()
	if err != nil {
		return kernel.Checker{}, err
	}
	mirror, err := settings.UbuntuMirror(b.Dirs)
	if err != nil {
		return kernel.Checker{}, err
	}
	c := kernel.Checker{Dirs: b.Dirs, Finder: f, Archive: cmp.Or(b.ArchiveURL, mirror)}
	if k := (PublishedKernels{Builds(b)}); k.On() {
		c.Published = k.version
	}
	return c, nil
}

// pin has the backend pin what base starts from, as how asks, and says
// what it pinned.
func (b Builds) pin(ctx context.Context, how backend.Pin) error {
	f, err := b.fromAsRecorded(b.From)
	if err != nil {
		return err
	}
	pinned, err := b.Backend.PinOrigin(ctx, f, how)
	if err != nil {
		return err
	}
	if pinned != "" {
		b.Info(msg.OriginPinned(pinned))
		b.mu.Lock()
		b.fresh = pinned
		b.mu.Unlock()
	}
	return nil
}

// fallBack is err, the end of a build of name: base's that didn't boot
// (backend.ErrBoot) from what the backend pinned in this run says so, has
// the backend pin the newest older one (PinOrigin's PinOlder) and builds
// base on that, once a run. Anything else is err as it is: what was
// pinned before this run booted then.
func (b Builds) fallBack(ctx context.Context, name image.Name, err error) error {
	if !errors.Is(err, backend.ErrBoot) || name != image.Base || b.From != "" {
		return err
	}
	b.mu.Lock()
	failed := b.fresh
	again := failed != "" && !b.fellBack
	b.fellBack = true
	b.mu.Unlock()
	if !again {
		return err
	}
	b.Warn(msg.OriginNoBoot(failed))
	if perr := b.pin(ctx, backend.PinOlder); perr != nil {
		return errors.Join(err, perr)
	}
	return b.buildOnce(ctx, name)
}

// Layers returns base, then the built-in layers and the user's, sorted:
// the scripts in the layers folder with names a layer can have (not a
// shared tool's or a built-in layer's).
func (b *Env) Layers() []string {
	names := slices.Concat([]string{image.Base}, image.Builtins)
	entries, _ := os.ReadDir(b.Dirs.Layers()) // no folder: no layers
	for _, e := range entries {
		n, ok := strings.CutSuffix(e.Name(), ".sh")
		if ok && image.LayerName(n) && !image.IsBuiltin(n) && b.isLayer(n) {
			names = append(names, n)
		}
	}
	slices.Sort(names[1:])
	return names
}

// LayerData is a layer's script as its build runs it: devvm's own for a
// built-in layer, else the user's, each with the prelude before it. A
// user's layer that's gone is an error matching fs.ErrNotExist.
func (b *Env) LayerData(layer string) ([]byte, error) {
	if image.IsBuiltin(layer) {
		return image.OwnScript(b.Assets, "layers/"+layer+".sh")
	}
	data, err := os.ReadFile(b.userLayer(layer))
	if err != nil {
		return nil, err
	}
	return image.WithPrelude(b.Assets, data)
}

func (b *Env) userLayer(layer string) string {
	return filepath.Join(b.Dirs.Layers(), layer+".sh")
}

func (b *Env) isLayer(layer string) bool {
	if image.IsBuiltin(layer) {
		return true
	}
	fi, err := os.Stat(b.userLayer(layer))
	return err == nil && fi.Mode().IsRegular()
}

// Parse reads an image's name as the user gives it (image.ParseName),
// refusing a part that isn't a built-in layer or one of the user's, as
// Check does: the one place a name the user gives is read.
func (b Names) Parse(s string) (image.Name, error) {
	return image.ParseName(s, b.checkLayer)
}

// Check refuses an image name with a part that isn't base, a built-in
// layer or one of the user's layers, bottom first: a shared tool's name
// says shared tools go in a VM, not an image. Names become file names:
// nothing else gets past it. An empty name is one empty part.
func (b Names) Check(name image.Name) error {
	if name == "" {
		return b.checkLayer("")
	}
	for _, p := range name.Layers() {
		if err := b.checkLayer(p); err != nil {
			return err
		}
	}
	return nil
}

// checkLayer refuses a part of an image's name that isn't base, a
// built-in layer or one of the user's layers.
func (b Names) checkLayer(p string) error {
	switch {
	case image.IsTool(p):
		return msg.ToolNotLayer(p)
	case p != image.Base && (!image.LayerName(p) || !b.isLayer(p)):
		return msg.UnknownLayer(p, strings.Join(b.Layers(), " "))
	}
	return nil
}

// ToolTarget is what the shared tools of a new VM on this backend are
// built for: base's C library as it is now, its record's (gnu when it
// isn't built), with the glibc version its record has, for musl its
// digest, and the backend's format.
func (b *Env) ToolTarget() (tools.Target, error) {
	tg := tools.Target{Libc: "gnu", Format: b.Backend.ToolFormat()}
	key, err := b.Key(image.Base)
	if err != nil {
		return tools.Target{}, err
	}
	rec, err := state.ReadImage(b.Dirs, key)
	if _, corrupt := errors.AsType[*state.CorruptError](err); corrupt || errors.Is(err, fs.ErrNotExist) {
		return tg, nil
	} else if err != nil {
		return tools.Target{}, err
	}
	if rec.Libc != "" {
		tg.Libc = rec.Libc
	}
	switch tg.Libc {
	case "gnu":
		tg.Glibc = rec.Glibc
	case "musl":
		tg.Base = rec.Digest
	}
	return tg, nil
}

// Build builds an image, and the images under it, unless they're built.
// Its layers are checked again (Names' Check): one may be gone since its
// name was read.
func (b Builds) Build(ctx context.Context, name image.Name) error {
	if err := Names(b).Check(name); err != nil {
		return err
	}
	if err := b.checkProxy(ctx); err != nil {
		return err
	}
	// Every key holds base's, so its features are chosen first.
	if err := Choice(b).Choose(); err != nil {
		return err
	}
	return b.build(ctx, name)
}

// checkProxy checks the company proxy builds go through, with
// config.toml's password saved (the shared tools' Proxy), before anything
// is asked or built, as a new VM's start does.
func (b Builds) checkProxy(ctx context.Context) error {
	if b.proxy() == nil {
		return nil
	}
	_, err := b.proxy().Upstream(ctx)
	return err
}

// proxy is the company proxy From's registry is asked through (the shared
// tools' Proxy); nil for the environment's.
func (b *Env) proxy() *settings.CompanyProxy {
	if b.Tools == nil {
		return nil
	}
	return b.Tools.Proxy
}

// build builds name and what it's built on, unless they're built, base
// falling back to an older origin when it doesn't boot (fallBack) once its
// first build has let go of its lock.
func (b Builds) build(ctx context.Context, name image.Name) error {
	return b.fallBack(ctx, name, b.buildOnce(ctx, name))
}

// buildOnce is one of build's builds, under a status line, as it looks
// up --from's image and the images built, then builds what's missing.
func (b Builds) buildOnce(ctx context.Context, name image.Name) error {
	defer b.Status(msg.CheckingImage(name.String()))()
	if err := b.lookUp(ctx); err != nil {
		return err
	}
	in, err := b.inputs()
	if err != nil {
		return err
	}
	plans, err := b.plan(in, name)
	if err != nil {
		return err
	}
	chain, p := chainOf(plans), plans[len(plans)-1]
	if p.Missing != "" {
		// Deleted since Names' Check.
		return msg.UnknownLayer(strings.TrimSuffix(p.Missing, ".sh"), strings.Join(b.Layers(), " "))
	}
	digest := ""
	if in.from != nil {
		digest = in.from.Digest
	}
	key := chain.Key()
	// What its key hashes is what it's given.
	spec := backend.ImageSpec{
		Image: name.String(), Key: key, Root: p.Root, Parent: p.Parent, From: p.from, Recipe: p.Recipe, Layout: state.ImageLayout(p.Layout),
		Net: backend.NetInternet,
	}
	// One devvm at a time builds it: another waits, then finds it built,
	// or left over from a build that didn't finish.
	unlock, err := b.lockBuild(ctx, name, key)
	if err != nil {
		return err
	}
	defer unlock()
	// What building it needs, only when it's built: an image the backend
	// has, with its record, needs none of it.
	done, leftover, err := b.built(ctx, key)
	if err != nil {
		return err
	}
	if done {
		return onItsRoot(b.Dirs, name, chain)
	}
	if b.Building != nil {
		b.Building()
	}
	if err := b.Review.RequireFor(b.Backend, name.String(), spec.Features()...); err != nil {
		return err
	}
	if leftover {
		b.Info(msg.ImageLeftover(name.String(), key))
		if err := b.deleteLocked(ctx, key, false); err != nil {
			return err
		}
	}
	for _, f := range p.unknown {
		b.Warn(msg.UnknownFeature(f))
	}
	libc, glibc, rootSHA := "", "", ""
	if parent := name.Parent(); parent != "" {
		if err := b.build(ctx, parent); err != nil {
			return err
		}
		rec, err := state.ReadImage(b.Dirs, spec.Parent)
		if err != nil {
			return err
		}
		libc, glibc, rootSHA = rec.Libc, rec.Glibc, rec.RootSHA256
	}
	// What a slim layer declares of the kernel, checked against the
	// current bundle, which its parent's build made current, and the
	// kernel its build VM boots.
	if spec.SlimLayer() {
		if spec.Kernel, err = b.layerKernel(ctx, name); err != nil {
			return err
		}
	}
	// The user's CAs, trusted while it builds: the image keeps none of
	// them, so its key holds none.
	cas, err := trust.Read(b.Dirs.TrustedCAs())
	if err != nil {
		return err
	}
	if spec.Trust, err = cas.Build(b.Assets); err != nil {
		return err
	}
	// Before anything of this image is made; its parent is built.
	need := func(f backend.Floors) uint64 { return f.Image }
	if name == image.Base {
		need = func(f backend.Floors) uint64 { return f.Base }
	}
	if err := (backend.Space{Free: b.FreeSpace}).Check(b.Backend, name.String(), need); err != nil {
		return err
	}

	switch {
	case b.From != "":
		b.Info(msg.BuildingImageFrom(b.From, name.String(), key))
	case name == image.Base:
		b.Info(msg.BuildingImage(name.String(), key))
		b.Say(msg.BaseBuildTime())
	default:
		b.Info(msg.BuildingImage(name.String(), key))
	}
	b.LogNote()
	out, slim, err := b.buildWith(ctx, spec, name, in.pin)
	if err != nil {
		return err
	}
	// The record is written last: an image without one didn't finish.
	// Every image on a --from base records it and its digest, and every
	// slim image its base's root's SHA-256.
	rec := state.Image{
		Name: name.String(), Chain: chain.String(), From: b.From, Digest: digest, Libc: libc, Glibc: glibc, Layout: spec.Layout,
		RootSHA256: rootSHA, Built: time.Now().UTC().Truncate(time.Second), MadeBy: b.Version,
	}
	if name == image.Base {
		rec.Libc, rec.Glibc = out.Libc, out.Glibc
		if b.From == "" {
			rec.Digest = out.Origin
		}
	}
	bundle := ""
	if slim != nil {
		bundle = slim.bundle
		rec.Kernel, rec.Root, rec.RootSHA256 = bundle, spec.Root, slim.rootSHA
		rec.Source = &state.ImageSource{Build: &state.BuildSource{CloudImage: out.Origin}}
	}
	if rec.Libc == "" {
		rec.Libc = "gnu"
	}
	if err := state.WriteImage(b.Dirs, key, rec); err != nil {
		return err
	}
	if bundle != "" {
		if err := b.firstKernel(ctx, bundle, in.snapshot); err != nil {
			return err
		}
	}
	b.sayFitted(out.Fitted)
	b.Info(msg.ImageReady(name.String()))
	return nil
}

// buildWith has the backend build spec, the image named name: base from
// the backend's own Ubuntu with its packages (basePackages), which a
// recording stores once the image is built, before its record, and a slim
// base's files (slimTake), which it returns once kept, with their kernel
// bundle's key and the root's SHA-256; nil for any other image. A slim
// base is checked against snapshot, the pin its key was worked out from.
func (b Builds) buildWith(ctx context.Context, spec backend.ImageSpec, name image.Name, snapshot *state.SnapshotPin) (backend.Built, *slimTake, error) {
	if name != image.Base || b.From != "" {
		out, err := b.Backend.BuildImage(ctx, spec)
		return out, nil, err
	}
	if spec.Layout != state.SlimLayout {
		snapshot = nil
	} else if snapshot == nil {
		return backend.Built{}, nil, errors.New("a slim base without a pinned snapshot")
	}
	pk, err := snapshotPins{b}.basePackages(ctx, spec.Key, snapshot)
	if err != nil {
		return backend.Built{}, nil, err
	}
	spec.Packages = pk.spec
	var slim *slimTake
	if snapshot != nil {
		slim = &slimTake{
			dirs: b.Dirs, assets: b.Assets, key: spec.Key, root: spec.Root, arch: archOf(b.Arch), snapshot: snapshot.Time, packages: pk.set,
			templateSize: cmp.Or(b.templateSize, backend.SlimTemplateGiB<<30),
		}
		spec.Slim = &backend.Slim{Take: slim.take}
	}
	out, err := b.Backend.BuildImage(ctx, spec)
	if err != nil {
		if pk.taken != nil {
			pk.taken.discard()
		}
		return out, nil, err
	}
	if pk.taken == nil {
		return out, slim, nil
	}
	return out, slim, pk.taken.commit(ctx, spec.Key, b.LogWriter(), b.Status)
}

// onItsRoot checks that name, built in d with chain, is on the bytes of
// its base's root it was built on: a slim layer records its base's root's
// SHA-256, and a base of the same key built again, or downloaded, may
// have other bytes, which the layer's disk, made over the first, can't go
// on. Such a layer is refused, naming it, as nothing new can be built on
// it under its key (slim_root_changed). A base whose record is missing or
// damaged isn't checked, as a VM's start doesn't check it: building base
// again in its place is refused while the layer's image boots its root
// (the backend's image_in_use), so the layer goes on as it was, and the
// next build of base, once nothing boots it, writes the record again.
// Nothing for any other image, or a record from before the root's SHA-256
// was kept.
func onItsRoot(d paths.Dirs, name image.Name, chain image.Chain) error {
	if name == image.Base || len(chain) < 2 {
		return nil
	}
	rec, err := state.ReadImage(d, chain.Key())
	if err != nil || rec.Layout != state.SlimLayout || rec.RootSHA256 == "" {
		return err
	}
	base, err := state.ReadImage(d, chain[0].Key)
	if _, corrupt := errors.AsType[*state.CorruptError](err); corrupt || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if base.RootSHA256 != rec.RootSHA256 {
		return msg.SlimRootChanged(name.String(), chain.Key())
	}
	return nil
}

// firstKernel makes bundle, a slim base's new kernel bundle from the
// snapshot at snapshot, the current one (state.KernelPin) when none is: a
// newer one is devvm update's to make current, so a base built since
// doesn't take VMs back to its own. It reads the pin under its lock, as
// devvm update writes it.
func (b Builds) firstKernel(ctx context.Context, bundle, snapshot string) error {
	unlock, err := b.LockKernelPin(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = state.ReadKernelPin(b.Dirs)
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return state.WriteKernelPin(b.Dirs, state.KernelPin{Current: bundle, Snapshot: snapshot, Made: time.Now().UTC().Truncate(time.Second)})
}

// LockKernelPin holds the lock of the current kernel (state.KernelPin),
// under which a devvm reads it again before it changes it, so two devvms
// never make an older kernel current over a newer one. Nothing else is
// locked under it.
func (b Builds) LockKernelPin(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(b.Dirs.ImageLocks(), 0o700); err != nil {
		return nil, err
	}
	return platform.LockFile(ctx, b.Dirs.KernelPinLock(), msg.Waiting(b.Status, msg.KernelPinWaiting()))
}

// sayFitted says what base got when the backend fitted it to the host
// (backend.Built's Fitted); nothing when it didn't.
func (b Builds) sayFitted(f backend.Size) {
	if f != (backend.Size{}) {
		b.Info(msg.BaseFitted(strconv.Itoa(f.CPUs), strconv.FormatFloat(f.MemoryGiB, 'g', -1, 64)))
	}
}

// lockBuild holds the lock of the image with key, named name, while it's
// built, waiting for another devvm that holds it under a status line
// (image_build_waiting). The system lets go of it when its devvm ends,
// however it ends.
func (b Builds) lockBuild(ctx context.Context, name image.Name, key string) (unlock func(), err error) {
	path, err := state.ImageLock(b.Dirs, key)
	if err != nil {
		return nil, err
	}
	return platform.LockFile(ctx, path, msg.Waiting(b.Status, msg.ImageBuildWaiting(name.String())))
}

// bumpRebuild changes the rebuild counter of the image named name on this
// backend and base, under the counters' lock: two devvms rebuilding at
// once each keep their change.
func (b Builds) bumpRebuild(ctx context.Context, name image.Name) error {
	if err := os.MkdirAll(b.Dirs.ImageLocks(), 0o700); err != nil {
		return err
	}
	unlock, err := platform.LockFile(ctx, b.Dirs.RebuildsLock(), msg.Waiting(b.Status, msg.RebuildsWaiting()))
	if err != nil {
		return err
	}
	defer unlock()
	return state.BumpRebuild(b.Dirs, b.Backend.Name(), b.From, name.String())
}

// lockFree holds the lock of the image with key, for deleting it, unless
// another devvm is building it (image_building).
func (b *Env) lockFree(key string) (unlock func(), err error) {
	path, err := state.ImageLock(b.Dirs, key)
	if err != nil {
		return nil, err
	}
	unlock, ok, err := platform.TryLockFile(path)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, msg.ImageBuilding(key)
	}
	return unlock, nil
}

// building reports whether another devvm is building the image with key.
func (b *Env) building(key string) (bool, error) {
	path, err := state.ImageLock(b.Dirs, key)
	if err != nil {
		return false, err
	}
	return platform.LockHeld(path)
}

// built reports whether the image with key is built: the backend has it,
// and its record. One without a record (leftover) is left over from a
// build that didn't finish, for the caller to delete; the caller holds
// its lock, so no other devvm is building it.
func (b Builds) built(ctx context.Context, key string) (done, leftover bool, err error) {
	keys, err := b.Backend.Images(ctx)
	if err != nil || !slices.Contains(keys, key) {
		return false, false, err
	}
	_, err = state.ReadImage(b.Dirs, key)
	if err == nil {
		return true, false, nil
	}
	if _, corrupt := errors.AsType[*state.CorruptError](err); !corrupt && !errors.Is(err, fs.ErrNotExist) {
		return false, false, err
	}
	return false, true, nil
}

// deleteImage deletes the image with key and its record, unless another
// devvm is building it (image_building), then its lock's file, which a
// build of it makes again.
func (b *Env) deleteImage(ctx context.Context, key string) error {
	unlock, err := b.lockFree(key)
	if err != nil {
		return err
	}
	defer unlock()
	return b.deleteLocked(ctx, key, true)
}

// deleteLocked deletes the image with key and its record, its lock held,
// and the lock's file when unlocking follows (a build that deletes a
// leftover keeps it).
func (b *Env) deleteLocked(ctx context.Context, key string, lockFile bool) error {
	if err := b.Backend.DeleteImage(ctx, key); err != nil {
		return err
	}
	if err := state.RemoveImage(b.Dirs, key); err != nil {
		return err
	}
	if !lockFile {
		return nil
	}
	path, err := state.ImageLock(b.Dirs, key)
	if err != nil {
		return err
	}
	// Safe while held: a devvm that then gets the lock on the removed file
	// tries again (platform.LockFile).
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Image is a built image as List finds it.
type Image struct {
	Key    string
	Name   string // "" for one without a record: a build that didn't finish
	From   string
	Digest string // what its base started from, as its record has it
	Chain  image.Chain
	Layout state.ImageLayout // as its record has it
	// Current is whether its key is still what its inputs hash to. One
	// that isn't is stale: nothing new is built on it.
	Current bool
	// Building is whether another devvm is building it: it has no record
	// and its lock is held. One without a record that isn't is unfinished.
	Building bool
}

// DeleteOrder orders images for deleting, an image before those it's
// built on, for slices.SortStableFunc: unfinished builds first, as a
// refused slim layer's build is one, then the longest chains. A slim
// layer's disk is an overlay of its parent's on Linux, and its instance
// boots its base's root, so its parent can't go before it.
func DeleteOrder(a, b Image) int {
	depth := func(i Image) int {
		if i.Name == "" {
			return math.MaxInt
		}
		return len(i.Chain)
	}
	return cmp.Compare(depth(b), depth(a))
}

// List returns the backend's images, with their records.
func (b Images) List(ctx context.Context) ([]Image, error) {
	keys, err := b.Backend.Images(ctx)
	if err != nil {
		return nil, err
	}
	in, err := b.inputs()
	if err != nil {
		return nil, err
	}
	var out []Image
	for _, key := range keys {
		rec, err := state.ReadImage(b.Dirs, key)
		if _, corrupt := errors.AsType[*state.CorruptError](err); corrupt || errors.Is(err, fs.ErrNotExist) {
			building, err := b.building(key)
			if err != nil {
				return nil, err
			}
			out = append(out, Image{Key: key, Building: building})
			continue
		} else if err != nil {
			return nil, err
		}
		img := Image{Key: key, Name: rec.Name, From: rec.From, Digest: rec.Digest, Chain: image.ParseChain(rec.Chain), Layout: rec.Layout}
		// Each against its own base's inputs, as last recorded.
		if in.from, err = b.fromAsRecorded(rec.From); err != nil {
			return nil, err
		}
		if c, err := b.chain(in, image.Name(rec.Name)); err == nil && c.Key() == key {
			img.Current = true
		}
		out = append(out, img)
	}
	return out, nil
}

// Rebuild builds an image again, from its parent as it is: its rebuild
// counter changes, so it gets a new key, and base first has the backend
// pin the newest of what it starts from (PinOrigin's PinNewest). A slim
// base has no counter: it downloads the newest published base when that's
// newer than the pin, unless Local (published), and otherwise pins the
// newest snapshot of Ubuntu's archive, which gives a new key once the
// snapshot is newer than its own, and builds nothing new until then
// (slimBaseCurrent), asking nothing. Then
// it deletes the stale images (the old one and those built on it among
// them) that no VM uses. When images are built on it, it asks first, and
// where it can't ask returns the question's refusal, unless Force; a
// refusal leaves every pin as it was.
func (b Builds) Rebuild(ctx context.Context, name image.Name) error {
	if err := Names(b).Check(name); err != nil {
		return err
	}
	if err := b.checkProxy(ctx); err != nil {
		return err
	}
	if err := Choice(b).Choose(); err != nil {
		return err
	}
	old, err := b.Key(name)
	if err != nil {
		return err
	}
	// Base starts again from the newest of what it starts from: a slim
	// base from the newest published base, when it's newer than the pin,
	// else from the newest snapshot alone, which moves its root's key, as
	// it has no rebuild counter. Its key at that snapshot is worked out
	// before anything is asked, and pinned only once it's answered.
	slimBase := name == image.Base && b.ImageLayout() == state.SlimLayout
	var newer state.SnapshotPin
	asked := false
	if slimBase {
		done, answered, err := (rebuilding{b}).published(ctx, old)
		if err != nil || done {
			return err
		}
		asked = answered
		// It builds from here on, never looking for the published base
		// again in this run.
		b.Local = true
		var same bool
		if newer, same, err = (rebuilding{b}).slimBaseCurrent(ctx, old); err != nil || same {
			return err
		}
	}
	if !asked {
		imgs, err := Images(b).List(ctx)
		if err != nil {
			return err
		}
		if ok, err := (rebuilding{b}).replaceAbove(imgs, name, old); err != nil || !ok {
			return err
		}
	}
	if name == image.Base {
		if err := b.pin(ctx, backend.PinNewest); err != nil {
			return err
		}
	}
	if slimBase {
		err = (snapshotPins{b}).pin(ctx, newer)
	} else {
		err = b.bumpRebuild(ctx, name)
	}
	if err != nil {
		return err
	}
	if err := b.build(ctx, name); err != nil {
		return err
	}
	return rebuilding{b}.deleteStale(ctx)
}

// rebuilding is Rebuild's steps.
type rebuilding struct{ Builds }

// deleteStale deletes the stale images a rebuild left that no VM uses,
// children first on the slim layout; one a VM uses, or one another devvm
// has started building since, stays, saying so.
func (b rebuilding) deleteStale(ctx context.Context) error {
	imgs, err := Images{b.Env}.List(ctx)
	if err != nil {
		return err
	}
	if b.ImageLayout() == state.SlimLayout {
		slices.SortStableFunc(imgs, DeleteOrder)
	}
	for _, img := range imgs {
		// One another devvm is building isn't left over.
		if img.Current || img.Building {
			continue
		}
		if err := b.deleteImage(ctx, img.Key); err != nil {
			// One a VM uses, or one another devvm has started building
			// since, stays, saying so.
			if m, ok := errors.AsType[msg.M](err); ok {
				b.Warn(m)
				continue
			}
			return err
		}
		if img.Name == "" {
			b.Info(msg.DeletedUnfinishedBuild(img.Key))
		} else {
			b.Info(msg.DeletedOldImage(img.Name, img.Key))
		}
	}
	return nil
}

// published is a slim base's rebuild from the newest published base,
// before anything is pinned: when downloading is on and its snapshot is
// newer than the pin, it asks about the images on base at old, as any
// rebuild does (answered), downloads it, which moves the pin, and deletes
// what's stale (done). Otherwise, and when the download is refused or
// can't be made, it says why (fallBackFrom), and base is built on this
// machine, with no second question once answered. A no is done, changing
// nothing, and a stall fails, keeping what came. Nothing for --local.
func (b rebuilding) published(ctx context.Context, old string) (done, answered bool, err error) {
	d := downloads(b)
	if !d.wanted() || b.Local {
		return false, false, nil
	}
	p, err := d.newest(ctx)
	if err == nil {
		err = PublishedBases(b.Builds).newerThanPin(p.Index)
	}
	if err != nil {
		return false, false, d.fallBackFrom(ctx, err)
	}
	imgs, err := Images{b.Env}.List(ctx)
	if err != nil {
		return false, false, err
	}
	if ok, err := b.replaceAbove(imgs, image.Base, old); err != nil || !ok {
		return true, true, err
	}
	if err := d.download(ctx, p); err != nil {
		return false, true, d.fallBackFrom(ctx, err)
	}
	return true, true, b.deleteStale(ctx)
}

// replaceAbove says which of imgs are built on name at old, the images a
// rebuild replaces, and asks whether to go on, unless Force: false, saying
// nothing changed, when the answer is no.
func (b rebuilding) replaceAbove(imgs []Image, name image.Name, old string) (bool, error) {
	var above []string
	for _, img := range imgs {
		if img.Current && img.Name != name.String() && slices.Contains(img.Chain, image.Link{Name: name.String(), Key: old}) {
			above = append(above, img.Name)
		}
	}
	if len(above) == 0 {
		return true, nil
	}
	b.Say(msg.RebuildReplaces(strings.Join(above, " "), name.String()))
	if b.Force {
		return true, nil
	}
	ok, err := b.Confirm(msg.Continue().AnsweredBy("--force"))
	if err == nil && !ok {
		b.Info(msg.NothingChanged())
	}
	return ok, err
}

// slimBaseCurrent works out a slim base's key at the newest snapshot
// (snapshotPins' newest), pinning nothing: same when it's old, base's key
// now, and the rebuild is then done. The same snapshot is the same base:
// built, there's nothing new to build (slimBaseSame); not built, it's
// built. Otherwise newer is the snapshot to pin.
func (b rebuilding) slimBaseCurrent(ctx context.Context, old string) (newer state.SnapshotPin, same bool, err error) {
	stop := b.Status(msg.CheckingImage(image.Base))
	newer, same, done, err := b.slimBaseSame(ctx, old)
	stop()
	if err != nil || !same || done {
		return newer, same, err
	}
	return newer, true, b.build(ctx, image.Base)
}

// slimBaseSame is slimBaseCurrent's checks, under its status line: newer
// and whether base's key at it is old; then, when it is, the cloud image
// pinned anew and whether base is built (done), its kernel made current
// again when none is.
func (b rebuilding) slimBaseSame(ctx context.Context, old string) (newer state.SnapshotPin, same, done bool, err error) {
	if newer, err = snapshotPins(b).newest(ctx); err != nil {
		return newer, false, false, err
	}
	in, err := b.inputs()
	if err != nil {
		return newer, false, false, err
	}
	in.snapshot, in.pin = newer.Time, &newer
	c, err := b.chain(in, image.Base)
	if err != nil || c.Key() != old {
		return newer, false, false, err
	}
	if err := b.pin(ctx, backend.PinNewest); err != nil {
		return newer, true, false, err
	}
	if done, _, err = b.built(ctx, old); err != nil || !done {
		return newer, true, false, err
	}
	rec, err := state.ReadImage(b.Dirs, old)
	if err != nil {
		return newer, true, false, err
	}
	if err := b.firstKernel(ctx, rec.Kernel, newer.Time); err != nil {
		return newer, true, false, err
	}
	b.Info(msg.RebuildBaseCurrent())
	return newer, true, true, nil
}

// Outdated returns the images a VM was made from that have changed since,
// base first: chain is the VM's, as its state records it. A --from base's
// digest is the one last recorded, so it looks nothing up.
func (b Builds) Outdated(chain string) ([]string, error) {
	in, err := b.inputs()
	if err != nil {
		return nil, err
	}
	return b.outdated(in, image.ParseChain(chain))
}

// WarnIfOutdated warns when an image a VM was made from has changed since
// (Outdated), naming devvm update. It never changes the VM.
func (b Builds) WarnIfOutdated(chain string) error {
	changed, err := b.Outdated(chain)
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		b.Warn(msg.VMOutdated(strings.Join(changed, ", ")))
	}
	return nil
}
