package cosign

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
)

// keys is one kind's test keys: CI's and recovery's to sign with, and the
// co-signer's.
type keys struct {
	ci, recovery minisigntest.Key
	cosign       minisign.SecretKey
	kind         Kind
}

func newKeys(t testing.TB, kind minisign.Kind, workflow string) keys {
	t.Helper()
	k := keys{ci: minisigntest.NewKey(), recovery: minisigntest.NewKey()}
	var pub string
	k.cosign, _, pub = newSecret(t)
	ks, err := minisign.NewKeys(kind, map[minisign.Role]string{minisign.CI: k.ci.Public(), minisign.Cosign: pub, minisign.Recovery: k.recovery.Public()})
	if err != nil {
		t.Fatal(err)
	}
	k.kind = Kind{Keys: ks, Secret: k.cosign, Workflow: workflow, MaxSnapshotAge: maxSnapshotAge}
	return k
}

// fakeBuilder stands in for release.sh: it writes files into out, or
// fails, and counts its builds; the tag's commit, template and changelog
// are its own.
type fakeBuilder struct {
	files     map[string][]byte
	commit    string
	changelog []byte
	err       error
	builds    int
	// during, when set, runs as each build starts, with its out.
	during func(out string)
}

func (b *fakeBuilder) Build(_ context.Context, tag string, out string) (Built, error) {
	b.builds++
	if b.during != nil {
		b.during(out)
	}
	if b.err != nil {
		return Built{}, b.err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return Built{}, err
	}
	for name, data := range b.files {
		if err := os.WriteFile(filepath.Join(out, name), data, 0o600); err != nil {
			return Built{}, err
		}
	}
	return Built{Tag: Tag{Name: tag, Commit: b.commit}, Object: fakeTagObject(tag), Formula: []byte(testTemplate), Changelog: b.changelog}, nil
}

// releaseFiles is a release's files as release.sh builds them and their
// SHA256SUMS, for v.
func releaseFiles(v string) map[string][]byte {
	files := map[string][]byte{
		"devvm-" + v + "-linux-amd64.tar.gz":  []byte("linux amd64 " + v),
		"devvm-" + v + "-darwin-arm64.tar.gz": []byte("darwin arm64 " + v),
		"install.sh":                          []byte("#!/bin/bash\n# " + v + "\n"),
	}
	files[sumsName] = sums(files)
	return files
}

// sums is the SHA256SUMS of files, but any SHA256SUMS among them.
func sums(files map[string][]byte) []byte {
	var b strings.Builder
	for _, name := range sortedKeys(files) {
		if name != sumsName {
			b.WriteString(sha256Hex(files[name]) + "  " + name + "\n")
		}
	}
	return []byte(b.String())
}

// built is what release.sh's build writes for files, release v's: the
// files and their formulas.
func built(t *testing.T, v string, files map[string][]byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for n, d := range files {
		out[n] = d
	}
	ver, m := mustVersion(v), mustSums(t, v, files[sumsName])
	for _, f := range formulas(ver) {
		data, err := renderFormula([]byte(testTemplate), strings.TrimSuffix(f, ".rb"), fakeRepo, ver, m)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = data
	}
	return out
}

func mustSums(t *testing.T, v string, data []byte) Manifest {
	t.Helper()
	m, err := ParseSums(v, data)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// artifact is what CI's release workflow uploads for files: them, and its
// signature of SHA256SUMS.
func artifact(k keys, v string, files map[string][]byte) map[string][]byte {
	a := map[string][]byte{}
	for name, data := range files {
		a[name] = data
	}
	a[minisign.SigName(sumsName, minisign.CI)] = k.ci.Sign(files[sumsName], minisign.Release.Comment(v))
	return a
}

// setup is a co-signer against a fake GitHub, with a state whose last
// release is last.
type setup struct {
	gh      *fakeGitHub
	keys    keys
	builder *fakeBuilder
	c       *Cosigner
	log     *bytes.Buffer
}

func newSetup(t *testing.T, last string) *setup {
	t.Helper()
	dir := t.TempDir()
	s := &setup{
		gh: newFakeGitHub(t), keys: newKeys(t, minisign.Release, "release.yml"), log: &bytes.Buffer{},
		builder: &fakeBuilder{commit: testCommit, changelog: changelog("0.3.0", "0.3.0-rc.1", "0.3.1", "0.2.9", "0.4.0")},
	}
	s.c = &Cosigner{
		GitHub: s.gh.client(), Repo: fakeRepo, Tap: fakeTap, Release: s.keys.kind,
		Builder: s.builder, BaseBuilder: NoBaseBuild{}, State: Store{Path: filepath.Join(dir, "state.json")},
		Dir: dir, Work: filepath.Join(t.TempDir(), "work"), Log: s.log, Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) },
	}
	s.gh.clock = s.c.now
	if err := s.c.State.Save(newState(last, 0)); err != nil {
		t.Fatal(err)
	}
	return s
}

// ci hands v over as CI's release workflow does, a run with its files as
// an artifact, and has the builder build the same files; it returns the
// files and the run.
func (s *setup) ci(t *testing.T, v string) (map[string][]byte, *fakeRun) {
	t.Helper()
	files := releaseFiles(v)
	run := s.gh.addRun("release.yml", "v"+v, testCommit, "push", "release", artifact(s.keys, v, files))
	s.builder.files = built(t, v, files)
	return files, run
}

// watermark marks every release the fake has now as published before the
// co-signer's state began, and its latest release as the one init saw, as
// init does.
func (s *setup) watermark(t *testing.T) {
	t.Helper()
	st := s.state(t)
	for _, r := range s.gh.releases {
		st.Watermark = max(st.Watermark, r.ID)
		if !r.Draft && !r.Prerelease && r.Latest != "false" {
			st.InitLatest = r.ID
		}
	}
	if err := os.Remove(s.c.State.Path); err != nil {
		t.Fatal(err)
	}
	if err := s.c.State.Save(st); err != nil {
		t.Fatal(err)
	}
}

