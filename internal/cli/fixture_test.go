package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/rogpeppe/go-internal/testscript"

	"github.com/devvmhq/devvm/internal/platform"
	folders "github.com/devvmhq/devvm/internal/project" // the scripts have their own project
	"github.com/devvmhq/devvm/internal/vmname"
)

// fixtureDir is where a release's frozen state is, in the repo at repo:
// testdata/VERSION/GOOS, as that release's own generate.sh left it.
func fixtureDir(repo, version string) string {
	return filepath.Join(repo, "testdata", version, runtime.GOOS)
}

// fixtureVM is what a fixture's vm.json says that depends on where it was
// made: its folder, that folder's and its .git's identities, where its
// backend kept it, and the host's ports it had.
type fixtureVM struct {
	Name      vmname.VM `json:"name"`
	Dir       string    `json:"dir"`
	Folder    string    `json:"folder"`
	Volume    string    `json:"folder_volume"`
	BackendAt string    `json:"backend_at"`
	MadeBy    string    `json:"made_by"`
	Git       struct {
		Made struct {
			GitID string `json:"git_id"`
		} `json:"made"`
	} `json:"git"`
	Ports struct {
		Forward string         `json:"forward"`
		Host    map[string]int `json:"host"`
	} `json:"ports"`
}

// fixture VERSION puts the state devvm VERSION left (testdata/VERSION/GOOS)
// into the sandbox, as that devvm would have left it here: its sandbox's
// folder becomes this one, and each VM's name's hash, its folder's and
// .git's identities and its backend's place become what they are here,
// and its host ports, and the ports it forwards, ones free here
// (FIXTURE_PORT_<port> names each). Nothing else changes. The VMs' folders must exist first. What that
// devvm's --json printed goes in $WORK/fixture/json, changed the same way.
func fixture(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 1 {
		ts.Fatalf("usage: fixture VERSION")
	}
	src := fixtureDir(ts.Getenv("DEVVM_REPO"), args[0])
	root := filepath.Dir(ts.Getenv("HOME"))
	r := fixtureReplacer(ts, src, root)
	modes := fixtureModes(ts, src)
	for _, top := range []string{"data", "config", "lima", "stub", "json"} {
		into := root
		if top == "json" {
			into = filepath.Join(ts.Getenv("WORK"), "fixture")
		}
		err := filepath.WalkDir(filepath.Join(src, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			mode, ok := modes[rel]
			if !ok {
				ts.Fatalf("%s: no mode in %s/modes", rel, src)
			}
			dst := filepath.Join(into, r.Replace(rel))
			if d.IsDir() {
				if err := os.MkdirAll(dst, 0o700); err != nil {
					return err
				}
				return os.Chmod(dst, mode)
			}
			b, err := os.ReadFile(path) //nolint:gosec // the repo's own fixture
			if err != nil {
				return err
			}
			if err := os.WriteFile(dst, []byte(r.Replace(string(b))), mode); err != nil {
				return err
			}
			return os.Chmod(dst, mode)
		})
		ts.Check(err)
	}
}

