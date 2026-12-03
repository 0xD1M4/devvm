package build

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// A published base is built by devvm-basebuild, outside devvm, in a
// container where devvm builds in a VM: the same recipe (slimRecipe's),
// run by every builder through backend.RunSteps, and taken through the
// same checks (slimTake, the packages' taken), into its Env's own
// folders. Its root has every feature, in their order, as a first run
// that takes the default has.

// BaseBuild builds a slim base's root, and a kernel bundle with its full
// set of modules, with a builder of its own (backend.Steps), at a
// snapshot of Ubuntu's archive, for Env's Arch.
type BaseBuild struct{ *Env }

// Root is a slim base's root and kernel bundle as BaseBuild built them,
// kept in its Env's folders: the root and the template in the image
// folder named by the root's key, the bundle in its own.
type Root struct {
	Key    string // the root's key, which names its folder too
	Bundle string // its kernel bundle's key
	// Record is the build's record, a tar in gzip: the snapshot's
	// InRelease files and package lists its build used, as apt.sh end
	// gave them back (N.InRelease, N.Packages), and packages.json, the
	// packages its root and its bundle were made of (state.PackageSet).
	Record []byte
}

// recipe is the root's plan at the snapshot of time at: every feature.
func (b BaseBuild) recipe(at string) (planned, error) {
	in := inputs{features: b.Features(), snapshot: at}
	return slimRecipe{b.Env}.plan(planned{Input: image.Input{Image: image.Base}}, in)
}

// RootKey is the key of the root BaseBuild builds at the snapshot of time
// at (ubuntu.SnapshotTime's form), which needs no network.
func (b BaseBuild) RootKey(at string) (string, error) {
	p, err := b.recipe(at)
	return p.Root, err
}

// Pin is the snapshot of time at, its InRelease files fetched and
// checked, as devvm pins one.
func (b BaseBuild) Pin(ctx context.Context, at string) (state.SnapshotPin, error) {
	snaps, err := Builds(b).snapshots()
	if err != nil {
		return state.SnapshotPin{}, err
	}
	return snaps.Snapshot(ctx, at)
}

// Kernel is the newest kernel the snapshot of time at has for Env's Arch,
// as the daily check reads the live archive (ubuntu.Finder.Kernel), at
// the snapshot service (SnapshotURL's) instead, and dated against the
// snapshot's own time: "" when its pockets with updates name none.
func (b BaseBuild) Kernel(ctx context.Context, at string) (string, error) {
	when, err := ubuntu.ParseSnapshotTime(at)
	if err != nil {
		return "", err
	}
	f, err := Archive(b).finder()
	if err != nil {
		return "", err
	}
	f.Arch, f.Now = archOf(b.Arch), func() time.Time { return when }
	v, err := f.Kernel(ctx, cmp.Or(b.SnapshotURL, ubuntu.SnapshotURL)+"/"+at, time.Time{})
	if errors.Is(err, ubuntu.ErrNoKernel) {
		return "", nil
	}
	return v, err
}

// Root builds the root at the snapshot of time at with r, in which it
// runs every step of the recipe, and keeps what the build gives back
// once it checks out, as devvm's own build does.
func (b BaseBuild) Root(ctx context.Context, r backend.Steps, at string) (Root, error) {
	pin, err := b.Pin(ctx, at)
	if err != nil {
		return Root{}, err
	}
	p, err := b.recipe(at)
	if err != nil {
		return Root{}, err
	}
	pk, err := cache{b.Dirs, b.Assets}.basePackages(p.Root, &pin)
	if err != nil {
		return Root{}, err
	}
	if pk.taken == nil {
		return Root{}, fmt.Errorf("a published base's packages are recorded, never replayed: %s holds a set of %s", b.Dirs.Data, p.Root)
	}
	defer pk.taken.discard()
	take := &slimTake{
		dirs: b.Dirs, assets: b.Assets, key: p.Root, root: p.Root, arch: archOf(b.Arch), snapshot: at, packages: pk.set,
		templateSize: cmp.Or(b.templateSize, backend.SlimTemplateGiB<<30),
	}
	spec := backend.ImageSpec{
		Image: image.Base, Key: p.Root, Root: p.Root, Recipe: p.Recipe, Layout: state.SlimLayout, Net: backend.NetInternet,
		Packages: pk.spec, Slim: &backend.Slim{Take: take.take},
	}
	if err := backend.RunSteps(ctx, r, spec, backend.Around{}); err != nil {
		return Root{}, err
	}
	installed, err := rootPackages(ctx, r)
	if err != nil {
		return Root{}, err
	}
	if _, err := backend.TakeSlim(ctx, r, spec.Slim); err != nil {
		return Root{}, err
	}
	rec, err := kernel.ReadRecord(b.Dirs, take.bundle)
	if err != nil {
		return Root{}, err
	}
	record, err := pk.taken.record(published(pk.taken.set, installed, rec), pin.Time)
	if err != nil {
		return Root{}, err
	}
	return Root{Key: p.Root, Bundle: take.bundle, Record: record}, nil
}