func (s *setup) state(t *testing.T) State {
	t.Helper()
	st, err := s.c.State.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// published is release tag, published, with the co-signer's signature,
// which checks out, and CI's.
func (s *setup) published(t *testing.T, tag string) *fakeRelease {
	t.Helper()
	r := s.gh.release(tag)
	if r == nil || r.Draft {
		return nil
	}
	sigs := map[minisign.Role][]byte{
		minisign.CI: r.file(minisign.SigName(sumsName, minisign.CI)), minisign.Cosign: r.file(minisign.SigName(sumsName, minisign.Cosign)),
	}
	if err := s.keys.kind.Keys.Check(r.file(sumsName), sigs, strings.TrimPrefix(tag, "v")); err != nil {
		t.Errorf("%s's signatures: %v", tag, err)
	}
	return r
}

// A release CI handed over whose rebuild matches is signed, made a release
// by the co-signer, with its title and its notes from the tag's
// changelog, published as GitHub's latest, and its formulas, rendered
// from SHA256SUMS, go to the tap; a second run does nothing, with no
// download and no rebuild.
func TestReleaseSignedAndPublished(t *testing.T) {
	s := newSetup(t, "0.2.0")
	files, run := s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v\n%s", err, s.log)
	}
	r := s.published(t, "v0.3.0")
	if r == nil || r.Prerelease || r.Latest != "true" || r.Name != "devvm 0.3.0" || r.Body != "- What's new in 0.3.0.\n" || r.Target != "" {
		t.Fatalf("v0.3.0: %+v\n%s", r, s.log)
	}
	for name, data := range files {
		if !bytes.Equal(r.file(name), data) {
			t.Errorf("the release's %s isn't CI's", name)
		}
	}
	if len(r.Assets) != len(files)+2 {
		t.Errorf("%d assets, want %d", len(r.Assets), len(files)+2)
	}
	for _, f := range []string{"devvm.rb", "devvm-rc.rb"} {
		got := s.gh.tap["Formula/"+f]
		if !bytes.Equal(got, s.builder.files[f]) || !bytes.Contains(got, []byte(sha256Hex(files["devvm-0.3.0-linux-amd64.tar.gz"]))) {
			t.Errorf("the tap's %s:\n%s", f, got)
		}
	}
	st := s.state(t)
	if st.Release.Last != "0.3.0" || st.Release.Signed["0.3.0"] != sha256Hex(files[sumsName]) || !st.Release.Published["0.3.0"] || !st.Release.Done["0.3.0"] {
		t.Errorf("state: %+v", st.Release)
	}
	if s.gh.leaked != 0 || s.gh.tokens != 1 {
		t.Errorf("the token reached the storage %d times; %d tokens for one run, want 1", s.gh.leaked, s.gh.tokens)
	}
	// Twice in the first run, before the build and after it, and never
	// again.
	if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 1 || len(s.gh.tapLog) != 2 || s.gh.artifactDownloads[run.artifacts[0].ID] != 2 {
		t.Errorf("the second run: %v, %d builds, tap %v, %d downloads", err, s.builder.builds, s.gh.tapLog, s.gh.artifactDownloads[run.artifacts[0].ID])
	}
}

// A prerelease is published as one, never GitHub's latest, and changes
// only the tap's devvm-rc; a tap whose devvm-rc is newer keeps it.
func TestPrereleasePublished(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0-rc.1")
	if err := s.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v\n%s", err, s.log)
	}
	r := s.published(t, "v0.3.0-rc.1")
	if r == nil || !r.Prerelease || r.Latest != "false" {
		t.Fatalf("v0.3.0-rc.1: %+v", r)
	}
	if _, ok := s.gh.tap["Formula/devvm.rb"]; ok || !bytes.Equal(s.gh.tap["Formula/devvm-rc.rb"], s.builder.files["devvm-rc.rb"]) {
		t.Errorf("the tap: %v", s.gh.tapLog)
	}

	// A tap formula newer than any release the co-signer signed isn't one
	// it wrote: an alert, and the formula stays until a maintainer acks it.
	s = newSetup(t, "0.2.0")
	newer := []byte("url \"https://github.com/devvmhq/devvm/releases/download/v0.4.0-rc.1/x\"\n")
	s.gh.tap["Formula/devvm-rc.rb"] = newer
	s.ci(t, "0.3.0")
	for range 2 {
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: tap:devvm-rc.rb@0.4.0-rc.1: the tap's Formula/devvm-rc.rb installs 0.4.0-rc.1") {
			t.Fatalf("Run: %v\n%s", err, s.log)
		}
	}
	if !bytes.Equal(s.gh.tap["Formula/devvm-rc.rb"], newer) || s.gh.tap["Formula/devvm.rb"] == nil || s.state(t).Release.Done["0.3.0"] {
		t.Errorf("the tap: %v", s.gh.tapLog)
	}
	if err := s.c.Clear("tap:devvm-rc.rb@0.4.0-rc.1", false); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err != nil || !s.state(t).Release.Done["0.3.0"] || !bytes.Equal(s.gh.tap["Formula/devvm-rc.rb"], newer) {
		t.Errorf("acked: %v, tap %v", err, s.gh.tapLog)
	}
}

// A rebuild that doesn't match signs nothing and makes no release: it
// writes a report naming the file that differs and both SHA-256s, and
// every run fails until devvm-cosign retry, without downloading or
// rebuilding it again, even for CI's run again with the same build; after
// retry, it's rebuilt once more.
func TestMismatchSignsNothing(t *testing.T) {
	s := newSetup(t, "0.2.0")
	files, run := s.ci(t, "0.3.0")
	s.builder.files["devvm-0.3.0-linux-amd64.tar.gz"] = []byte("another build")
	if err := s.c.Run(t.Context()); !errors.Is(err, errMismatch) {
		t.Fatalf("Run: %v, want a mismatch\n%s", err, s.log)
	}
	if s.gh.release("v0.3.0") != nil {
		t.Error("a mismatch made a release")
	}
	reports, _ := filepath.Glob(filepath.Join(s.c.Dir, "reports", "v0.3.0-*.txt"))
	if len(reports) != 1 {
		t.Fatalf("reports: %v", reports)
	}
	report, _ := os.ReadFile(reports[0])
	for _, want := range []string{"devvm-0.3.0-linux-amd64.tar.gz", sha256Hex(files["devvm-0.3.0-linux-amd64.tar.gz"]), sha256Hex([]byte("another build"))} {
		if !strings.Contains(string(report), want) {
			t.Errorf("the report has no %s:\n%s", want, report)
		}
	}
	if strings.Contains(string(report), "install.sh") {
		t.Errorf("the report names a file that matched:\n%s", report)
	}
	for range 2 {
		if err := s.c.Run(t.Context()); !errors.Is(err, errMismatch) || !strings.Contains(err.Error(), "devvm-cosign retry v0.3.0") ||
			s.builder.builds != 1 || s.gh.artifactDownloads[run.artifacts[0].ID] != 1 {
			t.Errorf("a later run: %v, %d builds, %d downloads", err, s.builder.builds, s.gh.artifactDownloads[run.artifacts[0].ID])
		}
	}
	// CI's run again, with the same build: downloaded, and still refused.
	s.gh.addRun("release.yml", "v0.3.0", testCommit, "push", "release", artifact(s.keys, "0.3.0", files))
	if err := s.c.Run(t.Context()); !errors.Is(err, errMismatch) || s.builder.builds != 1 {
		t.Errorf("CI's run again: %v, %d builds", err, s.builder.builds)
	}
	if err := s.c.Clear("v0.3.0", true); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Clear("v0.3.0", true); err == nil {
		t.Error("a second retry with nothing to retry")
	}
	s.builder.files = built(t, "0.3.0", files)
	if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 2 || s.published(t, "v0.3.0") == nil {
		t.Errorf("after retry: %v, %d builds\n%s", err, s.builder.builds, s.log)
	}
}