// fixtureReplacer replaces what the fixture at src says of where it was
// made with what it is in the sandbox at root.
func fixtureReplacer(ts *testscript.TestScript, src, root string) fixtureRewrite {
	lines := strings.Fields(ts.ReadFile(filepath.Join(src, "root")))
	if len(lines) != 2 {
		ts.Fatalf("%s/root: not the sandbox's folder and its physical path", src)
	}
	physical, err := filepath.EvalSymlinks(root)
	ts.Check(err)
	// The physical path first: on macOS the other is within it.
	pairs := []string{lines[1], physical, lines[0], root}
	where := func(dir string) string { return strings.NewReplacer(pairs...).Replace(dir) }
	lima := ts.Getenv("DEVVM_LIMA_HOME")
	var ports, ssh []string
	states, err := filepath.Glob(filepath.Join(src, "data", "devvm", "vms", "*", "vm.json"))
	ts.Check(err)
	for _, s := range states {
		var vm fixtureVM
		ts.Check(json.Unmarshal([]byte(ts.ReadFile(s)), &vm))
		hash, ok := vm.Name.Hash()
		if !ok {
			ts.Fatalf("%s: %q isn't a project VM's name", s, vm.Name)
		}
		dir := where(vm.Dir)
		pairs = append(pairs, hash, folders.Hash(dir))
		if vm.Folder != "" {
			pairs = append(pairs, vm.Folder, folderID(ts, dir))
		}
		if vm.Volume != "" {
			pairs = append(pairs, vm.Volume, folderVolume(ts, dir))
		}
		if id := vm.Git.Made.GitID; id != "" {
			pairs = append(pairs, id, folderID(ts, filepath.Join(dir, ".git")))
		}
		if vm.BackendAt != "" {
			if vm.BackendAt != locationHash(filepath.Join(lines[0], "lima")) {
				ts.Fatalf("%s: backend_at %s isn't its Lima home's", s, vm.BackendAt)
			}
			pairs = append(pairs, vm.BackendAt, locationHash(lima))
		}
		for k, p := range vm.Ports.Host {
			if k == "ssh" && vm.MadeBy != "0.1.0" {
				ssh = append(ssh, strconv.Itoa(p))
				continue
			}
			ports = append(ports, strconv.Itoa(p))
		}
		ports = append(ports, forwarded(ts, s, vm.Ports.Forward)...)
	}
	var set struct {
		Ports string `json:"ports"`
	}
	settings := filepath.Join(src, "data", "devvm", "settings.json")
	ts.Check(json.Unmarshal([]byte(ts.ReadFile(settings)), &set))
	ports = append(ports, forwarded(ts, settings, set.Ports)...)
	m := portsFreeHere(ts, ports)
	sshPortsHere(ts, ssh, m)
	for _, p := range ports {
		// A script names a forwarded port by what it is here.
		ts.Setenv("FIXTURE_PORT_"+p, m[p])
	}
	return fixtureRewrite{where: strings.NewReplacer(pairs...), ports: m, number: regexp.MustCompile(`\b[0-9]+\b`)}
}

// forwarded is the ports of list, a forwarded ports' list in the file
// file ("3000,5173"), each on its own: a fixture's lists have no ranges.
func forwarded(ts *testscript.TestScript, file, list string) []string {
	if list == "" || list == "none" {
		return nil
	}
	var out []string
	for p := range strings.SplitSeq(list, ",") {
		if _, err := strconv.Atoi(p); err != nil {
			ts.Fatalf("%s: forwarded port %q isn't one port", file, p)
		}
		out = append(out, p)
	}
	return out
}

// portsFreeHere maps each of the host ports a fixture had to a different
// one nothing listens on here, of the sandbox's own (freePorts): the VMs'
// own (ports.host) and the ports they and its defaults forward. The
// release made its fixture with ports free on its machine, which a
// program here may have (a web server on 3000), or another run of these
// tests, so a launch would find them taken and choose others, editing the
// VM's config, or warn that it can't forward them.
func portsFreeHere(ts *testscript.TestScript, had []string) map[string]string {
	m := make(map[string]string, len(had))
	for _, p := range had {
		m[p] = ""
	}
	free := freePorts(ts, len(m))
	i := 0
	for _, p := range had {
		if m[p] == "" {
			m[p] = strconv.Itoa(free[i])
			i++
		}
	}
	return m
}

// sshPortsHere maps each of the VMs' ssh ports a fixture had, which a
// release since 0.2.0-rc.1 chose from the ports browsers refuse (its
// sandbox's DEVVM_SSH_PORTS), to one of this sandbox's list, in m, as a
// user's VM keeps one of the same 17 ports after an upgrade. 0.1.0 chose
// them from the whole range, so its stay with the other host ports.
func sshPortsHere(ts *testscript.TestScript, had []string, m map[string]string) {
	list := strings.Split(ts.Getenv("DEVVM_SSH_PORTS"), ",")
	i := 0
	for _, p := range had {
		if _, ok := m[p]; ok {
			continue
		}
		if i == len(list) {
			ts.Fatalf("the fixture's ssh ports %q outnumber DEVVM_SSH_PORTS %q", had, list)
		}
		m[p] = list[i]
		i++
	}
}

// A fixtureRewrite changes a fixture's file, or a path in it, from where
// it was made to the sandbox: the paths, identities and hashes (where),
// then each host port, a number on its own (ports), not a part of a hash.
type fixtureRewrite struct {
	where  *strings.Replacer
	ports  map[string]string
	number *regexp.Regexp
}

// Replace rewrites s.
func (f fixtureRewrite) Replace(s string) string {
	return f.number.ReplaceAllStringFunc(f.where.Replace(s), func(n string) string {
		if p, ok := f.ports[n]; ok {
			return p
		}
		return n
	})
}

// locationHash is a backend's place as a VM's state records it
// (backend_at): the start of the SHA-256 of its home.
func locationHash(where string) string {
	sum := sha256.Sum256([]byte(where))
	return hex.EncodeToString(sum[:8])
}

