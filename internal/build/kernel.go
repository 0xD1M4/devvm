package build

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/trust"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// A kernel bundle is built on its own, apart from a slim base, when
// devvm update makes a newer kernel current, when the current bundle's
// recipe changed since it was built, and for a bundle's full set of
// modules (design.md's "Kernel updates"). Its build VM is a slim base's,
// confined with the internet, and its recipe the slim build's own steps
// that make the bundle: files.sh, apt.sh begin, build.sh sources, tools,
// bundle and lists, apt.sh end. It makes no image: what it gives back is
// checked as a slim base's bundle is, against the snapshot of its time,
// which devvm fetches and checks for it, and kept in the bundle's folder.

// bundleImage is the name a kernel bundle's build goes by in its spec and
// its messages, which no image has.
const bundleImage = "kernel"

// Kernel builds the kernel bundle that the snapshot of Ubuntu's archive at
// at (ubuntu.SnapshotTime's form) has, with its full set of modules when
// full is set, and returns its key. Its packages are recorded under the
// build's own key, which hashes everything it runs but full, so the full
// set of a bundle this machine built replays its packages with no network
// for them. A bundle kept already under its key stays as it is, and gets
// the full set's image when it lacks one (slimTake's keepBundle).
func (b Builds) Kernel(ctx context.Context, at string, full bool) (string, error) {
	if err := b.pin(ctx, backend.PinFirst); err != nil {
		return "", err
	}
	snaps, err := b.snapshots()
	if err != nil {
		return "", err
	}
	pin, err := snaps.Snapshot(ctx, at)
	if err != nil {
		return "", err
	}
	origin, err := b.Backend.Origin(nil, state.SlimLayout)
	if err != nil {
		return "", err
	}
	steps, err := slimRecipe{b.Env}.bundleSteps(at, false)
	if err != nil {
		return "", err
	}
	// Keyed without full, which the steps then get.
	key := image.Input{Backend: b.Backend.Name(), Image: bundleImage, Recipe: image.Recipe{Origin: origin, Steps: steps}, Layout: string(state.SlimLayout)}.Key()
	if full {
		if steps, err = (slimRecipe{b.Env}).bundleSteps(at, true); err != nil {
			return "", err
		}
	}
	spec := backend.ImageSpec{
		Image: bundleImage, Key: key, Recipe: image.Recipe{Origin: origin, Steps: steps}, Layout: state.SlimLayout, Net: backend.NetInternet, Bundle: true,
	}
	unlock, err := b.lockBuild(ctx, bundleImage, key)
	if err != nil {
		return "", err
	}
	defer unlock()
	// A build of the same key that didn't finish left its build VM.
	if _, leftover, err := b.built(ctx, key); err != nil {
		return "", err
	} else if leftover {
		if err := b.deleteLocked(ctx, key, false); err != nil {
			return "", err
		}
	}
	if err := b.Review.RequireFor(b.Backend, bundleImage, spec.Features()...); err != nil {
		return "", err
	}
	cas, err := trust.Read(b.Dirs.TrustedCAs())
	if err != nil {
		return "", err
	}
	if spec.Trust, err = cas.Build(b.Assets); err != nil {
		return "", err
	}
	if err := (backend.Space{Free: b.FreeSpace}).Check(b.Backend, bundleImage, func(f backend.Floors) uint64 { return f.Image }); err != nil {
		return "", err
	}
	b.Info(msg.KernelBuilding(at))
	b.LogNote()
	return b.buildBundle(ctx, spec, &pin, full)
}

// FullSetBuildable reports whether the kernel bundle with key, kept on
// this machine, has its full set of modules or this devvm can build it:
// a bundle whose key this devvm's recipe no longer gives, as after an
// upgrade that changed a file of the bundle's build, can't have one, as
// its build would give another bundle.
func (b Builds) FullSetBuildable(key string) (bool, error) {
	if kernel.HasFullSet(b.Dirs, key) {
		return true, nil
	}
	rec, err := kernel.ReadRecord(b.Dirs, key)
	if err != nil {
		return false, err
	}
	now, err := image.NewBundle(b.Assets, rec.PackageVersion, rec.Arch, rec.Snapshot, rec.Busybox)
	if err != nil {
		return false, err
	}
	return now.Key() == key, nil
}

