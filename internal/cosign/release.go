package cosign

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// formulas are the Homebrew formulas a release gets in the tap: devvm for
// a release, devvm-rc for every one.
func formulas(v version) []string {
	if v.prerelease() {
		return []string{"devvm-rc.rb"}
	}
	return []string{"devvm.rb", "devvm-rc.rb"}
}

// A candidate is a release CI handed over: its tag and version, and the
// newest successful run of the release workflow for that tag.
type candidate struct {
	tag string
	v   version
	run Run
}

// releaseRuns are the releases CI handed over that the co-signer hasn't
// published, oldest version first: from the successful runs of the
// pinned release workflow, pushed for a tag of this repo, each tag's
// newest run.
func (c *Cosigner) releaseRuns(ctx context.Context, s State, rs []Release) ([]candidate, error) {
	last, err := parseVersion(s.Release.Last)
	if err != nil {
		return nil, err
	}
	runs, err := c.GitHub.Runs(ctx, c.Repo, c.Release.Workflow, func(r Run) bool {
		v, _, kind := tagKind(r.HeadBranch)
		return kind != minisign.Release || v.compare(last) <= 0 && (s.Release.Signed[v.raw] == "" || s.Release.Published[v.raw])
	})
	if err != nil {
		return nil, fmt.Errorf("listing CI's runs of %s: %w", c.Release.Workflow, err)
	}
	published := map[string]bool{}
	for _, r := range rs {
		published[r.TagName] = published[r.TagName] || !r.Draft
	}
	seen := map[string]bool{}
	var out []candidate
	for _, r := range runs { // newest first: a tag's first is its newest
		v, _, kind := tagKind(r.HeadBranch)
		// Only a tag's push starts a release's run: one started otherwise, on
		// a branch of a tag's name, isn't one.
		if kind != minisign.Release || seen[r.HeadBranch] || r.Event != PushEvent || !fromWorkflow(r, c.Repo, c.Release.Workflow) {
			continue
		}
		seen[r.HeadBranch] = true
		if !published[r.HeadBranch] && !s.Release.Published[v.raw] {
			out = append(out, candidate{tag: r.HeadBranch, v: v, run: r})
		}
	}
	slices.SortStableFunc(out, func(a, b candidate) int { return a.v.compare(b.v) })
	return out, nil
}

// PushEvent is the GitHub Actions event a tag's push starts a run with,
// the only one a release's run is: GitHub's name for the event, not git
// push, which devvm never runs.
const PushEvent = "push"

// fromWorkflow is whether r is a successful run of the workflow file of
// repo's own, not a fork's.
func fromWorkflow(r Run, repo, workflow string) bool {
	return r.Path == ".github/workflows/"+workflow && r.Conclusion == "success" && r.HeadRepository.FullName == repo
}

