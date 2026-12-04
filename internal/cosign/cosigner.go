package cosign

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// A Cosigner is one run of the co-signer: for each release and base CI
// hands over as a workflow artifact, it rebuilds it and signs it on a
// match, then makes its release, the only one that does, and publishes it
// once two of the three keys signed it.
type Cosigner struct {
	GitHub Client
	// Repo is devvm's repository and Tap the Homebrew tap's.
	Repo, Tap string
	// Release is the release keys, and Base the base's, or nil while the
	// co-signer has none, when it leaves bases alone.
	Release Kind
	Base    *Kind
	// Builder rebuilds a release, and BaseBuilder a base.
	Builder     ReleaseBuilder
	BaseBuilder BaseBuilder
	State       Store
	// Dir is the state folder: kept/, reports/, src/ and stage/ are in
	// it, none of which the builds' containers can reach. Work is the
	// folder, in the build folder, each build's files go in, which they
	// write.
	Dir, Work string
	// Log gets what each run does, for the journal.
	Log io.Writer
	// Now is the clock; time.Now by default.
	Now func() time.Time
	// Lock takes the state folder's lock (Lock), failing at once when
	// another run holds it, or waiting for it when wait; BaseLock takes
	// the base build's own lock, failing at once. nil takes none, as in
	// the tests.
	Lock     func(wait bool) (func(), error)
	BaseLock func() (func(), error)

	// built is whether this run built already (oneBuild), and unlock lets
	// the state's lock go while it's held.
	built  bool
	unlock func()
}

// errWaiting is a release that isn't ready to publish yet, such as one
// waiting for the old key's signature: the next run looks again.
var errWaiting = errors.New("waiting")

func (c *Cosigner) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Cosigner) logf(format string, args ...any) {
	fmt.Fprintf(c.Log, format+"\n", args...)
}

// Run looks once at every release CI handed over, and every release on
// GitHub the co-signer hasn't finished with: what's published is checked
// first (a release someone else published is an alert), then each of
// CI's releases is rebuilt, signed, made a draft and published, oldest
// first, then CI's newest base. One that fails is logged and the rest
// still run. Run returns every failure, and every alert and refusal that
// a maintainer hasn't cleared, on every run until they do.
func (c *Cosigner) Run(ctx context.Context) error { return c.run(ctx, true) }

// Releases is a run that leaves bases alone, so a release needn't wait
// for a base's build that holds the timer's run for hours: the build lets
// the state's lock go while it builds (unlocked).
func (c *Cosigner) Releases(ctx context.Context) error { return c.run(ctx, false) }

// run is Run, which looks at CI's newest base too when bases. It waits
// for the state's lock: the two timers' runs, devvm-cosign@run and
// @releases, can start while the other holds it for a release's build.
func (c *Cosigner) run(ctx context.Context, bases bool) error {
	if c.Lock != nil {
		unlock, err := c.Lock(true)
		if err != nil {
			return err
		}
		c.unlock = unlock
		defer func() {
			if c.unlock != nil {
				c.unlock()
				c.unlock = nil
			}
		}()
	}
	c.built = false
	s, err := c.State.Load()
	if err != nil {
		return err
	}
	rs, err := c.GitHub.Releases(ctx, c.Repo, settled(s))
	if err != nil {
		return fmt.Errorf("listing %s's releases: %w", c.Repo, err)
	}
	var bs []Release
	if c.Base != nil {
		if bs, err = c.GitHub.Releases(ctx, c.Base.Repo, settledBase(s)); err != nil {
			return fmt.Errorf("listing %s's releases: %w", c.Base.Repo, err)
		}
	}
	if err := c.checkBehind(ctx, s, rs, bs); err != nil {
		return err
	}
	for _, dir := range []string{c.Work, filepath.Join(c.Dir, "stage"), filepath.Join(c.Dir, "src")} {
		if err := emptyDir(dir); err != nil {
			return err
		}
	}
	var errs []error
	note := func(tag string, err error) {
		switch {
		case err == nil:
		case errors.Is(err, errWaiting):
			c.logf("%s: %v", tag, err)
		default:
			c.logf("%s: %v", tag, err)
			errs = append(errs, fmt.Errorf("%s: %w", tag, err))
		}
	}
	// GitHub's latest release too, which /releases/latest/download/ serves
	// to curl | bash, wherever the list puts it.
	latest, found, err := c.GitHub.Latest(ctx, c.Repo)
	note("the latest release", err)
	seen := rs
	if found {
		seen = append(slices.Clip(rs), latest)
	}
	raised := foreign(&s, seen)
	if found && staleLatest(&s, latest) {
		raised = true
	}
	if raised {
		note("published releases", c.save(&s))
	}
	for _, r := range sorted(rs, true) {
		if !r.Draft {
			note(r.TagName, c.publishedRelease(ctx, &s, r))
		}
	}
	cands, err := c.releaseRuns(ctx, s, rs)
	note("CI's releases", err)
	for _, cd := range cands {
		note(cd.tag, c.release(ctx, &s, cd, rs))
	}
	switch {
	case c.Base == nil:
		c.logf("no base keys in the config, so bases are left alone")
	case !bases:
		c.logf("bases are left to devvm-cosign run")
	default:
		baser{c}.run(ctx, &s, bs, note)
	}
	return errors.Join(append(errs, held(s)...)...)
}

