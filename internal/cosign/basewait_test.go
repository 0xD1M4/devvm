package cosign

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
)

// published0 publishes the test base, base 41, whose root is v0.2.1's.
func (b *baseSetup) published0(t *testing.T) {
	t.Helper()
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.run(t)
	if !b.published(t, 41) {
		t.Fatalf("base-41:\n%s", b.log)
	}
}

// A release waits for its base: while the newest base has no root of its
// recipe, by its tag or by the keys its own devvm-basebuild works out at
// that base's snapshot, it isn't published, and the run says why; it is
// once a base has one, or a maintainer runs release-now, or 24 hours
// have gone, then with an alert. A tag with no devvm-basebuild waits for
// nothing. A release that waits downloads CI's artifact once, and its
// roots' keys are worked out once for each base's snapshot, dropped once
// it's published, by the co-signer or by hand, and, when working them out
// fails, worked out again an hour later.
func TestReleaseWaitsForBase(t *testing.T) {
	var run *fakeRun
	newer := func(t *testing.T) *baseSetup {
		t.Helper()
		b := newBaseSetup(t, 40)
		b.published0(t)
		_, run = b.setup.ci(t, "0.3.0")
		b.builder.keysErr = errNoBaseBuild
		return b
	}
	b := newer(t)
	if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") != nil || !strings.Contains(b.log.String(), "waits up to 24 hours") {
		t.Fatalf("waiting: %v\n%s", err, b.log)
	}
	held := b.state(t).Release.Held["0.3.0"]
	if held == 0 {
		t.Fatal("no hold recorded")
	}
	// The next day, still waiting, with no download.
	downloads := b.gh.artifactDownloads[run.artifacts[0].ID]
	b.c.Now = func() time.Time { return time.Unix(held, 0).Add(23 * time.Hour) }
	if err := b.c.Run(t.Context()); b.setup.published(t, "v0.3.0") != nil || b.gh.artifactDownloads[run.artifacts[0].ID] != downloads {
		t.Errorf("23 hours on: published, %v, %d downloads", err, b.gh.artifactDownloads[run.artifacts[0].ID]-downloads)
	}
	b.c.Now = func() time.Time { return time.Unix(held, 0).Add(25 * time.Hour) }
	if err := b.c.Run(t.Context()); b.setup.published(t, "v0.3.0") == nil || err == nil || !strings.Contains(err.Error(), "ALERT: base-wait:0.3.0") {
		t.Errorf("25 hours on: %v\n%s", err, b.log)
	}

	b = newer(t)
	if err := b.c.ReleaseNow("0.3.0"); err != nil {
		t.Fatal(err)
	}
	if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") == nil {
		t.Errorf("release-now: %v\n%s", err, b.log)
	}
	if err := b.c.ReleaseNow("v0.3"); err == nil {
		t.Error("release-now of no version")
	}

	// Its recipe's keys: the test base has arm64's root alone, so a
	// recipe whose amd64 root is missing waits; one whose roots are all
	// there, in a base of both, doesn't.
	b = newer(t)
	b.builder.keysErr, b.builder.keys = nil, map[string]string{"arm64": testRoot, "amd64": testRoot}
	for range 3 {
		if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") != nil {
			t.Errorf("one architecture's root: published, %v", err)
		}
	}
	if b.builder.asked != 1 {
		t.Errorf("the keys at one snapshot were worked out %d times", b.builder.asked)
	}
	// Its draft published by a maintainer: the next run checks it, and its
	// keys go.
	if keys := b.state(t).Release.Keys; len(keys) != 1 {
		t.Fatalf("a held release's keys: %v", keys)
	}
	b.gh.release("v0.3.0").Draft = false
	if err := b.c.Run(t.Context()); err != nil || !b.state(t).Release.Published["0.3.0"] {
		t.Errorf("its draft published by hand: %v\n%s", err, b.log)
	}
	if keys := b.state(t).Release.Keys; len(keys) != 0 {
		t.Errorf("a release published by hand kept its keys: %v", keys)
	}
	// Keys it fails to work out are tried again an hour later, not in
	// every run, and the release still waits.
	b = newer(t)
	b.builder.keysErr = errors.New("podman: the service is gone")
	start := time.Now()
	b.c.Now = func() time.Time { return start }
	for range 3 {
		if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") != nil {
			t.Errorf("keys failing: published, %v", err)
		}
	}
	if b.builder.asked != 1 || !strings.Contains(b.log.String(), "the service is gone (at ") {
		t.Errorf("failing keys worked out %d times in an hour\n%s", b.builder.asked, b.log)
	}
	b.c.Now = func() time.Time { return start.Add(rootKeysRetry) }
	if err := b.c.Run(t.Context()); err != nil || b.builder.asked != 2 {
		t.Errorf("an hour on: %v, asked %d", err, b.builder.asked)
	}
	b = newBaseSetup(t, 40)
	i, files := b.twoRoots(41)
	b.ci(t, i, files)
	b.builder.during = func() {
		if len(b.builder.jobs) == 2 {
			b.builder.built = BaseBuilt{Root: "2b3c4d5e6f70", Kernel: baseindex.Kernel{Key: "8e7d6c5b4a39", Arch: "amd64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1"}}
		}
	}
	b.run(t)
	b.setup.ci(t, "0.3.0")
	b.builder.keys = map[string]string{"arm64": testRoot, "amd64": "2b3c4d5e6f70"}
	if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") == nil {
		t.Errorf("its recipe's roots in the base: %v\n%s", err, b.log)
	}
	// Its keys, worked out while it was held, go once it's published.
	if keys := b.state(t).Release.Keys; b.builder.asked == 0 || len(keys) != 0 {
		t.Errorf("a published release's keys kept: %v, asked %d", keys, b.builder.asked)
	}

	b = newer(t)
	b.builder.keysErr = errNoRecipe
	if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") == nil {
		t.Errorf("a tag with no devvm-basebuild: %v\n%s", err, b.log)
	}
}

