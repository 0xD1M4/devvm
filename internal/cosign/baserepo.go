package cosign

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
)

// The base repository, devvmhq/base: what the co-signer watches there
// and how it keeps it short. Bases are pruned once pruneEvery, and a base
// release is kept while an index of the last keepFor names a file of it:
// devvm refuses an index whose snapshot is older than that, so no
// download can need one that's gone.
const (
	pruneEvery = 24 * time.Hour
	keepFor    = 60 * 24 * time.Hour
)

// settledBase is whether the co-signer is done with r, a release of the
// base repository's, given s: from before its state began, its own and
// published, or someone else's that it has alerted on.
func settledBase(s State) func(Release) bool {
	own := ownIDs(s)
	return func(r Release) bool {
		n, _ := baseindex.ParseTag(r.TagName)
		_, alerted := s.Others[baseForeignKey(r)]
		switch {
		case r.Draft:
			return false
		case r.ID <= s.Base.Watermark:
			return true
		case !own[r.ID]:
			return alerted
		}
		return s.Base.Published[strconv.FormatUint(n, 10)]
	}
}

// initBases fills in s from the base repository, as Init does from
// devvm's: the newest base published there, so the co-signer signs only
// later ones, and its highest release ID and latest release, so it
// alerts on any release published there after them but its own.
func (c baser) initBases(ctx context.Context, s *State) error {
	bs, err := c.GitHub.Releases(ctx, c.Base.Repo, func(r Release) bool { _, ok := baseindex.ParseTag(r.TagName); return !r.Draft && ok })
	if err != nil {
		return fmt.Errorf("listing %s's releases: %w", c.Base.Repo, err)
	}
	for _, r := range bs {
		s.Base.Watermark = max(s.Base.Watermark, r.ID)
		if n, ok := baseindex.ParseTag(r.TagName); ok && !r.Draft {
			s.Base.Last = max(s.Base.Last, n)
		}
	}
	latest, found, err := c.GitHub.Latest(ctx, c.Base.Repo)
	if err != nil {
		return fmt.Errorf("reading %s's latest release: %w", c.Base.Repo, err)
	}
	if found {
		s.Base.InitLatest, s.Base.Watermark = latest.ID, max(s.Base.Watermark, latest.ID)
	}
	return nil
}

// baseForeignKey is the alert's key for r, a release of the base
// repository's someone else published.
func baseForeignKey(r Release) string { return "base:" + foreignKey(r) }

// newestPublished is the highest serial the co-signer published, 0 for
// none.
func newestPublished(s State) uint64 {
	var n uint64
	for key, ok := range s.Base.Published {
		if v, err := strconv.ParseUint(key, 10, 64); err == nil && ok {
			n = max(n, v)
		}
	}
	return n
}

// raise raises the alert key in s.Others, once, for reason, and says
// whether it did.
func raise(s *State, key, reason string) bool {
	if _, seen := s.Others[key]; seen {
		return false
	}
	s.Others[key] = Alert{Reason: reason, Raised: 1}
	return true
}

// watchBases raises an alert, each once, for what's wrong in the base
// repository that the co-signer didn't do: a release published there
// since its state began that it didn't make, and a latest release that
// isn't the newest base it published, which every first run would
// download, or before it published one, the latest there was then.
func (c baser) watchBases(ctx context.Context, s *State, bs []Release) error {
	raised := false
	own := ownIDs(*s)
	for _, r := range bs {
		if !r.Draft && !own[r.ID] && r.ID > s.Base.Watermark {
			raised = raise(s, baseForeignKey(r), "published in "+c.Base.Repo+", but not by the co-signer, which publishes every base: find out who published it, delete it, and check who can write the repo") || raised
		}
	}
	newest := newestPublished(*s)
	latest, found, err := c.GitHub.Latest(ctx, c.Base.Repo)
	if err != nil {
		return err
	}
	n, _ := baseindex.ParseTag(latest.TagName)
	ours := own[latest.ID] && n == newest
	before := newest == 0 && latest.ID == s.Base.InitLatest
	if found && !ours && !before {
		raised = raise(s, "latest:"+baseForeignKey(latest), c.Base.Repo+"'s latest release, which every first run downloads, isn't the newest base the co-signer published: find out who made it the latest, and make the newest base the latest again") || raised
	}
	if raised {
		return c.save(s)
	}
	return nil
}