// run looks at the base repository, then signs and publishes CI's
// newest base, then prunes, holding the base build's lock: a base build
// lets the state's lock go while it builds, and another run leaves bases
// to it. note records each failure, by what it was of.
func (c baser) run(ctx context.Context, s *State, bs []Release, note func(string, error)) {
	if c.BaseLock != nil {
		unlock, err := c.BaseLock()
		if err != nil {
			c.logf("bases are left to another run, which holds the base build's lock: %v", err)
			return
		}
		defer unlock()
	}
	// A run that was killed mid-build leaves its VMs' disks, up to
	// disk_gib each, in vm-work: emptied here, under the base build's lock.
	for _, dir := range []string{filepath.Join(c.Dir, baseStage), filepath.Join(c.Dir, baseSrc), filepath.Join(c.Dir, vmWork)} {
		if err := emptyDir(dir); err != nil {
			note("bases", err)
			return
		}
	}
	for _, r := range sorted(bs, false) {
		if !r.Draft {
			note(r.TagName, c.publishedBase(ctx, s, r))
		}
	}
	note(c.Base.Repo, c.watchBases(ctx, s, bs))
	err := c.base(ctx, s, bs)
	note("CI's base", err)
	if errors.Is(err, errLockLost) {
		return
	}
	note(c.Base.Repo, c.staleBase(s))
	note("pruning "+c.Base.Repo, c.prune(ctx, s, bs))
}

// foreign raises an alert for each published release past the
// watermark, or a draft from before init published since, that isn't a
// draft the co-signer made, whatever its tag: only the co-signer
// publishes, so whoever else did, by hand or with a stolen token, is
// someone to find out about. Each release has its own alert, by its tag
// and ID, which once acked stays, so that release isn't alerted on again,
// but another of the same tag is. It says whether it raised one.
func foreign(s *State, rs []Release) bool {
	own := ownIDs(*s)
	raised := false
	for _, r := range rs {
		if _, seen := s.Others[foreignKey(r)]; r.Draft || own[r.ID] || !past(*s, r) || seen {
			continue
		}
		s.Others[foreignKey(r)] = Alert{Reason: "published, but not by the co-signer, which makes and publishes every release: find out who published it, delete it if it isn't one the co-signer made, and check who can write the repo", Raised: 1}
		raised = true
	}
	return raised
}