// release signs, then publishes, the release CI handed over in cd:
//  1. its version is newer than any it signed, or one it signed already
//     (a run that stopped), with the same SHA256SUMS;
//  2. CI's artifact holds SHA256SUMS, CI's signature of it, which checks
//     out with CI's key, and the files it lists, with its SHA-256s, and
//     nothing else (stage);
//  3. the co-signer's own build of its tag gives the same SHA256SUMS and
//     files, and the formulas it renders from SHA256SUMS, or it signs
//     nothing and writes a report (rebuild);
//  4. it signs SHA256SUMS, makes the release's draft, uploads every file,
//     and publishes it (publishRelease).
func (c *Cosigner) release(ctx context.Context, s *State, cd candidate, rs []Release) error {
	l, v := &s.Release.Ledger, cd.v.raw
	if l.Alerts[v].active() {
		return nil // held reports it
	}
	signed := l.Signed[v]
	last, err := parseVersion(s.Release.Last)
	if err != nil {
		return err
	}
	if signed == "" && cd.v.compare(last) <= 0 {
		if _, found, err := c.GitHub.ReleaseByTag(ctx, c.Repo, cd.tag); err != nil || found {
			return err // published before the co-signer's state began
		}
		// An alert, so it's said every run until a maintainer, who knows
		// why CI ran for it, acks it; acked, it's left alone.
		if _, raised := l.Alerts[v]; !raised {
			l.alert(v, "refused: CI handed it over, but it isn't newer than "+s.Release.Last+", the newest release the co-signer signed, so it's an older release replayed; find out why CI ran for it")
			return c.save(s)
		}
		return nil
	}
	if _, refused := l.refusedRun(cd.run.ID); refused {
		return nil // held reports it, with no download
	}
	draft, err := c.in(c.Repo).ownDraft(ctx, l, v, cd.tag, rs)
	if err != nil {
		return err
	}
	// Waiting for the old key's signature costs no download, and fails the
	// run, so the maintainer hears that the draft waits for them.
	if _, ok := draft.asset(legacySig); signed != "" && draft.ID != 0 && c.Release.Legacy != nil && !ok {
		return errLegacy
	}
	// A release signed before and held for its base waits with no download
	// either: CI's whole artifact would otherwise come again on every run
	// of its 24 hours.
	if signed != "" && draft.ID != 0 {
		if err := c.waitForBase(ctx, s, cd); err != nil {
			return err
		}
	}
	if signed == "" && c.built {
		return errNextRun // with no download
	}
	parse := func(data []byte) (Manifest, error) { return ParseSums(v, data) }
	h, err := c.stage(ctx, &c.Release, cd.run, sumsName, "stage", parse)
	if err != nil {
		return err
	}
	sum := h.m.sum()
	switch {
	case signed != "" && signed != sum:
		return fmt.Errorf("refused: its SHA256SUMS (%s) isn't the one the co-signer signed for %s (%s)", sum, v, signed)
	case l.Refused[sum].active():
		r := l.Refused[sum]
		r.Run = cd.run.ID
		l.Refused[sum] = r
		return c.save(s) // held reports it
	}
	if signed == "" {
		if ok, err := c.rebuild(ctx, s, cd, h); err != nil || !ok {
			return err
		}
		// The build took CI's files off the disk: staged again, and the
		// same manifest, for the upload.
		again, err := c.stage(ctx, &c.Release, cd.run, sumsName, "stage", parse)
		if err != nil {
			return err
		}
		if !bytes.Equal(again.m.Data, h.m.Data) {
			return fmt.Errorf("refused: CI's artifact's SHA256SUMS changed while the co-signer built it")
		}
		h = again
	}
	return c.publishRelease(ctx, s, cd, draft, h)
}

// An inRepo is the co-signer's calls on one repository's releases, the
// same for devvm's and the base repository's: its own draft, an upload
// that's safe to retry, and a download of an asset.
type inRepo struct {
	c    *Cosigner
	repo string
}

// in is the co-signer's calls on repo's releases.
func (c *Cosigner) in(repo string) inRepo { return inRepo{c: c, repo: repo} }

// ownDraft is the draft release of tag that the co-signer made for key,
// or an empty Release when it has none to use: none made, or one deleted
// since. A draft of tag that it didn't make is refused, as it makes the
// one it publishes. rs is the repository's releases.
func (in inRepo) ownDraft(ctx context.Context, l *Ledger, key, tag string, rs []Release) (Release, error) {
	id := l.draft(key)
	var mine Release
	for _, r := range rs {
		switch {
		case !r.Draft || r.TagName != tag:
		case r.ID == id:
			mine = r
		default:
			return Release{}, fmt.Errorf("a draft release of %s (ID %d) that the co-signer didn't make: delete it by hand, as the co-signer makes the release it publishes", tag, r.ID)
		}
	}
	if mine.ID != 0 || id == 0 {
		return mine, nil
	}
	// Not in the list read: read it by its ID.
	r, err := in.c.GitHub.Release(ctx, in.repo, id)
	switch {
	case isStatus(err, 404):
		return Release{}, nil
	case err != nil:
		return Release{}, err
	case !r.Draft:
		return Release{}, fmt.Errorf("%w: its release %d is published, which the next run finishes", errWaiting, id)
	}
	return r, nil
}