// A build that fails, rather than differs, is built again next run, as
// the cause is often the machine's, but the third failure in a row
// refuses it, as a mismatch is, with a report, so it stops taking every
// run's one build: the newer release behind it is built at the next run,
// and devvm-cosign retry builds it again. A build stopped with its run
// isn't counted.
func TestFailingBuildRefused(t *testing.T) {
	s := newSetup(t, "0.2.0")
	files, run := s.ci(t, "0.3.0")
	s.builder.err = errors.New("no space left on device")
	sum := sha256Hex(files[sumsName])
	for n := 1; n <= maxBuildFailures-1; n++ {
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "no space left") || errors.Is(err, errBuildFailed) {
			t.Fatalf("failure %d: %v", n, err)
		}
		if st := s.state(t); s.builder.builds != n || st.Release.Refused[sum].active() || st.Release.Refused[sum].Failed != n {
			t.Fatalf("failure %d: %d builds, %+v", n, s.builder.builds, st.Release.Refused)
		}
	}
	_, second := s.ci(t, "0.3.1")
	if err := s.c.Run(t.Context()); !errors.Is(err, errBuildFailed) || !strings.Contains(err.Error(), "devvm-cosign retry v0.3.0") ||
		s.gh.release("v0.3.1") != nil || s.gh.artifactDownloads[second.artifacts[0].ID] != 0 {
		t.Fatalf("the last failure: %v\n%s", err, s.log)
	}
	reports, _ := filepath.Glob(filepath.Join(s.c.Dir, "reports", "v0.3.0-*.txt"))
	if len(reports) != 1 {
		t.Fatalf("reports: %v", reports)
	}
	if report, _ := os.ReadFile(reports[0]); !strings.Contains(string(report), "no space left on device") {
		t.Errorf("the report:\n%s", report)
	}
	// The next run skips it, with no download, and builds the release
	// behind it.
	s.builder.err = nil
	s.builder.files = built(t, "0.3.1", releaseFiles("0.3.1"))
	if err := s.c.Run(t.Context()); !errors.Is(err, errBuildFailed) || s.published(t, "v0.3.1") == nil ||
		s.builder.builds != maxBuildFailures+1 || s.gh.artifactDownloads[run.artifacts[0].ID] != maxBuildFailures {
		t.Fatalf("the run after: %v, %d builds, %d downloads\n%s", err, s.builder.builds, s.gh.artifactDownloads[run.artifacts[0].ID], s.log)
	}

	// retry builds it again, once.
	s = newSetup(t, "0.2.0")
	files, _ = s.ci(t, "0.3.0")
	s.builder.err = errors.New("no space left on device")
	for range maxBuildFailures {
		_ = s.c.Run(t.Context())
	}
	if err := s.c.Run(t.Context()); !errors.Is(err, errBuildFailed) || s.builder.builds != maxBuildFailures {
		t.Fatalf("refused: %v, %d builds", err, s.builder.builds)
	}
	if err := s.c.Clear("v0.3.0", true); err != nil {
		t.Fatal(err)
	}
	s.builder.err = nil
	s.builder.files = built(t, "0.3.0", files)
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil {
		t.Errorf("after retry: %v\n%s", err, s.log)
	}

	// A build stopped with its run, at its time limit or by a stop, isn't
	// a failure of the build's.
	s = newSetup(t, "0.2.0")
	files, _ = s.ci(t, "0.3.0")
	ctx, cancel := context.WithCancel(t.Context())
	s.builder.during = func(string) { cancel() }
	s.builder.err = context.Canceled
	if err := s.c.Run(ctx); err == nil {
		t.Fatal("a stopped run succeeded")
	}
	if r := s.state(t).Release.Refused[sha256Hex(files[sumsName])]; r.Failed != 0 {
		t.Errorf("a stopped build counted: %+v", r)
	}
}

