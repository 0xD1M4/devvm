package basebuild

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/packaging"
)

// CI's base workflow (.github/workflows/base.yml) asks devvm-basebuild
// what to do each run (plan), checks that its two copies of each build
// agree (compare), writes the index (index) and signs it (sign). The
// decision and the index are made here, in Go, from files the workflow's
// steps hand over, so the workflow itself only runs commands.

// The plan's decisions: build a base, re-sign the published one with a
// new serial and expiry, withdraw a root from it, or nothing.
const (
	decideBuild    = "build"
	decideResign   = "resign"
	decideWithdraw = "withdraw"
	decideNothing  = "nothing"
)

// The plan's rules: a base whose archive changed is built again once its
// snapshot is this old, so about every other day; an index is re-signed
// once it expires within resignWithin, which with builds every other day
// happens only when they keep failing, and ahead of a build that's due
// only once it expires within urgentWithin; an index whose snapshot is
// resignAge old is never re-signed, but built, well before devvm and the
// co-signer refuse it at 60 days; and windowStable stable releases are in
// the window.
const (
	buildEvery   = 44 * time.Hour
	resignWithin = 21 * 24 * time.Hour
	urgentWithin = 7 * 24 * time.Hour
	resignAge    = 50 * 24 * time.Hour
	windowStable = 2
)

// planName is the plan's file in the plan's folder, and publishedDir the
// folder beside it that holds the published index and its signatures.
const (
	planName     = "plan.json"
	publishedDir = "published"
)

// A release is one of GitHub's list of a repository's releases, as its
// API gives them: its tag, and whether it's a draft.
type release struct {
	Tag   string `json:"tag_name"`
	Draft bool   `json:"draft"`
}

// window is the tags of the releases a base is built for, newest first:
// the newest windowStable published releases that aren't prereleases,
// the newest prerelease when it's newer than all of them, and the
// releases that wait for their base: each of tags (the repository's)
// newer than every published release, as a release tag's push hands its
// build over, and waiting, one a dispatch names. A waiting tag is in it
// until its release is published, whatever run named it; one whose
// release was abandoned is in it until a newer release is published.
// Drafts, tags that aren't a release's and older prereleases aren't in
// it.
func window(releases []release, tags []string, waiting string) ([]string, error) {
	if waiting != "" && !releaseTag(waiting) {
		return nil, fmt.Errorf("--waiting is a release's tag, v<version>, not %q", waiting)
	}
	var stable, pre []string
	for _, r := range releases {
		switch {
		case r.Draft || !releaseTag(r.Tag):
		case upgrade.Prerelease(r.Tag[1:]):
			pre = append(pre, r.Tag)
		default:
			stable = append(stable, r.Tag)
		}
	}
	newest := func(tags []string) []string {
		slices.SortFunc(tags, func(a, b string) int { return upgrade.Compare(b[1:], a[1:]) })
		return slices.Compact(tags)
	}
	stable, pre = newest(stable), newest(pre)
	published := newest(slices.Concat(stable, pre))
	out := slices.Clone(stable[:min(len(stable), windowStable)])
	if len(pre) > 0 && (len(stable) == 0 || upgrade.Compare(pre[0][1:], stable[0][1:]) > 0) {
		out = append(out, pre[0])
	}
	for _, t := range tags {
		if releaseTag(t) && (len(published) == 0 || upgrade.Compare(t[1:], published[0][1:]) > 0) {
			out = append(out, t)
		}
	}
	if waiting != "" {
		out = append(out, waiting)
	}
	return newest(out), nil
}

// releaseTag reports whether tag is a release's, v<version>.
func releaseTag(tag string) bool { return strings.HasPrefix(tag, "v") && upgrade.Valid(tag[1:]) }

// printWindow prints the window of o.releases, a line each.
func (o opts) printWindow(stdout io.Writer) error {
	data, err := safefile.Read(o.releases, 16<<20, safefile.Opts{})
	if err != nil {
		return err
	}
	var releases []release
	if err := json.Unmarshal(data, &releases); err != nil {
		return fmt.Errorf("%s isn't GitHub's list of releases: %w", o.releases, err)
	}
	var all []string
	if o.tags != "" {
		list, err := safefile.Read(o.tags, 1<<20, safefile.Opts{})
		if err != nil {
			return err
		}
		all = strings.Fields(string(list))
	}
	tags, err := window(releases, all, o.waiting)
	for _, t := range tags {
		if _, werr := fmt.Fprintln(stdout, t); werr != nil {
			return werr
		}
	}
	return err
}