// rebuild builds cd's tag with the co-signer's own devvm and compares it
// with CI's, and its formulas with those it renders from CI's SHA256SUMS.
// On a match it keeps the formulas and notes and records the manifest
// signed, and returns true; on a mismatch it writes a report and records
// the manifest refused, which held reports, and returns false.
func (c *Cosigner) rebuild(ctx context.Context, s *State, cd candidate, h handover) (bool, error) {
	if err := oneBuild(&c.built, h); err != nil {
		return false, err
	}
	c.logf("%s: CI's signature and files check out; rebuilding it", cd.tag)
	b, err := buildRelease(ctx, c.Builder, c.Dir, c.Repo, cd, h)
	if err != nil {
		return false, c.buildFailed(ctx, s, &s.Release.Ledger, cd.tag, cd.v.raw, h, err)
	}
	sum := h.m.sum()
	if len(b.diffs) > 0 {
		path, err := report(c.Dir, c.now(), cd.tag, h.m, b.diffs)
		if err != nil {
			return false, err
		}
		s.Release.refuse(sum, cd.v.raw, cd.run.ID)
		c.logf("%s: %v: %d files differ, in %s", cd.tag, errMismatch, len(b.diffs), path)
		return false, c.save(s)
	}
	dir := filepath.Join(c.Dir, "kept", cd.v.raw)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	for _, name := range sortedKeys(b.keep) {
		if err := writeWhole(filepath.Join(dir, name), b.keep[name], 0o600); err != nil {
			return false, err
		}
		s.Release.Kept[cd.v.raw+"/"+name] = sha256Hex(b.keep[name])
	}
	s.Release.Signed[cd.v.raw] = sum
	s.Release.Tags[cd.v.raw] = b.object
	s.Release.Runs[strconv.FormatInt(cd.run.ID, 10)] = cd.v.raw
	if cd.v.compare(mustVersion(s.Release.Last)) > 0 {
		s.Release.Last = cd.v.raw
	}
	return true, c.save(s)
}

// A releaseBuild is the co-signer's own build of a release, compared with
// CI's: the tag object it checked, the files it keeps for publishing (the
// notes and the formulas it rendered), and each file that differs.
type releaseBuild struct {
	object string
	keep   map[string][]byte
	diffs  []diff
}

// buildRelease builds cd's tag with builder, its files in a folder of the
// state folder dir's, and compares it with h, CI's: every file, and the
// formulas it renders for repo from CI's SHA256SUMS with the build's. An
// error is a build that failed, rather than differed.
func buildRelease(ctx context.Context, builder ReleaseBuilder, dir, repo string, cd candidate, h handover) (releaseBuild, error) {
	work, err := newOut(dir, cd.tag)
	if err != nil {
		return releaseBuild{}, err
	}
	defer os.RemoveAll(work)
	out := filepath.Join(work, "out")
	built, err := builder.Build(ctx, cd.tag, out)
	if err != nil {
		return releaseBuild{}, err
	}
	if built.Tag.Commit != cd.run.HeadSHA {
		return releaseBuild{}, fmt.Errorf("CI's run %d built %s, but %s is %s", cd.run.ID, cd.run.HeadSHA, cd.tag, built.Tag.Commit)
	}
	notes, err := releaseNotes(built.Changelog, cd.v.raw)
	if err != nil {
		return releaseBuild{}, err
	}
	b := releaseBuild{object: built.Object, keep: map[string][]byte{notesFile: []byte(notes)}}
	if b.diffs, err = compareBuild(h.m, out); err != nil {
		return releaseBuild{}, err
	}
	for _, f := range formulas(cd.v) {
		want, err := renderFormula(built.Formula, strings.TrimSuffix(f, ".rb"), repo, cd.v, h.m)
		if err != nil {
			return releaseBuild{}, err
		}
		got, err := readBuilt(filepath.Join(out, f))
		if err != nil {
			return releaseBuild{}, err
		}
		if !bytes.Equal(got, want) {
			ours := ""
			if got != nil {
				ours = sha256Hex(got)
			}
			// What's compared here is the co-signer's render, from the
			// signed SHA256SUMS, with its own build's.
			b.diffs = append(b.diffs, diff{f + " (rendered from SHA256SUMS, then the rebuild's)", sha256Hex(want), ours})
		}
		b.keep[f] = want
	}
	return b, nil
}

