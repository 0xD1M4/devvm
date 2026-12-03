package basebuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/state"
)

// The window is the newest two published releases and the newest
// prerelease when it's newer than both, newest first, with a release
// that waits for its base; drafts, other tags and older prereleases
// aren't in it, and a waiting tag that isn't a release's is refused.
func TestWindow(t *testing.T) {
	releases := []release{
		{Tag: "v0.4.0", Draft: true},
		{Tag: "v0.2.1"},
		{Tag: "v0.3.0-rc.1"},
		{Tag: "v0.2.0"},
		{Tag: "v0.2.2"},
		{Tag: "v0.2.2-rc.1"},
		{Tag: "base-20261209031700"},
		{Tag: "nightly"},
	}
	for _, c := range []struct {
		name     string
		releases []release
		waiting  string
		want     []string
		bad      string
	}{
		{"published", releases, "", []string{"v0.3.0-rc.1", "v0.2.2", "v0.2.1"}, ""},
		{"a release waiting", releases, "v0.3.0", []string{"v0.3.0", "v0.3.0-rc.1", "v0.2.2", "v0.2.1"}, ""},
		{"one already in it", releases, "v0.2.2", []string{"v0.3.0-rc.1", "v0.2.2", "v0.2.1"}, ""},
		{"an older prerelease", []release{{Tag: "v0.2.0"}, {Tag: "v0.2.0-rc.2"}}, "", []string{"v0.2.0"}, ""},
		{"none", nil, "", nil, ""},
		{"only one waiting", nil, "v0.2.1-rc.2", []string{"v0.2.1-rc.2"}, ""},
		{"not a release's tag", releases, "main", nil, "a release's tag"},
		{"no v", releases, "0.2.1", nil, "a release's tag"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := window(c.releases, nil, c.waiting)
			if (err == nil) != (c.bad == "") || err != nil && !strings.Contains(err.Error(), c.bad) || !slices.Equal(got, c.want) {
				t.Errorf("%q, %v; want %q, %q", got, err, c.want, c.bad)
			}
		})
	}
}

// The window has each release tag newer than every published release
// too, whose release waits for its base, as its tag's push handed its
// build over, whether or not its dispatch named it; an older tag, a draft's
// and a tag that isn't a release's aren't in it.
func TestWindowUnpublished(t *testing.T) {
	releases := []release{{Tag: "v0.2.1"}, {Tag: "v0.3.0-rc.1"}, {Tag: "v0.4.0", Draft: true}}
	tags := []string{"v0.2.0", "v0.2.1", "v0.3.0-rc.1", "v0.3.0-rc.2", "v0.4.0", "nightly", "v0.2.2"}
	got, err := window(releases, tags, "")
	if want := []string{"v0.4.0", "v0.3.0-rc.2", "v0.3.0-rc.1", "v0.2.1"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v; want %q", got, err, want)
	}
	if got, err := window(nil, []string{"v0.2.1"}, ""); err != nil || !slices.Equal(got, []string{"v0.2.1"}) {
		t.Errorf("none published: %q, %v", got, err)
	}
}

