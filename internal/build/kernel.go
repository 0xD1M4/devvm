package build

import (
	"cmp"
	"context"
	"errors"
	"runtime"
	"slices"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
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
		dirs: b.Dirs, assets: b.Assets, arch: runtime.GOARCH, snapshot: pin.Time, packages: pk.set, bundleOnly: true, full: full,
	}
	spec.Packages, spec.Slim = pk.spec, &backend.Slim{Take: take.take}
	_, err = b.Backend.BuildImage(ctx, spec)
	if pk.taken != nil {
		if err != nil {
			pk.taken.discard()
			return "", err
		}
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