// errLegacy is a signed draft waiting for the old release key's
// signature, which the maintainer makes by hand while releases bridge
// from that key: a failure, so every run tells them until they do.
var errLegacy = errors.New("signed, and waiting for you: sign its SHA256SUMS with the old release key (trusted comment devvm <version>) and upload SHA256SUMS.minisig to its draft")

// notesFile is the release's notes the co-signer keeps, from the tag's
// CHANGELOG.md.
const notesFile = "notes.md"

// mustVersion is v parsed, which State.check made sure it is.
func mustVersion(v string) version {
	out, _ := parseVersion(v)
	return out
}

// keptFile is the file name the co-signer kept for release v in its
// state folder dir, read again and checked against the SHA-256 the state
// recorded, as it sits on disk between runs.
func keptFile(dir string, s *State, v, name string) ([]byte, error) {
	want, ok := s.Release.Kept[v+"/"+name]
	if !ok {
		return nil, fmt.Errorf("the co-signer kept no %s for %s: copy kept/%s from the machine that signed it", name, v, v)
	}
	f, err := os.Open(filepath.Join(dir, "kept", v, name)) //nolint:gosec // the co-signer's own state folder
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if sha256Hex(data) != want {
		return nil, fmt.Errorf("kept/%s/%s isn't the file the co-signer kept: check the machine", v, name)
	}
	return data, nil
}

// releaseTitle is a release's title on GitHub, as scripts/publish.sh
// names it.
func releaseTitle(v string) string { return "devvm " + v }

// publishRelease signs h's SHA256SUMS, makes cd's draft release if the
// co-signer has none, uploads every file to it, and publishes it once two
// of three keys signed it, and while the bridge lasts the old key too, and
// the draft is exactly what it uploaded; then it checks the release again
// and finishes the tap.
func (c *Cosigner) publishRelease(ctx context.Context, s *State, cd candidate, draft Release, h handover) error {
	l, v := &s.Release.Ledger, cd.v.raw
	notes, err := keptFile(c.Dir, s, v, notesFile)
	if err != nil {
		return err
	}
	sig, err := c.Release.Secret.Sign(h.m.Data, minisign.Release.Comment(v))
	if err != nil {
		return err
	}
	if err := c.Release.Keys.Check(h.m.Data, map[minisign.Role][]byte{minisign.CI: h.ciSig, minisign.Cosign: sig}, v); err != nil {
		return fmt.Errorf("not published: %w", err)
	}
	if draft.ID == 0 {
		if draft, err = c.GitHub.CreateRelease(ctx, c.Repo, cd.tag, "", releaseTitle(v), string(notes), cd.v.prerelease()); err != nil {
			return fmt.Errorf("making its draft release: %w", err)
		}
		l.Drafts[v] = append(l.Drafts[v], draft.ID)
		if err := c.save(s); err != nil {
			return err
		}
	}
	keep := ""
	if c.Release.Legacy != nil {
		keep = legacySig
	}
	ids, err := c.in(c.Repo).upload(ctx, draft, h.assets(sig), keep)
	if err != nil {
		return err
	}
	c.logf("%s: signed, and its draft release holds its files", cd.tag)
	now, err := c.GitHub.Release(ctx, c.Repo, draft.ID)
	if err != nil {
		return err
	}
	if c.Release.Legacy != nil {
		old, a, err := c.in(c.Repo).download(ctx, now, legacySig, maxSig)
		if errors.Is(err, errWaiting) {
			return errLegacy
		} else if err != nil {
			return err
		}
		if err := c.Release.Legacy.Check(h.m.Data, old, minisign.LegacyComment(v)); err != nil {
			return fmt.Errorf("not published: its %s: %w", legacySig, err)
		}
		ids[legacySig] = a
	}
	if err := exact(now, cd.tag, releaseTitle(v), string(notes), ids, ""); err != nil {
		return fmt.Errorf("not published: %w", err)
	}
	// The tag must still be the one the rebuild checked: a tag deleted or
	// pushed again while the draft waited would publish other code.
	if obj, found, err := c.GitHub.TagRef(ctx, c.Repo, cd.tag); err != nil {
		return err
	} else if !found || obj != s.Release.Tags[v] {
		return fmt.Errorf("not published: %s now names %q, not the tag object %s the co-signer checked; find out who moved it", cd.tag, obj, s.Release.Tags[v])
	}
	if err := c.waitForBase(ctx, s, cd); err != nil {
		return err
	}
	// GitHub's latest only when it's newer than every release published,
	// so a release published after a newer one, as when the old key signs
	// the newer one's draft first, never moves the latest back.
	pub, err := c.GitHub.Publish(ctx, c.Repo, draft.ID, cd.v.prerelease(), !cd.v.prerelease() && !olderThanPublished(*s, cd.v))
	if err != nil {
		return fmt.Errorf("publishing: %w", err)
	}
	if err := exact(pub, cd.tag, releaseTitle(v), string(notes), ids, ""); err != nil {
		l.alert(v, "published, but "+err.Error()+": compare its files with its SHA256SUMS by hand. devvm and the install script refuse a file that doesn't match it, and Homebrew one that doesn't match its formula, which the tap doesn't get; with immutable releases on, the fix is a newer release")
		return c.save(s)
	}
	l.Published[v] = true
	delete(s.Release.Keys, v)
	if err := c.save(s); err != nil {
		return err
	}
	c.logf("%s: published", cd.tag)
	return c.finish(ctx, s, cd.tag, cd.v)
}

