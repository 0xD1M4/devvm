package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// slimGCEnv is a Housekeeping on one fake backend, f, in its own folders.
func slimGCEnv(t *testing.T) (Housekeeping, *backendtest.Fake) {
	t.Helper()
	dir := t.TempDir()
	d := paths.Dirs{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config"), Lima: filepath.Join(dir, "lima")}
	f := backendtest.New("fake", backend.Caps{})
	reg, err := backend.NewRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	return Housekeeping{&Env{Dirs: d, Registry: reg, Reporter: &msg.Fake{}}}, f
}

// listed is a listed image: slim or legacy, with its chain, base's key
// first, its own last; stale unless current; unfinished with no name.
func listed(name string, slim, current bool, chain ...string) ListedImage {
	img := build.Image{Name: name, Current: current}
	names := []string{"base", name}
	for i, k := range chain {
		img.Chain = append(img.Chain, image.Link{Name: names[min(i, 1)], Key: k})
	}
	if len(chain) > 0 {
		img.Key = chain[len(chain)-1]
	}
	if slim {
		img.Layout = state.SlimLayout
	}
	l := build.Listed{Image: img, State: build.StateStale}
	switch {
	case name == "":
		l.State = build.StateUnfinished
	case current:
		l.State = build.StateCurrent
	}
	return ListedImage{Listed: l, Backend: "fake"}
}

// slimState is a slim VM's state, on chain's images, with k its kernel.
func slimState(t *testing.T, chain string, k kernel.InVM) Known {
	t.Helper()
	st := &state.VM{Layout: state.SlimLayout, Chain: chain, Backend: "fake"}
	if err := kernel.Set(st, k); err != nil {
		t.Fatal(err)
	}
	return Known{Name: "devvm-p-0123456789abcd", State: st}
}

// gc keeps a stale slim image while a slim VM's state names it in its
// chain, an image it keeps names it in its record's (a layer, its base,
// until nothing more is kept), or an instance that isn't a stale image's
// boots its root; the rest goes, children first, unfinished builds before
// all. A legacy image goes as it did, whatever a legacy VM's state names,
// and a machine with nothing slim asks no backend anything more.
func TestPlanSlimKeeps(t *testing.T) {
	const base, oldBase, layer, oldLayer, gone, legacy = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd", "eeeeeeeeeeee", "ffffffffffff"
	h, f := slimGCEnv(t)
	imgs := []ListedImage{
		listed("base", true, true, base),
		listed("base", true, false, oldBase),
		listed("base+docker", true, false, oldBase, oldLayer),
		listed("base+docker", true, true, base, layer),
		listed("base", true, false, gone),
		listed("", false, false),
		listed("base", false, false, legacy),
	}
	imgs[5].Key = "111111111111"
	stale := StaleImages(imgs)
	legacyVM := Known{Name: "devvm-q-0123456789abcd", State: &state.VM{Chain: "base=" + legacy, Backend: "fake"}}
	for _, c := range []struct {
		name    string
		vms     []Known
		backing []backend.Backing
		kept    []string
		deleted []string
	}{
		{
			name: "a slim VM on the old layer keeps it and its base",
			vms:  []Known{slimState(t, "base="+oldBase+" base+docker="+oldLayer, kernel.InVM{}), legacyVM},
			kept: []string{oldBase, oldLayer}, deleted: []string{"111111111111", gone, legacy},
		},
		{
			name:    "an instance booting the old base keeps it",
			backing: []backend.Backing{{VM: "devvm-p-0123456789abcd", File: h.Dirs.SlimRoot(oldBase)}},
			kept:    []string{oldBase}, deleted: []string{"111111111111", oldLayer, gone, legacy},
		},
		{
			name:    "the old layer's own instance keeps nothing, as it goes too",
			backing: []backend.Backing{{VM: vmname.VM(vmname.ImagePrefix + oldLayer), File: h.Dirs.SlimRoot(oldBase)}},
			deleted: []string{"111111111111", oldLayer, oldBase, gone, legacy},
		},
	} {
		f.BackingFiles = c.backing
		g, err := h.PlanSlim(t.Context(), &Inventory{VMs: c.vms}, ImageListing{Images: imgs}, stale)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(g.Kept)
		if !slices.Equal(g.Kept, slices.Sorted(slices.Values(c.kept))) {
			t.Errorf("%s: kept %v, want %v", c.name, g.Kept, c.kept)
		}
		var keys []string
		for _, l := range g.Deleted(stale) {
			keys = append(keys, l.Key)
		}
		// Children first: the unfinished build, the layer, then the rest
		// in their order.
		if !slices.Equal(keys, c.deleted) {
			t.Errorf("%s: deleted %v, want %v", c.name, keys, c.deleted)
		}
	}

	// Nothing slim, a state that can't be read included: everything as it
	// was, and no backend asked.
	h, f = slimGCEnv(t)
	legacyOnly := []ListedImage{listed("base", false, false, legacy), listed("base+docker", false, false, legacy, oldLayer)}
	corrupt := Known{Hash: "x", Err: errors.New("corrupt")}
	g, err := h.PlanSlim(t.Context(), &Inventory{VMs: []Known{legacyVM, corrupt}}, ImageListing{Images: legacyOnly}, legacyOnly)
	if err != nil || len(g.Kept) != 0 || g.Kernels.Any() {
		t.Errorf("legacy: %+v, %v", g, err)
	}
	if got := g.Deleted(legacyOnly); len(got) != 2 || got[0].Key != legacy || got[1].Key != oldLayer {
		t.Errorf("legacy order: %v", got)
	}
	if m := f.Methods(); len(m) != 0 {
		t.Errorf("legacy asked the backend %v", m)
	}
}

// Where gc can't tell what a VM boots, a state it can't read or a
// backend that can't list what its instances read, it keeps every stale
// slim image and every kernel bundle.
func TestPlanSlimBlind(t *testing.T) {
	const old, bundle, cur = "bbbbbbbbbbbb", "999999999999", "888888888888"
	for name, setup := range map[string]func(h Housekeeping, f *backendtest.Fake) []Known{
		"a state that can't be read": func(Housekeeping, *backendtest.Fake) []Known {
			return []Known{{Hash: "x", Err: errors.New("corrupt")}}
		},
		"a backend that can't say": func(_ Housekeeping, f *backendtest.Fake) []Known {
			f.Errs = map[string]error{"Backing": errors.New("no limactl")}
			return nil
		},
		"a kernel section that can't be read": func(Housekeeping, *backendtest.Fake) []Known {
			st := &state.VM{Layout: state.SlimLayout, Backend: "fake"}
			if err := state.SetSection(st, kernel.Section, "not a section"); err != nil {
				t.Fatal(err)
			}
			return []Known{{Name: "devvm-p-0123456789abcd", State: st}}
		},
	} {
		h, f := slimGCEnv(t)
		oldBundles(t, h.Dirs, cur, bundle)
		vms := setup(h, f)
		imgs := []ListedImage{listed("base", true, false, old)}
		g, err := h.PlanSlim(t.Context(), &Inventory{VMs: vms}, ImageListing{Images: imgs}, imgs)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(g.Kept, []string{old}) || g.Kernels.Any() {
			t.Errorf("%s: %+v", name, g)
		}
	}
}

// unnamedFake is a backend with leftovers no VM names, or an error for
// them.
type unnamedFake struct {
	*backendtest.Fake
	disks []backend.Unnamed
	err   error
}

func (u unnamedFake) Forget(context.Context, vmname.VM) error { return nil }

func (u unnamedFake) Unnamed(context.Context) ([]backend.Unnamed, error) { return u.disks, u.err }

func (u unnamedFake) ForgetUnnamed(context.Context, []string) (int, error) { return len(u.disks), nil }

// gc --orphans lists each backend's disks no VM names, but a skipped
// backend's; one that can't say is a backend that didn't answer, never
// one with none.
func TestUnnamedOf(t *testing.T) {
	disk := backend.Unnamed{Name: "devvm-build-01234567-root", Size: 4096}
	a := unnamedFake{Fake: backendtest.New("a", backend.Caps{}), disks: []backend.Unnamed{disk}}
	b := unnamedFake{Fake: backendtest.New("b", backend.Caps{}), err: errors.New("no limactl")}
	c := unnamedFake{Fake: backendtest.New("c", backend.Caps{}), disks: []backend.Unnamed{disk}}
	reg, err := backend.NewRegistry(a, b, c)
	if err != nil {
		t.Fatal(err)
	}
	var r LeftoverReport
	got := Housekeeping{&Env{Registry: reg}}.unnamedOf(t.Context(), map[string]bool{"c": true}, &r)
	if len(got) != 1 || got[0].Backend != "a" || !slices.Equal(r.Unknown, []string{"b"}) {
		t.Errorf("unnamed %+v, unknown %v", got, r.Unknown)
	}
	if n, size := UnnamedSize(got); n != 1 || size != 4096 {
		t.Errorf("UnnamedSize = %d, %d", n, size)
	}
}

// oldBundles makes kernel bundles with these keys, made two hours ago,
// the first current.
func oldBundles(t *testing.T, d paths.Dirs, keys ...string) {
	t.Helper()
	then := time.Now().Add(-2 * time.Hour)
	for _, k := range keys {
		if err := os.MkdirAll(d.Kernel(k), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d.Kernel(k), then, then); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.WriteKernelPin(d, state.KernelPin{Current: keys[0]}); err != nil {
		t.Fatal(err)
	}
}

// gc deletes the kernel bundles no slim VM boots or falls back to, never
// the current one or one a VM's state names, and a backend's disk that
// reads a bundle's file keeps it; Apply deletes them, and the current
// bundle stays even when it changed since the plan.
func TestPlanSlimKernels(t *testing.T) {
	const cur, boot, prev, odd, backed = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd", "eeeeeeeeeeee"
	h, f := slimGCEnv(t)
	oldBundles(t, h.Dirs, cur, boot, prev, odd, backed)
	f.BackingFiles = []backend.Backing{{VM: "devvm-p-0123456789abcd", File: h.Dirs.KernelFile(backed, paths.KernelModulesFile)}}
	vms := []Known{slimState(t, "", kernel.InVM{Boot: kernel.Boot{Bundle: boot}, Previous: kernel.Boot{Bundle: prev}})}
	g, err := h.PlanSlim(t.Context(), &Inventory{VMs: vms}, ImageListing{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(g.Kernels.Bundles, []string{odd}) || len(g.KernelVersions) != 1 {
		t.Fatalf("bundles %+v", g)
	}
	// A remake whose new machine was made, of a VM now legacy: the old
	// machine, aside, keeps its kernel for an undo.
	aside := &state.VM{Backend: "fake"}
	if err := state.SetSection(aside, remakeSection, remakeInVM{Image: "base", Made: true, Was: &rereadInVM{Kernel: kernel.InVM{Boot: kernel.Boot{Bundle: odd}}}}); err != nil {
		t.Fatal(err)
	}
	withRemake := append(slices.Clone(vms), Known{Name: "devvm-q-0123456789abcd", State: aside})
	if g, err := h.PlanSlim(t.Context(), &Inventory{VMs: withRemake}, ImageListing{}, nil); err != nil || g.Kernels.Any() {
		t.Errorf("the old machine's kernel: %+v, %v", g.Kernels, err)
	}
	b := &build.Env{Dirs: h.Dirs, Backend: f, Reporter: &msg.Fake{}}
	p := GCPlan{Slim: g, cache: build.Images{Env: b}}
	done, err := p.Apply(t.Context())
	if err != nil || done.Kernels != 1 {
		t.Fatalf("Apply = %+v, %v", done, err)
	}
	for _, k := range []string{cur, boot, prev, backed} {
		if kernel.Gone(h.Dirs, k) {
			t.Errorf("%s went", k)
		}
	}
	if !kernel.Gone(h.Dirs, odd) {
		t.Error("the bundle no VM boots stayed")
	}
	// Made current since: it stays.
	oldBundles(t, h.Dirs, odd)
	if done, err := p.Apply(t.Context()); err != nil || done.Kernels != 0 || kernel.Gone(h.Dirs, odd) {
		t.Errorf("the bundle made current since: %+v, %v", done, err)
	}
}