// FullSet makes sure the kernel bundle with key, kept on this machine,
// has its full set of modules: downloaded from the newest published base
// when that lists the bundle with one (PublishedKernels' fullSet), and
// otherwise built from the bundle's own snapshot when it lacks one, which
// gives the same bundle, as its key holds everything that made it. A
// damaged full set is refused, naming the file to delete
// (kernel_full_set_damaged), a bundle whose record can't be read names
// its folder and devvm update (kernel_full_set_no_record), and one this
// devvm can't build (FullSetBuildable) isn't built at all
// (kernel_full_set_unbuildable).
func (b Builds) FullSet(ctx context.Context, key string) error {
	full := b.Dirs.KernelFile(key, paths.KernelFullFile)
	kept := func() (bool, error) {
		err := backend.CheckDiskSource(full)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		}
		return false, msg.KernelFullSetDamaged(full, kernel.Version(b.Dirs, key), err.Error()).Because(err)
	}
	if ok, err := kept(); ok || err != nil {
		return err
	}
	// Under the bundle's own lock, looked for again: two launches that both
	// need it build it once. The lock is on the bundle's key; Kernel's own
	// is on its build's key, which hashes the recipe, so the two never meet.
	unlock, err := b.lockBuild(ctx, bundleImage, key)
	if err != nil {
		return err
	}
	defer unlock()
	if ok, err := kept(); ok || err != nil {
		return err
	}
	// The newest published base's, when it still lists the bundle with
	// one: otherwise, saying why, it's built.
	if done, err := (PublishedKernels{b}).fullSet(ctx, key); err != nil || done {
		return err
	}
	rec, err := kernel.ReadRecord(b.Dirs, key)
	if err != nil {
		return msg.KernelFullSetNoRecord(b.Dirs.Kernel(key), err.Error()).Because(err)
	}
	unbuildable := msg.KernelFullSetUnbuildable(b.Dirs.Kernel(key), rec.PackageVersion)
	if ok, err := b.FullSetBuildable(key); err != nil {
		return err
	} else if !ok {
		return unbuildable
	}
	defer b.Status(msg.BuildingFullSet(rec.PackageVersion))()
	got, err := b.Kernel(ctx, rec.Snapshot, true)
	if err != nil {
		return err
	}
	if got != key {
		return unbuildable
	}
	return nil
}

// DeleteKernels deletes what devvm gc found of the kernel bundles that no
// VM boots or falls back to (kernel.FindUnused): u's bundles, and the full
// sets of u's FullSets. It holds the current kernel's lock, under which
// devvm update makes a bundle current, and reads the pin again under it:
// the current bundle stays, and so does the one it replaced and anything
// made in the last hour (kernel.Fresh), as FindUnused keeps them, since
// gc asks between its plan and this. It passes over a bundle whose own
// lock another devvm holds, building its full set (FullSet). It returns how
// many of each it deleted, up to a failure too.
func (b Images) DeleteKernels(ctx context.Context, u kernel.Unused) (bundles, fullSets int, err error) {
	unlock, err := Builds(b).LockKernelPin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	pin, err := state.ReadKernelPin(b.Dirs)
	if err != nil {
		return 0, 0, err
	}
	now := time.Now()
	del := func(key, path string, whole bool) (bool, error) {
		// The current bundle and the one it just replaced, and a bundle or
		// full set made since gc's plan, as while it asked.
		recent := pin.Replaced == key && now.Sub(pin.Made) < kernel.Fresh
		if key == pin.Current || recent || kernel.Recent(path, now) {
			return false, nil
		}
		free, err := b.lockFree(key)
		if msg.IDOf(err) == "image_building" {
			return false, nil
		} else if err != nil {
			return false, err
		}
		defer free()
		if err := os.RemoveAll(path); err != nil || !whole {
			return err == nil, err
		}
		// Its lock's file, safe while held, as deleteLocked's.
		lock, err := state.ImageLock(b.Dirs, key)
		if err == nil {
			if err = os.Remove(lock); errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		}
		return err == nil, err
	}
	for _, key := range u.Bundles {
		done, err := del(key, b.Dirs.Kernel(key), true)
		if err != nil {
			return bundles, fullSets, err
		}
		if done {
			bundles++
		}
	}
	for _, key := range u.FullSets {
		done, err := del(key, b.Dirs.KernelFile(key, paths.KernelFullFile), false)
		if err != nil {
			return bundles, fullSets, err
		}
		if done {
			fullSets++
		}
	}
	return bundles, fullSets, nil
}