// baseWait is how long a release waits for its base before it's
// published anyway, with an alert.
const baseWait = 24 * time.Hour

// waitForBase is errWaiting while release cd waits for its base: the
// newest base the co-signer published has no root built from cd's
// recipe, named by its tag or with the keys the tag's own devvm-basebuild
// works out at that base's snapshot, so a first run of the release would
// build its base where it should download it. It waits for at most
// baseWait from the first run that held it, then the release is published
// with an alert; devvm-cosign release-now publishes it at once. A tag with
// no devvm-basebuild has no base to wait for, nor does any while the
// co-signer has no base keys.
func (c *Cosigner) waitForBase(ctx context.Context, s *State, cd candidate) error {
	v := cd.v.raw
	if c.Base == nil || s.Release.Now[v] {
		return nil
	}
	idx, ok, err := (baser{c}).signedIndex(s, newestPublished(*s))
	if err != nil {
		return err
	}
	if ok {
		if slices.ContainsFunc(idx.Roots, func(r baseindex.Root) bool { return r.Tag == cd.tag }) {
			return nil
		}
		keys, err := c.rootKeys(ctx, s, cd, idx.Snapshot)
		switch {
		case errors.Is(err, errNoRecipe):
			return nil
		case err != nil && !errors.Is(err, errNoBaseBuild):
			// Keys it can't work out are a root it can't find: the release
			// still waits no more than baseWait.
			c.logf("%s: its roots' keys: %v", cd.tag, err)
		case err == nil && hasRoots(idx, keys):
			return nil
		}
	}
	now := c.now()
	if s.Release.Held[v] == 0 {
		s.Release.Held[v] = now.Unix()
		if err := c.save(s); err != nil {
			return err
		}
	}
	since := time.Unix(s.Release.Held[v], 0)
	if now.Sub(since) < baseWait {
		return fmt.Errorf("%w for its base: the newest base has no root built from its recipe, so it waits up to 24 hours from %s (devvm-cosign release-now %s publishes it at once)", errWaiting, since.UTC().Format(time.RFC3339), v)
	}
	if raise(s, "base-wait:"+v, "published without its base, after waiting 24 hours for one: its first runs build base until a base with its recipe's root is published; find out why CI's base workflow or the co-signer's build didn't make one") {
		return c.save(s)
	}
	return nil
}