// staleLatest raises an alert for latest, GitHub's latest release, when
// it's an older release made the latest again, which the install script's
// default then downloads, such as one with a known flaw: one from before
// the state began that isn't the latest release init saw, or is but is
// older than one the co-signer published, or one of the co-signer's own
// older than another it published. One someone else
// published since is foreign's. The alert is by its tag and ID, as
// foreign's, behind latest:. It says whether it raised one.
func staleLatest(s *State, latest Release) bool {
	key := "latest:" + foreignKey(latest)
	if _, seen := s.Others[key]; seen {
		return false
	}
	switch v, _, _ := tagKind(latest.TagName); {
	case !past(*s, latest) && latest.ID == s.InitLatest && !olderThanPublished(*s, v):
		return false
	case past(*s, latest) && (!ownIDs(*s)[latest.ID] || !olderThanPublished(*s, v)):
		return false
	}
	s.Others[key] = Alert{Reason: "GitHub's latest release, which the install script downloads by default, is an older release than the newest one, and only the co-signer publishes releases: find out who made it the latest, and make the newest release the latest again", Raised: 1}
	return true
}

// olderThanPublished is whether v is a release's version older than one
// the co-signer published that isn't a prerelease, which GitHub's latest
// release always is.
func olderThanPublished(s State, v version) bool {
	if v.raw == "" {
		return false
	}
	for p := range s.Release.Published {
		if pv := mustVersion(p); !pv.prerelease() && pv.compare(v) > 0 {
			return true
		}
	}
	return false
}

// foreignKey is the alert's key for r, a release someone else published.
func foreignKey(r Release) string { return r.TagName + "#" + strconv.FormatInt(r.ID, 10) }

// past is whether r is new since the state began: above the watermark,
// or one of the drafts there were then.
func past(s State, r Release) bool {
	return r.ID > s.Watermark || slices.Contains(s.InitDrafts, r.ID)
}

// ownIDs is the IDs of every draft release the co-signer made.
func ownIDs(s State) map[int64]bool {
	own := map[int64]bool{}
	for _, l := range []Ledger{s.Release.Ledger, s.Base.Ledger} {
		for _, ids := range l.Drafts {
			for _, id := range ids {
				own[id] = true
			}
		}
	}
	return own
}

// held is every alert and refusal in s that a maintainer hasn't cleared,
// as an error each, so every run fails until they do.
func held(s State) []error {
	var errs []error
	for _, key := range sortedKeys(s.Others) {
		if a := s.Others[key]; a.active() {
			errs = append(errs, fmt.Errorf("ALERT: %s: %s; once you've dealt with it, devvm-cosign ack %s", key, a.Reason, key))
		}
	}
	for _, k := range []struct {
		l      Ledger
		prefix string
	}{{s.Release.Ledger, "v"}, {s.Base.Ledger, baseindex.TagPrefix}} {
		for _, key := range sortedKeys(k.l.Alerts) {
			if a := k.l.Alerts[key]; a.active() {
				errs = append(errs, fmt.Errorf("ALERT: %s%s: %s; once you've dealt with it, devvm-cosign ack %s%s", k.prefix, key, a.Reason, k.prefix, key))
			}
		}
		for _, sum := range sortedKeys(k.l.Refused) {
			r := k.l.Refused[sum]
			switch {
			case !r.active():
			case r.Why != "":
				errs = append(errs, fmt.Errorf("%s%s: %w (%s): CI's manifest %s is refused (see reports/); once you've found and fixed why, devvm-cosign retry %s%s", k.prefix, r.Key, errBuildFailed, r.Why, sum, k.prefix, r.Key))
			default:
				errs = append(errs, fmt.Errorf("%s%s: %w: CI's manifest %s is refused (see reports/); once you've found and fixed why, devvm-cosign retry %s%s", k.prefix, r.Key, errMismatch, sum, k.prefix, r.Key))
			}
		}
	}
	return errs
}

// settled is whether the co-signer is done with release r, given s: a
// published release no newer than the watermark, one of its own it
// finished, or one someone else published that it has alerted on. GitHub
// lists the newest first, so a page of settled releases ends the list
// (Client.pages).
func settled(s State) func(Release) bool {
	own := ownIDs(s)
	return func(r Release) bool {
		v, n, kind := tagKind(r.TagName)
		_, alerted := s.Others[foreignKey(r)]
		switch {
		case r.Draft:
			return false
		case !past(s, r):
			return true
		case !own[r.ID]:
			return alerted
		case kind == minisign.Release:
			return s.Release.Done[v.raw]
		case kind == minisign.Base:
			return s.Base.Published[strconv.FormatUint(n, 10)]
		}
		return false
	}
}

