package vm

import (
	"context"
	"slices"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// What devvm gc and devvm space do with the slim layout (design.md's
// "gc"). A slim VM boots its base's root, in that image's folder, and
// its kernel bundle's files at every start, so gc keeps a stale slim image
// while a VM's state or an image's record names its key, or a backend's
// instance boots its root (backend.Housekeeping's Backing), and the
// kernel bundles each VM boots or falls back to (kernel.FindUnused). It
// deletes the stale images it doesn't keep children first, so a slim
// layer, or a refused build of one, goes before its parent, whose disk it
// may be an overlay of. A machine with nothing slim on it does as it did.

// SlimGC is what devvm gc keeps and deletes of the slim layout, gathered
// before it asks.
type SlimGC struct {
	// Kept are the keys of the stale slim images gc keeps, as a VM or an
	// image needs them.
	Kept []string
	// Kernels are the kernel bundles and full sets of modules gc deletes,
	// with what each takes and its kernel's package version, in order.
	Kernels               kernel.Unused
	KernelsSize, FullSize int64
	KernelVersions        []string
	FullVersions          []string
	// slim is whether anything on this machine is: else gc does as it did.
	slim bool
}

// Deleted is stale, the stale images, as gc deletes them: but those it
// keeps, and with anything slim on this machine children first
// (childrenFirst).
func (g SlimGC) Deleted(stale []ListedImage) []ListedImage {
	if !g.slim {
		return stale
	}
	out := slices.DeleteFunc(slices.Clone(stale), func(l ListedImage) bool { return slices.Contains(g.Kept, l.Key) })
	return childrenFirst(out)
}

// Keeps reports whether gc keeps the stale image with key.
func (g SlimGC) Keeps(key string) bool { return slices.Contains(g.Kept, key) }

// PlanSlim gathers what gc keeps and deletes of the slim layout, by the
// inventory inv and the images l lists, stale the stale ones among them.
// Nothing is kept for nothing slim: a machine with no slim image, VM or
// kernel bundle asks no backend anything more. Where it can't tell what a
// VM boots, as a state or a backend can't be read, it keeps every stale
// slim image and every kernel bundle.
func (h Housekeeping) PlanSlim(ctx context.Context, inv *Inventory, l ImageListing, stale []ListedImage) (SlimGC, error) {
	var g SlimGC
	bundles, err := kernel.Bundles(h.Dirs)
	if err != nil {
		return g, err
	}
	if !anySlim(inv, l.Images) && len(bundles) == 0 {
		return g, nil
	}
	g.slim = true
	backing, blind := h.backing(ctx, inv, l.Images)
	vms, unknown := slimKernels(inv)
	blind = blind || unknown
	var candidates []ListedImage
	for _, img := range stale {
		if img.Layout == state.SlimLayout {
			candidates = append(candidates, img)
		}
	}
	if blind {
		for _, c := range candidates {
			g.Kept = append(g.Kept, c.Key)
		}
		return g, nil
	}
	g.Kept = keptSlim(h.Dirs, inv, l.Images, candidates, backing)
	files := make([]string, 0, len(backing))
	for _, b := range backing {
		files = append(files, b.File)
	}
	if g.Kernels, err = kernel.FindUnused(h.Dirs, vms, files, time.Now()); err != nil {
		return g, err
	}
	for _, k := range g.Kernels.Bundles {
		g.KernelsSize += platform.Du(h.Dirs.Kernel(k))
		g.KernelVersions = append(g.KernelVersions, kernel.Version(h.Dirs, k)+" ("+k+")")
	}
	for _, k := range g.Kernels.FullSets {
		g.FullSize += platform.Du(h.Dirs.KernelFile(k, paths.KernelFullFile))
		g.FullVersions = append(g.FullVersions, kernel.Version(h.Dirs, k)+" ("+k+")")
	}
	return g, nil
}

// anySlim reports whether a VM's state or an image is slim. A state that
// can't be read isn't: without a slim image or kernel bundle, there's
// nothing slim for gc to keep.
func anySlim(inv *Inventory, imgs []ListedImage) bool {
	for _, k := range inv.VMs {
		if k.State != nil && k.State.Layout == state.SlimLayout {
			return true
		}
	}
	return slices.ContainsFunc(imgs, func(l ListedImage) bool { return l.Layout == state.SlimLayout })
}

// backing is the files every backend's instances read (Backing), and
// blind when a backend some VM's state names, or that lists an image,
// can't say: then what its VMs boot is unknown. One that's neither, not
// installed say, has none.
func (h Housekeeping) backing(ctx context.Context, inv *Inventory, imgs []ListedImage) (all []backend.Backing, blind bool) {
	for _, be := range h.Registry.All() {
		bs, err := be.Backing(ctx)
		if err != nil {
			has := slices.ContainsFunc(imgs, func(l ListedImage) bool { return l.Backend == be.Name() })
			blind = blind || inv.Used(be.Name()) || has
			continue
		}
		all = append(all, bs...)
	}
	return all, blind
}

// slimKernels is the kernel section of each slim VM's state, with the
// one a remake keeps for the old machine it set aside (remakeInVM's
// Was), which its undo gives back, whatever layout the new machine has;
// unknown when a state, a slim VM's kernel section or a remake's can't be
// read.
func slimKernels(inv *Inventory) (vms []kernel.InVM, unknown bool) {
	for _, k := range inv.VMs {
		if k.Err != nil {
			return nil, true
		}
		if k.State == nil {
			continue
		}
		r, err := state.Section[remakeInVM](k.State, remakeSection)
		if err != nil {
			return nil, true
		}
		if r.Made && r.Was != nil {
			vms = append(vms, r.Was.Kernel)
		}
		if k.State.Layout != state.SlimLayout {
			continue
		}
		in, err := kernel.Of(k.State)
		if err != nil {
			return nil, true
		}
		vms = append(vms, in)
	}
	return vms, false
}

// keptSlim is the keys of the candidates, stale slim images, that gc
// keeps: those a slim VM's state names in its chain, an image that isn't
// a candidate names in its record's chain (a layer, its parent), or an
// instance that isn't a candidate's boots the root of.
func keptSlim(d paths.Dirs, inv *Inventory, imgs, candidates []ListedImage, backing []backend.Backing) []string {
	isCandidate := map[string]bool{}
	for _, c := range candidates {
		isCandidate[c.Key] = true
	}
	need := map[string]bool{}
	for _, k := range inv.VMs {
		if k.State != nil && k.State.Layout == state.SlimLayout {
			for _, link := range image.ParseChain(k.State.Chain) {
				need[link.Key] = true
			}
		}
	}
	for _, img := range imgs {
		if !isCandidate[img.Key] {
			for _, link := range img.Chain {
				need[link.Key] = true
			}
		}
	}
	for _, b := range backing {
		if key, ok := b.VM.ImageKey(); ok && isCandidate[key] {
			continue
		}
		for _, c := range candidates {
			if b.File == d.SlimRoot(c.Key) {
				need[c.Key] = true
			}
		}
	}
	// Each chain names every image under its own, so a kept layer's base
	// is needed already: an instance boots only a base's root.
	var out []string
	for _, c := range candidates {
		if need[c.Key] {
			out = append(out, c.Key)
		}
	}
	return out
}

// childrenFirst orders stale images for deleting, an image before those
// it's built on (build.DeleteOrder). Its order is stable otherwise.
func childrenFirst(imgs []ListedImage) []ListedImage {
	out := slices.Clone(imgs)
	slices.SortStableFunc(out, func(a, b ListedImage) int { return build.DeleteOrder(a.Image, b.Image) })
	return out
}

// Unnamed is a backend's leftovers that none of its VMs names
// (backend.Forgetter's Unnamed), which gc --orphans deletes.
type Unnamed struct {
	Backend string
	Disks   []backend.Unnamed
}

// unnamedOf lists each backend's leftovers that none of its VMs names, but
// those of skipped backends; a backend that can't say is unknown.
func (h Housekeeping) unnamedOf(ctx context.Context, skipped map[string]bool, r *LeftoverReport) []Unnamed {
	var out []Unnamed
	for _, be := range h.Registry.All() {
		f, ok := backend.As[backend.Forgetter](be)
		if !ok || skipped[be.Name()] {
			continue
		}
		ds, err := f.Unnamed(ctx)
		if err != nil {
			r.unknown(be.Name())
			continue
		}
		if len(ds) > 0 {
			out = append(out, Unnamed{Backend: be.Name(), Disks: ds})
		}
	}
	return out
}

// UnnamedSize is how many disks us lists, and the disk they take.
func UnnamedSize(us []Unnamed) (count int, n int64) {
	for _, u := range us {
		for _, d := range u.Disks {
			count++
			n += d.Size
		}
	}
	return count, n
}

// forgetUnnamed deletes us, each backend's, returning how many it deleted.
func (h Housekeeping) forgetUnnamed(ctx context.Context, us []Unnamed) (int, error) {
	n := 0
	for _, u := range us {
		be, ok := h.Registry.Lookup(u.Backend)
		if !ok {
			continue
		}
		f, ok := backend.As[backend.Forgetter](be)
		if !ok {
			continue
		}
		names := make([]string, 0, len(u.Disks))
		for _, d := range u.Disks {
			names = append(names, d.Name)
		}
		done, err := f.ForgetUnnamed(ctx, names)
		n += done
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// deleteKernels deletes g's kernel bundles and full sets on b
// (build.Images.DeleteKernels).
func deleteKernels(ctx context.Context, b build.Images, g SlimGC) (bundles, full int, err error) {
	if !g.Kernels.Any() {
		return 0, 0, nil
	}
	return b.DeleteKernels(ctx, g.Kernels)
}