// staleBase raises an alert, once, when the newest base the co-signer
// published is staleAfter old, as the pipeline that replaces it every
// other day has stopped, whatever stopped it: a schedule GitHub turned
// off after 60 quiet days, CI's builds, or its own.
func (c baser) staleBase(s *State) error {
	newest := newestPublished(*s)
	at, ok := baseindex.SerialTime(newest)
	if newest == 0 || !ok || c.now().Sub(at) <= staleAfter {
		return nil
	}
	if raise(s, "stale:"+baseindex.Tag(newest), "the newest base published is more than 5 days old, and a base is built every other day: look at CI's base workflow's runs (GitHub turns a schedule off after 60 days with no activity) and at the co-signer's own") {
		return c.save(s)
	}
	return nil
}

// prune, once every pruneEvery, deletes each base release of the
// co-signer's whose files no index it signed in the last keepFor names,
// but never the newest it published, and drops the checked files and
// their fragments that those indexes don't name: each is only built
// again should a later index name it. A release it can't delete, such as
// an immutable one, is an alert, and its files stay. It also deletes each
// draft of its own that it never published and that's older than the
// newest base it published, such as one passed over, but none it raised an
// alert on.
func (c baser) prune(ctx context.Context, s *State, bs []Release) error {
	now := c.now()
	if now.Sub(time.Unix(s.Base.Pruned, 0)) < pruneEvery {
		return nil
	}
	tags, sums := map[string]bool{}, map[string]bool{}
	for key := range s.Base.Signed {
		serial, err := strconv.ParseUint(key, 10, 64)
		if at, ok := baseindex.SerialTime(serial); err != nil || !ok || now.Sub(at) > keepFor && serial != s.Base.Last {
			continue
		}
		i, ok, err := c.signedIndex(s, serial)
		if err != nil {
			return err
		}
		if !ok {
			// An index it signed but kept no copy of: nothing is pruned, as
			// what it names isn't known.
			c.logf("prune: the co-signer kept no copy of %s's index, so nothing is pruned", baseindex.Tag(serial))
			return nil
		}
		tags[baseindex.Tag(serial)] = true
		for _, f := range i.Files() {
			tags[f.Tag], sums[f.SHA256] = true, true
		}
	}
	own, newest := ownIDs(*s), baseindex.Tag(newestPublished(*s))
	var errs []error
	for _, r := range bs {
		n, ok := baseindex.ParseTag(r.TagName)
		key := strconv.FormatUint(n, 10)
		if _, alerted := s.Base.Alerts[key]; ok && r.Draft && own[r.ID] && n < newestPublished(*s) && !s.Base.Published[key] && !alerted {
			// A draft passed over (publishedShape): it holds a valid
			// co-signature, and published by hand it would be the latest
			// for devvms' first runs, so it goes. One alerted on stays, as
			// the maintainer looks into it.
			if err := deleteRelease(ctx, c.GitHub, c.Base.Repo, r.ID); err != nil {
				raise(s, "prune:"+r.TagName, "its draft, passed over for a newer base, holds a valid co-signature, but deleting it failed ("+err.Error()+"): delete it by hand")
				errs = append(errs, err)
				continue
			}
			c.logf("%s: its draft deleted, as it was passed over for a newer base that was published", r.TagName)
			continue
		}
		if !ok || r.Draft || !own[r.ID] || !s.Base.Published[key] || tags[r.TagName] || r.TagName == newest {
			continue
		}
		if err := deleteRelease(ctx, c.GitHub, c.Base.Repo, r.ID); err != nil {
			raise(s, "prune:"+r.TagName, "no index of the last 60 days names its files, but deleting it failed ("+err.Error()+"): delete it by hand, or leave it")
			errs = append(errs, err)
			continue
		}
		c.logf("%s: deleted, as no index of the last 60 days names its files", r.TagName)
	}
	maps.DeleteFunc(s.Base.Checked, func(sum string, _ uint64) bool { return !sums[sum] })
	maps.DeleteFunc(s.Base.Fragments, func(sum string, _ Fragment) bool { return !sums[sum] })
	s.Base.Pruned = now.Unix()
	return errors.Join(append(errs, c.save(s))...)
}