// tagKind is what tag names: a release's version, v<version>, or a base's
// serial, base-<serial>, and its kind; "" for neither.
func tagKind(tag string) (version, uint64, minisign.Kind) {
	if s, ok := strings.CutPrefix(tag, "v"); ok {
		if v, err := parseVersion(s); err == nil {
			return v, 0, minisign.Release
		}
	}
	if n, ok := baseindex.ParseTag(tag); ok {
		return version{}, n, minisign.Base
	}
	return version{}, 0, ""
}

// sorted is rs's releases (releases true) or bases, oldest first, each
// with a tag of its kind's form.
func sorted(rs []Release, releases bool) []Release {
	type keyed struct {
		r Release
		v version
		n uint64
	}
	var out []keyed
	for _, r := range rs {
		v, n, kind := tagKind(r.TagName)
		if releases && kind == minisign.Release || !releases && kind == minisign.Base {
			out = append(out, keyed{r: r, v: v, n: n})
		}
	}
	slices.SortStableFunc(out, func(a, b keyed) int {
		if releases {
			return a.v.compare(b.v)
		}
		return cmp.Compare(a.n, b.n)
	})
	var rel []Release
	for _, k := range out {
		rel = append(rel, k.r)
	}
	return rel
}

// checkBehind refuses a state older than what GitHub shows the
// co-signer signed: a release or base, a draft or published, with its
// signature and newer than the state's last, which a state it wrote never
// is, as it records a version before it uploads its signature. That's a
// state.json restored from an old backup, or replaced, which would let it
// sign an older release again. Only a signature that checks out with the
// co-signer's own key counts, so a file of that name that anyone uploaded
// stops nothing, and a base counts however long ago it expired. GitHub
// can only make this refuse, never let a run sign more.
func (c *Cosigner) checkBehind(ctx context.Context, s State, rs, bs []Release) error {
	last, err := parseVersion(s.Release.Last)
	if err != nil {
		return err
	}
	// ours is whether r has the co-signer's signature of its manifest
	// name, checked with ks's cosign key and the trusted comment that
	// subject gives the manifest's bytes.
	ours := func(repo string, r Release, ks minisign.Keys, name string, subject func([]byte) string) bool {
		if _, ok := r.asset(minisign.SigName(name, minisign.Cosign)); !ok {
			return false
		}
		data, _, err := c.in(repo).download(ctx, r, name, maxManifest)
		if err != nil {
			return false
		}
		sig, _, err := c.in(repo).download(ctx, r, minisign.SigName(name, minisign.Cosign), maxSig)
		return err == nil && ks.CheckRole(minisign.Cosign, data, sig, subject(data)) == nil
	}
	for _, r := range rs {
		v, _, kind := tagKind(r.TagName)
		if kind == minisign.Release && v.compare(last) > 0 && ours(c.Repo, r, c.Release.Keys, sumsName, func([]byte) string { return v.raw }) {
			return fmt.Errorf("state.json is behind GitHub: %s has the co-signer's signature, but the state's last release is %s; restore state.json from its backup", r.TagName, s.Release.Last)
		}
	}
	for _, r := range bs {
		_, n, kind := tagKind(r.TagName)
		if kind == minisign.Base && n > s.Base.Last && ours(c.Base.Repo, r, c.Base.Keys, indexName, indexSubject) {
			return fmt.Errorf("state.json is behind GitHub: %s has the co-signer's signature, but the state's last base is %d; restore state.json from its backup", r.TagName, s.Base.Last)
		}
	}
	return nil
}