// A recipe is a release whose recipe a base is built from: its tag and
// commit, and its root's key on each architecture at the plan's snapshot,
// as its own devvm-basebuild, bin, works them out; atPublished is the
// same at the published base's snapshot.
type recipe struct {
	Tag         string            `json:"tag"`
	Commit      string            `json:"commit"`
	Keys        map[string]string `json:"keys"`
	bin         string
	atPublished map[string]string
}

// readRecipes reads base-ci.sh recipes' lines in file: "TAG COMMIT
// PATH", a release's tag, its commit and the absolute path of its own
// devvm-basebuild, each tag once.
func readRecipes(file string) ([]recipe, error) {
	data, err := safefile.Read(file, 1<<20, safefile.Opts{})
	if err != nil {
		return nil, err
	}
	var out []recipe
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 || !releaseTag(f[0]) || !commitSum(f[1]) || !filepath.IsAbs(f[2]) {
			return nil, fmt.Errorf("%s's line %q isn't a release's tag, its commit and its devvm-basebuild", file, sc.Text())
		}
		if slices.ContainsFunc(out, func(r recipe) bool { return r.Tag == f[0] }) {
			return nil, fmt.Errorf("%s names %s twice", file, f[0])
		}
		out = append(out, recipe{Tag: f[0], Commit: f[1], bin: f[2]})
	}
	return out, sc.Err()
}

// commitSum reports whether s is a commit's SHA-1, in hex.
func commitSum(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

// keysAt are the keys of r's root on each architecture at the snapshot of
// time at, as r's own devvm-basebuild works them out, never this one's:
// another release's plan may differ. What makes its code safe to run is
// its tag's checks (base-ci.sh recipes); the empty environment it runs
// with is defence in depth, as it hides the workflow's own, such as
// GITHUB_OUTPUT, but not the runner's files.
func (r recipe) keysAt(ctx context.Context, at string) (map[string]string, error) {
	keys := map[string]string{}
	for _, arch := range baseindex.Arches() {
		var out, errs bytes.Buffer
		cmd := exec.CommandContext(ctx, r.bin, "key", "--snapshot", at, "--arch", arch) //nolint:gosec // G204: a release's own devvm-basebuild, which base-ci.sh built from its checked tag
		cmd.Stdout, cmd.Stderr, cmd.Env = &out, &errs, []string{}
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%s's devvm-basebuild key at %s on %s: %w: %s", r.Tag, at, arch, err, strings.TrimSpace(errs.String()))
		}
		key := strings.TrimSpace(out.String())
		if !image.IsKey(key) {
			return nil, fmt.Errorf("%s's devvm-basebuild gave %q, not a root's key", r.Tag, key)
		}
		keys[arch] = key
	}
	return keys, nil
}

// planIn is what a plan decides on: its clock; the newest published
// index, nil for none; the recipes, each with its keys at the published
// snapshot; the snapshot it would build; whether that snapshot's
// InRelease files differ from the published one's; the newest kernel the
// snapshot has on each architecture ("" for none known); and whether
// it's asked to build or to re-sign.
type planIn struct {
	now           time.Time
	published     *baseindex.Index
	recipes       []recipe
	snapshot      string
	changed       bool
	kernels       map[string]string
	force, resign bool
	// withdraw is the key of a root the plan is asked to withdraw, "" for
	// none.
	withdraw string
}

