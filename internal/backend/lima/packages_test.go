package lima

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A build's packages go into its VM before the recipe's steps, unpacked
// as root into an emptied PackagesDir, and its out/ comes back after the
// steps as a tar stream, before PackagesDir is deleted.
func TestBuildImagePackages(t *testing.T) {
	l, f := buildLima(t, "darwin", "")
	inst := "devvm-img-" + baseKey
	f.stdout = map[string]string{"limactl shell --start=false --workdir / " + inst + " sh -c cd '/' && exec 'sudo' 'sh' '-c' 'mkdir -p": "what came out"}
	var took string
	spec := baseSpec(t, l)
	spec.Packages = &backend.Packages{
		Send: func(w io.Writer) error { _, err := io.WriteString(w, "what goes in"); return err },
		Take: func(r io.Reader) error { b, err := io.ReadAll(r); took = string(b); return err },
	}
	if _, err := l.BuildImage(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if took != "what came out" {
		t.Errorf("took %q", took)
	}
	var steps []string
	for _, c := range f.calls {
		line := c.line()
		switch {
		case strings.Contains(line, "tar -x -C"):
			steps = append(steps, "in")
			d := `'\''/var/cache/devvm/packages'\''`
			if c.stdin != "what goes in" || !strings.Contains(line, "'rm -rf "+d+" && mkdir -p "+d+" && tar -x -C "+d+"'") {
				t.Errorf("in: %s, %q", line, c.stdin)
			}
		case strings.Contains(line, "tar -c -C"):
			steps = append(steps, "out")
		case strings.Contains(line, "'sudo' 'rm' '-rf' '/var/cache/devvm/packages'"):
			steps = append(steps, "rm")
		case strings.HasSuffix(line, inst+" bash -s"):
			steps = append(steps, "base.sh")
		}
	}
	if want := []string{"in", "base.sh", "out", "rm"}; !slices.Equal(steps, want) {
		t.Errorf("steps %q, want %q", steps, want)
	}
}

// What Send or Take fails with fails the build, and so does a VM that
// can't take its packages in or give them back.
func TestBuildImagePackagesFail(t *testing.T) {
	bad := errors.New("bad")
	for name, c := range map[string]struct {
		p    backend.Packages
		fail string
		want string
	}{
		"send":     {p: backend.Packages{Send: func(io.Writer) error { return bad }}},
		"take":     {p: backend.Packages{Take: func(io.Reader) error { return bad }}},
		"in":       {p: backend.Packages{Send: func(io.Writer) error { return nil }}, fail: "tar -x", want: "packages_send_failed"},
		"out":      {p: backend.Packages{Take: func(io.Reader) error { return nil }}, fail: "tar -c", want: "packages_take_failed"},
		"deleting": {p: backend.Packages{}, fail: "'rm' '-rf'", want: "packages_take_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			l, f := buildLima(t, "darwin", "")
			inst := "devvm-img-" + baseKey
			if c.fail != "" {
				prefix := "limactl shell --start=false --workdir / " + inst + " sh -c cd '/' && exec 'sudo' "
				if c.fail == "'rm' '-rf'" {
					f.fail = []string{prefix + c.fail}
				} else {
					f.fail = []string{prefix + "'sh' '-c' '" + map[string]string{"tar -x": "rm -rf", "tar -c": "mkdir -p"}[c.fail]}
				}
			}
			spec := baseSpec(t, l)
			spec.Packages = &c.p
			_, err := l.BuildImage(t.Context(), spec)
			switch {
			case c.want == "" && !errors.Is(err, bad):
				t.Errorf("got %v, want %v", err, bad)
			case c.want != "" && msg.IDOf(err) != c.want:
				t.Errorf("got %v, want %s", err, c.want)
			}
		})
	}
}

// A VM that can't give its packages back says why in the run log: the
// tar's own error output goes there, and so does the failure itself.
func TestBuildImagePackagesTakeLogged(t *testing.T) {
	l, f := buildLima(t, "darwin", "")
	var log bytes.Buffer
	l.Reporter = &msg.Fake{Log: &log}
	inst := "devvm-img-" + baseKey
	f.fail = []string{"limactl shell --start=false --workdir / " + inst + " sh -c cd '/' && exec 'sudo' 'sh' '-c' 'mkdir -p"}
	spec := baseSpec(t, l)
	spec.Packages = &backend.Packages{Take: func(io.Reader) error { return nil }}
	if _, err := l.BuildImage(t.Context(), spec); msg.IDOf(err) != "packages_take_failed" {
		t.Fatalf("got %v, want packages_take_failed", err)
	}
	if !strings.Contains(log.String(), "taking what the build gave back out of "+inst) {
		t.Errorf("the run log doesn't say why: %q", log.String())
	}
	for _, c := range f.calls {
		if strings.Contains(strings.Join(c.argv, " "), "tar -c") && c.stderr == nil {
			t.Error("the tar's error output goes nowhere")
		}
	}
}

