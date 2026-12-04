package cosign

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// The base's rules that its index alone can't hold: a newly built base's
// snapshot is at most newBuildAge old, so CI can't have both builders
// honestly build a fresh base from an old snapshot, which first runs
// would then take and pin; a serial is at most an hour after the run
// that wrote it was made; a run is one of the base workflow's on main,
// scheduled or started by hand or by release.yml; and the newest base
// published is an alert once it's staleAfter old, whatever stopped the
// next.
const (
	newBuildAge = 48 * time.Hour
	staleAfter  = 5 * 24 * time.Hour
	// maxBaseRuns is how many of the newest runs are looked at for one
	// with a base artifact: a run that decided nothing has none.
	maxBaseRuns = 20
)

// baseEvent is whether event is one a base's run may come from: its
// schedule, or a dispatch, by a maintainer or release.yml's last job.
func baseEvent(event string) bool { return event == "schedule" || event == "workflow_dispatch" }

// A baser is a run's bases: CI's newest base signed and published, the
// base repository watched and pruned, and a release's wait for its base
// read from what the co-signer published.
type baser struct{ *Cosigner }

// The base's own folders in the state folder: CI's staged files and the
// co-signer's builds, which a releases-only run (devvm-cosign releases)
// never empties, as a base's build may be using them.
const (
	baseStage = "stage-base"
	baseSrc   = "src-base"
	// vmWork is the build VMs' folder (BaseBuild's Disks).
	vmWork = "vm-work"
)

// baseRun is the newest successful run of the base workflow on main,
// scheduled or dispatched, of this repo's own, that has a base artifact:
// a run that decided nothing succeeds with none, and is passed over for
// the one before it. Only the newest that has one counts, as each base
// replaces the last.
func (c baser) baseRun(ctx context.Context) (Run, bool, error) {
	runs, err := c.GitHub.Runs(ctx, c.Repo, c.Base.Workflow, func(Run) bool { return true })
	if err != nil {
		return Run{}, false, fmt.Errorf("listing CI's runs of %s: %w", c.Base.Workflow, err)
	}
	n := 0
	for _, r := range runs {
		if !fromWorkflow(r, c.Repo, c.Base.Workflow) || r.HeadBranch != "main" || !baseEvent(r.Event) {
			continue
		}
		if n++; n > maxBaseRuns {
			break
		}
		arts, err := c.GitHub.Artifacts(ctx, c.Repo, r.ID, artifactName(indexName))
		if err != nil {
			return Run{}, false, fmt.Errorf("listing CI's run %d's artifacts: %w", r.ID, err)
		}
		if slices.ContainsFunc(arts, func(a Artifact) bool { return !a.Expired }) {
			return r, true, nil
		}
	}
	return Run{}, false, nil
}

