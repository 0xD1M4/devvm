package basebuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
)

// A planned build: two recipes, v0.2.2 and v0.2.1, their roots' keys on
// each architecture, at idxSnapshot, and the bundle both boot on each.
const idxSnapshot = "20261210T230000Z"

func idxPlan() planFile {
	return planFile{
		Decision: decideBuild, Snapshot: idxSnapshot,
		Recipes: []recipe{
			{Tag: "v0.2.2", Commit: strings.Repeat("b", 40), Keys: map[string]string{"arm64": "22222222aa64", "amd64": "22222222a864"}},
			{Tag: "v0.2.1", Commit: strings.Repeat("a", 40), Keys: map[string]string{"arm64": "11111111aa64", "amd64": "11111111a864"}},
		},
	}
}

// bundleKey is the key of the bundle every root of idxPlan boots on arch.
func bundleKey(arch string) string { return "b0" + strings.Repeat(arch[3:4], 10) }

// writeBuild writes what copy a of a build of tag on arch hands over into
// dir's build-ARCH-TAG: each published file, a few bytes of its own, and
// the fragment that names them, which change may edit first; it returns
// the fragment.
func writeBuild(t *testing.T, dir, tag, arch, key string, change func(*baseindex.Fragment)) baseindex.Fragment {
	t.Helper()
	at := filepath.Join(dir, artifactName("build", arch, tag, ""))
	if err := os.MkdirAll(at, 0o750); err != nil {
		t.Fatal(err)
	}
	file := func(role, key string) baseindex.File {
		name := baseindex.FileName(role, key, arch)
		data := []byte(name)
		if err := os.WriteFile(filepath.Join(at, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		return baseindex.File{
			Role: role, Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
			Contents: []baseindex.Inner{{Name: "inner", SHA256: strings.Repeat("d", 64), Size: 3}},
		}
	}
	b := bundleKey(arch)
	fr := baseindex.Fragment{
		Snapshot: idxSnapshot,
		Roots:    []baseindex.Root{{Key: key, Arch: arch, Kernel: b, Files: []baseindex.File{file(baseindex.RoleBase, key), file(baseindex.RoleRecord, key)}}},
		Kernels: []baseindex.Kernel{{
			Key: b, Arch: arch, PackageVersion: "7.0.0-45.45", Release: "7.0.0-45-generic", Busybox: "1:1.37.0-6ubuntu1",
			Files: []baseindex.File{file(baseindex.RoleKernel, b), file(baseindex.RoleModulesFull, b)},
		}},
	}
	if change != nil {
		change(&fr)
	}
	data, _ := json.Marshal(fr) // strings, numbers and slices of them: it can't fail
	if err := os.WriteFile(filepath.Join(at, fragmentName(arch)), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return fr
}

// writeBuilds writes copy a of every build p plans into a new folder.
func writeBuilds(t *testing.T, p planFile) string {
	t.Helper()
	dir := t.TempDir()
	for _, r := range p.Recipes {
		for _, arch := range baseindex.Arches() {
			writeBuild(t, dir, r.Tag, arch, r.Keys[arch], nil)
		}
	}
	return dir
}

// The index of a build: serial now and expiry 30 days on, the plan's
// snapshot, each recipe's root on each architecture with its tag and
// commit, newest first, and the bundle they share once; every file new,
// so in the index's own release, and copied out beside it. It's an index
// that baseindex reads and the co-signer's clock takes.
func TestIndexBuild(t *testing.T) {
	p := idxPlan()
	builds, out := writeBuilds(t, p), filepath.Join(t.TempDir(), "out")
	i, err := writeIndex(p, nil, builds, out, planNow())
	if err != nil {
		t.Fatal(err)
	}
	if i.Serial != 20261211000000 || i.Expires != "2027-01-10" || i.Snapshot != idxSnapshot || len(i.Roots) != 4 || len(i.Kernels) != 2 {
		t.Fatalf("%d %s %s, %d roots, %d kernels", i.Serial, i.Expires, i.Snapshot, len(i.Roots), len(i.Kernels))
	}
	if r := i.Roots[0]; r.Key != "22222222aa64" || r.Arch != "arm64" || r.Tag != "v0.2.2" || r.Commit != strings.Repeat("b", 40) {
		t.Errorf("the first root: %+v", r)
	}
	if r := i.Roots[3]; r.Key != "11111111a864" || r.Tag != "v0.2.1" {
		t.Errorf("the last root: %+v", r)
	}
	data, err := os.ReadFile(filepath.Join(out, baseindex.Name)) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	read, err := baseindex.Parse(data)
	if err != nil || read.Check(planNow(), 60*24*time.Hour, 0) != nil {
		t.Fatalf("the index written: %v", err)
	}
	var names []string
	for _, f := range read.Files() {
		if f.Tag != "base-20261211000000" {
			t.Errorf("%s's tag: %s", f.Name, f.Tag)
		}
		names = append(names, f.Name)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(names)
	if want := append([]string{baseindex.Name}, names...); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("out holds %q, want %q", got, want)
	}
}

// An index's serial goes above the published one's when the clock
// hasn't, and a file the published index names with the same SHA-256
// keeps its release, and isn't copied out again.
func TestIndexKeepsPublished(t *testing.T) {
	p := idxPlan()
	p.Recipes = p.Recipes[:1]
	builds, out := writeBuilds(t, p), filepath.Join(t.TempDir(), "out")
	pub := planIndex("20261209T110000Z", "0123456789ab", "7.0.0-44.44")
	pub.Serial = 20261211000000
	// The published base names this build's arm64 bundle's file, the same
	// bytes, from its own release.
	data, err := os.ReadFile(filepath.Join(builds, artifactName("build", "arm64", "v0.2.2", ""), fragmentName("arm64"))) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	var fr baseindex.Fragment
	if err := json.Unmarshal(data, &fr); err != nil {
		t.Fatal(err)
	}
	kept := fr.Kernels[0].Files[0]
	kept.Tag = "base-20261201000000"
	pub.Kernels[0].Files[0] = kept
	i, err := writeIndex(p, pub, builds, out, planNow())
	if err != nil {
		t.Fatal(err)
	}
	if i.Serial != 20261211000001 {
		t.Errorf("serial %d", i.Serial)
	}
	for _, f := range i.Files() {
		_, statErr := os.Stat(filepath.Join(out, f.Name))
		switch {
		case f.Name == kept.Name && (f.Tag != kept.Tag || statErr == nil):
			t.Errorf("%s: tag %s, copied %v", f.Name, f.Tag, statErr)
		case f.Name != kept.Name && (f.Tag != "base-20261211000001" || statErr != nil):
			t.Errorf("%s: tag %s, %v", f.Name, f.Tag, statErr)
		}
	}
}

// A build that isn't what was planned is refused, and nothing is
// written: a fragment of another snapshot, a root of another key, a
// file whose bytes aren't its fragment's, a build missing, two recipes
// whose shared bundle differs, and a published file of the same name
// with other bytes.
func TestIndexRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, builds string, pub *baseindex.Index)
		bad    string
	}{
		{"another snapshot", func(t *testing.T, b string, _ *baseindex.Index) {
			writeBuild(t, b, "v0.2.1", "amd64", "11111111a864", func(f *baseindex.Fragment) { f.Snapshot = "20261210T220000Z" })
		}, "snapshot"},
		{"another key", func(t *testing.T, b string, _ *baseindex.Index) {
			writeBuild(t, b, "v0.2.1", "amd64", "11111111ffff", nil)
		}, "11111111a864"},
		{"other bytes", func(t *testing.T, b string, _ *baseindex.Index) {
			name := baseindex.FileName(baseindex.RoleBase, "11111111a864", "amd64")
			if err := os.WriteFile(filepath.Join(b, artifactName("build", "amd64", "v0.2.1", ""), name), []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "SHA-256"},
		{"a build missing", func(t *testing.T, b string, _ *baseindex.Index) {
			if err := os.RemoveAll(filepath.Join(b, artifactName("build", "arm64", "v0.2.1", ""))); err != nil {
				t.Fatal(err)
			}
		}, "build-arm64-v0.2.1"},
		{"no full set", func(t *testing.T, b string, _ *baseindex.Index) {
			writeBuild(t, b, "v0.2.1", "amd64", "11111111a864", func(f *baseindex.Fragment) { f.Kernels[0].Files = f.Kernels[0].Files[:1] })
		}, "full set"},
		{"a bundle two ways", func(t *testing.T, b string, _ *baseindex.Index) {
			writeBuild(t, b, "v0.2.1", "amd64", "11111111a864", func(f *baseindex.Fragment) { f.Kernels[0].Busybox = "1:1.37.0-7" })
		}, "bundle"},
		{"a published name with other bytes", func(_ *testing.T, _ string, pub *baseindex.Index) {
			pub.Kernels[1].Files[0].Name = baseindex.FileName(baseindex.RoleKernel, bundleKey("amd64"), "amd64")
		}, "published"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := idxPlan()
			builds, out := writeBuilds(t, p), filepath.Join(t.TempDir(), "out")
			pub := planIndex("20261209T110000Z", "0123456789ab", "7.0.0-44.44")
			c.change(t, builds, pub)
			if _, err := writeIndex(p, pub, builds, out, planNow()); err == nil || !strings.Contains(err.Error(), c.bad) {
				t.Errorf("%v, want %q", err, c.bad)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("out: %v", err)
			}
		})
	}
}

// A re-sign is the published index with a new serial and expiry, and the
// same shape: the same snapshot, roots, kernels and tags, with no file
// copied out but the index; with nothing published there's nothing to
// re-sign.
func TestIndexResign(t *testing.T) {
	pub := planIndex("20261209T110000Z", "0123456789ab", "7.0.0-44.44")
	out := filepath.Join(t.TempDir(), "out")
	i, err := writeIndex(planFile{Decision: decideResign, Snapshot: pub.Snapshot}, pub, "", out, planNow())
	if err != nil {
		t.Fatal(err)
	}
	if i.Serial != 20261211000000 || i.Expires != "2027-01-10" || i.Shape() != pub.Shape() {
		t.Errorf("%d %s, shape %s, want %s", i.Serial, i.Expires, i.Shape(), pub.Shape())
	}
	entries, err := os.ReadDir(out)
	if err != nil || len(entries) != 1 {
		t.Errorf("out holds %v, %v", entries, err)
	}
	if _, err := writeIndex(planFile{Decision: decideResign}, nil, "", filepath.Join(t.TempDir(), "o"), planNow()); err == nil {
		t.Error("re-signed nothing")
	}
}

// A withdrawal's index is the published one without the root it names,
// on either architecture, and without the kernels only that root booted,
// with a new serial and expiry; every other entry is as it was.
func TestIndexWithdraw(t *testing.T) {
	pub := twoRoots("20261209T110000Z")
	other := planIndex("20261209T110000Z", "ba9876543210", "7.0.0-44.44")
	for n := range other.Kernels {
		other.Kernels[n].Key = fmt.Sprintf("%011d%d", 1, n)
		other.Roots[n].Kernel = other.Kernels[n].Key
		other.Kernels[n].Files = nil
		for _, role := range []string{baseindex.RoleKernel, baseindex.RoleModulesFull} {
			f := pub.Kernels[0].Files[0]
			f.Role, f.Name = role, baseindex.FileName(role, other.Kernels[n].Key, other.Kernels[n].Arch)
			other.Kernels[n].Files = append(other.Kernels[n].Files, f)
		}
	}
	pub.Roots = append(pub.Roots[:2], other.Roots...)
	pub.Kernels = append(pub.Kernels, other.Kernels...)
	i, err := writeIndex(planFile{Decision: decideWithdraw, Snapshot: pub.Snapshot, Withdraw: "ba9876543210"}, pub, "", filepath.Join(t.TempDir(), "out"), planNow())
	if err != nil {
		t.Fatal(err)
	}
	if len(i.Roots) != 2 || len(i.Kernels) != 2 || i.Roots[0].Key != "0123456789ab" || i.Serial <= pub.Serial || i.Snapshot != pub.Snapshot {
		t.Errorf("withdrawn: %+v", i)
	}
	if !reflect.DeepEqual(i.Roots, pub.Roots[:2]) || !reflect.DeepEqual(i.Kernels, pub.Kernels[:2]) {
		t.Errorf("the entries kept changed: %+v", i)
	}
}

// planThen runs a plan of v0.2.2 at idxSnapshot against pub, signed by
// keys' CI and co-signer keys, as change has it, and returns the opts
// for the jobs after it: the plan's folder and its SHA-256 as the plan
// printed them, and keys as the base keys built in.
func planThen(t *testing.T, pub *baseindex.Index, keys buildtest.BaseSigners, change func(*opts)) opts {
	t.Helper()
	recipes := writeRecipes(t, []string{"v0.2.2"}, map[string]string{
		idxSnapshot + " arm64": "22222222aa64", idxSnapshot + " amd64": "22222222a864",
		pub.Snapshot + " arm64": "0123456789ab", pub.Snapshot + " amd64": "0123456789ab",
	})
	dir := filepath.Join(t.TempDir(), "plan")
	o := planOpts(t, recipes, dir, pub, map[string]string{"amd64": "7.0.0-45.45"})
	data, _ := json.Marshal(pub) // strings, numbers and slices of them: it can't fail
	sigs := map[minisign.Role][]byte{}
	for _, r := range []minisign.Role{minisign.CI, minisign.Cosign} {
		sigs[r] = keys[r].Sign(data, minisign.Base.Comment(pub.Subject()))
	}
	o.latest = func(context.Context) (build.Fetched, error) {
		return build.Fetched{Tag: baseindex.Tag(pub.Serial), Data: data, Sigs: sigs, Index: *pub}, nil
	}
	change(o)
	var stdout bytes.Buffer
	if err := o.plan(t.Context(), &stdout); err != nil {
		t.Fatal(err)
	}
	sum := ""
	for line := range strings.Lines(stdout.String()) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "plan-sha256="); ok {
			sum = v
		}
	}
	return opts{planDir: dir, planSum: sum, keys: keys.Public(), now: planNow, log: &bytes.Buffer{}}
}

