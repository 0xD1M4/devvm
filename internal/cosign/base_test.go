package cosign

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// fakeBaseBuilder stands in for phase 5's base build: it writes files
// into out, and counts its builds.
type fakeBaseBuilder struct {
	files  map[string][]byte
	err    error
	builds int
}

func (b *fakeBaseBuilder) Build(_ context.Context, _ baseindex.Index, out string) error {
	b.builds++
	if b.err != nil {
		return b.err
	}
	for name, data := range b.files {
		if err := os.WriteFile(filepath.Join(out, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// baseSetup is a setup with base keys, and a base draft's files.
type baseSetup struct {
	*setup
	base    keys
	builder *fakeBaseBuilder
}

// newBaseSetup is a setup whose state's last base is base n of the
// setup's day (serialOf).
func newBaseSetup(t *testing.T, n uint64) *baseSetup {
	t.Helper()
	b := &baseSetup{setup: newSetup(t, "0.2.0"), base: newKeys(t, minisign.Base, "base.yml"), builder: &fakeBaseBuilder{}}
	b.c.Base, b.c.BaseBuilder = &b.base.kind, b.builder
	st := b.state(t)
	st.Base.Last = b.serial(n)
	if err := b.c.State.Save(st); err != nil {
		t.Fatal(err)
	}
	return b
}

// serial is base n's serial at the setup's time, tag its release's tag,
// and key its key in the state.
func (b *baseSetup) serial(n uint64) uint64 { return serialOf(b.c.now(), n) }
func (b *baseSetup) tag(n uint64) string    { return baseindex.Tag(b.serial(n)) }
func (b *baseSetup) key(n uint64) string    { return strconv.FormatUint(b.serial(n), 10) }

// baseFiles is a base's three files, by what's in its root and its
// kernel.
func baseFiles(image, kernel string) map[string][]byte {
	return map[string][]byte{baseName: []byte(image), recordName: []byte("record of " + image), kernelName: []byte(kernel)}
}

// baseIndex is base n's index of files, at the setup's time.
func (b *baseSetup) baseIndex(n uint64, files map[string][]byte) baseindex.Index {
	return indexOf(b.c.now(), n, files)
}

// ci hands base i over with files, as CI's base workflow does: a run on
// main with them, the index and CI's signature as its artifact.
func (b *baseSetup) ci(t *testing.T, i baseindex.Index, files map[string][]byte) []byte {
	t.Helper()
	data, _ := json.Marshal(i)
	a := map[string][]byte{indexName: data, minisign.SigName(indexName, minisign.CI): b.base.ci.Sign(data, minisign.Base.Comment(i.Subject()))}
	for n, d := range files {
		a[n] = d
	}
	b.gh.addRun("base.yml", "main", testCommit, "schedule", "base", a)
	b.builder.files = files
	return data
}

// draft hands base n over with files.
func (b *baseSetup) draft(t *testing.T, n uint64, files map[string][]byte) []byte {
	t.Helper()
	return b.ci(t, b.baseIndex(n, files), files)
}

// published is whether base n is published at the commit CI's run
// built its index on, never as GitHub's latest, with a co-signer
// signature that checks out.
func (b *baseSetup) published(t *testing.T, n uint64) bool {
	t.Helper()
	tag := b.tag(n)
	r := b.gh.release(tag)
	if r == nil || r.Draft {
		return false
	}
	sig := r.file(minisign.SigName(indexName, minisign.Cosign))
	var i baseindex.Index
	if err := json.Unmarshal(r.file(indexName), &i); err != nil {
		t.Fatal(err)
	}
	if err := b.base.kind.Keys.CheckRole(minisign.Cosign, r.file(indexName), sig, i.Subject()); err != nil {
		t.Errorf("%s's co-signer signature: %v", tag, err)
	}
	if r.Latest != "false" || r.Prerelease || r.Target != testCommit || r.Name != "devvm's base "+strconv.FormatUint(i.Serial, 10) {
		t.Errorf("%s: %+v", tag, r)
	}
	return true
}

// A base with new files is rebuilt, signed and published, and its files
// recorded as checked; the next base with the same files, a new serial
// and expiry, is signed without a rebuild.
func TestBaseRebuiltThenResigned(t *testing.T) {
	b := newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	first := b.baseIndex(41, files)
	b.ci(t, first, files)
	if err := b.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v\n%s", err, b.log)
	}
	if !b.published(t, 41) || b.builder.builds != 1 {
		t.Fatalf("base-41: %d builds\n%s", b.builder.builds, b.log)
	}
	st := b.state(t)
	if st.Base.Last != b.serial(41) || st.Base.Checked[sha256Hex(files[kernelName])] != b.serial(41) || !st.Base.Published[b.key(41)] {
		t.Errorf("state: %+v", st.Base)
	}
	if err := b.c.Run(t.Context()); err != nil || b.builder.builds != 1 || len(b.gh.releases) != 1 {
		t.Errorf("a run with nothing new: %v, %d builds", err, b.builder.builds)
	}
	// A re-sign: the same index but for its serial and expiry, its
	// snapshot and every file's release kept, as CI writes one.
	b.c.Now = func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) }
	resign := first
	resign.Serial, resign.Expires = b.serial(42), "2027-01-07"
	b.ci(t, resign, files)
	if err := b.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v\n%s", err, b.log)
	}
	if !b.published(t, 42) || b.builder.builds != 1 || !strings.Contains(b.log.String(), "without a rebuild") {
		t.Errorf("base-42: %d builds\n%s", b.builder.builds, b.log)
	}
	// A new base, then base-41's older files again with a new serial: each
	// is rebuilt, as only the last base signed is re-signed as it is, so
	// files checked once can't come back on their own.
	b.draft(t, 43, baseFiles("image 2", "kernel 2"))
	if err := b.c.Run(t.Context()); err != nil || !b.published(t, 43) {
		t.Fatalf("base-43: %v\n%s", err, b.log)
	}
	b.draft(t, 44, files)
	if err := b.c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v\n%s", err, b.log)
	}
	if !b.published(t, 44) || b.builder.builds != 3 {
		t.Errorf("an older base's files again: %d builds, want 3", b.builder.builds)
	}
	b.c.BaseBuilder = NoBaseBuild{}
	b.draft(t, 45, baseFiles("image 2", "kernel 2"))
	if err := b.c.Run(t.Context()); !errors.Is(err, errNoBaseBuild) || b.published(t, 45) {
		t.Errorf("base-43's files after base-44's, with no rebuild: %v", err)
	}
}