// base signs, then publishes to the base repository, the newest base CI
// handed over, as release does a release, with these differences. Only
// the newest run with a base artifact counts (baseRun). CI hands over
// only the files new in its index's release; one in an earlier release
// must be there, with GitHub's digest its SHA-256 (checkEarlier). Every
// entry of the index must be what the co-signer's own build made of its
// files (checkEntries): an index that's the last it signed but for its
// serial and expiry is signed without another build, as is a withdrawal
// a maintainer asked for, and any other is built (signBase). Its release,
// base-<serial>, is made in the base repository at its default branch,
// and is that repository's latest release.
func (c baser) base(ctx context.Context, s *State, bs []Release) error {
	l := &s.Base.Ledger
	run, found, err := c.baseRun(ctx)
	if err != nil || !found {
		return err
	}
	runKey := strconv.FormatInt(run.ID, 10)
	if _, refused := l.refusedRun(run.ID); refused || l.Published[l.Runs[runKey]] {
		return nil // refused (held reports it), or done
	}
	var idx baseindex.Index
	parse := func(data []byte) (Manifest, error) {
		i, m, err := c.parseBase(data, run)
		idx = i
		return m, err
	}
	h, err := c.stage(ctx, c.Base, run, indexName, baseStage, parse)
	if err != nil {
		return err
	}
	key := strconv.FormatUint(idx.Serial, 10)
	tag := baseindex.Tag(idx.Serial)
	signed := l.Signed[key]
	switch {
	case l.Alerts[key].active():
		return nil
	case signed == "" && idx.Serial <= s.Base.Last:
		// An alert, until a maintainer acks it; acked, it's left alone.
		if _, raised := l.Alerts[key]; !raised {
			l.alert(key, fmt.Sprintf("refused: CI handed it over, but its serial isn't above %d, the highest the co-signer signed, so it's an older base replayed; find out why CI built it", s.Base.Last))
			return c.save(s)
		}
		return nil
	case signed != "" && signed != h.m.sum():
		return fmt.Errorf("refused: %s's index (%s) isn't the one the co-signer signed for it (%s)", tag, h.m.sum(), signed)
	case l.Refused[h.m.sum()].active():
		return nil
	}
	draft, err := c.in(c.Base.Repo).ownDraft(ctx, l, key, tag, bs)
	if err != nil {
		return err
	}
	if signed == "" {
		if err := c.checkEarlier(ctx, idx); err != nil {
			return fmt.Errorf("refused: %w", err)
		}
		was := c.built
		if ok, err := c.signBase(ctx, s, tag, idx, h); err != nil || !ok {
			return err
		}
		// A build took CI's files off the disk: staged again, and the same
		// index, for the upload.
		if !was && c.built {
			again, err := c.stage(ctx, c.Base, run, indexName, baseStage, func(data []byte) (Manifest, error) {
				_, m, err := c.parseBase(data, run)
				return m, err
			})
			if err != nil {
				return err
			}
			if !bytes.Equal(again.m.Data, h.m.Data) {
				return fmt.Errorf("refused: CI's artifact's %s changed while the co-signer built it", indexName)
			}
			h = again
		}
	}
	return c.publishBase(ctx, s, tag, idx, draft, h)
}

// parseBase reads a base's index as ParseIndex does, and checks that its
// serial is at most an hour after run, CI's run that wrote it, was made;
// its manifest lists only the files new in its own release, which are
// all CI's artifact holds.
func (c baser) parseBase(data []byte, run Run) (baseindex.Index, Manifest, error) {
	i, m, err := ParseIndex(data, c.now(), c.Base.MaxSnapshotAge)
	if err != nil {
		return i, m, err
	}
	if at, _ := baseindex.SerialTime(i.Serial); run.CreatedAt.IsZero() || at.After(run.CreatedAt.Add(baseindex.SerialAhead)) {
		return baseindex.Index{}, Manifest{}, fmt.Errorf("%s's serial %d is more than an hour after CI's run %d was made, at %s", indexName, i.Serial, run.ID, run.CreatedAt.UTC().Format(time.RFC3339))
	}
	return i, ownFiles(i, m), nil
}

// ownFiles is m with only the files i lists in its own release, the
// ones its release uploads: a file in an earlier release is checked
// there (checkEarlier).
func ownFiles(i baseindex.Index, m Manifest) Manifest {
	own := baseindex.Tag(i.Serial)
	files := map[string]string{}
	for _, f := range i.Files() {
		if f.Tag == own {
			files[f.Name] = f.SHA256
		}
	}
	m.Files = files
	return m
}

// checkEarlier checks each file i lists in an earlier release: that
// release is the base repository's, published, and holds the file,
// uploaded, with its size and with GitHub's digest its SHA-256. A re-sign
// uploads nothing but its index and signatures, so every file it names
// is one of these.
func (c baser) checkEarlier(ctx context.Context, i baseindex.Index) error {
	own := baseindex.Tag(i.Serial)
	rels := map[string]Release{}
	for _, f := range i.Files() {
		if f.Tag == own {
			continue
		}
		r, ok := rels[f.Tag]
		if !ok {
			var found bool
			var err error
			if r, found, err = c.GitHub.ReleaseByTag(ctx, c.Base.Repo, f.Tag); err != nil {
				return err
			} else if !found {
				return fmt.Errorf("%s names %s in %s, which %s hasn't published", indexName, f.Name, f.Tag, c.Base.Repo)
			}
			rels[f.Tag] = r
		}
		a, ok := r.asset(f.Name)
		if !ok || a.State != uploaded || a.Size != f.Size || a.Digest != "sha256:"+f.SHA256 {
			return fmt.Errorf("%s names %s in %s, which doesn't hold it with its size and SHA-256", indexName, f.Name, f.Tag)
		}
	}
	return nil
}