// decide is what a run of CI's base workflow does, and why. It re-signs
// when asked, which needs a published base; when no release in the
// window can build one, re-signs an index that expires within
// resignWithin and else does nothing; builds when asked, or when none is
// published. Otherwise it builds when the published snapshot is
// resignAge old, as re-signing it would soon be refused; builds when one
// is due (due) and the index doesn't expire within urgentWithin; re-signs
// when it expires within resignWithin, so it doesn't lapse while builds
// keep failing; builds when one is due; and else does nothing. A build's
// snapshot must be newer than the published one's, as the co-signer
// refuses one that goes back.
func decide(in planIn) (string, string, error) {
	d, why, err := decision(in)
	if err == nil && d == decideBuild && in.published != nil && in.snapshot <= in.published.Snapshot {
		return "", "", fmt.Errorf("the snapshot %s isn't newer than the published base's, %s", in.snapshot, in.published.Snapshot)
	}
	return d, why, err
}

// decision is decide's, but for the build's snapshot.
func decision(in planIn) (string, string, error) {
	p := in.published
	switch {
	case in.withdraw != "" && p == nil:
		return "", "", errors.New("--withdraw: no base is published to withdraw a root from")
	case in.withdraw != "" && !slices.ContainsFunc(p.Roots, func(r baseindex.Root) bool { return r.Key == in.withdraw }):
		return "", "", fmt.Errorf("--withdraw: %s has no root %s", baseindex.Tag(p.Serial), in.withdraw)
	case in.withdraw != "" && !slices.ContainsFunc(p.Roots, func(r baseindex.Root) bool { return r.Key != in.withdraw }):
		return "", "", fmt.Errorf("--withdraw: %s's only root is %s, and an index needs one", baseindex.Tag(p.Serial), in.withdraw)
	case in.withdraw != "":
		return decideWithdraw, "asked to withdraw the root " + in.withdraw + " from " + baseindex.Tag(p.Serial), nil
	case in.resign && p == nil:
		return "", "", errors.New("--resign: no base is published to re-sign")
	case in.resign:
		return decideResign, "asked to re-sign " + baseindex.Tag(p.Serial), nil
	case len(in.recipes) == 0 && p != nil && expiring(p, in.now, resignWithin):
		// Kept in date even when every release in the window is passed
		// over, such as by signers that no longer match its tags.
		return decideResign, fmt.Sprintf("%s expires on %s, and no release in the window can build a base", baseindex.Tag(p.Serial), p.Expires), nil
	case len(in.recipes) == 0:
		return decideNothing, "no release in the window can build a base", nil
	case in.force:
		return decideBuild, "asked to build", nil
	case p == nil:
		return decideBuild, "no base is published yet", nil
	}
	why, err := due(in)
	if err != nil {
		return "", "", err
	}
	// The index's form, its expiry and snapshot among it, was checked when
	// it was read (build.PublishedBases.Latest), so neither parse fails.
	expires, _ := time.Parse(time.DateOnly, p.Expires)
	left := expires.AddDate(0, 0, 1).Sub(in.now)
	at, _ := ubuntu.ParseSnapshotTime(p.Snapshot)
	switch {
	case in.now.Sub(at) >= resignAge:
		return decideBuild, fmt.Sprintf("%s's snapshot, %s, is too old to re-sign", baseindex.Tag(p.Serial), p.Snapshot), nil
	case why != "" && left > urgentWithin:
		return decideBuild, why, nil
	case left <= resignWithin:
		return decideResign, fmt.Sprintf("%s expires on %s", baseindex.Tag(p.Serial), p.Expires), nil
	case why != "":
		return decideBuild, why, nil
	}
	return decideNothing, "nothing is due", nil
}

// expiring reports whether p, a checked index, expires within d of now.
func expiring(p *baseindex.Index, now time.Time, d time.Duration) bool {
	expires, _ := time.Parse(time.DateOnly, p.Expires) // checked when it was read, as decision's
	return expires.AddDate(0, 0, 1).Sub(now) <= d
}