// A base with a file no rebuild has matched isn't signed until the
// co-signer can rebuild bases; one whose rebuild differs is refused with
// a report, and every run says so; an older serial is refused.
func TestBaseRefused(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.c.BaseBuilder = NoBaseBuild{}
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Run(t.Context()); !errors.Is(err, errNoBaseBuild) || b.published(t, 41) {
		t.Errorf("no base build: %v", err)
	}

	b = newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.builder.files = baseFiles("image 1", "kernel 2")
	for range 2 {
		if err := b.c.Run(t.Context()); !errors.Is(err, errMismatch) || !strings.Contains(err.Error(), "retry "+b.tag(41)) || b.published(t, 41) {
			t.Errorf("a mismatch: %v", err)
		}
	}
	if st := b.state(t); len(st.Base.Refused) != 1 || len(st.Base.Checked) != 0 || b.builder.builds != 1 {
		t.Errorf("state: %+v, %d builds", st.Base, b.builder.builds)
	}

	b = newBaseSetup(t, 41)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "replayed") || b.builder.builds != 0 {
		t.Errorf("an older serial: %v", err)
	}

	// A base whose build keeps failing is refused at its third failure, as
	// a release is, and devvm-cosign retry builds it again.
	b = newBaseSetup(t, 40)
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	b.builder.err = errors.New("qemu-aarch64: not found")
	for n := 1; n < maxBuildFailures; n++ {
		if err := b.c.Run(t.Context()); err == nil || errors.Is(err, errBuildFailed) {
			t.Fatalf("failure %d: %v", n, err)
		}
	}
	for range 2 {
		if err := b.c.Run(t.Context()); !errors.Is(err, errBuildFailed) || !strings.Contains(err.Error(), "retry "+b.tag(41)) || b.builder.builds != maxBuildFailures {
			t.Fatalf("refused: %v, %d builds", err, b.builder.builds)
		}
	}
	if err := b.c.Clear(b.tag(41), true); err != nil {
		t.Fatal(err)
	}
	b.builder.err = nil
	if err := b.c.Run(t.Context()); err != nil || !b.published(t, 41) {
		t.Errorf("after retry: %v\n%s", err, b.log)
	}
}

