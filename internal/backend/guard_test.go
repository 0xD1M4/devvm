package backend_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

const (
	baseKey  = "0123456789ab"
	layerKey = "ba9876543210"
)

// Check is the first of a backend's problems, or nil.
func TestCheck(t *testing.T) {
	f := backendtest.New("fake", nil)
	if err := backend.Check(t.Context(), f); err != nil {
		t.Errorf("no problems: %v", err)
	}
	f.Missing = []backend.Problem{{Key: "lima", Msg: msg.ProgramMissing("Lima", "limactl")}, {Key: "qemu", Msg: msg.NoKVM()}}
	if got := msg.IDOf(backend.Check(t.Context(), f)); got != "program_missing" {
		t.Errorf("two problems: %s, want the first", got)
	}
}

func TestImageSpecValidate(t *testing.T) {
	base := backend.ImageSpec{Image: "base", Key: baseKey, Net: backend.NetInternet}
	for _, tc := range []struct {
		name   string
		change func(*backend.ImageSpec)
		err    string // in the error; "" for none
	}{
		{"base", func(*backend.ImageSpec) {}, ""},
		{"offline", func(s *backend.ImageSpec) { s.Net = backend.NetNone }, ""},
		{"a layer", func(s *backend.ImageSpec) { s.Image, s.Key, s.Parent = "base+foo", layerKey, baseKey }, ""},
		{"base --from", func(s *backend.ImageSpec) { s.From = &backend.From{Ref: "node:24"} }, ""},
		{"a layer --from", func(s *backend.ImageSpec) { s.Parent, s.From = layerKey, &backend.From{Ref: "node:24"} }, "only base"},
		{"an unconfined net", func(s *backend.ImageSpec) { s.Net = backend.NetDirect }, "confined"},
		{"the proxy's net", func(s *backend.ImageSpec) { s.Net = backend.NetProxy }, "confined"},
		{"a bad key", func(s *backend.ImageSpec) { s.Key = "../x" }, "invalid image key"},
		{"a bad parent key", func(s *backend.ImageSpec) { s.Parent = "x y" }, "invalid image key"},
		{"no key", func(s *backend.ImageSpec) { s.Key = "" }, "without a key"},
		{"a slim base", func(s *backend.ImageSpec) { slimBase(s) }, ""},
		{"a legacy base's slim files", func(s *backend.ImageSpec) { s.Slim = &backend.Slim{} }, "slim base"},
		{"a slim base without its files", func(s *backend.ImageSpec) { slimBase(s); s.Slim = nil }, "slim base"},
		{"a slim layer's slim files", func(s *backend.ImageSpec) { slimBase(s); s.Parent = layerKey }, "slim base"},
		{"a slim --from base's files", func(s *backend.ImageSpec) { slimBase(s); s.From = &backend.From{Ref: "node:24"} }, "slim base"},
		{"a kernel bundle alone", func(s *backend.ImageSpec) { slimBase(s); s.Bundle, s.Root = true, "" }, ""},
		{"a kernel bundle alone with a root", func(s *backend.ImageSpec) { slimBase(s); s.Bundle = true }, "root's key"},
		{"a slim base without its root's key", func(s *backend.ImageSpec) { slimBase(s); s.Root = "" }, "root's key"},
		{"a slim base's bad root key", func(s *backend.ImageSpec) { slimBase(s); s.Root = "../x" }, "root's key"},
		{"a legacy base with a root's key", func(s *backend.ImageSpec) { s.Root = "fedcba987654" }, "root's key"},
		{"a legacy base's kernel bundle", func(s *backend.ImageSpec) { s.Bundle = true }, "kernel bundle"},
		{"a slim layer's kernel bundle", func(s *backend.ImageSpec) { slimBase(s); s.Slim, s.Parent, s.Bundle = nil, layerKey, true }, "kernel bundle"},
		{"a slim layer", func(s *backend.ImageSpec) { slimLayer(s) }, ""},
		{"a slim layer on the full set", func(s *backend.ImageSpec) { slimLayer(s); s.Kernel.Full = true }, ""},
		{"a slim layer with no kernel", func(s *backend.ImageSpec) { slimLayer(s); s.Kernel = backend.Kernel{} }, "kernel"},
		{"a slim layer's bad kernel", func(s *backend.ImageSpec) { slimLayer(s); s.Kernel.Bundle = "../x" }, "kernel"},
		{"a slim layer's kernel rebuilding", func(s *backend.ImageSpec) { slimLayer(s); s.Kernel.Rebuild = true }, "kernel"},
		{"a legacy layer's kernel", func(s *backend.ImageSpec) {
			s.Image, s.Key, s.Parent, s.Kernel = "base+foo", layerKey, baseKey, backend.Kernel{Bundle: baseKey}
		}, "kernel"},
		{"a slim base's kernel", func(s *backend.ImageSpec) { slimBase(s); s.Kernel = backend.Kernel{Bundle: baseKey} }, "kernel"},
		{"a slim layer without its seal", func(s *backend.ImageSpec) { slimLayer(s); s.Recipe.Steps = s.Recipe.Steps[:1] }, "seal"},
		{"a slim layer's seal before a step", func(s *backend.ImageSpec) {
			slimLayer(s)
			s.Recipe.Steps = append(s.Recipe.Steps, image.Step{Name: "late.sh"})
		}, "seal"},
		{"a legacy layer's seal", func(s *backend.ImageSpec) {
			s.Image, s.Key, s.Parent = "base+foo", layerKey, baseKey
			s.Recipe.Steps = []image.Step{backend.LayerSealStep([]byte("seal\n"))}
		}, "seal"},
		{"a legacy base's chroot", func(s *backend.ImageSpec) {
			s.Recipe.Steps = []image.Step{{Name: "base.sh", Chroot: backend.SlimRoot}}
		}, "chroot"},
		{"another chroot", func(s *backend.ImageSpec) {
			slimBase(s)
			s.Recipe.Steps[0].Chroot = "/"
		}, "chroot"},
	} {
		spec := base
		tc.change(&spec)
		if err := spec.Validate(); (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.err)
		}
	}
}

