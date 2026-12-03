package cosign

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// base signs, then publishes, the newest base CI handed over, as release
// does a release, with these differences. Only the newest successful run
// of the base workflow counts, as each base replaces the last. An index
// whose every file a past rebuild of the co-signer's matched, and which is
// the last index it signed but for its serial and expiry, is signed
// without another rebuild, so an unchanged base is re-signed well inside
// its 30 days. Its release, base-<serial>, is made at the commit of main
// that CI's run wrote the index on, and is never GitHub's latest release,
// which is devvm's newest release's.
func (c *Cosigner) base(ctx context.Context, s *State, rs []Release) error {
	l := &s.Base.Ledger
	// The first page holds the newest runs, and only the newest counts.
	runs, err := c.GitHub.Runs(ctx, c.Repo, c.Base.Workflow, func(Run) bool { return true })
	if err != nil {
		return fmt.Errorf("listing CI's runs of %s: %w", c.Base.Workflow, err)
	}
	var run Run
	for _, r := range runs {
		if fromWorkflow(r, c.Repo, c.Base.Workflow) && r.HeadBranch == "main" {
			run = r
			break
		}
	}
	runKey := strconv.FormatInt(run.ID, 10)
	if _, refused := l.refusedRun(run.ID); run.ID == 0 || refused || l.Published[l.Runs[runKey]] {
		return nil // none yet, refused (held reports it), or done
	}
	var idx baseindex.Index
	h, err := c.stage(ctx, c.Base, run, indexName, func(data []byte) (Manifest, error) {
		i, m, err := ParseIndex(data, c.now(), c.Base.MaxSnapshotAge)
		idx = i
		return m, err
	})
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
	draft, err := c.ownDraft(ctx, l, key, tag, rs)
	if err != nil {
		return err
	}
	if signed == "" {
		was := c.built
		if ok, err := c.rebuildBase(ctx, s, tag, idx, h); err != nil || !ok {
			return err
		}
		// A build took CI's files off the disk: staged again, and the same
		// index, for the upload.
		if !was && c.built {
			again, err := c.stage(ctx, c.Base, run, indexName, func(data []byte) (Manifest, error) {
				_, m, err := ParseIndex(data, c.now(), c.Base.MaxSnapshotAge)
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

// rebuildBase records idx as signed: at once when it's the last index
// the co-signer signed but for its serial and expiry, and every file is
// one a past rebuild matched, and otherwise once the co-signer's own
// rebuild of it matches, recording each file it checked; a mismatch
// writes a report and records the index refused, and returns false.
func (c *Cosigner) rebuildBase(ctx context.Context, s *State, tag string, idx baseindex.Index, h handover) (bool, error) {
	key := strconv.FormatUint(idx.Serial, 10)
	var unchecked []string
	for _, name := range sortedKeys(h.m.Files) {
		if _, ok := s.Base.Checked[h.m.Files[name]]; !ok {
			unchecked = append(unchecked, name)
		}
	}
	if len(unchecked) == 0 && idx.Shape() == s.Base.Shape {
		c.logf("%s: the last base it signed, with a new serial and expiry, so it's signed without a rebuild", tag)
	} else {
		if err := oneBuild(&c.built, h); err != nil {
			return false, err
		}
		c.logf("%s: CI's signature and files check out, and %d files are new; rebuilding it", tag, len(unchecked))
		diffs, err := buildBase(ctx, c.BaseBuilder, c.Dir, tag, idx, h, unchecked)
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
		for _, sum := range h.m.Files {
			if _, ok := s.Base.Checked[sum]; !ok {
				s.Base.Checked[sum] = idx.Serial
			}
		}
	}
	s.Base.Signed[key] = h.m.sum()
	s.Base.Runs[strconv.FormatInt(h.run.ID, 10)] = key
	s.Base.Last = max(s.Base.Last, idx.Serial)
	s.Base.Shape = idx.Shape()
	return true, c.save(s)
}

// buildBase builds idx, base tag, with builder, its files in a folder of
// the state folder dir's, and compares it with h, CI's, returning each
// file that differs; unchecked are the files no rebuild has matched yet.
// An error is a build that failed, rather than differed.
func buildBase(ctx context.Context, builder BaseBuilder, dir, tag string, idx baseindex.Index, h handover, unchecked []string) ([]diff, error) {
	work, err := newOut(dir, tag)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	out := filepath.Join(work, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		return nil, err
	}
	if err := builder.Build(ctx, idx, out); err != nil {
		return nil, fmt.Errorf("%v: %w", unchecked, err)
	}
	return compareBuild(h.m, out)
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

// publishBase signs h's index, makes tag's draft release at the index's
// commit if the co-signer has none, uploads every file, and publishes it,
// never as GitHub's latest, once two of three keys signed it and the
// draft is exactly what it uploaded; then it checks it again.
func (c *Cosigner) publishBase(ctx context.Context, s *State, tag string, idx baseindex.Index, draft Release, h handover) error {
	l, key := &s.Base.Ledger, strconv.FormatUint(idx.Serial, 10)
	sig, err := c.Base.Secret.Sign(h.m.Data, minisign.Base.Comment(h.m.Subject))
	if err != nil {
		return err
	}
	if err := c.Base.Keys.Check(h.m.Data, map[minisign.Role][]byte{minisign.CI: h.ciSig, minisign.Cosign: sig}, h.m.Subject); err != nil {
		return fmt.Errorf("not published: %w", err)
	}
	if draft.ID == 0 {
		if draft, err = c.GitHub.CreateRelease(ctx, c.Repo, tag, h.run.HeadSHA, baseTitle(idx), baseNotes(idx), false); err != nil {
			return fmt.Errorf("making its draft release: %w", err)
		}
		l.Drafts[key] = append(l.Drafts[key], draft.ID)
		if err := c.save(s); err != nil {
			return err
		}
	}
	ids, err := c.upload(ctx, draft, h.assets(sig), "")
	if err != nil {
		return err
	}
	c.logf("%s: signed, and its draft release holds its files", tag)
	now, err := c.GitHub.Release(ctx, c.Repo, draft.ID)
	if err != nil {
		return err
	}
	if err := exact(now, tag, baseTitle(idx), baseNotes(idx), ids, ""); err != nil {
		return fmt.Errorf("not published: %w", err)
	}
	pub, err := c.GitHub.Publish(ctx, c.Repo, draft.ID, false, false)
	if err != nil {
		return fmt.Errorf("publishing: %w", err)
	}
	if err := exact(pub, tag, baseTitle(idx), baseNotes(idx), ids, ""); err != nil {
		l.alert(key, "published, but "+err.Error()+": compare its files with its index by hand; devvm refuses a file that doesn't match it")
		return c.save(s)
	}
	l.Published[key] = true
	c.logf("%s: published", tag)
	return c.save(s)
}

// publishedBase looks at r, a published base, as publishedRelease does a
// release: its own draft that it didn't see published is checked.
func (c *Cosigner) publishedBase(ctx context.Context, s *State, r Release) error {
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
// check out, and every file has its SHA-256, downloaded.
func (c *Cosigner) checkPublishedBase(ctx context.Context, s *State, r Release, key string) error {
	data, _, err := c.download(ctx, r, indexName, maxManifest)
	if err != nil {
		return err
	}
	if sha256Hex(data) != s.Base.Signed[key] {
		return fmt.Errorf("its index isn't the one the co-signer signed")
	}
	_, m, err := parseIndex(data)
	if err != nil {
		return err
	}
	var names []string
	for _, role := range []minisign.Role{minisign.CI, minisign.Cosign} {
		name := minisign.SigName(indexName, role)
		sig, _, err := c.download(ctx, r, name, maxSig)
		if err != nil {
			return err
		}
		if err := c.Base.Keys.CheckRole(role, m.Data, sig, m.Subject); err != nil {
			return err
		}
		names = append(names, name)
	}
	return c.GitHub.checkFiles(ctx, c.Repo, r, m, names...)
}

// sum is the manifest's SHA-256.
func (m Manifest) sum() string { return sha256Hex(m.Data) }