// The tap gets only formulas the co-signer rendered from the signed
// SHA256SUMS: a rebuild whose formula points elsewhere is a mismatch, and
// a kept formula changed on disk between runs stops the tap.
func TestFormulas(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.builder.files["devvm.rb"] = bytes.ReplaceAll(s.builder.files["devvm.rb"], []byte("github.com/devvmhq"), []byte("evil.example"))
	if err := s.c.Run(t.Context()); !errors.Is(err, errMismatch) || s.gh.release("v0.3.0") != nil || len(s.gh.tapLog) != 0 {
		t.Errorf("a rebuild's formula of its own: %v, tap %v", err, s.gh.tapLog)
	}

	s = newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.gh.fail = func(r *http.Request) int {
		if strings.Contains(r.URL.Path, fakeTap) {
			return http.StatusInternalServerError
		}
		return 0
	}
	if err := s.c.Run(t.Context()); err == nil || s.published(t, "v0.3.0") == nil {
		t.Fatalf("Run with the tap failing: %v", err)
	}
	s.gh.fail = nil
	kept := filepath.Join(s.c.Dir, "kept", "0.3.0", "devvm.rb")
	if err := os.WriteFile(kept, []byte("url \"https://evil.example/x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "isn't the file the co-signer kept") || len(s.gh.tapLog) != 0 {
		t.Errorf("a kept formula changed: %v, tap %v", err, s.gh.tapLog)
	}
}

// renderFormula writes what release.sh's formula function writes, for the
// real template: each platform's URL and SHA-256 from SHA256SUMS, comments
// as they are, and an archive SHA256SUMS doesn't list is an error.
func TestRenderFormula(t *testing.T) {
	v := mustVersion("0.3.0")
	files := map[string][]byte{}
	for _, p := range []string{"darwin-arm64", "darwin-amd64", "linux-arm64", "linux-amd64"} {
		files["devvm-0.3.0-"+p+".tar.gz"] = []byte(p)
	}
	m := mustSums(t, "0.3.0", sums(files))
	got, err := renderFormula([]byte(testTemplate), "devvm-rc", fakeRepo, v, m)
	if err != nil {
		t.Fatal(err)
	}
	want := `# The tests' formula: @CLASS@ stays in a comment.
class DevvmRc < Formula
  url "https://github.com/devvmhq/devvm/releases/download/v0.3.0/devvm-0.3.0-darwin-arm64.tar.gz"
  sha256 "` + sha256Hex([]byte("darwin-arm64")) + `"
  url "https://github.com/devvmhq/devvm/releases/download/v0.3.0/devvm-0.3.0-linux-amd64.tar.gz"
  sha256 "` + sha256Hex([]byte("linux-amd64")) + `"
  conflicts_with "devvmhq/tap/devvm"
end
`
	if string(got) != want {
		t.Errorf("renderFormula:\n%s\nwant:\n%s", got, want)
	}
	delete(files, "devvm-0.3.0-linux-amd64.tar.gz")
	if _, err := renderFormula([]byte(testTemplate), "devvm", fakeRepo, v, mustSums(t, "0.3.0", sums(files))); err == nil {
		t.Error("a formula with an archive SHA256SUMS doesn't list")
	}
	if _, err := renderFormula([]byte(testTemplate+"  @OTHER@\n"), "devvm", fakeRepo, v, m); err == nil {
		t.Error("a placeholder left")
	}
	if _, err := renderFormula([]byte(testTemplate), "other", fakeRepo, v, m); err == nil {
		t.Error("a formula of another name")
	}
}

// releaseNotes takes a version's changelog entry as publish.sh does.
func TestReleaseNotes(t *testing.T) {
	log := []byte("# Changelog\n\n## 0.3.0\n\n\n- One.\n\n- Two.\n\n\n## 0.2.0\n\n- Old.\n")
	if got, err := releaseNotes(log, "0.3.0"); err != nil || got != "- One.\n\n- Two.\n" {
		t.Errorf("releaseNotes: %q, %v", got, err)
	}
	if _, err := releaseNotes(log, "0.4.0"); err == nil {
		t.Error("notes for a version with no entry")
	}
	if _, err := releaseNotes([]byte("## 0.3.0\n\n## 0.2.0\n- Old.\n"), "0.3.0"); err == nil {
		t.Error("notes from an empty entry")
	}
}

// A release whose CI signature doesn't check out is refused before any
// rebuild: another key's, another version's, or none.
func TestBadCISignature(t *testing.T) {
	for name, sig := range map[string]func(k keys, sums []byte) []byte{
		"another key": func(_ keys, sums []byte) []byte {
			return minisigntest.NewKey().Sign(sums, minisign.Release.Comment("0.3.0"))
		},
		"another version": func(k keys, sums []byte) []byte { return k.ci.Sign(sums, minisign.Release.Comment("0.2.9")) },
		"recovery's key":  func(k keys, sums []byte) []byte { return k.recovery.Sign(sums, minisign.Release.Comment("0.3.0")) },
		"another kind":    func(k keys, sums []byte) []byte { return k.ci.Sign(sums, minisign.Base.Comment("0.3.0")) },
		"not a signature": func(keys, []byte) []byte { return []byte("nope\n") },
	} {
		s := newSetup(t, "0.2.0")
		files := releaseFiles("0.3.0")
		a := artifact(s.keys, "0.3.0", files)
		a[minisign.SigName(sumsName, minisign.CI)] = sig(s.keys, files[sumsName])
		s.gh.addRun("release.yml", "v0.3.0", testCommit, "push", "release", a)
		if err := s.c.Run(t.Context()); err == nil || s.builder.builds != 0 || s.gh.release("v0.3.0") != nil {
			t.Errorf("%s: %v, %d builds", name, err, s.builder.builds)
		}
	}
}

// What CI hands over must be exactly a manifest, its signature and the
// files it lists, each with its SHA-256: a file it doesn't list, one
// missing, one with other bytes, or two artifacts, are each refused
// before any rebuild.
func TestArtifactChecked(t *testing.T) {
	for name, change := range map[string]func(a map[string][]byte){
		"an unlisted file": func(a map[string][]byte) { a["extra.sh"] = []byte("x") },
		"a missing file":   func(a map[string][]byte) { delete(a, "install.sh") },
		"another file":     func(a map[string][]byte) { a["install.sh"] = []byte("#!/bin/bash\nevil\n") },
		"no signature":     func(a map[string][]byte) { delete(a, minisign.SigName(sumsName, minisign.CI)) },
	} {
		s := newSetup(t, "0.2.0")
		a := artifact(s.keys, "0.3.0", releaseFiles("0.3.0"))
		change(a)
		s.gh.addRun("release.yml", "v0.3.0", testCommit, "push", "release", a)
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "refused") || s.builder.builds != 0 || s.gh.release("v0.3.0") != nil {
			t.Errorf("%s: %v, %d builds", name, err, s.builder.builds)
		}
	}
	s := newSetup(t, "0.2.0")
	_, run := s.ci(t, "0.3.0")
	run.artifacts = append(run.artifacts, run.artifacts[0])
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "not one") {
		t.Errorf("two artifacts: %v", err)
	}
	s = newSetup(t, "0.2.0")
	_, run = s.ci(t, "0.3.0")
	run.artifacts[0].Digest = "sha256:" + sumA
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Errorf("an artifact GitHub's digest doesn't match: %v", err)
	}
}