// Init writes the first state.json, from the newest release and base
// published on GitHub, so the co-signer signs only newer ones. It refuses
// to replace a state there is.
func (c *Cosigner) Init(ctx context.Context) error {
	if _, err := c.State.Load(); !errors.Is(err, errNoState) {
		if err == nil {
			return fmt.Errorf("%s is already there: the co-signer has a state", c.State.Path)
		}
		return err
	}
	// Each list is read until a page of published releases after the
	// newest published release, or base, or its end.
	var release bool
	rs, err := c.GitHub.Releases(ctx, c.Repo, func(r Release) bool {
		_, _, kind := tagKind(r.TagName)
		release = release || !r.Draft && kind == minisign.Release
		return !r.Draft && release
	})
	if err != nil {
		return fmt.Errorf("listing %s's releases: %w", c.Repo, err)
	}
	last := "0.0.0"
	for _, r := range sorted(rs, true) {
		if !r.Draft {
			last = strings.TrimPrefix(r.TagName, "v")
		}
	}
	s := newState(last, 0)
	for _, r := range rs {
		s.Watermark = max(s.Watermark, r.ID)
		if r.Draft {
			s.InitDrafts = append(s.InitDrafts, r.ID)
		}
	}
	latest, found, err := c.GitHub.Latest(ctx, c.Repo)
	if err != nil {
		return fmt.Errorf("reading %s's latest release: %w", c.Repo, err)
	}
	if found {
		s.InitLatest, s.Watermark = latest.ID, max(s.Watermark, latest.ID)
	}
	if c.Base != nil {
		if err := (baser{c}).initBases(ctx, &s); err != nil {
			return err
		}
	}
	if err := c.State.Save(s); err != nil {
		return err
	}
	c.logf("wrote %s: it signs releases newer than %s and bases after %d, and alerts on any release published after GitHub's release %d but its own", c.State.Path, last, s.Base.Last, s.Watermark)
	return nil
}

// Clear clears what a maintainer dealt with for tag, a release's or a
// base's: its refusals (retry true), so the next run rebuilds it, or its
// alert (retry false), so the next run looks at it again. It never runs
// on its own: devvm-cosign retry and ack are the maintainer's.
func (c *Cosigner) Clear(tag string, retry bool) error {
	s, err := c.State.Load()
	if err != nil {
		return err
	}
	if a, ok := s.Others[tag]; ok && !retry {
		if !a.active() {
			return fmt.Errorf("%s has no alert to clear", tag)
		}
		a.Acked = a.Raised
		s.Others[tag] = a
		if err := c.State.Save(s); err != nil {
			return err
		}
		c.logf("%s: its alert is cleared, and it isn't alerted on again", tag)
		return nil
	}
	v, n, kind := tagKind(tag)
	l, key := &s.Release.Ledger, v.raw
	switch kind {
	case minisign.Release:
	case minisign.Base:
		l, key = &s.Base.Ledger, strconv.FormatUint(n, 10)
	default:
		return fmt.Errorf("%q isn't a release's tag, v<version>, or a base's, base-<serial>", tag)
	}
	switch {
	case retry && l.retry(key) == 0:
		return fmt.Errorf("%s has no refusal to retry", tag)
	case !retry && !l.ack(key):
		return fmt.Errorf("%s has no alert to clear", tag)
	}
	if err := c.State.Save(s); err != nil {
		return err
	}
	if retry {
		c.logf("%s: its refusals are cleared, so the next run rebuilds CI's build of it again", tag)
	} else {
		c.logf("%s: its alert is cleared, so the next run looks at it again", tag)
	}
	return nil
}

// emptyDir makes dir, or empties it in place: never a new folder of its
// name, as the podman service's unit binds work/ writable when it starts,
// and a folder made again would be another, which it can't write.
func emptyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := removeAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// removeAll removes path and everything in it, as os.RemoveAll does,
// and when that fails, it makes each folder in it the owner's to read,
// write and search, then tries again: a process that escaped a build VM's
// QEMU runs as the co-signer's user, and a folder it left mode 000 in
// vm-work would otherwise stop every later base's build. A process that
// could swap a folder for a link is all but gone by then: QEMU's sandbox
// dies with it, and the podman service, whose containers write the build
// folder, stops once a run no longer needs it. A link swapped in anyway,
// in the moment before the sandbox's last process dies, would only get its
// owner's bits on a file of the co-signer's. A file another user owns
// still fails it.
func removeAll(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // a folder, the owner's alone, which it searches to delete what's in it
		}
		return nil
	})
	return os.RemoveAll(path)
}

// save writes s, logging nothing: a failure is the caller's.
func (c *Cosigner) save(s *State) error { return c.State.Save(*s) }
