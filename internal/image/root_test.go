package image

import (
	"reflect"
	"slices"
	"testing"
)

// rootInput is a slim base's root's key input with every field set.
func rootInput() RootInput {
	return RootInput{Arch: "arm64", Steps: []Step{
		{Name: "slim/files.sh", Data: []byte("files\n"), Root: true},
		{Name: "slim/build.sh", Data: []byte("build\n"), Args: []string{"root", "20261128T000000Z"}, Root: true},
		{Name: "base.sh", Data: []byte("base\n"), Chroot: "/var/lib/devvm-build/root"},
	}}
}

// The root's key changes with the architecture and with each field of
// each step, its order and its count; the same input is the same key, 12
// hex digits.
func TestRootKeyChangesWithEachField(t *testing.T) {
	first := rootInput().Key()
	if !IsKey(first) || rootInput().Key() != first {
		t.Fatalf("key %q, then %q", first, rootInput().Key())
	}
	for name, change := range map[string]func(in *RootInput){
		"the architecture":  func(in *RootInput) { in.Arch = "amd64" },
		"a step more":       func(in *RootInput) { in.Steps = append(in.Steps, Step{}) },
		"a step fewer":      func(in *RootInput) { in.Steps = in.Steps[1:] },
		"the steps' order":  func(in *RootInput) { slices.Reverse(in.Steps) },
		"an argument more":  func(in *RootInput) { in.Steps[1].Args = append(in.Steps[1].Args, "x") },
		"no arguments":      func(in *RootInput) { in.Steps[1].Args = nil },
		"a step in no root": func(in *RootInput) { in.Steps[2].Chroot = "" },
	} {
		in := rootInput()
		change(&in)
		if in.Key() == first {
			t.Errorf("%s: the same key", name)
		}
	}
	// Every field of a step, whatever fields it gains: each one set to
	// another value moves the key.
	change := map[reflect.Kind]func(f reflect.Value){
		reflect.String: func(f reflect.Value) { f.SetString(f.String() + "x") },
		reflect.Bool:   func(f reflect.Value) { f.SetBool(!f.Bool()) },
		reflect.Slice:  func(f reflect.Value) { f.Set(reflect.Append(f, reflect.Zero(f.Type().Elem()))) },
	}
	st := reflect.TypeFor[Step]()
	for i := range st.NumField() {
		in := rootInput()
		f := reflect.ValueOf(&in.Steps[0]).Elem().Field(i)
		set, ok := change[f.Kind()]
		if !ok {
			t.Fatalf("Step.%s: a %s, which this test doesn't change", st.Field(i).Name, f.Kind())
		}
		set(f)
		if in.Key() == first {
			t.Errorf("Step.%s: the same key", st.Field(i).Name)
		}
	}
}

// A root's key and an image's key never hash alike: the root's has its
// own format.
func TestRootKeyIsItsOwn(t *testing.T) {
	in := rootInput()
	if in.Key() == (Input{Image: Base, Recipe: Recipe{Steps: in.Steps}}).Key() {
		t.Error("a root's key is an image's")
	}
}

// slimBase is a slim base's image key input: its root's key, the backend,
// its origin's image settings and its build VM's own.
func slimBase() Input {
	return Input{
		Backend: "lima", Image: Base, Root: "0123456789ab", Layout: "slim",
		Recipe: Recipe{
			Origin: []Step{
				{Name: "ubuntu-image", Args: []string{"pin"}, BuildVM: true},
				{Name: "disk", Args: []string{"100"}},
				{Name: "base.yaml", Data: []byte("cpus: 4\n"), BuildVM: true},
				{Name: "slim.yaml", Data: []byte("vmType: vz\n")},
			},
			Steps: []Step{{Name: "slim/build.sh", Data: []byte("build\n")}},
		},
		Rebuild: "1",
	}
}

// A slim base's image key is its backend, its root's key, the origin's
// settings for the image and its layout: not its build VM's own origin
// steps, its recipe's steps, which the root's key holds, or a rebuild
// counter.
func TestSlimBaseKey(t *testing.T) {
	first := slimBase().Key()
	for name, c := range map[string]struct {
		change func(in *Input)
		moves  bool
	}{
		"the backend":           {func(in *Input) { in.Backend = "qemu" }, true},
		"the root's key":        {func(in *Input) { in.Root = "ba9876543210" }, true},
		"base's disk":           {func(in *Input) { in.Recipe.Origin[1].Args = []string{"50"} }, true},
		"slim.yaml":             {func(in *Input) { in.Recipe.Origin[3].Data = []byte("vmType: qemu\n") }, true},
		"the layout":            {func(in *Input) { in.Layout = "" }, true},
		"the cloud image's pin": {func(in *Input) { in.Recipe.Origin[0].Args = []string{"newer"} }, false},
		"base.yaml":             {func(in *Input) { in.Recipe.Origin[2].Data = []byte("cpus: 2\n") }, false},
		"the recipe's steps":    {func(in *Input) { in.Recipe.Steps = nil }, false},
		"the rebuild counter":   {func(in *Input) { in.Rebuild = "2" }, false},
	} {
		in := slimBase()
		c.change(&in)
		if moved := in.Key() != first; moved != c.moves {
			t.Errorf("%s: the key moved %v, want %v", name, moved, c.moves)
		}
	}
}

// A legacy image's key ignores BuildVM, which only a slim base's origin
// steps have.
func TestKeyIgnoresBuildVMWithoutARoot(t *testing.T) {
	in := input()
	in.Recipe.Origin[0].BuildVM = true
	if got, want := in.Key(), input().Key(); got != want {
		t.Errorf("BuildVM moved a legacy key: %s, want %s", got, want)
	}
}