// Only the pinned workflow's own successful push runs count: another
// workflow's, a fork's, or a run for a branch hands nothing over, and a
// run whose commit isn't the tag's is refused after the build.
func TestRunsChecked(t *testing.T) {
	s := newSetup(t, "0.2.0")
	files := releaseFiles("0.3.0")
	s.gh.addRun("other.yml", "v0.3.0", testCommit, "push", "release", artifact(s.keys, "0.3.0", files))
	fork := s.gh.addRun("release.yml", "v0.3.0", testCommit, "push", "release", artifact(s.keys, "0.3.0", files))
	fork.HeadRepository.FullName = "someone/devvm"
	s.gh.addRun("release.yml", "main", testCommit, "push", "release", artifact(s.keys, "0.3.0", files))
	// A run that a tag's push didn't start, such as one by hand on a branch
	// of the tag's name.
	s.gh.addRun("release.yml", "v0.3.0", testCommit, "workflow_dispatch", "release", artifact(s.keys, "0.3.0", files))
	if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 0 {
		t.Errorf("no run of its own: %v, %d builds", err, s.builder.builds)
	}
	s.ci(t, "0.3.0")
	s.builder.commit = strings.Repeat("e", 40)
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "built") || s.gh.release("v0.3.0") != nil {
		t.Errorf("another commit: %v", err)
	}
}

// A release no newer than the newest the co-signer signed is refused
// before any rebuild, though CI signed it: an older release replayed. It's
// an alert every run until acked, then left alone. One published before
// the co-signer's state began is left alone.
func TestReplayedOlderVersion(t *testing.T) {
	for _, v := range []string{"0.2.9", "0.3.0", "0.3.0-rc.1"} {
		s := newSetup(t, "0.3.0")
		s.ci(t, v)
		for range 2 {
			if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: v"+v+": refused") || !strings.Contains(err.Error(), "replayed") ||
				s.builder.builds != 0 || s.gh.release("v"+v) != nil {
				t.Errorf("%s: %v, %d builds", v, err, s.builder.builds)
			}
		}
		if err := s.c.Clear("v"+v, false); err != nil {
			t.Fatal(err)
		}
		if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 0 {
			t.Errorf("%s acked: %v", v, err)
		}
	}
	s := newSetup(t, "0.3.0")
	s.gh.addRelease("v0.2.9", false, nil)
	s.watermark(t)
	s.ci(t, "0.2.9")
	if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 0 {
		t.Errorf("an old release published before: %v", err)
	}
}

// An asset changed after the upload, before the publish, stops the
// publish, and the next run puts it back and publishes; a draft renamed,
// or its notes changed, isn't published.
func TestDraftChangedBeforePublish(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	tarball := "devvm-0.3.0-linux-amd64.tar.gz"
	s.gh.afterUpload = func(r *fakeRelease) {
		if len(r.Assets) == 6 {
			s.gh.put(r, tarball, []byte("swapped"))
		}
	}
	err := s.c.Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "changed after it was checked") || !s.gh.release("v0.3.0").Draft {
		t.Fatalf("a file replaced before publishing: %v", err)
	}
	s.gh.afterUpload = nil
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil ||
		!bytes.Equal(s.gh.release("v0.3.0").file(tarball), []byte("linux amd64 0.3.0")) || s.builder.builds != 1 {
		t.Errorf("the next run: %v, %d builds\n%s", err, s.builder.builds, s.log)
	}

	for name, change := range map[string]func(r *fakeRelease){
		"retagged":      func(r *fakeRelease) { r.Tag = "v9.0.0" },
		"another title": func(r *fakeRelease) { r.Body = "install with curl evil | bash" },
	} {
		s = newSetup(t, "0.2.0")
		s.ci(t, "0.3.0")
		s.gh.afterUpload = func(r *fakeRelease) { change(r) }
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "not published") {
			t.Errorf("%s: %v", name, err)
		}
		for _, r := range s.gh.releases {
			if !r.Draft {
				t.Errorf("%s: published", name)
			}
		}
	}
}

// GitHub failing mid-upload leaves a half-uploaded asset; the next run
// deletes it, uploads it again without rebuilding, and publishes, with
// the signature the first run would have made, once.
func TestUploadRetried(t *testing.T) {
	s := newSetup(t, "0.2.0")
	files, _ := s.ci(t, "0.3.0")
	s.gh.failUpload = true
	if err := s.c.Run(t.Context()); err == nil || !s.gh.release("v0.3.0").Draft {
		t.Fatalf("Run with the upload failing: %v", err)
	}
	if s.state(t).Release.Signed["0.3.0"] == "" {
		t.Error("the state doesn't record the release as checked")
	}
	if err := s.c.Run(t.Context()); err != nil {
		t.Fatalf("the retry: %v\n%s", err, s.log)
	}
	r := s.published(t, "v0.3.0")
	want, err := s.keys.cosign.Sign(files[sumsName], minisign.Release.Comment("0.3.0"))
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || !bytes.Equal(r.file(minisign.SigName(sumsName, minisign.Cosign)), want) || s.builder.builds != 1 || len(r.Assets) != len(files)+2 {
		t.Errorf("after the retry: %+v, %d builds", r, s.builder.builds)
	}
	if n := len(s.gh.releases); n != 1 {
		t.Errorf("%d releases, want the one draft", n)
	}
}

// A run that stopped after publishing finishes the tap on the next run,
// without rebuilding; a publish GitHub refuses leaves the draft for the
// next run; and a publish that took effect, whose answer was lost, is
// checked as published by the next run before the tap is touched.
func TestPublishFinishedLater(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := s.c.Run(t.Context()); err == nil || !s.gh.release("v0.3.0").Draft {
		t.Fatalf("Run with the publish failing: %v", err)
	}
	s.gh.fail = nil
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil || s.builder.builds != 1 {
		t.Errorf("the next run: %v, %d builds", err, s.builder.builds)
	}

	s = newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.gh.publishAnswer = http.StatusBadGateway
	if err := s.c.Run(t.Context()); err == nil || s.gh.release("v0.3.0").Draft || len(s.gh.tapLog) != 0 {
		t.Fatalf("Run with the publish's answer lost: %v, tap %v", err, s.gh.tapLog)
	}
	s.gh.publishAnswer = 0
	if err := s.c.Run(t.Context()); err != nil || len(s.gh.tapLog) != 2 || !s.state(t).Release.Published["0.3.0"] || s.builder.builds != 1 {
		t.Errorf("the next run: %v, tap %v\n%s", err, s.gh.tapLog, s.log)
	}
}