// slimBase makes s a slim base's: its files given back, base.sh in its
// root.
func slimBase(s *backend.ImageSpec) {
	s.Layout, s.Slim, s.Root = state.SlimLayout, &backend.Slim{}, "fedcba987654"
	s.Recipe.Steps = []image.Step{{Name: "base.sh", Chroot: backend.SlimRoot}}
}

// slimLayer makes s a slim layer's: on a slim base, booting a kernel
// bundle.
func slimLayer(s *backend.ImageSpec) {
	s.Image, s.Key, s.Parent, s.Layout = "base+foo", layerKey, baseKey, state.SlimLayout
	s.Kernel = backend.Kernel{Bundle: "bbbbbbbbbbbb"}
	s.Recipe.Steps = []image.Step{{Name: "foo.sh"}, backend.LayerSealStep([]byte("seal\n"))}
}

func toolsSpec() backend.ToolsSpec {
	return backend.ToolsSpec{
		Name: "node", Base: baseKey, Out: "/d/tools-build", OutAt: "/mnt/devvm-tools", Net: backend.NetInternet,
		Script: backend.Script{Name: "build.sh", Data: []byte("#!/bin/bash\n")},
	}
}

func TestToolsSpecValidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*backend.ToolsSpec)
		format string // the backend's
		err    string // in the error; "" for none
	}{
		{"build.sh's format", func(*backend.ToolsSpec) {}, "", ""},
		{"the backend's own format", func(s *backend.ToolsSpec) { s.Format = "ext4" }, "ext4", ""},
		{"offline", func(s *backend.ToolsSpec) { s.Net = backend.NetNone }, "", ""},
		{"another format", func(s *backend.ToolsSpec) { s.Format = "ext4" }, "", "format"},
		{"an unconfined net", func(s *backend.ToolsSpec) { s.Net = backend.NetDirect }, "", "confined"},
		{"a bad key", func(s *backend.ToolsSpec) { s.Base = "../x" }, "", "invalid image key"},
		{"a relative folder", func(s *backend.ToolsSpec) { s.Out = "out" }, "", "absolute"},
		{"a relative mount", func(s *backend.ToolsSpec) { s.OutAt = "mnt" }, "", "absolute"},
		{"the last of four slots", func(s *backend.ToolsSpec) { s.Slot, s.Slots = 3, 4 }, "", ""},
		{"a slot past the run's", func(s *backend.ToolsSpec) { s.Slot, s.Slots = 2, 2 }, "", "slot"},
		{"a slot with none counted", func(s *backend.ToolsSpec) { s.Slot = 1 }, "", "slot"},
		{"more slots than there are", func(s *backend.ToolsSpec) { s.Slots = backend.MaxToolSlots + 1 }, "", "slot"},
		{"a slot before the first", func(s *backend.ToolsSpec) { s.Slot = -1 }, "", "slot"},
		{"a slim base's kernel", func(s *backend.ToolsSpec) { s.Kernel.Bundle = "bbbbbbbbbbbb" }, "", ""},
		{"a bad kernel", func(s *backend.ToolsSpec) { s.Kernel.Bundle = "../x" }, "", "kernel"},
		{"the full set", func(s *backend.ToolsSpec) { s.Kernel = backend.Kernel{Bundle: "bbbbbbbbbbbb", Full: true} }, "", "kernel"},
		{"a set with no kernel", func(s *backend.ToolsSpec) { s.Kernel.Full = true }, "", "kernel"},
	} {
		spec := toolsSpec()
		tc.change(&spec)
		if err := spec.Validate(tc.format); (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.err)
		}
	}
}