// deleteRelease deletes gh's repo's release id, with its files; its tag
// stays. Only pruning deletes a release.
func deleteRelease(ctx context.Context, gh Client, repo string, id int64) error {
	return gh.do(ctx, http.MethodDelete, gh.repoURL(repo, "releases", strconv.FormatInt(id, 10)), nil, "", http.StatusNoContent, nil)
}

// errLockLost is a base's build after which the state's lock couldn't be
// taken again, or the state read: nothing more of the run's bases is
// done, as the state it holds may not be the file's.
var errLockLost = errors.New("the state's lock couldn't be taken again after the base's build, so the run's bases stop here")

// errStateMoved is a base whose build ran while the state's lock was let
// go, and the state changed meanwhile as no other run should have
// changed it: it's built again at the next run.
var errStateMoved = fmt.Errorf("%w: the state's last base changed while this base built, so it's looked at again by the next run", errWaiting)

// unlocked runs fn, a base's build of hours, with the state's lock let go,
// so a release isn't held up behind it (devvm-cosign releases), then
// takes the lock again, waiting for it, and reads the state into s: only
// when its bases are as they were, as only a base's run changes them and
// the base build's lock keeps it to one, does what fn built still count;
// errStateMoved when they aren't.
func (c baser) unlocked(s *State, fn func() error) error {
	if c.Lock == nil || c.unlock == nil {
		return fn()
	}
	was := s.Base
	c.unlock()
	c.unlock = nil
	err := fn()
	unlock, lerr := c.Lock(true)
	if lerr != nil {
		return errors.Join(errLockLost, err, lerr)
	}
	c.unlock = unlock
	now, lerr := c.State.Load()
	if lerr != nil {
		return errors.Join(errLockLost, err, lerr)
	}
	moved := now.Base.Last != was.Last || now.Base.Shape != was.Shape || now.Base.Snapshot != was.Snapshot || !maps.Equal(now.Base.Signed, was.Signed)
	*s = now
	if moved {
		return errStateMoved
	}
	return err
}

// Withdraw lets the next index CI hands over without the root of key,
// on any architecture, be signed with no rebuild, which a maintainer
// starts with devvm-cosign withdraw KEY, then dispatches CI's base
// workflow with withdraw set to KEY. It never runs on its own.
func (c *Cosigner) Withdraw(key string) error {
	if !baseindex.IsKey(key) {
		return fmt.Errorf("%q isn't a root's key, 12 hex digits", key)
	}
	s, err := c.State.Load()
	if err != nil {
		return err
	}
	if n, ok := s.Base.Withdrawals[key]; ok {
		return fmt.Errorf("the root %s was asked to be withdrawn already (withdrawn by base %d; 0 for not yet)", key, n)
	}
	s.Base.Withdrawals[key] = 0
	if err := c.State.Save(s); err != nil {
		return err
	}
	c.logf("the root %s may be withdrawn: dispatch CI's base workflow with withdraw set to %s, and the next run signs and publishes its index without it", key, key)
	return nil
}

// ReleaseNow lets release v be published without waiting for its base
// (waitForBase), for an urgent fix, which a maintainer starts with
// devvm-cosign release-now VERSION. It never runs on its own.
func (c *Cosigner) ReleaseNow(v string) error {
	ver, err := parseVersion(v)
	if err != nil {
		return err
	}
	s, err := c.State.Load()
	if err != nil {
		return err
	}
	s.Release.Now[ver.raw] = true
	if err := c.State.Save(s); err != nil {
		return err
	}
	c.logf("%s is published without waiting for its base: start devvm-cosign@releases, or wait for the next run", v)
	return nil
}