// devvm-basebuild window reads GitHub's list of releases and prints the
// window's tags, a line each.
func TestMainWindow(t *testing.T) {
	file := filepath.Join(t.TempDir(), "releases.json")
	data := `[{"tag_name": "v0.2.2", "draft": false, "prerelease": false, "name": "x"}, {"tag_name": "v0.3.0-rc.1", "draft": false}]`
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := Main(t.Context(), []string{"window", "--releases", file, "--waiting", "v0.3.0"}, nil, &out, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	if got := out.String(); got != "v0.3.0\nv0.3.0-rc.1\nv0.2.2\n" {
		t.Errorf("printed %q", got)
	}
	tags := filepath.Join(t.TempDir(), "tags")
	if err := os.WriteFile(tags, []byte("v0.2.2\nv0.3.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := Main(t.Context(), []string{"window", "--releases", file, "--tags", tags}, nil, &out, &errs); code != 0 || out.String() != "v0.3.1\nv0.3.0-rc.1\nv0.2.2\n" {
		t.Errorf("with tags: exit %d, %q: %s", code, out.String(), errs.String())
	}
	if err := os.WriteFile(file, []byte(`{"message": "Bad credentials"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Main(t.Context(), []string{"window", "--releases", file}, nil, &out, &errs); code != 1 {
		t.Errorf("a list that isn't one: exit %d", code)
	}
	if code := Main(t.Context(), []string{"window"}, nil, &out, &errs); code != 2 {
		t.Errorf("no --releases: exit %d", code)
	}
}

// fakeBuilder writes a devvm-basebuild that answers key with the key
// keys names for its snapshot and architecture ("SNAPSHOT ARCH"), and
// fails for any other.
func fakeBuilder(t *testing.T, keys map[string]string) string {
	t.Helper()
	var cases strings.Builder
	for at, key := range keys {
		fmt.Fprintf(&cases, "  '%s') echo %s ;;\n", at, key)
	}
	// It fails when it sees the plan's own environment, such as the
	// workflow's GITHUB_OUTPUT.
	script := "#!/bin/sh\n[ -z \"${GITHUB_OUTPUT:-}\" ] || { echo 'GITHUB_OUTPUT is set' >&2; exit 3; }\n" +
		"[ \"$1 $2 $4\" = 'key --snapshot --arch' ] || exit 2\ncase \"$3 $5\" in\n" + cases.String() +
		"  *) echo \"no key for $3 $5\" >&2; exit 1 ;;\nesac\n"
	bin := filepath.Join(t.TempDir(), "devvm-basebuild")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // G306: a fake command, which must run
		t.Fatal(err)
	}
	return bin
}

// readRecipes reads base-ci.sh recipes' lines: a release's tag, its
// commit and its own devvm-basebuild's absolute path, each tag once.
func TestReadRecipes(t *testing.T) {
	commit := strings.Repeat("a", 40)
	for _, c := range []struct {
		name, data string
		want       int
		bad        string
	}{
		{"two", "v0.2.2 " + commit + " /bin/b2\nv0.2.1 " + commit + " /bin/b1\n", 2, ""},
		{"none", "", 0, ""},
		{"a field short", "v0.2.2 " + commit + "\n", 0, "isn't"},
		{"not a tag", "main " + commit + " /bin/b\n", 0, "isn't"},
		{"a short commit", "v0.2.2 abc /bin/b\n", 0, "isn't"},
		{"a relative path", "v0.2.2 " + commit + " bin/b\n", 0, "isn't"},
		{"a tag twice", "v0.2.2 " + commit + " /bin/b\nv0.2.2 " + commit + " /bin/c\n", 0, "twice"},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "recipes")
			if err := os.WriteFile(file, []byte(c.data), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := readRecipes(file)
			if (err == nil) != (c.bad == "") || err != nil && !strings.Contains(err.Error(), c.bad) || len(got) != c.want {
				t.Errorf("%+v, %v; want %d, %q", got, err, c.want, c.bad)
			}
		})
	}
}

// planNow is the tests' clock: the published index planIndex makes is a
// day and a half old by it, its snapshot an hour before that.
func planNow() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }

// planIndex is a published index at the snapshot at, serial a day and a
// half before planNow, with a root of key on each architecture, each
// booting a kernel of version v.
func planIndex(at, key, v string) *baseindex.Index {
	serial := uint64(20261209120000)
	i := &baseindex.Index{Format: baseindex.Format, Serial: serial, Expires: "2027-01-08", Snapshot: at}
	for n, arch := range baseindex.Arches() {
		k := fmt.Sprintf("%011d%d", 0, n)
		file := func(role, key string) baseindex.File {
			return baseindex.File{
				Role: role, Name: baseindex.FileName(role, key, arch), Tag: baseindex.Tag(serial), SHA256: strings.Repeat("c", 64), Size: 1,
				Contents: []baseindex.Inner{{Name: "inner", SHA256: strings.Repeat("d", 64), Size: 1}},
			}
		}
		i.Roots = append(i.Roots, baseindex.Root{
			Key: key, Arch: arch, Kernel: k, Tag: "v0.2.1", Commit: strings.Repeat("a", 40),
			Files: []baseindex.File{file(baseindex.RoleBase, key), file(baseindex.RoleRecord, key)},
		})
		i.Kernels = append(i.Kernels, baseindex.Kernel{
			Key: k, Arch: arch, PackageVersion: v, Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
			Files: []baseindex.File{file(baseindex.RoleKernel, k), file(baseindex.RoleModulesFull, k)},
		})
	}
	return i
}

// twoRoots is planIndex at the snapshot at, with a second root,
// ba9876543210, on each architecture, which boots the same kernels.
func twoRoots(at string) *baseindex.Index {
	i := planIndex(at, "0123456789ab", "7.0.0-44.44")
	i.Roots = append(i.Roots, planIndex(at, "ba9876543210", "7.0.0-44.44").Roots...)
	return i
}

// The decision, in decision's order: --resign's re-sign; nothing with no
// recipe; --force's build, or one when nothing's published; a build when
// the published snapshot is 50 days old; a build that's due (a recipe
// with no root, a newer kernel, or an archive that changed under a
// snapshot 44 hours old) while the index has over 7 days left; a re-sign
// when it expires within 21 days; a build that's due; else nothing. A
// build's snapshot must be newer than the published one's.
func TestDecide(t *testing.T) {
	const published, now = "20261209T110000Z", "20261210T230000Z"
	have := func(r recipe) recipe {
		r.atPublished = map[string]string{"arm64": "0123456789ab", "amd64": "0123456789ab"}
		return r
	}
	in := func(change func(*planIn)) planIn {
		p := planIn{
			now: planNow(), published: planIndex(published, "0123456789ab", "7.0.0-44.44"), snapshot: now,
			recipes: []recipe{have(recipe{Tag: "v0.2.1"})},
			kernels: map[string]string{"arm64": "7.0.0-44.44", "amd64": "7.0.0-44.44"},
		}
		change(&p)
		return p
	}
	for _, c := range []struct {
		name string
		in   planIn
		want string
		why  string
	}{
		{"nothing due", in(func(*planIn) {}), decideNothing, "nothing is due"},
		{"none published", in(func(p *planIn) { p.published = nil }), decideBuild, "no base is published"},
		{"no recipe", in(func(p *planIn) { p.recipes = nil }), decideNothing, "no release"},
		{"no recipe, none published", in(func(p *planIn) { p.recipes, p.published = nil, nil }), decideNothing, "no release"},
		{"no recipe, expiring", in(func(p *planIn) {
			p.recipes, p.now = nil, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
		}), decideResign, "expires"},
		{"a recipe with no root", in(func(p *planIn) {
			p.recipes = append(p.recipes, recipe{Tag: "v0.2.2", atPublished: map[string]string{"arm64": "0123456789ab", "amd64": "ba9876543210"}})
		}), decideBuild, "v0.2.2 has no root on amd64"},
		{"a newer kernel", in(func(p *planIn) { p.kernels["amd64"] = "7.0.0-45.45" }), decideBuild, "7.0.0-45.45"},
		{"an older kernel", in(func(p *planIn) { p.kernels["amd64"] = "7.0.0-43.43" }), decideNothing, ""},
		{"no kernel found", in(func(p *planIn) { p.kernels = map[string]string{} }), decideNothing, ""},
		{"changed, but young", in(func(p *planIn) { p.changed = true }), decideNothing, ""},
		{"changed and 44 hours old", in(func(p *planIn) { p.changed, p.now = true, planNow().Add(12*time.Hour) }), decideBuild, "changed"},
		{"old, but unchanged", in(func(p *planIn) { p.now = planNow().Add(12 * time.Hour) }), decideNothing, ""},
		{"expiring", in(func(p *planIn) { p.now = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }), decideResign, "expires"},
		{"expiring, a build due", in(func(p *planIn) {
			p.now, p.changed = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), true
		}), decideBuild, "changed"},
		{"expiring within a week, a build due", in(func(p *planIn) {
			p.now, p.changed = time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC), true
		}), decideResign, "expires"},
		{"too old to re-sign", in(func(p *planIn) { p.now = time.Date(2027, 1, 28, 11, 0, 0, 0, time.UTC) }), decideBuild, "too old to re-sign"},
		{"an older snapshot, nothing due", in(func(p *planIn) { p.snapshot = published }), decideNothing, "nothing is due"},
		{"an older snapshot, expiring", in(func(p *planIn) {
			p.snapshot, p.now = published, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
		}), decideResign, "expires"},
		{"asked to re-sign", in(func(p *planIn) { p.resign = true }), decideResign, "asked"},
		{"asked to build", in(func(p *planIn) { p.force = true }), decideBuild, "asked"},
		{"asked to build, none published", in(func(p *planIn) { p.force, p.published = true, nil }), decideBuild, "asked"},
		{"asked to withdraw", in(func(p *planIn) { p.published, p.withdraw = twoRoots(published), "0123456789ab" }), decideWithdraw, "withdraw the root 0123456789ab"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, why, err := decide(c.in)
			if err != nil || got != c.want || !strings.Contains(why, c.why) {
				t.Errorf("%s (%s), %v; want %s (%s)", got, why, err, c.want, c.why)
			}
		})
	}
	// Refused: a re-sign with nothing published, a build whose snapshot
	// isn't newer than the published one's, and a recipe whose keys at
	// the published snapshot are missing.
	for name, p := range map[string]planIn{
		"nothing to re-sign":          in(func(p *planIn) { p.resign, p.published = true, nil }),
		"an older snapshot":           in(func(p *planIn) { p.force, p.snapshot = true, published }),
		"an older snapshot, a kernel": in(func(p *planIn) { p.snapshot, p.kernels["amd64"] = published, "7.0.0-45.45" }),
		"no keys":                     in(func(p *planIn) { p.recipes = []recipe{{Tag: "v0.2.1"}} }),
		"nothing to withdraw from":    in(func(p *planIn) { p.withdraw, p.published = "0123456789ab", nil }),
		"no such root":                in(func(p *planIn) { p.published, p.withdraw = twoRoots(published), "ffffffffffff" }),
		"the only root":               in(func(p *planIn) { p.withdraw = "0123456789ab" }),
	} {
		if got, why, err := decide(p); err == nil {
			t.Errorf("%s: %s (%s)", name, got, why)
		}
	}
}

// planOpts is opts for a plan of the recipes in file, written to out, at
// planNow, at the snapshot of its hour before, with published as the
// newest published base (nil for none), kernels as each architecture's
// newest at any snapshot, and every snapshot's InRelease files the same.
func planOpts(t *testing.T, file, out string, published *baseindex.Index, kernels map[string]string) *opts {
	t.Helper()
	o := &opts{recipes: file, out: out, log: &bytes.Buffer{}}
	o.now = planNow
	o.latest = func(context.Context) (build.Fetched, error) {
		if published == nil {
			return build.Fetched{}, fmt.Errorf("devvmhq/base: %w", build.ErrUnpublished)
		}
		data, _ := json.Marshal(published) // strings, numbers and slices of them: it can't fail
		return build.Fetched{Tag: baseindex.Tag(published.Serial), Data: data, Index: *published, Sigs: nil}, nil
	}
	o.pin = func(_ context.Context, at string) (state.SnapshotPin, error) {
		return state.SnapshotPin{Time: at, InRelease: map[string]string{"resolute": strings.Repeat("1", 64)}}, nil
	}
	o.kernelAt = func(_ context.Context, _, arch string) (string, error) { return kernels[arch], nil }
	return o
}

// writeRecipes writes base-ci.sh recipes' lines for each tag, with a fake
// devvm-basebuild whose keys are keys's (fakeBuilder's).
func writeRecipes(t *testing.T, tags []string, keys map[string]string) string {
	t.Helper()
	var lines strings.Builder
	for _, tag := range tags {
		fmt.Fprintf(&lines, "%s %s %s\n", tag, strings.Repeat("a", 40), fakeBuilder(t, keys))
	}
	file := filepath.Join(t.TempDir(), "recipes")
	if err := os.WriteFile(file, []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// readPlan reads the plan out holds.
func readPlan(t *testing.T, out string) planFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(out, planName)) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	var p planFile
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A plan works out each recipe's keys with its own devvm-basebuild, run
// with none of the plan's environment, at the snapshot it builds and at
// the published one's, and decides: a build at the hour before now, of
// each recipe whose keys aren't an earlier one's, newest first, on each
// architecture twice; it writes the plan and the published index for the
// jobs after it, and prints the workflow's outputs.
func TestPlanBuild(t *testing.T) {
	const snap, published = "20261210T230000Z", "20261209T110000Z"
	keys := map[string]string{
		snap + " arm64": "aaaaaaaaaaa1", snap + " amd64": "aaaaaaaaaaa2",
		published + " arm64": "0123456789ab", published + " amd64": "0123456789ab",
	}
	file := writeRecipes(t, []string{"v0.2.2", "v0.2.1"}, keys)
	out := filepath.Join(t.TempDir(), "plan")
	// Each release's devvm-basebuild runs with none of the plan's
	// environment, such as the workflow's GITHUB_OUTPUT.
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "outputs"))
	pub := planIndex(published, "0123456789ab", "7.0.0-44.44")
	o := planOpts(t, file, out, pub, map[string]string{"arm64": "7.0.0-45.45"})
	var stdout bytes.Buffer
	if err := o.plan(t.Context(), &stdout); err != nil {
		t.Fatal(err)
	}
	p := readPlan(t, out)
	if p.Decision != decideBuild || p.Snapshot != snap || len(p.Recipes) != 1 || p.Recipes[0].Tag != "v0.2.2" ||
		p.Recipes[0].Keys["arm64"] != "aaaaaaaaaaa1" || p.Recipes[0].Keys["amd64"] != "aaaaaaaaaaa2" || p.Published != baseindex.Tag(pub.Serial) {
		t.Errorf("the plan: %+v", p)
	}
	if _, err := os.Stat(filepath.Join(out, "published", baseindex.Name)); err != nil {
		t.Errorf("the published index: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	var matrix struct {
		Include []job `json:"include"`
	}
	data, err := os.ReadFile(filepath.Join(out, planName)) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 5 || lines[0] != "decision=build" || lines[2] != "snapshot="+snap || lines[3] != "plan-sha256="+sha256Hex(data) ||
		!strings.HasPrefix(lines[1], "why=") || json.Unmarshal([]byte(strings.TrimPrefix(lines[4], "matrix=")), &matrix) != nil {
		t.Fatalf("printed:\n%s", stdout.String())
	}
	want := []job{
		{Arch: "arm64", Runner: "ubuntu-24.04-arm", Tag: "v0.2.2", Commit: strings.Repeat("a", 40), Copy: "a"},
		{Arch: "arm64", Runner: "ubuntu-24.04-arm", Tag: "v0.2.2", Commit: strings.Repeat("a", 40), Copy: "b"},
		{Arch: "amd64", Runner: "ubuntu-24.04", Tag: "v0.2.2", Commit: strings.Repeat("a", 40), Copy: "a"},
		{Arch: "amd64", Runner: "ubuntu-24.04", Tag: "v0.2.2", Commit: strings.Repeat("a", 40), Copy: "b"},
	}
	if !slices.Equal(matrix.Include, want) {
		t.Errorf("the matrix: %+v", matrix.Include)
	}
}

// A release whose own devvm-basebuild can't work out its keys is passed
// over, saying so, so one broken release in the window never stops the
// others' bases; with none left, nothing is built.
func TestPlanPassesOver(t *testing.T) {
	const snap = "20261210T230000Z"
	good := fakeBuilder(t, map[string]string{snap + " arm64": "aaaaaaaaaaa1", snap + " amd64": "aaaaaaaaaaa2"})
	bad := fakeBuilder(t, nil)
	file := filepath.Join(t.TempDir(), "recipes")
	commit := strings.Repeat("a", 40)
	if err := os.WriteFile(file, []byte("v0.2.2 "+commit+" "+bad+"\nv0.2.1 "+commit+" "+good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "plan")
	o := planOpts(t, file, out, nil, nil)
	var log bytes.Buffer
	o.log = &log
	if err := o.plan(t.Context(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if p := readPlan(t, out); p.Decision != decideBuild || len(p.Recipes) != 1 || p.Recipes[0].Tag != "v0.2.1" || !strings.Contains(log.String(), "v0.2.2") {
		t.Errorf("%+v\n%s", p, log.String())
	}
	if err := os.WriteFile(file, []byte("v0.2.2 "+commit+" "+bad+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out = filepath.Join(t.TempDir(), "plan")
	o = planOpts(t, file, out, nil, nil)
	if err := o.plan(t.Context(), &bytes.Buffer{}); err != nil || readPlan(t, out).Decision != decideNothing {
		t.Errorf("none left: %v", err)
	}
}

// A plan with nothing due, and one that re-signs, has no matrix; one
// with nothing published writes no published index; one whose published
// index is refused fails, unless asked to build, when it's passed over.
func TestPlanOthers(t *testing.T) {
	const snap, published = "20261210T230000Z", "20261209T110000Z"
	keys := map[string]string{snap + " arm64": "aaaaaaaaaaa1", snap + " amd64": "aaaaaaaaaaa2", published + " arm64": "0123456789ab", published + " amd64": "0123456789ab"}
	file := writeRecipes(t, []string{"v0.2.1"}, keys)
	pub := planIndex(published, "0123456789ab", "7.0.0-44.44")
	for _, c := range []struct {
		name     string
		pub      *baseindex.Index
		change   func(*opts)
		decision string
		matrix   bool
	}{
		{"nothing due", pub, func(*opts) {}, decideNothing, false},
		{"re-sign", pub, func(o *opts) { o.resign = true }, decideResign, false},
		{"none published", nil, func(*opts) {}, decideBuild, true},
		{"the archive changed, 44 hours on", pub, func(o *opts) {
			o.now, o.snapshot = func() time.Time { return planNow().Add(12 * time.Hour) }, snap
			published := pub.Snapshot
			o.pin = func(_ context.Context, at string) (state.SnapshotPin, error) {
				sum := strings.Repeat("1", 64)
				if at != published {
					sum = strings.Repeat("2", 64)
				}
				return state.SnapshotPin{Time: at, InRelease: map[string]string{"resolute": sum}}, nil
			}
		}, decideBuild, true},
		{"refused, but asked to build", pub, func(o *opts) {
			o.force = true
			o.latest = func(context.Context) (build.Fetched, error) { return build.Fetched{}, errors.New("a bad signature") }
		}, decideBuild, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "plan")
			o := planOpts(t, file, out, c.pub, nil)
			c.change(o)
			var stdout bytes.Buffer
			if err := o.plan(t.Context(), &stdout); err != nil {
				t.Fatal(err)
			}
			p := readPlan(t, out)
			_, err := os.Stat(filepath.Join(out, "published", baseindex.Name))
			if p.Decision != c.decision || strings.Contains(stdout.String(), "matrix=") != c.matrix || (err == nil) != (p.Published != "") {
				t.Errorf("%+v, published %v:\n%s", p, err, stdout.String())
			}
		})
	}
	out := filepath.Join(t.TempDir(), "plan")
	o := planOpts(t, file, out, pub, nil)
	o.latest = func(context.Context) (build.Fetched, error) { return build.Fetched{}, errors.New("a bad signature") }
	if err := o.plan(t.Context(), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "a bad signature") {
		t.Errorf("a refused index: %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a failed plan wrote %s: %v", out, err)
	}
	o = planOpts(t, file, t.TempDir(), pub, nil)
	if err := o.plan(t.Context(), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "there already") {
		t.Errorf("an --out that's there: %v", err)
	}
}