// due is why a build is due, or "" when none is (decide).
func due(in planIn) (string, error) {
	p := in.published
	for _, r := range in.recipes {
		for _, arch := range baseindex.Arches() {
			key := r.atPublished[arch]
			if key == "" {
				return "", fmt.Errorf("no key for %s on %s at %s", r.Tag, arch, p.Snapshot)
			}
			if _, _, ok := p.Entry(key, arch); !ok {
				return fmt.Sprintf("%s has no root on %s in %s", r.Tag, arch, baseindex.Tag(p.Serial)), nil
			}
		}
	}
	for _, arch := range baseindex.Arches() {
		v := in.kernels[arch]
		if v != "" && ubuntu.Newer(v, newestKernel(p, arch)) {
			return fmt.Sprintf("the kernel %s on %s is newer than %s's", v, arch, baseindex.Tag(p.Serial)), nil
		}
	}
	at, _ := ubuntu.ParseSnapshotTime(p.Snapshot) // checked when it was read, as decision's
	if in.changed && in.now.Sub(at) >= buildEvery {
		return fmt.Sprintf("Ubuntu's archive changed since %s's snapshot, %s", baseindex.Tag(p.Serial), p.Snapshot), nil
	}
	return "", nil
}

// newestKernel is the newest package version of p's kernels on arch.
func newestKernel(p *baseindex.Index, arch string) string {
	var v string
	for _, k := range p.Kernels {
		if k.Arch == arch && ubuntu.Newer(k.PackageVersion, v) {
			v = k.PackageVersion
		}
	}
	return v
}

// A planFile is the plan the workflow's later jobs read: the decision
// and why, the snapshot it builds or the published one it re-signs, the
// recipes it builds, each with its keys, and the published base's tag,
// "" for none, whose index and signatures are in publishedDir beside it.
type planFile struct {
	Decision  string   `json:"decision"`
	Why       string   `json:"why"`
	Snapshot  string   `json:"snapshot"`
	Recipes   []recipe `json:"recipes"`
	Published string   `json:"published"`
	// Withdraw is the key of the root a withdrawal takes out.
	Withdraw string `json:"withdraw,omitempty"`
}

// A job is one build of the workflow's matrix: a recipe, by its tag and
// commit, on an architecture, on its runner, as copy a or b.
type job struct {
	Arch   string `json:"arch"`
	Runner string `json:"runner"`
	Tag    string `json:"tag"`
	Commit string `json:"commit"`
	Copy   string `json:"copy"`
}

// runners are GitHub's hosted runners that build each architecture
// natively.
func runners() map[string]string {
	return map[string]string{"arm64": "ubuntu-24.04-arm", "amd64": "ubuntu-24.04"}
}

// baseKeys are the base keys built into devvm-basebuild (packaging's
// keys/), by role, as devvm trusts its own: each one that's there and
// isn't a placeholder. CI's devvm-basebuild is main's, so they're the
// keys devvm's newest code checks a base with.
func baseKeys() map[minisign.Role]string {
	keys := map[minisign.Role]string{}
	for _, r := range minisign.Roles() {
		if k := packaging.Trusted(minisign.KeyFile(minisign.Base, r)); k != "" {
			keys[r] = k
		}
	}
	return keys
}

// planDefaults fills in the plan's clock and its reads of the published
// base (at build.PublishedURL, checked with the base keys built into
// devvm-basebuild) and of Ubuntu's snapshots, in work, a folder of the
// run's own.
func (o *opts) planDefaults(work string) {
	if o.now == nil {
		o.now = time.Now
	}
	env := func(arch string) *build.Env {
		return &build.Env{
			Dirs:   paths.Dirs{Data: filepath.Join(work, "data"), Config: filepath.Join(work, "config")},
			Assets: assets.FS, Arch: arch, Reporter: o.reporter, BaseURL: build.PublishedURL, BaseKeys: baseKeys(),
		}
	}
	if o.latest == nil {
		o.latest = build.PublishedBases{Env: env("")}.Latest
	}
	if o.pin == nil {
		o.pin = build.BaseBuild{Env: env("")}.Pin
	}
	if o.kernelAt == nil {
		o.kernelAt = func(ctx context.Context, at, arch string) (string, error) {
			return build.BaseBuild{Env: env(arch)}.Kernel(ctx, at)
		}
	}
}