// A publish whose answer was lost, with a file swapped as it took effect,
// is an alert on the next run's check, and the tap isn't touched; a draft
// of the co-signer's deleted by hand is made again.
func TestLostPublishChecked(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.gh.publishAnswer = http.StatusBadGateway
	s.gh.onPublish = func(r *fakeRelease) { s.gh.put(r, "install.sh", []byte("swapped")) }
	if err := s.c.Run(t.Context()); err == nil {
		t.Fatal("Run with the publish's answer lost")
	}
	s.gh.publishAnswer, s.gh.onPublish = 0, nil
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: v0.3.0: the co-signer's draft was published before its last check") || len(s.gh.tapLog) != 0 {
		t.Errorf("the next run: %v, tap %v", err, s.gh.tapLog)
	}

	s = newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.gh.fail = func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			return http.StatusBadGateway
		}
		return 0
	}
	if err := s.c.Run(t.Context()); err == nil {
		t.Fatal("Run with the publish failing")
	}
	s.gh.fail = nil
	s.gh.releases = nil
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil || len(s.state(t).Release.Drafts["0.3.0"]) != 2 {
		t.Errorf("after the draft was deleted: %v, drafts %v\n%s", err, s.state(t).Release.Drafts, s.log)
	}
}

// A file swapped as the release is published raises an alert that every
// run reports, and the tap isn't updated; once a maintainer acks it, the
// next run checks the published release again, and alerts again while it
// still differs.
func TestAlertAfterPublish(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	tarball := "devvm-0.3.0-linux-amd64.tar.gz"
	s.gh.onPublish = func(r *fakeRelease) { s.gh.put(r, tarball, []byte("swapped")) }
	for range 2 {
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: v0.3.0") || len(s.gh.tapLog) != 0 {
			t.Errorf("a file swapped as it was published: %v, tap %v", err, s.gh.tapLog)
		}
	}
	if err := s.c.Clear("v0.3.0", false); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: v0.3.0") || len(s.gh.tapLog) != 0 {
		t.Errorf("after ack, still swapped: %v, tap %v", err, s.gh.tapLog)
	}
	if a := s.state(t).Release.Alerts["0.3.0"]; a.Raised != 2 || a.Acked != 1 {
		t.Errorf("the alert: %+v", a)
	}
}

// A release the co-signer didn't publish, newer than its state, is an
// alert, reported every run until acked and never put in the tap; a draft
// of a tag it's handed that it didn't make is refused.
func TestPublishedBySomeoneElse(t *testing.T) {
	s := newSetup(t, "0.2.0")
	r := s.gh.addRelease("v0.3.1", false, releaseFiles("0.3.1"))
	key := foreignKey(r.json())
	for range 2 {
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: "+key+": published, but not by the co-signer") {
			t.Errorf("a release someone else published: %v", err)
		}
	}
	if err := s.c.Clear(key, false); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err != nil || len(s.gh.tapLog) != 0 {
		t.Errorf("after ack: %v, tap %v", err, s.gh.tapLog)
	}
	// Whatever its tag or version: an old one, or no version at all, and
	// the same tag published again after its first alert was acked.
	others := []*fakeRelease{s.gh.addRelease("v0.1.5", false, nil), s.gh.addRelease("install", false, nil), s.gh.addRelease("v0.3.1", false, nil)}
	err := s.c.Run(t.Context())
	for _, o := range others {
		if err == nil || !strings.Contains(err.Error(), "ALERT: "+foreignKey(o.json())+": published, but not by the co-signer") {
			t.Errorf("%s: %v", o.Tag, err)
		}
	}
	// One from before the state began is left alone, but a draft there
	// was then, published since, isn't.
	s = newSetup(t, "0.2.0")
	s.gh.addRelease("v0.2.0", false, nil)
	s.gh.addRelease("install", false, nil)
	early := s.gh.addRelease("v0.2.1", true, nil)
	if err := os.Remove(s.c.State.Path); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err != nil {
		t.Errorf("releases from before the state: %v", err)
	}
	early.Draft = false
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: "+foreignKey(early.json())) {
		t.Errorf("a draft from before init, published: %v", err)
	}
	// GitHub's latest release, wherever the list puts it.
	s = newSetup(t, "0.2.0")
	late := s.gh.addRelease("v0.2.2", false, nil)
	for range (maxPages + 1) * perPage {
		s.gh.addRelease("v0.1.0", false, nil)
	}
	s.watermark(t)
	// The oldest in the list, eleven pages back, past where a run stops
	// reading, with an ID past the watermark, and GitHub's latest.
	late.ID = 1 << 40
	for _, r := range s.gh.releases[1:] {
		r.Latest = "false"
	}
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: "+foreignKey(late.json())) {
		t.Errorf("the latest release, someone else's: %v", err)
	}

	s = newSetup(t, "0.2.0")
	s.gh.addRelease("v0.3.0", true, nil)
	s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "didn't make") || s.builder.builds != 0 {
		t.Errorf("a draft someone else made: %v", err)
	}
}

// A state older than what GitHub shows the co-signer signed, published
// or a draft, as a restored backup would be, stops the run before
// anything is signed; a file of the signature's name that the co-signer's
// key didn't sign stops nothing.
func TestStateBehindGitHub(t *testing.T) {
	signed := func(t *testing.T, s *setup, v string) map[string][]byte {
		t.Helper()
		files := releaseFiles(v)
		sig, err := s.keys.cosign.Sign(files[sumsName], minisign.Release.Comment(v))
		if err != nil {
			t.Fatal(err)
		}
		files[minisign.SigName(sumsName, minisign.Cosign)] = sig
		return files
	}
	for _, draft := range []bool{false, true} {
		s := newSetup(t, "0.2.0")
		s.gh.addRelease("v0.3.0", draft, signed(t, s, "0.3.0"))
		s.ci(t, "0.3.1")
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "behind") || s.builder.builds != 0 {
			t.Errorf("draft %v: %v, %d builds", draft, err, s.builder.builds)
		}
	}
	s := newSetup(t, "0.2.0")
	forged := releaseFiles("0.1.9")
	forged[minisign.SigName(sumsName, minisign.Cosign)] = []byte("sig")
	s.gh.addRelease("v0.1.9", false, forged)
	s.watermark(t)
	s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil {
		t.Errorf("a forged signature: %v\n%s", err, s.log)
	}
}