// rootKeysRetry is how long a failure to work out a held release's roots'
// keys is kept before they're worked out again.
const rootKeysRetry = time.Hour

// rootKeys is the keys of cd's roots at the snapshot at (RootKeys), which
// build the tag's devvm-basebuild, for minutes: worked out once for each
// snapshot, and kept in the state while the release waits for its base.
// A failure, but for a tag with no recipe, no base build or a run
// stopped, is kept too, and worked out again only rootKeysRetry later, so
// a broken podman service doesn't build devvm-basebuild in every run.
func (c *Cosigner) rootKeys(ctx context.Context, s *State, cd candidate, at string) (map[string]string, error) {
	v := cd.v.raw
	if k, ok := s.Release.Keys[v]; ok && k.Snapshot == at {
		if k.Failed == 0 {
			return k.Keys, nil
		}
		if since := time.Unix(k.Failed, 0); c.now().Sub(since) < rootKeysRetry {
			return nil, fmt.Errorf("%s (at %s; tries again at %s)", k.Error, since.UTC().Format(time.RFC3339), since.Add(rootKeysRetry).UTC().Format(time.RFC3339))
		}
	}
	keys, err := c.BaseBuilder.RootKeys(ctx, cd.tag, at)
	switch {
	case err == nil:
		s.Release.Keys[v] = HeldKeys{Snapshot: at, Keys: keys}
		return keys, c.save(s)
	case errors.Is(err, errNoRecipe) || errors.Is(err, errNoBaseBuild) || ctx.Err() != nil:
		return nil, err
	}
	s.Release.Keys[v] = HeldKeys{Snapshot: at, Failed: c.now().Unix(), Error: err.Error()}
	if serr := c.save(s); serr != nil {
		return nil, serr
	}
	return nil, err
}

// hasRoots is whether idx has a root of each key in keys, on its
// architecture, and keys has one for each architecture a base is for.
func hasRoots(idx baseindex.Index, keys map[string]string) bool {
	for _, arch := range baseindex.Arches() {
		if _, _, ok := idx.Entry(keys[arch], arch); keys[arch] == "" || !ok {
			return false
		}
	}
	return true
}

// publishedRelease looks at r, a published release: one the co-signer
// published gets its tap finished; its own draft that it didn't see
// published (its publish's answer lost, or a maintainer published it) is
// checked as published first. One it didn't make is foreign's.
func (c *Cosigner) publishedRelease(ctx context.Context, s *State, r Release) error {
	v, _, _ := tagKind(r.TagName)
	l := &s.Release.Ledger
	switch {
	case s.Release.Done[v.raw] || l.Alerts[v.raw].active():
		return nil
	case l.Published[v.raw]:
		return c.finish(ctx, s, r.TagName, v)
	case l.Signed[v.raw] != "" && l.draft(v.raw) == r.ID:
		if err := c.checkPublished(ctx, s, r, v); err != nil {
			l.alert(v.raw, "the co-signer's draft was published before its last check, and "+err.Error()+": compare its files with its SHA256SUMS by hand, then ack it; the tap isn't updated")
			return c.save(s)
		}
		l.Published[v.raw] = true
		delete(s.Release.Keys, v.raw)
		if err := c.save(s); err != nil {
			return err
		}
		return c.finish(ctx, s, r.TagName, v)
	}
	return nil // not its own: foreign alerts on it, if it's new
}