// plan decides what this run of CI's base workflow does (decide), for the
// recipes in o.recipes, at o.snapshot or the hour before now, and writes
// the plan and the published index into o.out; it prints the workflow's
// outputs: the decision, why, the snapshot and, for a build, the matrix
// of its jobs, each recipe whose keys an earlier one's aren't, newest
// first, on each architecture, twice. A published index that doesn't
// check out fails it, unless it's asked to build, when it's passed over
// as none, saying so.
func (o *opts) plan(ctx context.Context, stdout io.Writer) error {
	if _, err := os.Lstat(o.out); err == nil || !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("--out %s is there already", o.out)
	}
	work, err := os.MkdirTemp("", "devvm-basebuild-plan-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	o.planDefaults(work)
	recipes, err := readRecipes(o.recipes)
	if err != nil {
		return err
	}
	in := planIn{now: o.now(), recipes: recipes, force: o.force, resign: o.resign, withdraw: o.withdraw, snapshot: o.snapshot}
	if in.snapshot == "" {
		in.snapshot = ubuntu.SnapshotBefore(in.now)
	}
	f, err := o.latest(ctx)
	switch {
	case errors.Is(err, build.ErrUnpublished):
	case err != nil && o.force:
		o.logf("the published base is passed over, as --force asks: %v", err)
	case err != nil:
		return fmt.Errorf("the published base: %w", err)
	default:
		in.published = &f.Index
	}
	if err := o.read(ctx, &in); err != nil {
		return err
	}
	decision, why, err := decide(in)
	if err != nil {
		return err
	}
	p := planFile{Decision: decision, Why: why, Snapshot: in.snapshot}
	if decision == decideResign || decision == decideWithdraw {
		p.Snapshot = in.published.Snapshot
	}
	if decision == decideWithdraw {
		p.Withdraw = in.withdraw
	}
	if decision == decideBuild {
		p.Recipes = distinct(in.recipes)
	}
	if in.published != nil {
		p.Published = f.Tag
	}
	sum, err := writePlan(o.out, p, f, in.published != nil)
	if err != nil {
		return err
	}
	o.logf("%s: %s", decision, why)
	return printOutputs(stdout, p, sum)
}

// read fills in what in's decision reads beyond the published index,
// unless it's asked to re-sign or withdraw, which read nothing more: each recipe's
// keys at the snapshot and the published one's (keyed), the snapshot
// pinned as devvm pins one, so CI never builds at a snapshot devvm would
// refuse; and, with a published base and not asked to build, whether the
// archive and its kernels moved on since.
func (o opts) read(ctx context.Context, in *planIn) error {
	if in.resign || in.withdraw != "" {
		return nil
	}
	in.recipes = o.keyed(ctx, in.recipes, in.snapshot, in.published)
	if len(in.recipes) == 0 {
		return nil
	}
	now, err := o.pin(ctx, in.snapshot)
	if err != nil || in.published == nil || in.force {
		return err
	}
	then, err := o.pin(ctx, in.published.Snapshot)
	if err != nil {
		return err
	}
	in.changed = !maps.Equal(now.InRelease, then.InRelease)
	in.kernels = map[string]string{}
	for _, arch := range baseindex.Arches() {
		if in.kernels[arch], err = o.kernelAt(ctx, in.snapshot, arch); err != nil {
			return err
		}
	}
	return nil
}

// keyed is each of recipes with its keys at the snapshot at, and at pub's
// when there's one: a recipe whose own devvm-basebuild can't work them out
// is passed over, saying so, so one broken release in the window never
// stops every other one's base.
func (o opts) keyed(ctx context.Context, recipes []recipe, at string, pub *baseindex.Index) []recipe {
	var out []recipe
	for _, r := range recipes {
		var err error
		r.Keys, err = r.keysAt(ctx, at)
		if err == nil && pub != nil {
			r.atPublished, err = r.keysAt(ctx, pub.Snapshot)
		}
		if err != nil {
			o.logf("%s is passed over: %v", r.Tag, err)
			continue
		}
		out = append(out, r)
	}
	return out
}

// distinct is recipes but each whose keys an earlier one's are: a
// release whose recipe is unchanged builds the root its newer one does.
func distinct(recipes []recipe) []recipe {
	var out []recipe
	for _, r := range recipes {
		if !slices.ContainsFunc(out, func(o recipe) bool { return maps.Equal(o.Keys, r.Keys) }) {
			out = append(out, r)
		}
	}
	return out
}