// guardedFake is a registry holding a fake with these capabilities, and
// the fake behind its guard.
func guardedFake(t *testing.T, caps backend.Caps) (*backend.Registry, *backendtest.Fake, backend.Backend) {
	t.Helper()
	f := backendtest.New("fake", caps)
	r, err := backend.NewRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.Lookup("fake")
	return r, f, b
}

// A registry's backend refuses, before the backend sees it, a create,
// start or build that needs a feature it lacks or only emulates
// unreviewed, or a build spec that isn't valid: whatever its caller
// checked first.
func TestGuardRefuses(t *testing.T) {
	ctx := t.Context()
	vmSpec := backend.VMSpec{Name: "devvm-x", Want: backend.Want{Project: "/p", Size: backend.Size{CPUs: 2}}}
	image := backend.ImageSpec{Image: "base+nix", Key: layerKey, Parent: baseKey, Net: backend.NetInternet}
	for _, tc := range []struct {
		name string
		call func(backend.Backend) error
		want string // the refusal's names, or a text in its error
	}{
		{
			"a create without the project mount", func(b backend.Backend) error { return b.CreateVM(ctx, baseKey, vmSpec) },
			"backend_lacks backend=fake feature=project-mount what=devvm-x",
		},
		{"a start with network policy", func(b backend.Backend) error {
			return b.Start(ctx, "devvm-x", backend.Want{}, backend.Confinement{Net: backend.NetProxy})
		}, "backend_unreviewed backend=fake feature=egress-proxy what=devvm-x"},
		{"a start with a size", func(b backend.Backend) error {
			return b.Start(ctx, "devvm-x", backend.Want{Size: backend.Size{DiskGiB: 80}}, backend.Confinement{})
		}, "backend_lacks backend=fake feature=disk what=devvm-x"},
		{
			"a build of the nix layer", func(b backend.Backend) error { _, err := b.BuildImage(ctx, image); return err },
			"backend_lacks backend=fake feature=nix-layer what=base+nix",
		},
		{
			"a build on the internet", func(b backend.Backend) error { return b.BuildTools(ctx, toolsSpec()) },
			"backend_lacks backend=fake feature=build-confinement what=node",
		},
		{"an image build with no key", func(b backend.Backend) error {
			_, err := b.BuildImage(ctx, backend.ImageSpec{Image: "base", Net: backend.NetInternet})
			return err
		}, "without a key"},
		{"a tools build in another format", func(b backend.Backend) error {
			s := toolsSpec()
			s.Format = "ext4"
			return b.BuildTools(ctx, s)
		}, "format"},
		{"a base downloaded", func(b backend.Backend) error {
			return b.ImportBase(ctx, importSpec(), backend.SlimFiles{Key: baseKey, Root: "fedcba987654"})
		}, "backend_lacks backend=fake feature=base-download what=base"},
		{"a layer's files imported", func(b backend.Backend) error {
			s := importSpec()
			s.Parent = layerKey
			return b.ImportBase(ctx, s, backend.SlimFiles{Key: baseKey, Root: "fedcba987654"})
		}, "only a slim base's files"},
		{"files of another key", func(b backend.Backend) error {
			return b.ImportBase(ctx, importSpec(), backend.SlimFiles{Key: layerKey, Root: "fedcba987654"})
		}, "only a slim base's files"},
	} {
		_, f, b := guardedFake(t, backend.Caps{
			backend.FeatureClone: backend.Native, backend.FeatureCPUs: backend.Native,
			backend.FeatureEgressProxy: backend.Emulated(false), backend.FeatureBuildImage: backend.Native,
		})
		err := tc.call(b)
		if got := msg.NamesOf(err); got != tc.want && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, got, tc.want)
		}
		if ms := f.Methods(); len(ms) != 0 {
			t.Errorf("%s: the backend was asked %q", tc.name, ms)
		}
	}
}

// importSpec is a slim base's spec, as a download's ImportBase gets it.
func importSpec() backend.ImageSpec {
	return backend.ImageSpec{Image: "base", Key: baseKey, Root: "fedcba987654", Layout: state.SlimLayout, Net: backend.NetInternet}
}