// base from Ubuntu's image whose VM doesn't start is a BootError, which
// keeps the logged failure; a layer's isn't.
func TestBuildImageNoBoot(t *testing.T) {
	l, f := buildLima(t, "darwin", "")
	f.fail = []string{"sandbox-exec"}
	_, err := l.BuildImage(t.Context(), baseSpec(t, l))
	if _, logged := errors.AsType[*backend.LoggedError](err); !errors.Is(err, backend.ErrBoot) || !logged || msg.IDOf(err) != "start_failed" {
		t.Errorf("base: %v", err)
	}
	l, f = buildLima(t, "darwin", "Stopped")
	f.fail = []string{"sandbox-exec"}
	spec := backend.ImageSpec{Image: "docker", Key: layerKey, Parent: baseKey, Net: backend.NetInternet}
	if _, err := l.BuildImage(t.Context(), spec); err == nil || errors.Is(err, backend.ErrBoot) {
		t.Errorf("a layer: %v", err)
	}
}

// A step that reached no package source (it exits 75) fails the build
// with build_sources_unreachable, not as a script that failed.
func TestBuildImageSourcesUnreachable(t *testing.T) {
	l, f := buildLima(t, "darwin", "")
	inst := "devvm-img-" + baseKey
	f.exit = map[string]int{"limactl shell --start=false " + inst + " bash -s": backend.ExitUnreachable}
	_, err := l.BuildImage(t.Context(), baseSpec(t, l))
	if e, ok := errors.AsType[*backend.LoggedError](err); !ok || e.Msg.Names() != "build_sources_unreachable script=base.sh vm="+inst {
		t.Errorf("got %v", err)
	}
	f.exit = map[string]int{"limactl shell --start=false " + inst + " bash -s": 1}
	_, err = l.BuildImage(t.Context(), baseSpec(t, l))
	if msg.IDOf(err) == "build_sources_unreachable" {
		t.Errorf("exit 1: %v", err)
	}
	// A slim base's own script that reached no snapshot (it exits 76)
	// names Ubuntu's snapshot service.
	l, f = buildLima(t, "darwin", "")
	slim := slimSpec(t, l)
	slim.Recipe.Steps = []image.Step{{Name: backend.SlimBuildScript, Data: []byte("build\n"), Args: []string{"sources", "https://s/x"}, Root: true}}
	slim.Slim = &backend.Slim{Take: func(io.Reader) (backend.SlimFiles, error) { return backend.SlimFiles{}, nil }}
	f.exit = map[string]int{"limactl shell --start=false --workdir / " + inst + " sudo bash -s -- sources": backend.ExitSnapshotUnreachable}
	_, err = l.BuildImage(t.Context(), slim)
	if e, ok := errors.AsType[*backend.LoggedError](err); !ok || e.Msg.Names() != "build_snapshot_unreachable script="+backend.SlimBuildScript+" vm="+inst {
		t.Errorf("slim/build.sh's exit 76: %v", err)
	}
	// Any other step's exit 76 is its own failure: base.sh's, a layer's,
	// or a feature's in a slim base's root.
	for name, c := range map[string]struct {
		parent string // base's instance's status, "" for none
		spec   func(*Lima) backend.ImageSpec
		line   string
	}{
		"base.sh": {"", func(l *Lima) backend.ImageSpec { return baseSpec(t, l) }, "limactl shell --start=false " + inst + " bash -s"},
		"a layer": {"Stopped", func(*Lima) backend.ImageSpec {
			return backend.ImageSpec{Image: "foo", Key: layerKey, Parent: baseKey, Recipe: image.Recipe{Steps: []image.Step{{Name: "foo.sh", Data: []byte("exit 76\n")}}}}
		}, "limactl shell --start=false " + vmname.ImagePrefix + layerKey + " bash -s"},
		"a feature in the root": {"", func(*Lima) backend.ImageSpec {
			s := slim
			s.Recipe.Steps = []image.Step{{Name: "docker.sh", Data: []byte("exit 76\n"), Chroot: backend.SlimRoot}}
			return s
		}, "limactl shell --start=false --workdir / " + inst + " sudo chroot " + backend.SlimRoot + " /usr/bin/env HOME=/etc/skel USER=root LOGNAME=root bash -s"},
	} {
		l, f := buildLima(t, "darwin", c.parent)
		f.exit = map[string]int{c.line: backend.ExitSnapshotUnreachable}
		if _, err := l.BuildImage(t.Context(), c.spec(l)); msg.IDOf(err) != "script_failed" {
			t.Errorf("%s's exit 76: %v", name, err)
		}
		// Nor is its 77 the layer check's.
		l, f = buildLima(t, "darwin", c.parent)
		f.exit = map[string]int{c.line: backend.ExitKernelOutput}
		if _, err := l.BuildImage(t.Context(), c.spec(l)); msg.IDOf(err) != "script_failed" {
			t.Errorf("%s's exit 77: %v", name, err)
		}
	}
	// The slim layer check's 77 says the layer left something of the
	// kernel's in the image.
	l, f = buildLima(t, "darwin", "")
	check := slimSpec(t, l)
	check.Recipe.Steps = []image.Step{{Name: backend.SlimLayerCheck, Data: []byte("exit 77\n"), Root: true}}
	check.Slim = &backend.Slim{Take: func(io.Reader) (backend.SlimFiles, error) { return backend.SlimFiles{}, nil }}
	f.exit = map[string]int{"limactl shell --start=false --workdir / " + inst + " sudo bash -s": backend.ExitKernelOutput}
	if _, err := l.BuildImage(t.Context(), check); msg.NamesOf(err) != "layer_kernel_output vm="+inst {
		t.Errorf("the layer check's exit 77: %v", err)
	}
}