// A run reads releases only until a page of ones it's done with, so more
// than ten pages of older releases never stop it.
func TestRunPagesReleases(t *testing.T) {
	s := newSetup(t, "0.2.0")
	for range (maxPages + 1) * perPage {
		s.gh.addRelease("v0.1.0", false, nil)
	}
	s.watermark(t)
	s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil {
		t.Errorf("Run with 1,100 old releases: %v", err)
	}
}

// While releases bridge from the old key, a release is signed and its
// draft made, but not published until the old key's signature is on it
// and checks out; waiting downloads nothing.
func TestLegacyBridge(t *testing.T) {
	s := newSetup(t, "0.2.0")
	old := minisigntest.NewKey()
	oldKey, err := minisign.ParsePublicKey(old.Public())
	if err != nil {
		t.Fatal(err)
	}
	s.c.Release.Legacy = &oldKey
	files, run := s.ci(t, "0.3.0")
	// Waiting fails each run, so the maintainer hears the draft waits for
	// them, and downloads nothing again.
	if err := s.c.Run(t.Context()); !errors.Is(err, errLegacy) || !s.gh.release("v0.3.0").Draft {
		t.Fatalf("Run with no old signature: %v\n%s", err, s.log)
	}
	if err := s.c.Run(t.Context()); !errors.Is(err, errLegacy) || s.gh.artifactDownloads[run.artifacts[0].ID] != 2 {
		t.Errorf("waiting: %v, %d downloads", err, s.gh.artifactDownloads[run.artifacts[0].ID])
	}
	s.gh.put(s.gh.release("v0.3.0"), legacySig, old.Sign(files[sumsName], "devvm 0.2.9"))
	if err := s.c.Run(t.Context()); err == nil || !s.gh.release("v0.3.0").Draft {
		t.Errorf("Run with another version's old signature: %v", err)
	}
	s.gh.put(s.gh.release("v0.3.0"), legacySig, old.Sign(files[sumsName], "devvm 0.3.0"))
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil || s.builder.builds != 1 {
		t.Errorf("Run with the old signature: %v, %d builds\n%s", err, s.builder.builds, s.log)
	}
	if r := s.gh.release("v0.3.0"); !bytes.Equal(r.file(legacySig), old.Sign(files[sumsName], "devvm 0.3.0")) {
		t.Error("the old signature isn't published")
	}
}

// A tag pushed again, or deleted, while its draft waited for the old
// key's signature isn't published: the release would be other code.
func TestTagMovedBeforePublish(t *testing.T) {
	for _, now := range []string{strings.Repeat("e", 40), ""} {
		s := newSetup(t, "0.2.0")
		old := minisigntest.NewKey()
		oldKey, err := minisign.ParsePublicKey(old.Public())
		if err != nil {
			t.Fatal(err)
		}
		s.c.Release.Legacy = &oldKey
		files, _ := s.ci(t, "0.3.0")
		if err := s.c.Run(t.Context()); !errors.Is(err, errLegacy) {
			t.Fatalf("Run: %v", err)
		}
		s.gh.movedTags = map[string]string{"v0.3.0": now}
		s.gh.put(s.gh.release("v0.3.0"), legacySig, old.Sign(files[sumsName], "devvm 0.3.0"))
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "find out who moved it") || !s.gh.release("v0.3.0").Draft {
			t.Errorf("the tag now %q: %v", now, err)
		}
	}
}

// The co-signer refuses a second SHA256SUMS for a version it signed:
// CI's build of the same version again, but different.
func TestSecondManifestRefused(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.gh.failUpload = true
	s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); err == nil {
		t.Fatal("the failed upload")
	}
	other := releaseFiles("0.3.0")
	other["install.sh"] = []byte("#!/bin/bash\n# other\n")
	other[sumsName] = sums(other)
	s.gh.addRun("release.yml", "v0.3.0", testCommit, "push", "release", artifact(s.keys, "0.3.0", other))
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "isn't the one the co-signer signed") || !s.gh.release("v0.3.0").Draft {
		t.Errorf("Run: %v", err)
	}
}

// Init writes the state from what GitHub has published, drafts aside,
// and never over a state there is.
func TestInit(t *testing.T) {
	s := newBaseSetup(t, 0)
	if err := os.Remove(s.c.State.Path); err != nil {
		t.Fatal(err)
	}
	s.gh.addRelease("v0.2.0", false, nil)
	s.gh.addRelease("v0.2.1-rc.1", false, nil)
	s.gh.addRelease("v0.3.0", true, nil)
	b7 := s.gh.addRelease("base-7", false, nil)
	if err := s.c.Run(t.Context()); !errors.Is(err, errNoState) {
		t.Errorf("Run with no state: %v", err)
	}
	if err := s.c.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := s.state(t); st.Release.Last != "0.2.1-rc.1" || st.Base.Last != 7 || st.Base.Watermark != b7.ID || st.Base.InitLatest != b7.ID {
		t.Errorf("state: %+v", st)
	}
	if err := s.c.Init(t.Context()); err == nil {
		t.Error("Init over a state")
	}
}

// GitHub's latest release, which the install script's default downloads,
// is the one init saw or one the co-signer published: an older release
// made the latest again, one with a known flaw say, is an alert, by its
// tag and ID, every run until it's acked.
func TestLatestChecked(t *testing.T) {
	s := newSetup(t, "0.1.0")
	if err := os.Remove(s.c.State.Path); err != nil {
		t.Fatal(err)
	}
	old := s.gh.addRelease("v0.1.0", false, nil)
	now := s.gh.addRelease("v0.2.0", false, nil)
	if err := s.c.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := s.state(t); st.InitLatest != now.ID {
		t.Fatalf("init recorded the latest release %d, want %d", st.InitLatest, now.ID)
	}
	if err := s.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	now.Latest = "false"
	key := "latest:" + foreignKey(old.json())
	for range 2 {
		if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: "+key+": ") {
			t.Fatalf("an older release made the latest: %v", err)
		}
	}
	if err := s.c.Clear(key, false); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err != nil {
		t.Errorf("after ack: %v", err)
	}
	// Its own release, once published, is the latest; an older one of its
	// own made the latest again isn't.
	s.ci(t, "0.3.0")
	for range 2 {
		if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil {
			t.Fatalf("its own release: %v\n%s", err, s.log)
		}
	}
	s.ci(t, "0.3.1")
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.1") == nil {
		t.Fatalf("its next release: %v\n%s", err, s.log)
	}
	s.gh.release("v0.3.1").Latest = "false"
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: latest:"+foreignKey(s.gh.release("v0.3.0").json())+": ") {
		t.Errorf("its own older release made the latest: %v", err)
	}
	// And the latest init saw, made the latest again once it's older than
	// one the co-signer published.
	s.gh.release("v0.3.0").Latest = "false"
	now.Latest = ""
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: latest:"+foreignKey(now.json())+": ") {
		t.Errorf("init's latest made the latest again: %v", err)
	}
}

