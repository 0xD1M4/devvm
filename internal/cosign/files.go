package cosign

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/minisign"
)

// maxAsset bounds each file a release holds: a release's files come to
// 2 GiB at most, which release.sh checks, and a base's are smaller.
const maxAsset = 2 << 30

// artifactName is the artifact each kind's CI workflow uploads its build
// in, by its manifest's name: SHA256SUMS or base-index.json, CI's
// signature of it, and every file it lists, and nothing else.
func artifactName(manifest string) string {
	if manifest == indexName {
		return "base"
	}
	return "release"
}

// A handover is a build CI handed over: its run, and once staged, its
// manifest, CI's signature of it and its files, unzipped.
type handover struct {
	run   Run
	m     Manifest
	ciSig []byte
	files map[string]staged
}

// stage downloads run's artifact of kind into a folder of the state
// folder's stage, its kind's (stage, or baseStage), which the builds
// can't write, and checks it: the manifest (parse reads it), CI's
// signature of it with k's CI key and the trusted comment its subject
// gives, and the files, exactly the ones its manifest lists, each with
// its SHA-256, and nothing else. A base's manifest lists only the files
// new in its release (ownFiles).
func (c *Cosigner) stage(ctx context.Context, k *Kind, run Run, name, stage string, parse func([]byte) (Manifest, error)) (handover, error) {
	h := handover{run: run}
	arts, err := c.GitHub.Artifacts(ctx, c.Repo, run.ID, artifactName(name))
	if err != nil {
		return h, fmt.Errorf("listing CI's run %d's artifacts: %w", run.ID, err)
	}
	if len(arts) != 1 {
		return h, fmt.Errorf("CI's run %d has %d artifacts named %s, not one", run.ID, len(arts), artifactName(name))
	}
	dir, err := os.MkdirTemp(filepath.Join(c.Dir, stage), strconv.FormatInt(run.ID, 10)+"-")
	if err != nil {
		return h, err
	}
	if h.files, err = c.GitHub.fetchArtifact(ctx, c.Repo, arts[0], dir); err != nil {
		return h, err
	}
	sigName := minisign.SigName(name, minisign.CI)
	manifest, ok := h.files[name]
	sig, sigOK := h.files[sigName]
	if !ok || !sigOK {
		return h, fmt.Errorf("refused: CI's artifact has no %s or no %s", name, sigName)
	}
	data, err := manifest.read(maxManifest)
	if err != nil {
		return h, err
	}
	if h.ciSig, err = sig.read(maxSig); err != nil {
		return h, err
	}
	if h.m, err = parse(data); err != nil {
		return h, fmt.Errorf("refused: %w", err)
	}
	if err := k.Keys.CheckRole(minisign.CI, h.m.Data, h.ciSig, h.m.Subject); err != nil {
		return h, fmt.Errorf("refused: %w", err)
	}
	for _, f := range sortedKeys(h.files) {
		if _, listed := h.m.Files[f]; !listed && f != name && f != sigName {
			return h, fmt.Errorf("refused: CI's artifact holds %s, which %s doesn't list, and everything published must be signed", f, name)
		}
	}
	for _, f := range sortedKeys(h.m.Files) {
		got, ok := h.files[f]
		switch {
		case !ok:
			return h, fmt.Errorf("refused: CI's artifact has no %s, which %s lists", f, name)
		case got.sum != h.m.Files[f]:
			return h, fmt.Errorf("refused: CI's %s has the SHA-256 %s, not %s's %s", f, got.sum, name, h.m.Files[f])
		}
	}
	return h, nil
}

// A source is the bytes an asset is uploaded from: a staged file of CI's,
// checked, or a signature in memory.
type source struct {
	size int64
	sum  string
	path string
	data []byte
}

func bytesSource(data []byte) source {
	return source{size: int64(len(data)), sum: sha256Hex(data), data: data}
}

func (s source) open() (io.ReadCloser, error) {
	if s.path == "" {
		return io.NopCloser(bytes.NewReader(s.data)), nil
	}
	return os.Open(s.path)
}