// folderID is a folder's identity here, which must exist.
func folderID(ts *testscript.TestScript, dir string) string {
	id, err := platform.FolderID(dir)
	if err != nil {
		ts.Fatalf("the fixture's folder %s: %v (make it first)", dir, err)
	}
	return id
}

// folderVolume is a folder's volume here, bound to it as a state records
// it (platform.VolumeOf), or "" where this machine can't tell its volume,
// as on Linux's tmpfs: the folder must exist.
func folderVolume(ts *testscript.TestScript, dir string) string {
	fs, err := platform.StatFolder(dir)
	if err != nil {
		ts.Fatalf("the fixture's folder %s: %v (make it first)", dir, err)
	}
	vol := fs.Volume
	if vol == "" {
		// None on Linux, where StatFolder gave it.
		vol, _ = platform.VolumeUUID(context.Background(), fs) //nolint:forbidigo // a script's command, which testscript gives no context
	}
	return platform.VolumeOf(vol, fs.ID)
}

// jsonSuperset [-shape] WANT GOT checks that the JSON file GOT has all
// that WANT has: each of an object's keys, with a value that has all its
// value has, each of an array's elements in GOT's array, and the same
// numbers, strings and booleans; with -shape, any of the same type.
// -changes PATH takes the value at PATH (.a.b) as changed, its type kept.
// Newer devvms' --json may add, never take away.
func jsonSuperset(ts *testscript.TestScript, neg bool, args []string) {
	var c supersetCheck
	for len(args) > 2 {
		switch args[0] {
		case "-shape":
			c.shape = true
			args = args[1:]
		case "-changes":
			c.changes = append(c.changes, args[1])
			args = args[2:]
		default:
			ts.Fatalf("json_superset: unknown flag %s", args[0])
		}
	}
	if neg || len(args) != 2 {
		ts.Fatalf("usage: json_superset [-shape] [-changes PATH]... WANT GOT")
	}
	var want, got any
	ts.Check(json.Unmarshal([]byte(ts.ReadFile(args[0])), &want))
	ts.Check(json.Unmarshal([]byte(ts.ReadFile(args[1])), &got))
	if path, ok := c.hasAll(got, want, ""); !ok {
		ts.Fatalf("%s lacks %s's %s", args[1], args[0], path)
	}
}

// supersetCheck is how json_superset compares: by shape alone, or by
// value but for the paths that change.
type supersetCheck struct {
	shape   bool
	changes []string
}

// hasAll reports whether got has all that want has, as jsonSuperset
// says, and else where it doesn't, want being at path.
func (c supersetCheck) hasAll(got, want any, path string) (string, bool) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return path, false
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				return path + "." + k, false
			}
			if p, ok := c.hasAll(gv, wv, path+"."+k); !ok {
				return p, false
			}
		}
		return "", true
	case []any:
		g, ok := got.([]any)
		if !ok {
			return path, false
		}
		for i, wv := range w {
			if !slices.ContainsFunc(g, func(gv any) bool { _, ok := c.hasAll(gv, wv, path+"[]"); return ok }) {
				return path + "[" + strconv.Itoa(i) + "]", false
			}
		}
		return "", true
	default:
		if c.shape || slices.Contains(c.changes, path) {
			return path, reflect.TypeOf(got) == reflect.TypeOf(want)
		}
		return path, got == want
	}
}

// fixtureModes reads a fixture's modes file: each path's mode, which git
// doesn't keep.
func fixtureModes(ts *testscript.TestScript, src string) map[string]os.FileMode {
	modes := map[string]os.FileMode{}
	sc := bufio.NewScanner(strings.NewReader(ts.ReadFile(filepath.Join(src, "modes"))))
	for sc.Scan() {
		mode, path, ok := strings.Cut(sc.Text(), " ")
		m, err := strconv.ParseUint(mode, 8, 32)
		if !ok || err != nil {
			ts.Fatalf("%s/modes: %q", src, sc.Text())
		}
		modes[path] = os.FileMode(m)
	}
	return modes
}