// Bundle builds the kernel bundle of the snapshot of time at with its full
// set of modules, as devvm update's build of one does, with r, and keeps it
// once it checks out; it returns its key.
func (b BaseBuild) Bundle(ctx context.Context, r backend.Steps, at string) (string, error) {
	pin, err := b.Pin(ctx, at)
	if err != nil {
		return "", err
	}
	steps, err := slimRecipe{b.Env}.bundleSteps(at, true)
	if err != nil {
		return "", err
	}
	// Its packages are recorded under a key of its recipe's, as devvm's
	// own build of a bundle alone records them under its build's key
	// (Kernel's, which hashes the backend's origin too): this Env's
	// folders are its own, so only the name has to be one.
	key := image.Input{Image: bundleImage, Recipe: image.Recipe{Steps: steps}, Layout: string(state.SlimLayout)}.Key()
	pk, err := cache{b.Dirs, b.Assets}.basePackages(key, &pin)
	if err != nil {
		return "", err
	}
	if pk.taken != nil {
		defer pk.taken.discard()
	}
	take := &slimTake{dirs: b.Dirs, assets: b.Assets, arch: archOf(b.Arch), snapshot: at, packages: pk.set, bundleOnly: true, full: true}
	spec := backend.ImageSpec{
		Image: bundleImage, Recipe: image.Recipe{Steps: steps}, Layout: state.SlimLayout, Net: backend.NetInternet, Packages: pk.spec,
		Slim: &backend.Slim{Take: take.take},
	}
	if err := backend.RunSteps(ctx, r, spec, backend.Around{}); err != nil {
		return "", err
	}
	if _, err := backend.TakeSlim(ctx, r, spec.Slim); err != nil {
		return "", err
	}
	return take.bundle, nil
}

// rootPackages is each package installed in the root the build made, by
// its name, version and architecture ("name version arch"), as its dpkg
// has them.
func rootPackages(ctx context.Context, r backend.Steps) (map[string]bool, error) {
	var out bytes.Buffer
	argv := []string{"sudo", "chroot", backend.SlimRoot, "dpkg-query", "-W", "-f", "${Package} ${Version} ${Architecture}\n"}
	if err := r.Exec(ctx, argv, backend.ExecOpts{Stdout: &out, Stderr: r.Log()}); err != nil {
		return nil, err
	}
	got := map[string]bool{}
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 3 {
			got[strings.Join(f, " ")] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(got) == 0 {
		return nil, errors.New("the root's dpkg lists no package")
	}
	return got, nil
}

// published is what a published base was made of, of set (what the
// build downloaded, its builder's own tools among it): the packages
// installed in its root, and its bundle's .deb files, by name and order.
func published(set state.PackageSet, installed map[string]bool, rec kernel.Record) state.PackageSet {
	out := state.PackageSet{Recorded: set.Recorded}
	for _, p := range set.Packages {
		inBundle := slices.ContainsFunc(rec.Debs, func(d kernel.Deb) bool { return d.Sum == p.SHA256 })
		if installed[p.Name+" "+p.Version+" "+p.Arch] || inBundle {
			out.Packages = append(out.Packages, p)
		}
	}
	slices.SortFunc(out.Packages, func(a, b state.Package) int {
		return strings.Compare(a.Name+" "+a.Arch, b.Name+" "+b.Arch)
	})
	return out
}

// record is the build's record (Root's Record): the InRelease files and
// package lists t kept, as the build named them, and set as
// packages.json, in a tar in name order, each file root's, read-only and
// of the snapshot's time (at), in gzip with no name or time, so the same
// build gives the same bytes.
func (t *taken) record(set state.PackageSet, at string) ([]byte, error) {
	when, err := ubuntu.ParseSnapshotTime(at)
	if err != nil {
		return nil, err
	}
	set.Recorded = when
	files := map[string]func() ([]byte, error){}
	inRelease := 0
	for _, name := range t.names {
		if strings.HasSuffix(name, ".InRelease") {
			data := t.releases[inRelease]
			inRelease++
			files[name] = func() ([]byte, error) { return data, nil }
			continue
		}
		files[name] = func() ([]byte, error) {
			return os.ReadFile(filepath.Join(t.dir, name)) //nolint:gosec // the build's own folder, a name the take checked
		}
	}
	files["packages.json"] = func() ([]byte, error) { return json.MarshalIndent(set, "", "  ") }
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(zw)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		data, err := files[name]()
		if err != nil {
			return nil, err
		}
		h := &tar.Header{Name: name, Mode: 0o444, Size: int64(len(data)), ModTime: when.UTC(), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