// A release named by the newest base's root by its tag is published at
// once; without base keys, no release waits.
func TestReleaseWithItsBase(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	i := b.baseIndex(41, files)
	i.Roots[0].Tag = "v0.3.0"
	b.ci(t, i, files)
	b.run(t)
	b.setup.ci(t, "0.3.0")
	b.builder.keysErr = errors.New("not asked")
	if err := b.c.Run(t.Context()); err != nil || b.setup.published(t, "v0.3.0") == nil {
		t.Errorf("a release in the newest base: %v\n%s", err, b.log)
	}

	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	if err := s.c.Run(t.Context()); err != nil || s.published(t, "v0.3.0") == nil {
		t.Errorf("no base keys: %v", err)
	}
}

// Each run, the timer's and the releases-only one, waits for the state's
// lock while the other holds it, rather than failing at once, as a lock
// taken without waiting does.
func TestRunsWaitForTheLock(t *testing.T) {
	s := newSetup(t, "0.2.0")
	for name, run := range map[string]func(context.Context) error{"run": s.c.Run, "releases": s.c.Releases} {
		var asked []bool
		s.c.Lock = func(wait bool) (func(), error) {
			asked = append(asked, wait)
			if !wait {
				return nil, errors.New("another devvm-cosign run holds the lock")
			}
			return func() {}, nil // the other run let it go
		}
		if err := run(t.Context()); err != nil || !slices.Equal(asked, []bool{true}) {
			t.Errorf("%s: %v, waiting %v", name, err, asked)
		}
	}
}

// A base's build lets the state's lock go while it builds, so a release
// is published meanwhile by a releases-only run; the base is published
// once its build ends and the lock is taken again. When the state's bases
// changed meanwhile, which no other run does, the build doesn't count.
func TestBaseBuildLetsTheLockGo(t *testing.T) {
	b := newBaseSetup(t, 40)
	dir := t.TempDir()
	lock := func(c *Cosigner) {
		c.Lock = func(wait bool) (func(), error) { return LockFile(filepath.Join(dir, "lock"), wait) }
		c.BaseLock = func() (func(), error) { return LockFile(filepath.Join(dir, "base.lock"), false) }
	}
	lock(b.c)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	other := *b.c
	lock(&other)
	during := errors.New("not run")
	b.builder.during = func() {
		// CI hands a release over while the base builds, and a maintainer
		// lets it publish without its base and starts a releases-only run.
		b.setup.ci(t, "0.3.0")
		if err := b.c.ReleaseNow("0.3.0"); err != nil {
			t.Error(err)
		}
		during = other.Releases(t.Context())
	}
	b.run(t)
	if during != nil || b.setup.published(t, "v0.3.0") == nil || !b.published(t, 41) {
		t.Errorf("during the base's build: %v; v0.3.0 published %v\n%s", during, b.setup.published(t, "v0.3.0") != nil, b.log)
	}
	if !b.state(t).Release.Published["0.3.0"] {
		t.Error("the base's run lost the release's record")
	}
	// Another base run, meanwhile, leaves bases to the one that holds the
	// base build's lock.
	unlock, err := b.c.BaseLock()
	if err != nil {
		t.Fatal(err)
	}
	b.draft(t, 42, baseFiles("image 2", "kernel 2"))
	if err := b.c.Run(t.Context()); err != nil || b.published(t, 42) || !strings.Contains(b.log.String(), "left to another run") {
		t.Errorf("a base build running: %v", err)
	}
	unlock()

	// The state's bases changed while the base built: the build doesn't
	// count, and the next run looks again.
	b = newBaseSetup(t, 40)
	lock(b.c)
	b.draft(t, 42, baseFiles("image 2", "kernel 2"))
	b.builder.during = func() {
		st := b.state(t)
		st.Base.Last = b.serial(41)
		if err := b.c.State.Save(st); err != nil {
			t.Error(err)
		}
	}
	if err := b.c.Run(t.Context()); err != nil || b.published(t, 42) || !strings.Contains(b.log.String(), "changed while this base built") {
		t.Errorf("the state moved: %v\n%s", err, b.log)
	}
	// The lock can't be taken again after the build: nothing more of the
	// bases is done, and nothing is saved without it.
	b = newBaseSetup(t, 40)
	lock(b.c)
	b.draft(t, 42, baseFiles("image 2", "kernel 2"))
	takes := 0
	b.c.Lock = func(wait bool) (func(), error) {
		// The run's own take, then the one after the build, which fails.
		if takes++; takes > 1 {
			return nil, errors.New("no lock")
		}
		return LockFile(filepath.Join(dir, "lock"), wait)
	}
	pruned := b.state(t).Base.Pruned
	if err := b.c.Run(t.Context()); !errors.Is(err, errLockLost) || b.published(t, 42) || b.state(t).Base.Pruned != pruned {
		t.Errorf("the lock lost: %v", err)
	}
}