// writePlan writes p into a new folder out, and, when there's one,
// published, the published index f and each of its signatures, into its
// publishedDir; it returns the plan's SHA-256.
func writePlan(out string, p planFile, f build.Fetched, published bool) (string, error) {
	data, _ := json.MarshalIndent(p, "", "  ")                                   // strings and slices of them: it can't fail
	if err := os.MkdirAll(filepath.Join(out, publishedDir), 0o755); err != nil { //nolint:gosec // G301: what's published is public
		return "", err
	}
	data = append(data, '\n')
	files := map[string][]byte{filepath.Join(out, planName): data}
	if published {
		files[filepath.Join(out, publishedDir, baseindex.Name)] = f.Data
		for r, sig := range f.Sigs {
			files[filepath.Join(out, publishedDir, minisign.SigName(baseindex.Name, r))] = sig
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := writeNew(name, files[name]); err != nil {
			return "", err
		}
	}
	return sha256Hex(data), nil
}

// sha256Hex is data's SHA-256, in hex.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// printOutputs prints p as the workflow's outputs, NAME=VALUE lines: the
// decision, why, the snapshot, sum, the plan's SHA-256, which a job's
// output holds where no later job's artifact can change it, and, for a
// build, the matrix of its jobs.
func printOutputs(stdout io.Writer, p planFile, sum string) error {
	lines := []string{"decision=" + p.Decision, "why=" + strings.ReplaceAll(p.Why, "\n", " "), "snapshot=" + p.Snapshot, "plan-sha256=" + sum}
	if p.Decision == decideBuild {
		var jobs []job
		for _, r := range p.Recipes {
			for _, arch := range baseindex.Arches() {
				for _, c := range []string{"a", "b"} {
					jobs = append(jobs, job{Arch: arch, Runner: runners()[arch], Tag: r.Tag, Commit: r.Commit, Copy: c})
				}
			}
		}
		matrix, _ := json.Marshal(map[string][]job{"include": jobs}) // strings alone: it can't fail
		lines = append(lines, "matrix="+string(matrix))
	}
	_, err := io.WriteString(stdout, strings.Join(lines, "\n")+"\n")
	return err
}

// readPlanFile reads the plan in the folder dir, whose SHA-256 must be
// sum, the plan job's output: the plan's artifact is one that a later job
// of the run could replace, but not that output.
func readPlanFile(dir, sum string) (planFile, error) {
	data, err := safefile.Read(filepath.Join(dir, planName), 1<<20, safefile.Opts{})
	if err != nil {
		return planFile{}, err
	}
	if got := sha256Hex(data); got != sum {
		return planFile{}, fmt.Errorf("%s's SHA-256 is %s, not the plan job's %s", filepath.Join(dir, planName), got, sum)
	}
	var p planFile
	if err := json.Unmarshal(data, &p); err != nil {
		return planFile{}, fmt.Errorf("%s: %w", filepath.Join(dir, planName), err)
	}
	return p, nil
}

// readPublished reads the published index in the plan's folder dir, as
// the plan wrote it once its signatures checked out, and checks them
// again with keys, the base keys, as the plan's artifact is one a later
// job could replace: nil when the plan found none.
func readPublished(dir string, p planFile, keys map[minisign.Role]string) (*baseindex.Index, error) {
	if p.Published == "" {
		return nil, nil
	}
	at := filepath.Join(dir, publishedDir)
	data, err := safefile.Read(filepath.Join(at, baseindex.Name), baseindex.MaxSize, safefile.Opts{})
	if err != nil {
		return nil, err
	}
	sigs := map[minisign.Role][]byte{}
	for _, r := range minisign.Roles() {
		sig, err := safefile.Read(filepath.Join(at, minisign.SigName(baseindex.Name, r)), maxSig, safefile.Opts{})
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			sigs[r] = sig
		}
	}
	i, err := build.CheckPublished(keys, p.Published, data, sigs)
	if err != nil {
		return nil, fmt.Errorf("the plan's published index: %w", err)
	}
	return &i, nil
}

// maxSig is the most of a signature's file that's read.
const maxSig = 4 << 10