// A base whose CI signature is for another serial, or whose snapshot is
// older than the bound, is refused before anything is built, whether or
// not its files were checked before: an unchanged base can't be kept on
// an old snapshot by re-signing it.
func TestBaseIndexChecked(t *testing.T) {
	b := newBaseSetup(t, 40)
	i := b.baseIndex(41, baseFiles("image 1", "kernel 1"))
	data, _ := json.Marshal(i)
	other := i
	other.Serial = b.serial(42)
	a := map[string][]byte{indexName: data, minisign.SigName(indexName, minisign.CI): b.base.ci.Sign(data, minisign.Base.Comment(other.Subject()))}
	for n, d := range baseFiles("image 1", "kernel 1") {
		a[n] = d
	}
	b.gh.addRun("base.yml", "main", testCommit, "schedule", "base", a)
	if err := b.c.Run(t.Context()); err == nil || b.builder.builds != 0 {
		t.Errorf("another serial's signature: %v", err)
	}

	b = newBaseSetup(t, 40)
	files := baseFiles("image 1", "kernel 1")
	b.draft(t, 41, files)
	if err := b.c.Run(t.Context()); err != nil || !b.published(t, 41) {
		t.Fatalf("base 41: %v", err)
	}
	b.c.Now = func() time.Time { return time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC) }
	stale := b.baseIndex(42, files)
	stale.Snapshot = "20261201T000000Z"
	b.ci(t, stale, files)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "days old") || b.published(t, 42) {
		t.Errorf("a re-signed base on a 61-day snapshot: %v", err)
	}
}

// A base someone else published, newer than the state, is an alert, and a
// base the co-signer signed, however long ago it expired, counts in
// checkBehind.
func TestBasePublishedElsewhere(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.gh.addRelease(b.tag(41), false, nil)
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "ALERT: "+b.tag(41)) {
		t.Errorf("a base someone else published: %v", err)
	}

	b = newBaseSetup(t, 40)
	old := b.baseIndex(41, baseFiles("image 1", "kernel 1"))
	old.Expires = "2025-01-01"
	data, _ := json.Marshal(old)
	sig, err := b.base.cosign.Sign(data, minisign.Base.Comment(old.Subject()))
	if err != nil {
		t.Fatal(err)
	}
	b.gh.addRelease(b.tag(41), false, map[string][]byte{indexName: data, minisign.SigName(indexName, minisign.Cosign): sig})
	if err := b.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "behind") {
		t.Errorf("an expired base the co-signer signed: %v", err)
	}
}

// A base published with its answer lost is checked as published by the
// next run, then recorded; one whose file was swapped as it was
// published is an alert.
func TestBasePublishChecked(t *testing.T) {
	for _, swap := range []bool{false, true} {
		b := newBaseSetup(t, 40)
		b.draft(t, 41, baseFiles("image 1", "kernel 1"))
		b.gh.publishAnswer = http.StatusBadGateway
		if swap {
			b.gh.onPublish = func(r *fakeRelease) { b.gh.put(r, kernelName, []byte("swapped")) }
		}
		if err := b.c.Run(t.Context()); err == nil {
			t.Fatal("Run with the publish's answer lost")
		}
		b.gh.publishAnswer, b.gh.onPublish = 0, nil
		err := b.c.Run(t.Context())
		switch st := b.state(t); {
		case !swap && (err != nil || !st.Base.Published[b.key(41)]):
			t.Errorf("the next run: %v, %+v", err, st.Base)
		case swap && (err == nil || !strings.Contains(err.Error(), "ALERT: "+b.tag(41)) || st.Base.Published[b.key(41)]):
			t.Errorf("a swapped file: %v", err)
		}
	}
}

// Without base keys, bases are left alone.
func TestNoBaseKeys(t *testing.T) {
	b := newBaseSetup(t, 40)
	b.c.Base = nil
	b.draft(t, 41, baseFiles("image 1", "kernel 1"))
	if err := b.c.Run(t.Context()); err != nil || b.builder.builds != 0 || !strings.Contains(b.log.String(), "no base keys") {
		t.Errorf("Run: %v\n%s", err, b.log)
	}
}