// Every release's frozen state (testdata/v<release>/) has CLI tests of
// its own, which put it in a sandbox with fixture v<release> and run
// today's commands on it, and every fixture a script names is a folder
// there. Each release's scripts are its own, as their checks are of that
// release's VMs.
func TestFixtureScripts(t *testing.T) {
	folders, err := filepath.Glob(filepath.Join("..", "..", "testdata", "v*", runtime.GOOS))
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := filepath.Glob(filepath.Join(scriptsDir(), "*.txtar"))
	if err != nil {
		t.Fatal(err)
	}
	named := map[string][]string{}
	for _, s := range scripts {
		b, err := os.ReadFile(s) //nolint:gosec // the repo's own scripts
		if err != nil {
			t.Fatal(err)
		}
		script, _, _ := strings.Cut(string(b), "\n-- ")
		for line := range strings.Lines(script) {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "fixture" {
				named[f[1]] = append(named[f[1]], filepath.Base(s))
			}
		}
	}
	for _, f := range folders {
		release := filepath.Base(filepath.Dir(f))
		if len(named[release]) == 0 {
			t.Errorf("testdata/%s has no CLI test: no script runs fixture %s", release, release)
		}
	}
	for release, by := range named {
		if !slices.Contains(folders, fixtureDir(filepath.Join("..", ".."), release)) {
			t.Errorf("%q run fixture %s, which isn't a folder in testdata", by, release)
		}
	}
	if len(named) == 0 {
		t.Error("no script runs fixture")
	}
}

// A fixture's host port becomes this sandbox's wherever it stands on its
// own, in JSON, YAML, URLs and sandbox profiles, and never where its digits
// are part of a hash or a longer number.
func TestFixtureRewritePorts(t *testing.T) {
	f := fixtureRewrite{where: strings.NewReplacer("/made", "/here"), ports: map[string]string{"28662": "50001"}, number: regexp.MustCompile(`\b[0-9]+\b`)}
	for in, want := range map[string]string{
		`"ssh": 28662,`:                  `"ssh": 50001,`,
		`"ssh.localPort": "28662"`:       `"ssh.localPort": "50001"`,
		`"http://192.168.5.2:28662"`:     `"http://192.168.5.2:50001"`,
		`(remote ip "localhost:28662"))`: `(remote ip "localhost:50001"))`,
		"127.0.0.1:28662\n":              "127.0.0.1:50001\n",
		`"key": "a28662b", "n": 128662`:  `"key": "a28662b", "n": 128662`,
		`/made/28662`:                    `/here/50001`,
	} {
		if got := f.Replace(in); got != want {
			t.Errorf("Replace(%q) = %q, want %q", in, got, want)
		}
	}
}

// json_superset's check: added keys and elements pass; a key gone, a
// value changed or an element gone fails, naming where; -shape takes any
// value of the same type, -changes one at its path.
func TestHasAll(t *testing.T) {
	want := `{"a":1,"b":{"c":"x"},"l":[{"n":"p"},{"n":"q"}]}`
	for _, tc := range []struct {
		got   string
		check supersetCheck
		path  string // "" when it has all
	}{
		{got: want},
		{got: `{"a":1,"b":{"c":"x","d":2},"l":[{"n":"q"},{"n":"p","m":1},{"n":"r"}],"z":true}`},
		{got: `{"a":1,"b":{},"l":[{"n":"p"},{"n":"q"}]}`, path: ".b.c"},
		{got: `{"a":2,"b":{"c":"x"},"l":[{"n":"p"},{"n":"q"}]}`, path: ".a"},
		{got: `{"a":1,"b":{"c":"x"},"l":[{"n":"p"}]}`, path: ".l[1]"},
		{got: `{"a":1,"b":"x","l":[{"n":"p"},{"n":"q"}]}`, path: ".b"},
		{got: `{"a":2,"b":{"c":"y"},"l":[{"n":"o"}]}`, check: supersetCheck{shape: true}},
		{got: `{"a":"1","b":{"c":"x"},"l":[{"n":"p"},{"n":"q"}]}`, check: supersetCheck{shape: true}, path: ".a"},
		{got: `{"a":1,"b":{"c":"y"},"l":[{"n":"p"},{"n":"q"}]}`, check: supersetCheck{changes: []string{".b.c"}}},
		{got: `{"a":1,"b":{"c":2},"l":[{"n":"p"},{"n":"q"}]}`, check: supersetCheck{changes: []string{".b.c"}}, path: ".b.c"},
	} {
		var w, g any
		if err := json.Unmarshal([]byte(want), &w); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(tc.got), &g); err != nil {
			t.Fatal(err)
		}
		path, ok := tc.check.hasAll(g, w, "")
		if ok != (tc.path == "") || !ok && path != tc.path {
			t.Errorf("%s %+v: %q, %v; want %q", tc.got, tc.check, path, ok, tc.path)
		}
	}
}
