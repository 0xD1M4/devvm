package kernel

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// FindUnused keeps the current bundle and its full set, the kernel each
// slim VM boots and the one before it (a full set only while one of those
// is it), every bundle a backend's disk reads a file of, and what was made
// in the last hour; the rest goes. With no current bundle nothing goes, and
// one that can't be read fails.
func TestFindUnused(t *testing.T) {
	const cur, boot, prev, odd, full, backed, young = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc", "dddddddddddd", "eeeeeeeeeeee", "ffffffffffff", "111111111111"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)
	setup := func(t *testing.T) paths.Dirs {
		t.Helper()
		d := paths.Dirs{Data: t.TempDir()}
		for _, k := range []string{cur, boot, prev, odd, full, backed, young} {
			for _, f := range []string{paths.KernelRecordFile, paths.KernelFullFile} {
				if err := os.MkdirAll(d.Kernel(k), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(d.KernelFile(k, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if k != young {
					must(t, os.Chtimes(d.KernelFile(k, f), old, old))
				}
			}
			if k != young {
				must(t, os.Chtimes(d.Kernel(k), old, old))
			}
		}
		// Not a bundle's folder.
		must(t, os.MkdirAll(d.Kernel("notakey"), 0o700))
		must(t, state.WriteKernelPin(d, state.KernelPin{Current: cur}))
		return d
	}
	d := setup(t)
	vms := []InVM{
		{Boot: Boot{Bundle: boot}, Previous: Boot{Bundle: prev, Full: true}},
		{Boot: Boot{Bundle: full, Full: true}, Unchecked: true, Previous: Boot{Bundle: boot}},
	}
	backing := []string{d.KernelFile(backed, paths.KernelModulesFile), "/elsewhere/" + odd}
	got, err := FindUnused(d, vms, backing, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{odd}; !slices.Equal(got.Bundles, want) {
		t.Errorf("bundles %v, want %v", got.Bundles, want)
	}
	// boot's full set: no VM boots it with the full set; backed's: its
	// subset's file is what a disk reads.
	if want := []string{boot, backed}; !slices.Equal(got.FullSets, want) {
		t.Errorf("full sets %v, want %v", got.FullSets, want)
	}
	// A disk reading the full set keeps it.
	got, err = FindUnused(d, vms, []string{d.KernelFile(backed, paths.KernelFullFile)}, now)
	if err != nil || slices.Contains(got.FullSets, backed) || !slices.Contains(got.Bundles, odd) {
		t.Errorf("with a disk reading backed's full set: %+v, %v", got, err)
	}

	// The bundle the current one replaced stays for an hour after, with its
	// full set, as a start may be moving to it.
	must(t, state.WriteKernelPin(d, state.KernelPin{Current: cur, Made: now.Add(-time.Minute), Replaced: odd}))
	if got, err := FindUnused(d, vms, nil, now); err != nil || slices.Contains(got.Bundles, odd) || slices.Contains(got.FullSets, odd) {
		t.Errorf("the bundle just replaced: %+v, %v", got, err)
	}
	must(t, state.WriteKernelPin(d, state.KernelPin{Current: cur, Made: old, Replaced: odd}))
	if got, err := FindUnused(d, vms, nil, now); err != nil || !slices.Contains(got.Bundles, odd) {
		t.Errorf("the bundle replaced two hours ago: %+v, %v", got, err)
	}

	// No current bundle: nothing goes.
	must(t, os.Remove(d.KernelPin()))
	if got, err := FindUnused(d, nil, nil, now); err != nil || got.Any() {
		t.Errorf("with no current bundle: %+v, %v", got, err)
	}
	// One that can't be read fails.
	must(t, os.WriteFile(d.KernelPin(), []byte("{"), 0o600))
	if _, err := FindUnused(d, nil, nil, now); err == nil {
		t.Error("an unreadable pin didn't fail")
	}
	// No bundles at all: nothing, and no pin read.
	if got, err := FindUnused(paths.Dirs{Data: t.TempDir()}, nil, nil, now); err != nil || got.Any() {
		t.Errorf("with no bundles: %+v, %v", got, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
