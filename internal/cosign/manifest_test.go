package cosign

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
)

const (
	sumA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sumB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// ParseSums reads GoReleaser's lines and refuses anything else: a name
// with a folder or a leading dot, a name twice, a short sum, an unended
// line, and more files than a release has.
func TestParseSums(t *testing.T) {
	m, err := ParseSums("0.3.0", []byte(sumA+"  devvm-0.3.0-linux-amd64.tar.gz\n"+sumB+"  install.sh\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Files["install.sh"] != sumB || m.Files["devvm-0.3.0-linux-amd64.tar.gz"] != sumA || m.Subject != "0.3.0" || m.Name != sumsName {
		t.Errorf("ParseSums: %+v", m)
	}
	var many strings.Builder
	for i := range maxFiles + 1 {
		many.WriteString(sumA + "  f" + string(rune('a'+i%26)) + strings.Repeat("x", i) + "\n")
	}
	for name, data := range map[string]string{
		"a folder":         sumA + "  ../install.sh\n",
		"a leading dot":    sumA + "  .install.sh\n",
		"twice":            sumA + "  a\n" + sumB + "  a\n",
		"a short sum":      "abc  a\n",
		"upper case":       strings.ToUpper(sumA) + "  a\n",
		"one space":        sumA + " a\n",
		"no newline":       sumA + "  a",
		"empty":            "",
		"a blank line":     sumA + "  a\n\n",
		"too many files":   many.String(),
		"over the size":    strings.Repeat("x", maxManifest+1),
		"binary mode star": sumA + " *a\n",
		"the co-signer's":  sumA + "  SHA256SUMS.cosign.minisig\n",
		"the old key's":    sumA + "  SHA256SUMS.minisig\n",
		"itself":           sumA + "  SHA256SUMS\n",
	} {
		if _, err := ParseSums("0.3.0", []byte(data)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The test base's root and kernel bundle, on arm64, and their files'
// names.
const (
	testRoot   = "1a2b3c4d5e6f"
	testBundle = "9f8e7d6c5b4a"
	baseName   = "base-" + testRoot + "-arm64.tar.gz"
	recordName = "record-" + testRoot + "-arm64.tar.gz"
	kernelName = "kernel-" + testBundle + "-arm64.tar.gz"
)

// serialOf is a test's base n's serial at now: n seconds after now's
// midnight, UTC, as CI writes the time it wrote the index.
func serialOf(now time.Time, n uint64) uint64 {
	s, _ := strconv.ParseUint(now.UTC().Truncate(24*time.Hour).Format("20060102150405"), 10, 64)
	return s + n
}

// index is a good base index at now, base 41 of today's snapshot, for a
// test to change.
func index(now time.Time) baseindex.Index {
	return indexOf(now, 41, map[string][]byte{baseName: []byte("base"), recordName: []byte("record"), kernelName: []byte("kernel")})
}

// indexOf is the index of base n at now, a root and its kernel bundle,
// each file's SHA-256 and size those of files' by its name, every file in
// its own release.
func indexOf(now time.Time, n uint64, files map[string][]byte) baseindex.Index {
	serial := serialOf(now, n)
	tag := baseindex.Tag(serial)
	file := func(role, name string) baseindex.File {
		// A real published file's contents, as baseindex reads them; a
		// stand-in's, its bytes as one file inside.
		inner, err := baseindex.ReadContents(bytes.NewReader(files[name]), name, modulesFull)
		if err != nil {
			inner = []baseindex.Inner{{Name: "inner", SHA256: sha256Hex(files[name]), Size: int64(len(files[name]))}}
		}
		return baseindex.File{
			Role: role, Name: name, Tag: tag, SHA256: sha256Hex(files[name]), Size: int64(len(files[name])), Contents: inner,
		}
	}
	return baseindex.Index{
		Format: 1, Serial: serial, Expires: now.Add(30 * 24 * time.Hour).Format(time.DateOnly),
		Snapshot: now.UTC().Truncate(24 * time.Hour).Format("20060102T150405Z"),
		Roots: []baseindex.Root{{
			// The root's release's commit, which isn't the commit of main
			// that CI's run wrote the index on: the base's release is made
			// at that one.
			Key: testRoot, Arch: "arm64", Kernel: testBundle, Tag: "v0.2.1", Commit: strings.Repeat("c", 40),
			Files: []baseindex.File{file(baseindex.RoleBase, baseName), file(baseindex.RoleRecord, recordName)},
		}},
		Kernels: []baseindex.Kernel{{
			Key: testBundle, Arch: "arm64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
			Files: []baseindex.File{file(baseindex.RoleKernel, kernelName)},
		}},
	}
}

func indexJSON(t *testing.T, i baseindex.Index) []byte {
	t.Helper()
	b, _ := json.Marshal(i)
	return b
}

// maxSnapshotAge is the tests' bound on a base's snapshot, the config's
// default.
const maxSnapshotAge = 60 * 24 * time.Hour

// ParseIndex takes a good index, whose subject names its format, serial
// and expiry and whose manifest lists every root's and kernel's file, and
// refuses one whose form baseindex refuses, one of another format, and
// one out of date by the co-signer's own clock, with no tolerance:
// expired, its serial over an hour ahead, its snapshot too old or ahead.
func TestParseIndex(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	i, m, err := ParseIndex(indexJSON(t, index(now)), now, maxSnapshotAge)
	if err != nil {
		t.Fatal(err)
	}
	if m.Subject != "1 20261201000041 2026-12-31" || i.Subject() != m.Subject || len(m.Files) != 3 ||
		m.Files[kernelName] != sha256Hex([]byte("kernel")) || m.Files[recordName] != sha256Hex([]byte("record")) || m.Name != indexName {
		t.Errorf("ParseIndex: %+v %+v", i, m)
	}
	// The expiry is the last day the index is taken, in UTC, and a
	// snapshot up to the bound old is taken.
	for name, change := range map[string]func(*baseindex.Index){
		"expiring today":       func(i *baseindex.Index) { i.Expires = now.Format(time.DateOnly) },
		"a 60-day snapshot":    func(i *baseindex.Index) { i.Snapshot = "20261002T120000Z" },
		"a serial an hour on":  func(i *baseindex.Index) { i.Serial = 20261201130000 },
		"a snapshot of a time": func(i *baseindex.Index) { i.Snapshot = "20261201T000041Z" },
	} {
		good := index(now)
		change(&good)
		if _, _, err := ParseIndex(indexJSON(t, good), now, maxSnapshotAge); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*baseindex.Index){
		"expired":                     func(i *baseindex.Index) { i.Expires = now.AddDate(0, 0, -1).Format(time.DateOnly) },
		"a 61-day snapshot":           func(i *baseindex.Index) { i.Snapshot = "20261001T115959Z" },
		"a snapshot ahead":            func(i *baseindex.Index) { i.Serial, i.Snapshot = 20261201125959, "20261201T120001Z" },
		"32 days ahead":               func(i *baseindex.Index) { i.Expires = now.Add(32 * 24 * time.Hour).Format(time.DateOnly) },
		"a serial over an hour ahead": func(i *baseindex.Index) { i.Serial = 20261201130001 },
		"a counter's serial":          func(i *baseindex.Index) { i.Serial = 41 },
		"no format":                   func(i *baseindex.Index) { i.Format = 0 },
		"format 2":                    func(i *baseindex.Index) { i.Format = 2 },
		"no roots":                    func(i *baseindex.Index) { i.Roots, i.Kernels = nil, nil },
		"a file twice":                func(i *baseindex.Index) { i.Roots[0].Files[1] = i.Roots[0].Files[0] },
		"another key's file":          func(i *baseindex.Index) { i.Roots[0].Files[0].Name = "base-abcdefabcdef-arm64.tar.gz" },
		"the index":                   func(i *baseindex.Index) { i.Roots[0].Files[0].Name = indexName },
	} {
		bad := index(now)
		change(&bad)
		if _, _, err := ParseIndex(indexJSON(t, bad), now, maxSnapshotAge); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	good := string(indexJSON(t, index(now)))
	for name, data := range map[string]string{
		"an unknown field": strings.Replace(good, `{"format":1`, `{"format":1,"min_devvm":"0.3.0"`, 1),
		"two values":       good + good,
		"not JSON":         "{",
		"over the size":    strings.Repeat(" ", maxManifest+1),
	} {
		if _, _, err := ParseIndex([]byte(data), now, maxSnapshotAge); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// indexSubject reads the subject of an index whatever its times, so an
// expired base signed by the co-signer still counts as signed (checkBehind),
// and only of an index that's otherwise good.
func TestIndexSubject(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	old := index(now.AddDate(-1, 0, 0))
	old.Snapshot = "20251101T000000Z"
	if got := indexSubject(indexJSON(t, old)); got != old.Subject() {
		t.Errorf("an expired index's subject: %q, want %q", got, old.Subject())
	}
	old.Serial = 0
	if got := indexSubject(indexJSON(t, old)); got != "" {
		t.Errorf("an index with no serial: %q", got)
	}
}

// Versions order as publish.sh orders them, and only release.sh's forms
// parse.
func TestVersions(t *testing.T) {
	order := []string{"0.2.0-alpha.1", "0.2.0-beta.1", "0.2.0-rc.1", "0.2.0-rc.2", "0.2.0-rc.10", "0.2.0", "0.2.1", "0.10.0", "1.0.0"}
	for i, a := range order {
		va, err := parseVersion(a)
		if err != nil {
			t.Fatal(err)
		}
		for j, b := range order {
			vb, err := parseVersion(b)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := va.compare(vb), cmpInt(i, j); got != want {
				t.Errorf("compare(%s, %s) = %d, want %d", a, b, got, want)
			}
		}
	}
	for _, bad := range []string{"", "v1.0.0", "1.0", "01.0.0", "1.0.0-RC.1", "1.0.0-rc", "1.0.0-rc.01", "1.0.0+x", "1234567890.0.0", "1.0.0\n"} {
		if _, err := parseVersion(bad); err == nil {
			t.Errorf("parseVersion(%q): no error", bad)
		}
	}
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// FuzzParseSums: no input panics, and every file it lists is a plain name
// with a SHA-256.
func FuzzParseSums(f *testing.F) {
	f.Add([]byte(sumA + "  install.sh\n"))
	f.Add([]byte(sumA + "  ../x\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := ParseSums("0.3.0", data)
		if err != nil {
			return
		}
		for name, sum := range m.Files {
			if !fileName.MatchString(name) || !hexSum.MatchString(sum) || strings.Contains(name, "/") {
				t.Fatalf("listed %q %q", name, sum)
			}
		}
	})
}

// FuzzParseIndex: no input panics, and an index it takes has a subject
// that names its own serial and expiry, and a manifest of every file it
// lists, each a name a manifest may list, with a SHA-256.
func FuzzParseIndex(f *testing.F) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	b, _ := json.Marshal(index(now))
	f.Add(b)
	f.Add([]byte(`{"format":1}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		i, m, err := ParseIndex(data, now, maxSnapshotAge)
		if err != nil {
			return
		}
		if m.Subject != i.Subject() || i.Serial == 0 || len(m.Files) != len(i.Files()) {
			t.Fatalf("took %q as %+v", data, i)
		}
		for name, sum := range m.Files {
			if !fileName.MatchString(name) || reserved(name) || !hexSum.MatchString(sum) {
				t.Fatalf("listed %q %q", name, sum)
			}
		}
	})
}