// What the backend has, or an unreviewed emulation let through, reaches
// it, without a second warning: the caller's own Require gave one.
func TestGuardLetsThrough(t *testing.T) {
	ctx := t.Context()
	r, f, b := guardedFake(t, backend.Caps{
		backend.FeatureClone: backend.Native, backend.FeatureProjectMount: backend.Native,
		backend.FeatureEgressProxy: backend.Emulated(false), backend.FeatureBuildImage: backend.Native,
		backend.FeatureBuildConfinement: backend.Native, backend.FeatureBaseDownload: backend.Native,
	})
	f.ImageKeys = []string{baseKey}
	var warned msg.Recorder
	r.Unreviewed, r.Reporter = backend.ParseUnreviewed("fake:egress-proxy"), &msg.Fake{OnWarn: warned.Add}
	if err := b.CreateVM(ctx, baseKey, backend.VMSpec{Name: "devvm-x", Project: "/p"}); err != nil {
		t.Errorf("CreateVM: %v", err)
	}
	if err := b.Start(ctx, "devvm-x", backend.Want{}, backend.Confinement{Net: backend.NetProxy}); err != nil {
		t.Errorf("Start: %v", err)
	}
	if _, err := b.BuildImage(ctx, backend.ImageSpec{Image: "base", Key: baseKey, Net: backend.NetNone}); err != nil {
		t.Errorf("BuildImage: %v", err)
	}
	if err := b.BuildTools(ctx, toolsSpec()); err != nil {
		t.Errorf("BuildTools: %v", err)
	}
	f.ImageKeys = nil
	if err := b.ImportBase(ctx, importSpec(), backend.SlimFiles{Key: baseKey, Root: "fedcba987654"}); err != nil {
		t.Errorf("ImportBase: %v", err)
	}
	if ms := f.Methods(); !slices.Equal(ms, []string{"CreateVM", "Start", "BuildImage", "BuildTools", "ImportBase"}) {
		t.Errorf("the backend was asked %q", ms)
	}
	if len(warned.Names()) != 0 {
		t.Errorf("warned %q", warned.Names())
	}
}

// forgetful is a backend with the optional Forgetter role.
type forgetful struct {
	*backendtest.Fake
	forgot *[]vmname.VM
}

func (f forgetful) Forget(_ context.Context, vm vmname.VM) error {
	*f.forgot = append(*f.forgot, vm)
	return nil
}

// Unnamed is none.
func (f forgetful) Unnamed(context.Context) ([]backend.Unnamed, error) { return nil, nil }

// ForgetUnnamed deletes nothing.
func (f forgetful) ForgetUnnamed(context.Context, []string) (int, error) { return 0, nil }

// As finds a registry's backend's optional role behind its guard, which
// a type assertion doesn't.
func TestAs(t *testing.T) {
	var forgot []vmname.VM
	k := forgetful{backendtest.New("forgetful", nil), &forgot}
	r, err := backend.NewRegistry(k, backendtest.New("plain", nil))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.Lookup("forgetful")
	if _, ok := b.(backend.Forgetter); ok {
		t.Error("the guard is a Forgetter: As isn't needed")
	}
	if f, ok := backend.As[backend.Forgetter](b); !ok || f.Forget(t.Context(), "devvm-x") != nil || !slices.Equal(forgot, []vmname.VM{"devvm-x"}) {
		t.Errorf("As: no Forgetter behind the guard (forgot %q)", forgot)
	}
	if _, ok := backend.As[backend.Forgetter](k); !ok {
		t.Error("As: no Forgetter on the backend itself")
	}
	plain, _ := r.Lookup("plain")
	if _, ok := backend.As[backend.Forgetter](plain); ok {
		t.Error("As: a Forgetter of a backend without")
	}
	// A guarded backend registered again is guarded once, by its new
	// registry.
	again, err := backend.NewRegistry(b)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := again.Lookup("forgetful")
	if _, ok := backend.As[backend.Forgetter](b2); !ok {
		t.Error("As: no Forgetter behind a registry's guard of a guarded backend")
	}
}

// The guard has every role, guarded: a guarded backend handed on as
// Images or Machines alone still refuses what its backend lacks.
func TestGuardRoles(t *testing.T) {
	_, f, b := guardedFake(t, nil)
	var (
		_ backend.Host         = b
		_ backend.Housekeeping = b
	)
	var im backend.Images = b
	var ms backend.Machines = b
	ctx := t.Context()
	if _, err := im.BuildImage(ctx, backend.ImageSpec{Image: "base", Key: baseKey, Net: backend.NetNone}); msg.IDOf(err) != "backend_lacks" {
		t.Errorf("Images.BuildImage: %v", err)
	}
	if err := ms.CreateVM(ctx, baseKey, backend.VMSpec{Name: "devvm-x", Project: "/p"}); msg.IDOf(err) != "backend_lacks" {
		t.Errorf("Machines.CreateVM: %v", err)
	}
	if got := f.Methods(); len(got) != 0 {
		t.Errorf("the backend was asked %q", got)
	}
}