// signBase records idx as signed once its every entry is what the
// co-signer's own build made of its files (checkEntries): at once when
// it's the last index the co-signer signed but for its serial and
// expiry, or a withdrawal a maintainer asked for, and otherwise once its
// own build of each root with a file it hasn't checked matches CI's. A
// newly built base's snapshot is no older than the last it signed and at
// most two days old. A mismatch writes a report and records the index
// refused, and returns false.
func (c baser) signBase(ctx context.Context, s *State, tag string, idx baseindex.Index, h handover) (bool, error) {
	key := strconv.FormatUint(idx.Serial, 10)
	// A root withdrawn never comes back, beside a build or not: its key
	// holds its snapshot, so a fresh build of its recipe has another.
	for _, r := range idx.Roots {
		if n := s.Base.Withdrawals[r.Key]; n != 0 {
			return false, c.refuseBase(s, key, tag, h, fmt.Sprintf("it lists the root %s, which %s withdrew", r.Key, baseindex.Tag(n)))
		}
	}
	jobs := baseJobs(s.Base, idx)
	removed, withdrawal, err := c.withdrawal(s, idx)
	if err != nil {
		return false, err
	}
	frags := s.Base.Fragments
	passedOver := false
	if len(jobs) == 0 && idx.Shape() != s.Base.Shape && !withdrawal {
		shape, err := c.publishedShape(ctx, s)
		if err != nil {
			return false, err
		}
		passedOver = shape != "" && idx.Shape() == shape
	}
	switch {
	case len(jobs) == 0 && idx.Shape() == s.Base.Shape:
		c.logf("%s: the last base it signed, with a new serial and expiry, so it's signed without a rebuild", tag)
	case passedOver:
		c.logf("%s: the newest base it published, with a new serial and expiry, so it's signed without a rebuild; %s, which it signed after, was never published and is passed over", tag, baseindex.Tag(s.Base.Last))
	case len(jobs) == 0 && withdrawal:
		c.logf("%s: the last base it signed without %s, which you asked it to withdraw, so it's signed without a rebuild", tag, strings.Join(removed, ", "))
	case len(jobs) == 0:
		return false, c.refuseBase(s, key, tag, h, "every file in it was checked before, but it's neither the last base the co-signer signed with a new serial and expiry nor a withdrawal you asked for (devvm-cosign withdraw), so CI reshaped a signed base")
	default:
		if why := c.newSnapshot(s.Base, idx); why != "" {
			return false, c.refuseBase(s, key, tag, h, why)
		}
		if err := oneBuild(&c.built, h); err != nil {
			return false, err
		}
		c.logf("%s: CI's signature and files check out, and %d of its roots' recipes need building; rebuilding them", tag, len(jobs))
		var diffs []diff
		err := c.unlocked(s, func() error {
			var err error
			frags, diffs, err = c.buildBase(ctx, s.Base.Fragments, tag, idx, jobs)
			return err
		})
		if errors.Is(err, errStateMoved) || errors.Is(err, errLockLost) {
			return false, err
		}
		if err != nil {
			return false, c.buildFailed(ctx, s, &s.Base.Ledger, tag, key, h, err)
		}
		if len(diffs) > 0 {
			path, err := report(c.Dir, c.now(), tag, h.m, diffs)
			if err != nil {
				return false, err
			}
			s.Base.refuse(h.m.sum(), key, h.run.ID)
			c.logf("%s: %v: %d files differ, in %s", tag, errMismatch, len(diffs), path)
			return false, c.save(s)
		}
	}
	if err := checkEntries(frags, idx); err != nil {
		return false, c.refuseBase(s, key, tag, h, err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(c.keptIndex(idx.Serial)), 0o700); err != nil {
		return false, err
	}
	if err := writeWhole(c.keptIndex(idx.Serial), h.m.Data, 0o600); err != nil {
		return false, err
	}
	s.Base.Fragments = frags
	for _, f := range idx.Files() {
		if _, ok := s.Base.Checked[f.SHA256]; !ok {
			s.Base.Checked[f.SHA256] = idx.Serial
		}
	}
	for _, k := range removed {
		s.Base.Withdrawals[k] = idx.Serial
	}
	s.Base.Signed[key] = h.m.sum()
	s.Base.Runs[strconv.FormatInt(h.run.ID, 10)] = key
	s.Base.Last = max(s.Base.Last, idx.Serial)
	s.Base.Shape = idx.Shape()
	s.Base.Snapshot = max(s.Base.Snapshot, idx.Snapshot)
	return true, c.save(s)
}

// publishedShape is the shape of the newest base the co-signer published
// when every newer base it signed was, as far as it can tell, never
// published, as when GitHub refused a publish until CI's next run, and ""
// otherwise. CI re-signs the newest published index, which then has that
// shape, not the last signed one's. Signing it is no rollback only when no
// devvm saw a newer one, which the state alone can't show, as a publish
// whose answer was lost and whose check then failed leaves no record of
// it: so it takes positive evidence for each newer serial it signed, no
// alert on it, ever, and GitHub's answer that the base repository has no
// published release of its tag. An error, such as GitHub's failing or a
// kept index that isn't the one signed, is returned, so the run fails and
// the next tries again, rather than refusing the index as CI's reshaping
// of a signed base: that refusal stays for positive evidence alone.
func (c baser) publishedShape(ctx context.Context, s *State) (string, error) {
	n := newestPublished(*s)
	if n == 0 || n >= s.Base.Last {
		return "", nil
	}
	for key := range s.Base.Signed {
		serial, err := strconv.ParseUint(key, 10, 64)
		if err != nil {
			return "", fmt.Errorf("state.json's signed base %q: %w", key, err)
		}
		if serial <= n {
			continue
		}
		if _, alerted := s.Base.Alerts[key]; alerted {
			return "", nil
		}
		_, found, err := c.GitHub.ReleaseByTag(ctx, c.Base.Repo, baseindex.Tag(serial))
		if err != nil {
			return "", fmt.Errorf("checking whether %s published %s: %w", c.Base.Repo, baseindex.Tag(serial), err)
		}
		if found {
			return "", nil
		}
	}
	idx, ok, err := c.signedIndex(s, n)
	if err != nil || !ok {
		return "", err
	}
	return idx.Shape(), nil
}

// refuseBase refuses h's index, base key's, for why, with a report, as a
// mismatch is refused: held reports it every run until devvm-cosign
// retry.
func (c baser) refuseBase(s *State, key, tag string, h handover, why string) error {
	text := fmt.Sprintf("%s: the co-signer refused CI's %s (SHA-256 %s), so it signed nothing.\nChecked %s:\n\n%s\n",
		tag, h.m.Name, h.m.sum(), c.now().UTC().Format(time.RFC3339), why)
	path, err := writeReport(c.Dir, c.now(), tag, text)
	if err != nil {
		return err
	}
	s.Base.refuse(h.m.sum(), key, h.run.ID)
	c.logf("%s: refused: %s, in %s", tag, why, path)
	return c.save(s)
}

// newSnapshot is why a newly built base's snapshot is refused, "" when
// it isn't: older than the last base the co-signer signed, as a snapshot
// that went back would bring older packages, or more than newBuildAge
// old.
func (c baser) newSnapshot(b BaseState, idx baseindex.Index) string {
	at, _ := time.Parse("20060102T150405Z", idx.Snapshot) // Parse checked its form
	switch {
	case idx.Snapshot < b.Snapshot:
		return fmt.Sprintf("its snapshot %s is older than %s, the last base's the co-signer signed, and a base's snapshot never goes back", idx.Snapshot, b.Snapshot)
	case c.now().Sub(at) > newBuildAge:
		return fmt.Sprintf("it's a new build, and its snapshot %s is more than two days old by the co-signer's clock, %s", idx.Snapshot, c.now().UTC().Format(time.RFC3339))
	}
	return ""
}

// A baseJob is one build a base needs: a root's recipe on an
// architecture, and the roots of idx it builds.
type baseJob struct {
	Recipe
	arch string
}

// baseJobs is each build idx needs, in its roots' order: a root with a
// file the co-signer hasn't checked, or checked only as another recipe's
// build, or whose kernel has a file it hasn't checked. A kernel shared by
// two roots is built once, with the first.
func baseJobs(b BaseState, idx baseindex.Index) []baseJob {
	var jobs []baseJob
	kernels := map[string]bool{}
	for _, r := range idx.Roots {
		need := false
		for _, f := range r.Files {
			fr, ok := b.Fragments[f.SHA256]
			need = need || !ok || !slices.Contains(fr.Builds, Recipe{Tag: r.Tag, Commit: r.Commit})
		}
		if k := r.Kernel + " " + r.Arch; !kernels[k] {
			for _, kn := range idx.Kernels {
				if kn.Key == r.Kernel && kn.Arch == r.Arch && slices.ContainsFunc(kn.Files, func(f baseindex.File) bool {
					_, ok := b.Fragments[f.SHA256]
					return !ok
				}) {
					need = true
				}
			}
		}
		j := baseJob{Recipe: Recipe{Tag: r.Tag, Commit: r.Commit}, arch: r.Arch}
		if need && !slices.Contains(jobs, j) {
			jobs = append(jobs, j)
			kernels[r.Kernel+" "+r.Arch] = true
		}
	}
	return jobs
}

// buildBase builds each of jobs with the BaseBuilder, each its files in
// a folder of the state folder's own, and compares them with idx: it
// returns frags with the fragments of every file that matched, and each
// file that differs. An error is a build that failed, rather than
// differed.
func (c baser) buildBase(ctx context.Context, frags map[string]Fragment, tag string, idx baseindex.Index, jobs []baseJob) (map[string]Fragment, []diff, error) {
	out := make(map[string]Fragment, len(frags))
	for k, v := range frags {
		out[k] = v
	}
	var diffs []diff
	for _, j := range jobs {
		dir, err := os.MkdirTemp(filepath.Join(c.Dir, baseSrc), tag+"-")
		if err != nil {
			return nil, nil, err
		}
		c.logf("%s: building %s's root on %s at %s", tag, j.Tag, j.arch, idx.Snapshot)
		built, err := c.BaseBuilder.Build(ctx, BaseJob{Tag: j.Tag, Commit: j.Commit, Arch: j.arch, Snapshot: idx.Snapshot, Out: dir})
		if err == nil {
			var d []diff
			d, err = compareJob(out, idx, j, built, dir)
			diffs = append(diffs, d...)
		}
		_ = os.RemoveAll(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("%s on %s: %w", j.Tag, j.arch, err)
		}
	}
	slices.SortFunc(diffs, func(a, b diff) int { return strings.Compare(a.name, b.name) })
	return out, diffs, nil
}

// compareJob compares job's build, its files in dir and its identity
// built, with idx's entries for them: the root of the job's tag on its
// architecture has the key built worked out, its kernel the bundle's key
// and versions, and every file of theirs idx lists the build's SHA-256,
// size and contents. Each file that matched gets the fragment the
// build made of it in frags; each that didn't is a diff.
func compareJob(frags map[string]Fragment, idx baseindex.Index, j baseJob, built BaseBuilt, dir string) ([]diff, error) {
	var diffs []diff
	root, ok := findRoot(idx, j)
	if !ok {
		return nil, fmt.Errorf("%s lists no root of %s on %s", indexName, j.Tag, j.arch)
	}
	if root.Key != built.Root {
		return []diff{{name: fmt.Sprintf("the key of %s's root on %s", j.Tag, j.arch), ci: root.Key, ours: built.Root}}, nil
	}
	if root.Kernel != built.Kernel.Key {
		return []diff{{name: fmt.Sprintf("the kernel of %s's root on %s", j.Tag, j.arch), ci: root.Kernel, ours: built.Kernel.Key}}, nil
	}
	var kernel baseindex.Kernel
	for _, k := range idx.Kernels {
		if k.Key == root.Kernel && k.Arch == root.Arch {
			kernel = k
		}
	}
	if kernel.PackageVersion != built.Kernel.PackageVersion || kernel.Release != built.Kernel.Release || kernel.Busybox != built.Kernel.Busybox {
		return []diff{{
			name: "the versions of the kernel " + kernel.Key + " on " + j.arch,
			ci:   kernel.PackageVersion + " " + kernel.Release + " " + kernel.Busybox,
			ours: built.Kernel.PackageVersion + " " + built.Kernel.Release + " " + built.Kernel.Busybox,
		}}, nil
	}
	want := map[string]Fragment{}
	for _, f := range root.Files {
		want[f.SHA256] = Fragment{Role: f.Role, Name: f.Name, Key: root.Key, Arch: root.Arch, Kernel: root.Kernel, Builds: []Recipe{j.Recipe}}
	}
	for _, f := range kernel.Files {
		want[f.SHA256] = Fragment{
			Role: f.Role, Name: f.Name, Key: kernel.Key, Arch: kernel.Arch,
			PackageVersion: kernel.PackageVersion, Release: kernel.Release, Busybox: kernel.Busybox,
		}
	}
	for _, f := range slices.Concat(root.Files, kernel.Files) {
		fr := want[f.SHA256]
		// The name is the build's: its role, and the key and architecture
		// it worked out itself.
		name := baseindex.FileName(f.Role, fr.Key, j.arch)
		ours, err := hashFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if ours != f.SHA256 {
			diffs = append(diffs, diff{name, f.SHA256, ours})
			continue
		}
		inner, size, err := readContents(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if size != f.Size || !slices.Equal(inner, f.Contents) {
			diffs = append(diffs, diff{name + " (its size and contents)", f.SHA256, ours})
			continue
		}
		fr.Size, fr.Contents = size, inner
		if was, ok := frags[f.SHA256]; ok && was.Builds != nil {
			fr.Builds = was.Builds
			if !slices.Contains(fr.Builds, j.Recipe) {
				fr.Builds = append(slices.Clip(fr.Builds), j.Recipe)
			}
		}
		frags[f.SHA256] = fr
	}
	return diffs, nil
}

// findRoot is idx's root of j's tag and commit on its architecture.
func findRoot(idx baseindex.Index, j baseJob) (baseindex.Root, bool) {
	for _, r := range idx.Roots {
		if r.Tag == j.Tag && r.Commit == j.Commit && r.Arch == j.arch {
			return r, true
		}
	}
	return baseindex.Root{}, false
}

// readContents is the size of the published file at path and each file
// inside it, as baseindex reads them.
func readContents(path string) ([]baseindex.Inner, int64, error) {
	f, err := os.Open(path) //nolint:gosec // a file of the co-signer's own build, which hashFile found regular
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	inner, err := baseindex.ReadContents(f, filepath.Base(path), modulesFull)
	return inner, fi.Size(), err
}

// modulesFull is the one file inside a full set of modules' published
// file, as devvm-basebuild names it.
const modulesFull = "modules-full.erofs"

// checkEntries checks that every entry of idx is what the co-signer's own
// build made of its files, frags: each file's role, name, size and
// contents, its entry's key and architecture, a root's kernel and a
// kernel's versions, and for a root's file its release tag and commit
// among those the co-signer built it from. Each file's release isn't
// compared, as an index names an earlier one for a file it publishes no
// longer. So a file checked once can only ever be published as what its
// build made it: CI can't relabel a checked root as another release's,
// another architecture's or another role's.
func checkEntries(frags map[string]Fragment, idx baseindex.Index) error {
	check := func(f baseindex.File, want Fragment, recipe *Recipe) error {
		got, ok := frags[f.SHA256]
		switch {
		case !ok:
			return fmt.Errorf("%s names %s (%s), which no build of the co-signer's made", indexName, f.Name, f.SHA256)
		case recipe != nil && !slices.Contains(got.Builds, *recipe):
			return fmt.Errorf("%s names %s as %s's, but the co-signer built it only from %v", indexName, f.Name, recipe.Tag, got.Builds)
		}
		got.Builds = nil
		want.Role, want.Name, want.Size, want.Contents = f.Role, f.Name, f.Size, f.Contents
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("%s names %s as %+v, but the co-signer's build made it as %+v", indexName, f.Name, want, got)
		}
		return nil
	}
	for _, r := range idx.Roots {
		for _, f := range r.Files {
			if err := check(f, Fragment{Key: r.Key, Arch: r.Arch, Kernel: r.Kernel}, &Recipe{Tag: r.Tag, Commit: r.Commit}); err != nil {
				return err
			}
		}
	}
	for _, k := range idx.Kernels {
		for _, f := range k.Files {
			if err := check(f, Fragment{Key: k.Key, Arch: k.Arch, PackageVersion: k.PackageVersion, Release: k.Release, Busybox: k.Busybox}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// withdrawal is whether idx withdraws roots from the last index the
// co-signer signed, as a maintainer asked it to, and the keys it
// withdraws: its snapshot is that index's, every root and kernel it lists
// is one of that index's, as it is there, and each root it leaves out is
// one devvm-cosign withdraw named and no index has withdrawn yet. An
// index that leaves out a root nobody asked to withdraw isn't one.
func (c baser) withdrawal(s *State, idx baseindex.Index) ([]string, bool, error) {
	if len(s.Base.Withdrawals) == 0 {
		return nil, false, nil
	}
	last, ok, err := c.lastIndex(s)
	if err != nil || !ok || idx.Snapshot != last.Snapshot {
		return nil, false, err
	}
	for _, r := range idx.Roots {
		if !slices.ContainsFunc(last.Roots, func(l baseindex.Root) bool { return reflect.DeepEqual(l, r) }) {
			return nil, false, nil
		}
	}
	for _, k := range idx.Kernels {
		if !slices.ContainsFunc(last.Kernels, func(l baseindex.Kernel) bool { return reflect.DeepEqual(l, k) }) {
			return nil, false, nil
		}
	}
	var removed []string
	for _, r := range last.Roots {
		if slices.ContainsFunc(idx.Roots, func(i baseindex.Root) bool { return i.Key == r.Key && i.Arch == r.Arch }) {
			continue
		}
		if n, asked := s.Base.Withdrawals[r.Key]; !asked || n != 0 {
			return nil, false, nil
		}
		if !slices.Contains(removed, r.Key) {
			removed = append(removed, r.Key)
		}
	}
	return removed, len(removed) > 0, nil
}

// keptIndex is where the co-signer keeps the index of serial it signed.
func (c baser) keptIndex(serial uint64) string {
	return filepath.Join(c.Dir, "kept", baseindex.Tag(serial)+".json")
}

// lastIndex is the last index the co-signer signed, read from where it
// kept it and checked against the SHA-256 the state recorded; false when
// it kept none, as for the base init found.
func (c baser) lastIndex(s *State) (baseindex.Index, bool, error) {
	return c.signedIndex(s, s.Base.Last)
}

// signedIndex is the index of serial the co-signer signed, as lastIndex
// reads it.
func (c baser) signedIndex(s *State, serial uint64) (baseindex.Index, bool, error) {
	want := s.Base.Signed[strconv.FormatUint(serial, 10)]
	if want == "" {
		return baseindex.Index{}, false, nil
	}
	data, err := readFile(c.keptIndex(serial), maxManifest, 0)
	if errors.Is(err, os.ErrNotExist) {
		return baseindex.Index{}, false, nil
	} else if err != nil {
		return baseindex.Index{}, false, err
	}
	if sha256Hex(data) != want {
		return baseindex.Index{}, false, fmt.Errorf("kept/%s.json isn't the index the co-signer signed: check the machine", baseindex.Tag(serial))
	}
	i, err := baseindex.Parse(data)
	return i, err == nil, err
}

// baseTitle and baseNotes are a base's release's title and notes, which
// the co-signer writes from its index.
func baseTitle(i baseindex.Index) string { return "devvm's base " + strconv.FormatUint(i.Serial, 10) }

func baseNotes(i baseindex.Index) string {
	var tags []string
	for _, r := range i.Roots {
		if !slices.Contains(tags, r.Tag) {
			tags = append(tags, r.Tag)
		}
	}
	return fmt.Sprintf("devvm's base, format %d, from Ubuntu's snapshot %s, for devvm %s. It expires at the end of %s (UTC).\n",
		i.Format, i.Snapshot, strings.Join(tags, ", "), i.Expires)
}

// publishBase signs h's index, makes tag's draft release in the base
// repository, at its default branch, if the co-signer has none, uploads
// the index, both signatures and every file new in it, and publishes it
// as that repository's latest release once two of three keys signed it
// and the draft is exactly what it uploaded.
func (c baser) publishBase(ctx context.Context, s *State, tag string, idx baseindex.Index, draft Release, h handover) error {
	l, key := &s.Base.Ledger, strconv.FormatUint(idx.Serial, 10)
	sig, err := c.Base.Secret.Sign(h.m.Data, minisign.Base.Comment(h.m.Subject))
	if err != nil {
		return err
	}
	if err := c.Base.Keys.Check(h.m.Data, map[minisign.Role][]byte{minisign.CI: h.ciSig, minisign.Cosign: sig}, h.m.Subject); err != nil {
		return fmt.Errorf("not published: %w", err)
	}
	gh := c.GitHub
	if draft.ID == 0 {
		if draft, err = gh.CreateRelease(ctx, c.Base.Repo, tag, "", baseTitle(idx), baseNotes(idx), false); err != nil {
			return fmt.Errorf("making its draft release: %w", err)
		}
		l.Drafts[key] = append(l.Drafts[key], draft.ID)
		if err := c.save(s); err != nil {
			return err
		}
	}
	ids, err := c.in(c.Base.Repo).upload(ctx, draft, h.assets(sig), "")
	if err != nil {
		return err
	}
	c.logf("%s: signed, and its draft release holds its files", tag)
	now, err := gh.Release(ctx, c.Base.Repo, draft.ID)
	if err != nil {
		return err
	}
	if err := exact(now, tag, baseTitle(idx), baseNotes(idx), ids, ""); err != nil {
		return fmt.Errorf("not published: %w", err)
	}
	pub, err := gh.Publish(ctx, c.Base.Repo, draft.ID, false, true)
	if err != nil {
		return fmt.Errorf("publishing: %w", err)
	}
	if err := exact(pub, tag, baseTitle(idx), baseNotes(idx), ids, ""); err != nil {
		l.alert(key, "published, but "+err.Error()+": compare its files with its index by hand; devvm refuses a file that doesn't match it")
		return c.save(s)
	}
	l.Published[key] = true
	c.logf("%s: published, as %s's latest release", tag, c.Base.Repo)
	return c.save(s)
}

// publishedBase looks at r, a published base, as publishedRelease does a
// release: its own draft that it didn't see published is checked.
func (c baser) publishedBase(ctx context.Context, s *State, r Release) error {
	n, _ := baseindex.ParseTag(r.TagName)
	l, key := &s.Base.Ledger, strconv.FormatUint(n, 10)
	switch {
	case l.Published[key] || l.Alerts[key].active():
		return nil
	case l.Signed[key] != "" && l.draft(key) == r.ID:
		if err := c.checkPublishedBase(ctx, s, r, key); err != nil {
			l.alert(key, "the co-signer's draft was published before its last check, and "+err.Error()+": compare its files with its index by hand, then ack it")
		} else {
			l.Published[key] = true
		}
		return c.save(s)
	}
	return nil // not its own: foreign alerts on it, if it's new
}

// checkPublishedBase checks r, the co-signer's draft of base key,
// published: its index is the one it signed, CI's signature and its own
// check out, and every file new in it has its SHA-256, downloaded.
func (c baser) checkPublishedBase(ctx context.Context, s *State, r Release, key string) error {
	gh := c.GitHub
	data, _, err := c.in(c.Base.Repo).download(ctx, r, indexName, maxManifest)
	if err != nil {
		return err
	}
	if sha256Hex(data) != s.Base.Signed[key] {
		return fmt.Errorf("its index isn't the one the co-signer signed")
	}
	i, m, err := parseIndex(data)
	if err != nil {
		return err
	}
	var names []string
	for _, role := range []minisign.Role{minisign.CI, minisign.Cosign} {
		name := minisign.SigName(indexName, role)
		sig, _, err := c.in(c.Base.Repo).download(ctx, r, name, maxSig)
		if err != nil {
			return err
		}
		if err := c.Base.Keys.CheckRole(role, m.Data, sig, m.Subject); err != nil {
			return err
		}
		names = append(names, name)
	}
	return gh.checkFiles(ctx, c.Base.Repo, r, ownFiles(i, m), names...)
}

// sum is the manifest's SHA-256.
func (m Manifest) sum() string { return sha256Hex(m.Data) }