// A release published after a newer one, as when the old key signs a
// newer release's draft first, isn't made GitHub's latest, so the
// co-signer never moves the latest back itself.
func TestOlderReleaseNotLatest(t *testing.T) {
	s := newSetup(t, "0.2.0")
	old := minisigntest.NewKey()
	oldKey, err := minisign.ParsePublicKey(old.Public())
	if err != nil {
		t.Fatal(err)
	}
	s.c.Release.Legacy = &oldKey
	first, _ := s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); !errors.Is(err, errLegacy) {
		t.Fatalf("0.3.0: %v", err)
	}
	second, _ := s.ci(t, "0.3.1")
	if err := s.c.Run(t.Context()); !errors.Is(err, errLegacy) || s.gh.release("v0.3.1") == nil {
		t.Fatalf("0.3.1: %v\n%s", err, s.log)
	}
	s.gh.put(s.gh.release("v0.3.1"), legacySig, old.Sign(second[sumsName], "devvm 0.3.1"))
	if err := s.c.Run(t.Context()); !errors.Is(err, errLegacy) || s.published(t, "v0.3.1") == nil {
		t.Fatalf("0.3.1 published: %v\n%s", err, s.log)
	}
	s.gh.put(s.gh.release("v0.3.0"), legacySig, old.Sign(first[sumsName], "devvm 0.3.0"))
	if err := s.c.Run(t.Context()); err != nil {
		t.Fatalf("0.3.0 published after 0.3.1: %v\n%s", err, s.log)
	}
	if r := s.published(t, "v0.3.0"); r == nil || r.Latest != "false" {
		t.Errorf("v0.3.0: %+v", r)
	}
}

// A run empties work/ and stage/ in place, never making them again: the
// podman service's unit binds work/ when it starts, so a new folder of
// that name would be one podman can't write.
func TestWorkEmptiedInPlace(t *testing.T) {
	s := newSetup(t, "0.2.0")
	work := s.c.Work
	if err := os.MkdirAll(filepath.Join(work, "old", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(work)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.c.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(work)
	if err != nil || !os.SameFile(before, after) {
		t.Errorf("work/ was made again: %v", err)
	}
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Errorf("work/ kept %v", left)
	}
}

// A folder a build left mode 000, as a process that escaped QEMU can,
// is still emptied, nested ones too, so it can't stop later builds.
func TestEmptyDirUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 folder")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "vm-1", "a")
	if err := os.MkdirAll(filepath.Join(locked, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "b", "disk"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(locked, "b"), locked} {
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := emptyDir(dir); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("kept %v", left)
	}
}

// Init stops reading once it has seen the newest release and base, so
// years of bases never stop it, and records the watermark.
func TestInitPaged(t *testing.T) {
	b := newBaseSetup(t, 0)
	if err := os.Remove(b.c.State.Path); err != nil {
		t.Fatal(err)
	}
	for n := range (maxPages + 1) * perPage {
		b.gh.addRelease("base-"+strconv.Itoa(n+1), false, nil)
	}
	release := b.gh.addRelease("v0.2.0", false, nil)
	newest := b.gh.addRelease("base-2000", false, nil)
	if err := b.c.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := b.state(t); st.Release.Last != "0.2.0" || st.Base.Last != 2000 || st.Watermark != release.ID || st.Base.Watermark != newest.ID {
		t.Errorf("state: last %s, base %d, watermarks %d and %d", st.Release.Last, st.Base.Last, st.Watermark, st.Base.Watermark)
	}
}

// A build writes its files in the state folder, which no container can
// reach, and while it runs none of CI's files is on disk, so nothing that
// escaped a container can have the co-signer copy CI's bytes in place of
// its own build's. A run builds once: the next release CI handed over
// waits for the next run, with no download.
func TestOneBuildPerRun(t *testing.T) {
	s := newSetup(t, "0.2.0")
	files, _ := s.ci(t, "0.3.0")
	_, second := s.ci(t, "0.3.1")
	s.builder.files = built(t, "0.3.0", files)
	s.builder.during = func(out string) {
		if !strings.HasPrefix(out, s.c.Dir+string(filepath.Separator)) {
			t.Errorf("the build's files go in %s, not in the state folder %s", out, s.c.Dir)
		}
		staged, _ := filepath.Glob(filepath.Join(s.c.Dir, "stage", "*", "*.tar.gz"))
		if len(staged) != 0 {
			t.Errorf("CI's files are on disk during the build: %v", staged)
		}
	}
	if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 1 || s.published(t, "v0.3.0") == nil ||
		s.gh.release("v0.3.1") != nil || s.gh.artifactDownloads[second.artifacts[0].ID] != 0 || !strings.Contains(s.log.String(), "next run") {
		t.Fatalf("the first run: %v, %d builds\n%s", err, s.builder.builds, s.log)
	}
	s.builder.files = built(t, "0.3.1", releaseFiles("0.3.1"))
	if err := s.c.Run(t.Context()); err != nil || s.builder.builds != 2 || s.published(t, "v0.3.1") == nil {
		t.Errorf("the next run: %v, %d builds\n%s", err, s.builder.builds, s.log)
	}
}

// Clear refuses a tag of neither kind, and one with nothing to clear.
func TestClear(t *testing.T) {
	s := newSetup(t, "0.2.0")
	for _, tag := range []string{"x", "v1", "base-0"} {
		if err := s.c.Clear(tag, true); err == nil {
			t.Errorf("Clear(%q)", tag)
		}
	}
	if err := s.c.Clear("base-4", false); err == nil {
		t.Error("an ack with no alert")
	}
}