// assets are what h's release holds: the manifest, CI's signature and
// sig, the co-signer's, and every file the manifest lists.
func (h handover) assets(sig []byte) map[string]source {
	want := map[string]source{
		h.m.Name:                                    bytesSource(h.m.Data),
		minisign.SigName(h.m.Name, minisign.CI):     bytesSource(h.ciSig),
		minisign.SigName(h.m.Name, minisign.Cosign): bytesSource(sig),
	}
	for name := range h.m.Files {
		f := h.files[name]
		want[name] = source{size: f.size, sum: f.sum, path: f.path}
	}
	return want
}

// upload makes r, a draft the co-signer made, hold want's assets, safely
// again after a run that stopped: an asset with the bytes it should have,
// by size and GitHub's digest, is kept, and any other, such as a
// half-finished upload's or one nobody should have added, is deleted,
// but for keep's, which someone else uploads. Each upload's bytes are
// hashed as they're sent, and one that isn't what was checked is deleted
// again. It returns each asset as uploaded.
func (in inRepo) upload(ctx context.Context, r Release, want map[string]source, keep string) (map[string]Asset, error) {
	c, repo := in.c, in.repo
	got := map[string]Asset{}
	for _, a := range r.Assets {
		w, wanted := want[a.Name]
		switch {
		case a.Name == keep && keep != "":
		case wanted && a.State == uploaded && a.Size == w.size && a.Digest == "sha256:"+w.sum:
			got[a.Name] = a
		default:
			c.logf("%s: deleting its %s (%s, %d bytes), which isn't the file the co-signer checked", r.TagName, a.Name, a.State, a.Size)
			if err := c.GitHub.DeleteAsset(ctx, repo, a.ID); err != nil {
				return nil, fmt.Errorf("deleting its %s: %w", a.Name, err)
			}
		}
	}
	for _, name := range sortedKeys(want) {
		if _, ok := got[name]; ok {
			continue
		}
		w := want[name]
		f, err := w.open()
		if err != nil {
			return nil, err
		}
		a, sum, err := c.GitHub.Upload(ctx, repo, r.ID, name, f, w.size)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("uploading %s: %w", name, err)
		}
		if sum != w.sum || a.Size != w.size {
			_ = c.GitHub.DeleteAsset(ctx, repo, a.ID)
			return nil, fmt.Errorf("its %s changed on disk while it was uploaded: not published", name)
		}
		got[name] = a
	}
	return got, nil
}

// exact checks that r, as GitHub has it now, is the release the
// co-signer made: its tag, name and notes, and as its assets exactly
// want's, by GitHub's ID, size and digest, plus keep when it isn't "". An
// asset deleted and uploaded again has another ID, even with the same
// name.
func exact(r Release, tag, name, body string, want map[string]Asset, keep string) error {
	switch {
	case r.TagName != tag:
		return fmt.Errorf("its tag is now %q, not the %s it was made as", r.TagName, tag)
	case !sameText(r.Name, name) || !sameText(r.Body, body):
		return errors.New("its title or notes changed after the co-signer wrote them")
	}
	for _, a := range r.Assets {
		w, ok := want[a.Name]
		switch {
		case a.Name == keep && keep != "":
		case !ok:
			return fmt.Errorf("its asset %s appeared after it was checked", a.Name)
		case a.ID != w.ID || a.Size != w.Size || a.State != uploaded || w.Digest != "" && a.Digest != w.Digest:
			return fmt.Errorf("its %s changed after it was checked", a.Name)
		}
	}
	for n := range want {
		if _, ok := r.asset(n); !ok {
			return fmt.Errorf("its %s is gone", n)
		}
	}
	return nil
}

// sameText is whether a and b are the same text but for line endings and
// the space at either end, which GitHub may change in what it keeps.
func sameText(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return norm(a) == norm(b)
}