// checkPublished checks r, the co-signer's draft, published: its
// SHA256SUMS is the one it signed, CI's signature and its own check out,
// and the old key's while the bridge lasts, every file has its SHA-256,
// downloaded, and its title and notes are the co-signer's.
func (c *Cosigner) checkPublished(ctx context.Context, s *State, r Release, v version) error {
	data, _, err := c.in(c.Repo).download(ctx, r, sumsName, maxManifest)
	if err != nil {
		return err
	}
	if sha256Hex(data) != s.Release.Signed[v.raw] {
		return fmt.Errorf("its SHA256SUMS isn't the one the co-signer signed")
	}
	m, err := ParseSums(v.raw, data)
	if err != nil {
		return err
	}
	sigs := map[minisign.Role][]byte{}
	for _, role := range []minisign.Role{minisign.CI, minisign.Cosign} {
		if sigs[role], _, err = c.in(c.Repo).download(ctx, r, minisign.SigName(sumsName, role), maxSig); err != nil {
			return err
		}
		if err := c.Release.Keys.CheckRole(role, m.Data, sigs[role], v.raw); err != nil {
			return err
		}
	}
	names := []string{minisign.SigName(sumsName, minisign.CI), minisign.SigName(sumsName, minisign.Cosign)}
	if c.Release.Legacy != nil {
		old, _, err := c.in(c.Repo).download(ctx, r, legacySig, maxSig)
		if err != nil {
			return err
		}
		if err := c.Release.Legacy.Check(m.Data, old, minisign.LegacyComment(v.raw)); err != nil {
			return err
		}
		names = append(names, legacySig)
	}
	notes, err := keptFile(c.Dir, s, v.raw, notesFile)
	if err != nil {
		return err
	}
	if !sameText(r.Name, releaseTitle(v.raw)) || !sameText(r.Body, string(notes)) {
		return fmt.Errorf("its title or notes aren't the co-signer's")
	}
	return c.GitHub.checkFiles(ctx, c.Repo, r, m, names...)
}

// formulaVersion is the release the formula data installs, from its
// first download URL; "" for none.
func formulaVersion(data []byte) string {
	m := regexp.MustCompile(`/releases/download/v([0-9a-z.-]+)/`).FindSubmatch(data)
	if m == nil {
		return ""
	}
	return string(m[1])
}

// finish updates the tap for release tag, v, which the co-signer
// published and checked after: the formulas it rendered from the signed
// SHA256SUMS and kept, each checked again, each only when the tap's is
// older, then records the release done.
func (c *Cosigner) finish(ctx context.Context, s *State, tag string, ver version) error {
	v := ver.raw
	message := "devvm " + v
	if ver.prerelease() {
		message = "devvm-rc " + v
	}
	for _, f := range formulas(ver) {
		want, err := keptFile(c.Dir, s, v, f)
		if err != nil {
			return fmt.Errorf("the tap's %s: %w", f, err)
		}
		path := "Formula/" + f
		have, sha, found, err := c.GitHub.Contents(ctx, c.Tap, path, "main")
		if err != nil {
			return err
		}
		if found && bytes.Equal(have, want) {
			continue
		}
		if was, err := parseVersion(formulaVersion(have)); found && err == nil && was.compare(ver) > 0 {
			// Newer than any release the co-signer signed: nothing it
			// published, so someone else wrote the tap, which would hold
			// every update back. Its alert is its own, by the formula and
			// the version it installs, whatever else was raised on v.
			key := "tap:" + f + "@" + was.raw
			if a, raised := s.Others[key]; was.compare(mustVersion(s.Release.Last)) > 0 && (!raised || a.active()) {
				if !raised {
					s.Others[key] = Alert{Reason: "the tap's " + path + " installs " + was.raw + ", newer than any release the co-signer signed, so someone else wrote it, and it holds " + v + " back: find out who and put the tap right", Raised: 1}
					return c.save(s)
				}
				return nil // held reports it
			}
			c.logf("%s: the tap's %s stays at %s, which is newer", tag, path, was.raw)
			continue
		}
		if err := c.GitHub.PutContents(ctx, c.Tap, path, "main", message, want, sha); err != nil {
			return fmt.Errorf("the tap's %s: %w", path, err)
		}
		c.logf("%s: the tap's %s is now devvm %s", tag, path, v)
	}
	s.Release.Done[v] = true
	return c.save(s)
}