// layerKernel checks what the slim layer of name, its top image, declares
// of the kernel (kernel.Declarations) against the current bundle, before
// it's built: a line that isn't a declaration is refused
// (layer_kernel_declaration_bad), and so is an option the kernel doesn't
// build (layer_kernel_feature_missing). It returns the kernel the layer's
// build VM boots: the current bundle, with the full set of modules when
// a layer of name declares an option only that set builds (FullFor),
// which is built first (FullSet). With no current bundle the build is
// refused (kernel_none), and with one that's gone or damaged, naming its
// folder (kernel_bundle_damaged), which devvm update builds again.
func (b Builds) layerKernel(ctx context.Context, name image.Name) (backend.Kernel, error) {
	layers := name.Layers()
	if len(layers) == 0 {
		return backend.Kernel{}, nil
	}
	pin, err := state.ReadKernelPin(b.Dirs)
	if errors.Is(err, fs.ErrNotExist) {
		return backend.Kernel{}, msg.KernelNone(name.Parent().String())
	} else if err != nil {
		return backend.Kernel{}, err
	}
	rec, err := kernel.ReadRecord(b.Dirs, pin.Current)
	if err != nil {
		// devvm update builds a bundle that's gone, and names one it can't.
		return backend.Kernel{}, msg.KernelBundleDamaged(b.Dirs.Kernel(pin.Current), err.Error()).Because(err)
	}
	layer := layers[len(layers)-1]
	data, err := b.LayerData(layer)
	if err != nil {
		return backend.Kernel{}, err
	}
	opts, err := kernel.Declarations(data)
	if d, ok := errors.AsType[*kernel.DeclarationError](err); ok {
		return backend.Kernel{}, msg.LayerKernelDeclarationBad(layer, strconv.Itoa(d.Line), strconv.Quote(d.Text))
	} else if err != nil {
		return backend.Kernel{}, err
	}
	if len(opts) > 0 {
		f, err := kernel.ReadFeatures(b.Dirs, rec.Key)
		if err != nil {
			return backend.Kernel{}, err
		}
		if missing, _ := f.Need(opts); missing != "" {
			return backend.Kernel{}, msg.LayerKernelFeatureMissing(layer, missing, rec.PackageVersion)
		}
	}
	k := backend.Kernel{Bundle: rec.Key, Full: FullFor(b.Env, name, rec.Key)}
	if k.Full {
		if err := b.FullSet(ctx, rec.Key); err != nil {
			return backend.Kernel{}, err
		}
	}
	return k, nil
}

// FullFor reports whether a layer of the image named name, as b reads
// its scripts, declares a kernel option that only the full set of
// bundle's modules builds (kernel.Declarations). A layer that isn't
// there, or whose lines or the bundle's features can't be read, asks
// nothing: its build checks its lines against the bundle it's built
// with.
func FullFor(b *Env, name image.Name, bundle string) bool {
	layers := name.Layers()
	if len(layers) == 0 {
		return false
	}
	f, err := kernel.ReadFeatures(b.Dirs, bundle)
	if err != nil {
		return false
	}
	for _, layer := range layers {
		data, err := b.LayerData(layer)
		if err != nil {
			continue
		}
		opts, err := kernel.Declarations(data)
		if err != nil {
			continue
		}
		if _, full := f.Need(opts); full {
			return true
		}
	}
	return false
}

// buildBundle has the backend build spec, a kernel bundle's build alone
// from the snapshot pin, its full set of modules too when full is set,
// with its packages recorded or replayed under its key as a base's are,
// and returns the bundle's key.
func (b Builds) buildBundle(ctx context.Context, spec backend.ImageSpec, pin *state.SnapshotPin, full bool) (string, error) {
	pk, err := cache{b.Dirs, b.Assets}.basePackages(spec.Key, pin)
	if err != nil {
		return "", err
	}
	take := &slimTake{
		dirs: b.Dirs, assets: b.Assets, arch: archOf(b.Arch), snapshot: pin.Time, packages: pk.set, bundleOnly: true, full: full,
	}
	spec.Packages, spec.Slim = pk.spec, &backend.Slim{Take: take.take}
	_, err = b.Backend.BuildImage(ctx, spec)
	if pk.taken != nil {
		if err != nil {
			pk.taken.discard()
			return "", err
		}
		// The set is the bundle's, which gc keeps it with.
		pk.taken.set.Kernel = take.bundle
		if err := pk.taken.commit(ctx, spec.Key, b.LogWriter(), b.Status); err != nil {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}
	if take.bundle == "" {
		return "", errors.New("the kernel bundle's build gave back no bundle")
	}
	return take.bundle, nil
}

// bundleSteps is a kernel bundle's build's own steps, after the backend's
// (Origin): files.sh with devvm's files after it, apt.sh begin, build.sh
// sources (the snapshot at at), tools, bundle (with full, its full set of
// modules too) and lists, which leaves apt.sh end only the snapshot's
// lists to give back, then apt.sh end.
func (r slimRecipe) bundleSteps(at string, full bool) ([]image.Step, error) {
	b := r.b
	files, err := r.files()
	if err != nil {
		return nil, err
	}
	build, err := image.OwnScript(b.Assets, slimBuild)
	if err != nil {
		return nil, err
	}
	apt, err := image.OwnScript(b.Assets, "layers/apt.sh")
	if err != nil {
		return nil, err
	}
	step := func(args ...string) image.Step {
		return image.Step{Name: slimBuild, Data: build, Args: args, Root: true}
	}
	url := cmp.Or(b.SnapshotURL, ubuntu.SnapshotURL) + "/" + at
	bundle := step("bundle", at)
	if full {
		bundle.Args = slices.Concat(bundle.Args, []string{"full"})
	}
	return []image.Step{
		files,
		{Name: "apt.sh", Data: apt, Args: []string{"begin"}, Root: true},
		step("sources", url), step("tools"), bundle, step("lists", url),
		{Name: "apt.sh", Data: apt, Args: []string{"end"}, Root: true},
	}, nil
}