// download is r's asset name, at most maxBytes, and the asset; errWaiting
// when it isn't there or isn't uploaded yet.
func (in inRepo) download(ctx context.Context, r Release, name string, maxBytes int64) ([]byte, Asset, error) {
	a, ok := r.asset(name)
	if !ok || a.State != uploaded {
		return nil, Asset{}, fmt.Errorf("%w for %s", errWaiting, name)
	}
	data, err := in.c.GitHub.DownloadBytes(ctx, in.repo, a, maxBytes)
	return data, a, err
}

// checkFiles checks that r holds every file m lists, each one's bytes,
// downloaded once, with m's SHA-256 (and GitHub's digest, when it has
// one, saying the same), and no asset but those, m and names': what a
// release the co-signer made but didn't see published must hold.
func (c Client) checkFiles(ctx context.Context, repo string, r Release, m Manifest, names ...string) error {
	for _, a := range r.Assets {
		if _, listed := m.Files[a.Name]; !listed && a.Name != m.Name && !slices.Contains(names, a.Name) {
			return fmt.Errorf("its asset %s isn't in %s", a.Name, m.Name)
		}
	}
	for _, name := range sortedKeys(m.Files) {
		want := m.Files[name]
		a, ok := r.asset(name)
		if !ok || a.State != uploaded {
			return fmt.Errorf("it has no %s, which %s lists", name, m.Name)
		}
		got, err := c.Download(ctx, repo, a, maxAsset, io.Discard)
		if err != nil {
			return err
		}
		if got != want || a.Digest != "" && a.Digest != "sha256:"+want {
			return fmt.Errorf("its %s has the SHA-256 %s, not %s's %s", name, got, m.Name, want)
		}
	}
	return nil
}

// A diff is one file whose two builds differ: CI's SHA-256 and the
// co-signer's, "" for a file one of them doesn't have.
type diff struct {
	name, ci, ours string
}

// compareBuild compares the co-signer's build in out with m: every file m
// lists, and for a release SHA256SUMS itself, with each file its own
// SHA256SUMS lists that CI's doesn't. What else the build leaves in out,
// such as GoReleaser's metadata, is never published, as only what m lists
// is uploaded.
func compareBuild(m Manifest, out string) ([]diff, error) {
	if _, err := os.Stat(out); err != nil {
		return nil, fmt.Errorf("reading the rebuild's files: %w", err)
	}
	var diffs []diff
	for _, name := range sortedKeys(m.Files) {
		ours, err := hashFile(filepath.Join(out, name))
		if err != nil {
			return nil, err
		}
		if ours != m.Files[name] {
			diffs = append(diffs, diff{name, m.Files[name], ours})
		}
	}
	if m.Kind == minisign.Release {
		data, err := readBuilt(filepath.Join(out, m.Name))
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(data, m.Data) {
			ours := ""
			if data != nil {
				ours = sha256Hex(data)
			}
			diffs = append(diffs, diff{m.Name, sha256Hex(m.Data), ours})
		}
		if theirs, err := ParseSums(m.Subject, data); err == nil {
			for _, name := range sortedKeys(theirs.Files) {
				if _, listed := m.Files[name]; !listed {
					diffs = append(diffs, diff{name, "", theirs.Files[name]})
				}
			}
		}
	}
	slices.SortFunc(diffs, func(a, b diff) int { return strings.Compare(a.name, b.name) })
	return diffs, nil
}

// readBuilt reads the rebuild's file at path, at most maxManifest bytes;
// nil when the build has none.
func readBuilt(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxManifest {
		return nil, fmt.Errorf("the rebuild's %s isn't a regular file of %d bytes at most", filepath.Base(path), maxManifest)
	}
	return os.ReadFile(path) //nolint:gosec // a file of the co-signer's own build
}