// The jobs after the plan read its folder only when its SHA-256 is the
// one the plan printed, and the published index in it only when two of
// three base keys built into devvm-basebuild sign it: a build's index is
// written from its builds, and a re-sign's from the published index.
func TestPlanThenIndex(t *testing.T) {
	keys := buildtest.NewBaseSigners()
	pub := planIndex("20261209T110000Z", "0123456789ab", "7.0.0-44.44")
	o := planThen(t, pub, keys, func(*opts) {})
	o.builds, o.out = writeBuilds(t, readPlan(t, o.planDir)), filepath.Join(t.TempDir(), "out")
	if err := o.makeIndex(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(o.out, baseindex.Name)); err != nil {
		t.Errorf("the build's index: %v", err)
	}
	o = planThen(t, pub, keys, func(o *opts) { o.resign = true })
	o.out = filepath.Join(t.TempDir(), "out")
	if err := o.makeIndex(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(o.out, baseindex.Name))
	if err != nil {
		t.Fatal(err)
	}
	if i, err := baseindex.Parse(data); err != nil || i.Shape() != pub.Shape() {
		t.Errorf("the re-sign's index: %v", err)
	}
	for name, change := range map[string]func(o *opts){
		"another plan":  func(o *opts) { o.planSum = strings.Repeat("0", 64) },
		"no plan's sum": func(o *opts) { o.planSum = "" },
		"other keys":    func(o *opts) { o.keys = buildtest.NewBaseSigners().Public() },
		"no keys":       func(o *opts) { o.keys = map[minisign.Role]string{} },
		"a changed index": func(o *opts) {
			at := filepath.Join(o.planDir, publishedDir, baseindex.Name)
			if err := os.WriteFile(at, append(data, ' '), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		o := planThen(t, pub, keys, func(o *opts) { o.resign = true })
		o.out = filepath.Join(t.TempDir(), "out")
		change(&o)
		if err := o.makeIndex(); err == nil {
			t.Errorf("%s: written", name)
		}
	}
}

// compare takes each build's two copies' fragments when they're the
// same, and refuses a pair that differs, naming each side's SHA-256 of
// the file and of what it holds, or a copy that's missing.
func TestCompare(t *testing.T) {
	p := idxPlan()
	dir := t.TempDir()
	for _, r := range p.Recipes {
		for _, arch := range baseindex.Arches() {
			for _, side := range []string{"a", "b"} {
				writeFragment(t, dir, r.Tag, arch, side, writeBuild(t, t.TempDir(), r.Tag, arch, r.Keys[arch], nil))
			}
		}
	}
	var log bytes.Buffer
	if err := compare(p, dir, &log); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	other := writeBuild(t, t.TempDir(), "v0.2.1", "amd64", "11111111a864", func(f *baseindex.Fragment) {
		f.Roots[0].Files[0].SHA256 = strings.Repeat("e", 64)
		f.Roots[0].Files[0].Contents[0].SHA256 = strings.Repeat("f", 64)
	})
	writeFragment(t, dir, "v0.2.1", "amd64", "b", other)
	log.Reset()
	err := compare(p, dir, &log)
	if err == nil || !strings.Contains(err.Error(), "v0.2.1 on amd64") ||
		!strings.Contains(log.String(), strings.Repeat("e", 64)) || !strings.Contains(log.String(), strings.Repeat("f", 64)) {
		t.Errorf("%v\n%s", err, log.String())
	}
	if err := os.RemoveAll(filepath.Join(dir, artifactName("fragment", "arm64", "v0.2.2", "b"))); err != nil {
		t.Fatal(err)
	}
	if err := compare(p, dir, &log); err == nil || !strings.Contains(err.Error(), "fragment-arm64-v0.2.2-b") {
		t.Errorf("a copy missing: %v", err)
	}
}

// writeFragment writes fr as side's fragment of tag on arch into dir.
func writeFragment(t *testing.T, dir, tag, arch, side string, fr baseindex.Fragment) {
	t.Helper()
	at := filepath.Join(dir, artifactName("fragment", arch, tag, side))
	if err := os.MkdirAll(at, 0o750); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(fr) // strings, numbers and slices of them: it can't fail
	if err := os.WriteFile(filepath.Join(at, fragmentName(arch)), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sign signs the index with the key on its input, with the trusted
// comment devvm-base and the index's subject, as CI's signature, once
// the key checks out as the CI base key devvm-basebuild was built with;
// any other key, none built in, an index that isn't one and a signature
// there already are refused, writing nothing.
func TestSign(t *testing.T) {
	pub := planIndex("20261209T110000Z", "0123456789ab", "7.0.0-44.44")
	dir := t.TempDir()
	index := filepath.Join(dir, baseindex.Name)
	data, _ := json.Marshal(pub) // strings, numbers and slices of them: it can't fail
	if err := os.WriteFile(index, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ci, other := minisigntest.NewKey(), minisigntest.NewKey()
	sigFile := filepath.Join(dir, minisign.SigName(baseindex.Name, minisign.CI))
	for _, c := range []struct {
		name, key, built string
		bad              string
	}{
		{"another key", string(other.SecretFile()), ci.Public(), "isn't CI's base key"},
		{"no key built in", string(ci.SecretFile()), "", "no CI base key"},
		{"no key given", "", ci.Public(), "not a minisign secret key"},
	} {
		o := opts{index: index, ciKey: c.built, log: &bytes.Buffer{}}
		if err := o.sign(strings.NewReader(c.key)); err == nil || !strings.Contains(err.Error(), c.bad) {
			t.Errorf("%s: %v", c.name, err)
		}
		if _, err := os.Stat(sigFile); !os.IsNotExist(err) {
			t.Errorf("%s: a signature written", c.name)
		}
	}
	o := opts{index: index, ciKey: ci.Public(), log: &bytes.Buffer{}}
	if err := o.sign(bytes.NewReader(ci.SecretFile())); err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(sigFile) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	key, err := minisign.ParsePublicKey(ci.Public())
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Check(data, sig, minisign.Base.Comment(pub.Subject())); err != nil {
		t.Errorf("the signature: %v", err)
	}
	if err := o.sign(bytes.NewReader(ci.SecretFile())); err == nil {
		t.Error("signed over a signature")
	}
	if err := os.WriteFile(index, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sigFile); err != nil {
		t.Fatal(err)
	}
	if err := o.sign(bytes.NewReader(ci.SecretFile())); err == nil {
		t.Error("signed an index that isn't one")
	}
}