// hashFile is the SHA-256 of the regular file at path, never a link's
// target; "" when there's none.
func hashFile(path string) (string, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("the rebuild's %s isn't a regular file", filepath.Base(path))
	}
	f, err := os.Open(path) //nolint:gosec // a file of the co-signer's own build
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxAsset+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// report writes the diff report for tag, whose rebuild didn't match at
// now, into the state folder state's reports/, and returns its path.
// Nothing is filed publicly.
func report(state string, now time.Time, tag string, m Manifest, diffs []diff) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: the co-signer's rebuild doesn't match CI's %s (SHA-256 %s), so it signed nothing.\n", tag, m.Name, sha256Hex(m.Data))
	fmt.Fprintf(&b, "Checked %s. Each file that differs, with CI's SHA-256 and the co-signer's (none: that build has no such file):\n\n", now.UTC().Format(time.RFC3339))
	for _, d := range diffs {
		fmt.Fprintf(&b, "%s\n  CI:        %s\n  co-signer: %s\n", d.name, orNone(d.ci), orNone(d.ours))
	}
	return writeReport(state, now, tag, b.String())
}

// writeReport writes text as tag's report in the state folder's reports/,
// named for the time, and returns its path.
func writeReport(state string, now time.Time, tag, text string) (string, error) {
	dir := filepath.Join(state, "reports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, tag+"-"+now.UTC().Format("20060102T150405Z")+".txt")
	return path, writeWhole(path, []byte(text), 0o600)
}

// errBuildFailed is a manifest whose build failed maxBuildFailures times
// in a row, refused as a mismatch is.
var errBuildFailed = fmt.Errorf("the co-signer's build of it failed %d times in a row, so it signed nothing", maxBuildFailures)

// buildFailed records that the co-signer's build of h's manifest, key's
// in l, for tag, failed with err, and returns what the run reports: err,
// so the next run builds it again, or, at the maxBuildFailures'th failure
// in a row, nothing, as it's then refused with a report, which held
// reports every run until devvm-cosign retry, and the next run builds the
// release or base behind it. A build stopped with its run, at its time
// limit say, isn't counted.
func (c *Cosigner) buildFailed(ctx context.Context, s *State, l *Ledger, tag, key string, h handover, err error) error {
	if ctx.Err() != nil {
		return err
	}
	if !l.failed(h.m.sum(), key, h.run.ID, err.Error()) {
		return errors.Join(fmt.Errorf("its build failed, and the next run builds it again: %w", err), c.save(s))
	}
	text := fmt.Sprintf("%s: the co-signer's build of CI's %s (SHA-256 %s) failed %d times in a row, so it signed nothing.\nChecked %s. The last failure:\n\n%v\n",
		tag, h.m.Name, h.m.sum(), maxBuildFailures, c.now().UTC().Format(time.RFC3339), err)
	path, rerr := writeReport(c.Dir, c.now(), tag, text)
	if rerr != nil {
		return errors.Join(err, rerr, c.save(s))
	}
	c.logf("%s: %v: %v, in %s", tag, errBuildFailed, err, path)
	return c.save(s)
}

// errNextRun is a build that waits for the next run, as a run makes one.
var errNextRun = fmt.Errorf("%w for the next run, as each run builds one release or base", errWaiting)

// oneBuild lets a run build once, and takes CI's files that h staged off
// the disk first, keeping only its manifest and CI's signature. Each run
// builds once, so the podman service, which runs only while the run does,
// lives for one build, and a process that escaped one build's container
// is gone before the next build's host git and release.sh run; and no
// CI file is on disk while the build runs, so nothing that escaped can
// have the co-signer's own build copy CI's bytes in place of its own,
// unless it has them from elsewhere: with CI compromised too, an escape
// counts as the co-signer's compromise, both builders', which the design
// accepts. The run stages CI's files again for the upload once the build
// matched.
func oneBuild(built *bool, h handover) error {
	if *built {
		return errNextRun
	}
	*built = true
	for name := range h.m.Files {
		if err := os.Remove(h.files[name].path); err != nil {
			return err
		}
	}
	return nil
}

// newOut is a new folder, in the state folder state's src/, for one
// build's files: release.sh copies them there on the host, and the
// co-signer reads them there, where no build's container, nor anything
// that escaped one, can swap a file or the folder itself.
func newOut(state, tag string) (string, error) {
	return os.MkdirTemp(filepath.Join(state, "src"), tag+"-")
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// errMismatch is a rebuild that doesn't match CI's.
var errMismatch = errors.New("the co-signer's rebuild doesn't match CI's, so it signed nothing")
