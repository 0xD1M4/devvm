package baseindex

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	sumA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sumB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	commit = "0123456789abcdef0123456789abcdef01234567"
)

// file is a published file of role for the entry key on arch, in tag.
func file(role, key, arch, tag string) File {
	f := File{Role: role, Name: FileName(role, key, arch), Tag: tag, SHA256: sumA, Size: 100}
	switch role {
	case RoleBase:
		f.Contents = []Inner{{Name: "root.erofs", SHA256: sumB, Size: 300}, {Name: "template.raw", SHA256: sumA, Size: 4 << 30}}
	case RoleModulesFull:
		f.Contents = []Inner{{Name: "modules-full.erofs", SHA256: sumB, Size: 250}}
	default:
		f.Contents = []Inner{{Name: "a", SHA256: sumB, Size: 0}}
	}
	return f
}

// good is a good index on 2026-12-09: a root and its kernel on each
// architecture, the amd64 ones in an earlier release.
func good() Index {
	tag, old := "base-20261209031700", "base-20261207031700"
	return Index{
		Format: 1, Serial: 20261209031700, Expires: "2027-01-08", Snapshot: "20261209T000000Z",
		Roots: []Root{
			{
				Key: "1a2b3c4d5e6f", Arch: "arm64", Kernel: "9f8e7d6c5b4a", Tag: "v0.2.1", Commit: commit,
				Files: []File{file(RoleBase, "1a2b3c4d5e6f", "arm64", tag), file(RoleRecord, "1a2b3c4d5e6f", "arm64", tag)},
			},
			{
				Key: "1a2b3c4d5e6f", Arch: "amd64", Kernel: "0123456789ab", Tag: "v0.2.1", Commit: commit,
				Files: []File{file(RoleBase, "1a2b3c4d5e6f", "amd64", old), file(RoleRecord, "1a2b3c4d5e6f", "amd64", old)},
			},
		},
		Kernels: []Kernel{
			{
				Key: "9f8e7d6c5b4a", Arch: "arm64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
				Files: []File{file(RoleKernel, "9f8e7d6c5b4a", "arm64", tag), file(RoleModulesFull, "9f8e7d6c5b4a", "arm64", tag)},
			},
			{
				Key: "0123456789ab", Arch: "amd64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
				Files: []File{file(RoleKernel, "0123456789ab", "amd64", old)},
			},
		},
	}
}

// encode is i's JSON.
func encode(i Index) []byte {
	data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
	return data
}

// Parse takes a good index, as JSON would carry it, with its subject the
// format, serial and expiry, and its files each named for its role, its
// entry's key and its architecture.
func TestParse(t *testing.T) {
	i, err := Parse(encode(good()))
	if err != nil {
		t.Fatal(err)
	}
	if i.Subject() != "1 20261209031700 2027-01-08" || len(i.Files()) != 7 || i.Roots[1].Files[0].Name != "base-1a2b3c4d5e6f-amd64.tar.gz" {
		t.Errorf("Parse: %+v, subject %q, %d files", i, i.Subject(), len(i.Files()))
	}
	for name, change := range map[string]func(*Index){
		"no modules-full":       func(i *Index) { i.Kernels[0].Files = i.Kernels[0].Files[:1] },
		"a root alone":          func(i *Index) { i.Roots, i.Kernels = i.Roots[:1], i.Kernels[:1] },
		"one kernel, two roots": func(i *Index) { i.Roots[1], i.Kernels = withKey(i.Roots[0], "abcdefabcdef"), i.Kernels[:1] },
		"an empty inner file":   func(i *Index) { i.Roots[0].Files[1].Contents[0].Size = 0 },
	} {
		ok := good()
		change(&ok)
		if _, err := Parse(encode(ok)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// withKey is r under another key, its files named for it.
func withKey(r Root, key string) Root {
	r.Key = key
	r.Files = []File{file(RoleBase, key, r.Arch, r.Files[0].Tag), file(RoleRecord, key, r.Arch, r.Files[1].Tag)}
	return r
}

// Parse refuses whatever isn't format 1's form: every field checked,
// every name made of its role, key and architecture, every tag a base's
// release no newer than the index's own, each entry and file once, and
// the bounds on files and their contents.
func TestParseRefuses(t *testing.T) {
	for name, change := range map[string]func(*Index){
		"no serial":                   func(i *Index) { i.Serial = 0 },
		"a counter's serial":          func(i *Index) { i.Serial = 41 },
		"a serial that isn't a time":  func(i *Index) { i.Serial = 20261309031700 },
		"a serial with seconds 60":    func(i *Index) { i.Serial = 20261209031760 },
		"a bad expiry":                func(i *Index) { i.Expires = "soon" },
		"an expiry with a time":       func(i *Index) { i.Expires = "2027-01-08T00:00:00Z" },
		"a bad snapshot":              func(i *Index) { i.Snapshot = "2026-12-09" },
		"no snapshot":                 func(i *Index) { i.Snapshot = "" },
		"a snapshot after the serial": func(i *Index) { i.Snapshot = "20261209T040000Z" },
		"no roots":                    func(i *Index) { i.Roots, i.Kernels = nil, nil },
		"a root's bad key":            func(i *Index) { i.Roots[0].Key = "1A2B3C4D5E6F" },
		"a short key":                 func(i *Index) { i.Roots[0].Key = "1a2b" },
		"a bad arch":                  func(i *Index) { i.Roots[0].Arch = "riscv64" },
		"no release tag":              func(i *Index) { i.Roots[0].Tag = "" },
		"a release tag that isn't":    func(i *Index) { i.Roots[0].Tag = "main" },
		"a short commit":              func(i *Index) { i.Roots[0].Commit = "0123abc" },
		"a root twice":                func(i *Index) { i.Roots[1] = i.Roots[0] },
		"a root with no kernel":       func(i *Index) { i.Roots[0].Kernel = "abcabcabcabc" },
		"a kernel of the other arch":  func(i *Index) { i.Roots[0].Kernel = "0123456789ab" },
		"a kernel no root names":      func(i *Index) { i.Roots = i.Roots[:1] },
		"a kernel twice":              func(i *Index) { i.Kernels = append(i.Kernels, i.Kernels[0]) },
		"a kernel's bad key":          func(i *Index) { i.Kernels[0].Key = "x" },
		"no package version":          func(i *Index) { i.Kernels[0].PackageVersion = "" },
		"a newline in a version":      func(i *Index) { i.Kernels[0].PackageVersion = "7.0.0-44.44\nfile x" },
		"a space in busybox":          func(i *Index) { i.Kernels[0].Busybox = "1 2" },
		"no release":                  func(i *Index) { i.Kernels[0].Release = "" },
		"a root with no record":       func(i *Index) { i.Roots[0].Files = i.Roots[0].Files[:1] },
		"a root with two bases":       func(i *Index) { i.Roots[0].Files[1] = i.Roots[0].Files[0] },
		"a kernel's role on a root": func(i *Index) {
			i.Roots[0].Files[1] = file(RoleKernel, "1a2b3c4d5e6f", "arm64", i.Roots[0].Files[1].Tag)
		},
		"a root's role on a kernel": func(i *Index) {
			i.Kernels[0].Files[1] = file(RoleRecord, "9f8e7d6c5b4a", "arm64", i.Kernels[0].Files[1].Tag)
		},
		"a kernel with no kernel":      func(i *Index) { i.Kernels[0].Files = i.Kernels[0].Files[1:] },
		"an unknown role":              func(i *Index) { i.Roots[0].Files[1].Role = "initrd" },
		"another key's name":           func(i *Index) { i.Roots[0].Files[0].Name = FileName(RoleBase, "abcdefabcdef", "arm64") },
		"the other arch's name":        func(i *Index) { i.Roots[0].Files[0].Name = FileName(RoleBase, "1a2b3c4d5e6f", "amd64") },
		"a folder in a name":           func(i *Index) { i.Roots[0].Files[0].Name = "../" + i.Roots[0].Files[0].Name },
		"the index's name":             func(i *Index) { i.Roots[0].Files[0].Name = Name },
		"one name twice":               func(i *Index) { i.Roots[1].Files[0].Name = i.Roots[0].Files[0].Name },
		"no tag":                       func(i *Index) { i.Roots[0].Files[0].Tag = "" },
		"a release's tag":              func(i *Index) { i.Roots[0].Files[0].Tag = "v0.2.1" },
		"a tag after the index's":      func(i *Index) { i.Roots[0].Files[0].Tag = "base-20261209031701" },
		"a tag with a zero":            func(i *Index) { i.Roots[0].Files[0].Tag = "base-020261209031700" },
		"a bad sha":                    func(i *Index) { i.Roots[0].Files[0].SHA256 = strings.ToUpper(sumA) },
		"an empty file":                func(i *Index) { i.Roots[0].Files[0].Size = 0 },
		"a file over its bound":        func(i *Index) { i.Roots[0].Files[0].Size = MaxFileSize + 1 },
		"no contents":                  func(i *Index) { i.Roots[0].Files[0].Contents = nil },
		"an inner folder":              func(i *Index) { i.Roots[0].Files[0].Contents[0].Name = "a/root.erofs" },
		"an inner dot":                 func(i *Index) { i.Roots[0].Files[0].Contents[0].Name = ".." },
		"an inner file twice":          func(i *Index) { i.Roots[0].Files[0].Contents[1].Name = "root.erofs" },
		"an inner bad sha":             func(i *Index) { i.Roots[0].Files[0].Contents[0].SHA256 = "x" },
		"an inner negative size":       func(i *Index) { i.Roots[0].Files[0].Contents[0].Size = -1 },
		"an inner file over its bound": func(i *Index) { i.Roots[0].Files[0].Contents[0].Size = MaxInnerSize + 1 },
		"too many inner files": func(i *Index) {
			for n := range MaxContents {
				i.Roots[0].Files[1].Contents = append(i.Roots[0].Files[1].Contents, Inner{Name: fmt.Sprint("f", n), SHA256: sumA, Size: 1})
			}
		},
		"too many files": func(i *Index) {
			for n := len(i.Files()); n <= MaxFiles; n += 2 {
				i.Roots = append(i.Roots, withKey(i.Roots[0], fmt.Sprintf("%012x", n)))
			}
		},
	} {
		bad := good()
		change(&bad)
		if _, err := Parse(encode(bad)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	data := string(encode(good()))
	for name, raw := range map[string]string{
		"an unknown field":         strings.Replace(data, `{"format":1`, `{"format":1,"min_devvm":"0.2.1"`, 1),
		"an unknown file field":    strings.Replace(data, `"role":"base"`, `"role":"base","url":"https://x"`, 1),
		"two values":               data + data,
		"a value after it":         data + " 1",
		"not JSON":                 "{",
		"null":                     "null",
		"over the size":            `{"format":1}` + strings.Repeat(" ", MaxSize),
		"a serial as a string":     strings.Replace(data, `"serial":20261209031700`, `"serial":"20261209031700"`, 1),
		"a fractional serial":      strings.Replace(data, `"serial":20261209031700`, `"serial":20261209031700.5`, 1),
		"a key twice in an object": strings.Replace(data, `{"format":1`, `{"format":1,"format":1`, 1),
		"a key twice in two cases": strings.Replace(data, `{"format":1`, `{"format":1,"Serial":20261209031600`, 1),
		"a key in another case":    strings.Replace(data, `"expires":`, `"Expires":`, 1),
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The format is read before anything else, so an index of a format this
// devvm doesn't know is ErrFormat, whatever else it holds, and not a
// broken index; an index with no format, or one that isn't a number, is
// broken.
func TestFormat(t *testing.T) {
	for raw, want := range map[string]int{
		`{"format":1,"serial":1}`:           1,
		`{"format":2,"roots":{"new":true}}`: 2,
		`{"serial":1,"format":3}`:           3,
	} {
		if got, err := ReadFormat([]byte(raw)); err != nil || got != want {
			t.Errorf("ReadFormat(%s) = %d, %v, want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{`{}`, `{"format":"1"}`, `{"format":0}`, `{"format":-1}`, `{"format":1.5}`, `[1]`, `x`, `{"format":1}{"format":2}`} {
		if got, err := ReadFormat([]byte(raw)); err == nil {
			t.Errorf("ReadFormat(%s) = %d", raw, got)
		}
	}
	if _, err := Parse([]byte(`{"format":2,"roots":{"new":true}}`)); !errors.Is(err, ErrFormat) {
		t.Errorf("a format 2 index: %v, want ErrFormat", err)
	}
	if _, err := Parse([]byte(`{"serial":1}`)); err == nil || errors.Is(err, ErrFormat) {
		t.Errorf("no format: %v, want a broken index", err)
	}
}

// Check takes an index in date at now: its expiry no earlier than today
// and at most 31 days after its serial, its serial no more than an hour
// ahead, and its snapshot at most maxAge old and not ahead, the expiry's
// and the snapshot's bounds loosened by skew, this machine's tolerance.
func TestCheck(t *testing.T) {
	const maxAge = 60 * 24 * time.Hour
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		change func(*Index)
		at     time.Time
		skew   time.Duration
		ok     bool
	}{
		{"in date", func(*Index) {}, now, 0, true},
		{"expiring today", func(i *Index) { i.Expires = "2026-12-09" }, now, 0, true},
		{"expired", expiring("2026-12-08"), now, 0, false},
		{"expired at midnight", expiring("2026-12-08"), time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), 0, false},
		{"expired, inside the skew", expiring("2026-12-08"), time.Date(2026, 12, 9, 0, 59, 0, 0, time.UTC), time.Hour, true},
		{"expired, past the skew", expiring("2026-12-08"), time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC), time.Hour, false},
		{"31 days after the serial", func(i *Index) { i.Expires = "2027-01-09" }, now, 0, true},
		{"32 days after the serial", func(i *Index) { i.Expires = "2027-01-10" }, now, 0, false},
		{"32 days after an old serial", expiring("2027-01-02"), now, 0, false},
		{"31 days after an old serial", expiring("2027-01-01"), now, 0, true},
		{"a serial an hour ahead", func(i *Index) { i.Serial = 20261209130000 }, now, 0, true},
		{"a serial over an hour ahead", func(i *Index) { i.Serial = 20261209130001 }, now, 0, false},
		{"a serial a day ahead, whatever the skew", func(i *Index) { i.Serial = 20261210120000 }, now, time.Hour, false},
		{"a 60-day snapshot", func(i *Index) { i.Snapshot = "20261010T120000Z" }, now, 0, true},
		{"a 61-day snapshot", func(i *Index) { i.Snapshot = "20261009T115959Z" }, now, 0, false},
		{"a 60-day snapshot and 59 minutes", func(i *Index) { i.Snapshot = "20261010T110100Z" }, now, time.Hour, true},
		{"a 60-day snapshot and 61 minutes", func(i *Index) { i.Snapshot = "20261010T105900Z" }, now, time.Hour, false},
		{"a snapshot ahead", func(i *Index) { i.Serial, i.Snapshot = 20261209125959, "20261209T120001Z" }, now, 0, false},
		{"a snapshot ahead, inside the skew", func(i *Index) { i.Serial, i.Snapshot = 20261209125959, "20261209T125900Z" }, now, time.Hour, true},
		{"a clock a day behind", func(*Index) {}, now.Add(-24 * time.Hour), time.Hour, false},
		// A serial a quarter of an hour ahead, its expiry 31 days after it
		// but over 31 days after the clock: the co-signer's clock, with no
		// tolerance, refuses it, and devvm's, with an hour, takes it.
		{"over 31 days after the clock, with none", func(i *Index) { signed(i, 20261210001500, "20261209T000000Z", "2027-01-10") }, time.Date(2026, 12, 9, 23, 50, 0, 0, time.UTC), 0, false},
		{"over 31 days after the clock, with an hour", func(i *Index) { signed(i, 20261210001500, "20261209T000000Z", "2027-01-10") }, time.Date(2026, 12, 9, 23, 50, 0, 0, time.UTC), time.Hour, true},
		{"a clock a day ahead, past the expiry", func(i *Index) { i.Expires = "2026-12-09" }, now.Add(24 * time.Hour), time.Hour, false},
	} {
		i := good()
		tc.change(&i)
		if _, err := Parse(encode(i)); err != nil {
			t.Fatalf("%s: the index doesn't parse: %v", tc.name, err)
		}
		if err := i.Check(tc.at, maxAge, tc.skew); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

// expiring is an index signed on 1 December that expires on day, so only
// its expiry decides a check at the tests' times.
func expiring(day string) func(*Index) {
	return func(i *Index) { signed(i, 20261201000000, "20261201T000000Z", day) }
}

// signed makes i the index of serial, snapshot and expires, every file in
// its own release.
func signed(i *Index, serial uint64, snapshot, expires string) {
	i.Serial, i.Snapshot, i.Expires = serial, snapshot, expires
	for _, fs := range [][]File{i.Roots[0].Files, i.Roots[1].Files, i.Kernels[0].Files, i.Kernels[1].Files} {
		for n := range fs {
			fs[n].Tag = Tag(serial)
		}
	}
}

// Shape is what two indexes of one unchanged base share: everything but
// the serial and the expiry.
func TestShape(t *testing.T) {
	a, b := good(), good()
	b.Serial, b.Expires = 20261210031700, "2027-01-09"
	if a.Shape() != b.Shape() {
		t.Error("a new serial and expiry changed the shape")
	}
	for name, change := range map[string]func(*Index){
		"the snapshot":  func(i *Index) { i.Snapshot = "20261208T000000Z" },
		"a file's tag":  func(i *Index) { i.Roots[0].Files[0].Tag = "base-20261208031700" },
		"a file's sum":  func(i *Index) { i.Kernels[1].Files[0].SHA256 = sumB },
		"a root less":   func(i *Index) { i.Roots = i.Roots[:1] },
		"a root's tag":  func(i *Index) { i.Roots[0].Tag = "v0.2.2" },
		"an inner size": func(i *Index) { i.Roots[0].Files[0].Contents[0].Size++ },
	} {
		c := good()
		change(&c)
		if c.Shape() == a.Shape() {
			t.Errorf("%s: the same shape", name)
		}
	}
}

// Entry finds the root of a key on an architecture, and the kernel it
// names, and nothing for another key or architecture.
func TestEntry(t *testing.T) {
	i := good()
	r, k, ok := i.Entry("1a2b3c4d5e6f", "amd64")
	if !ok || r.Arch != "amd64" || k.Key != "0123456789ab" || k.Arch != "amd64" {
		t.Errorf("Entry: %+v %+v %v", r, k, ok)
	}
	for _, q := range [][2]string{{"1a2b3c4d5e6e", "amd64"}, {"1a2b3c4d5e6f", "riscv64"}, {"9f8e7d6c5b4a", "arm64"}, {"", ""}} {
		if r, _, ok := i.Entry(q[0], q[1]); ok {
			t.Errorf("Entry(%q, %q) = %+v", q[0], q[1], r)
		}
	}
	// Its files by role, none for a role it lacks.
	if f := FileOf(r.Files, RoleRecord); f.Role != RoleRecord || f.Name == "" {
		t.Errorf("FileOf record: %+v", f)
	}
	if f := FileOf(r.Files, RoleKernel); f.Name != "" {
		t.Errorf("FileOf kernel on a root: %+v", f)
	}
}

// A published file's contents are each file inside it, in order, with
// its SHA-256 and size: a tar in gzip's, or a gzip's one file, named as
// asked; a folder, a link, a name an index can't give or too many files
// are refused.
func TestReadContents(t *testing.T) {
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	tgz := func(hs ...tar.Header) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		tw := tar.NewWriter(zw)
		for _, h := range hs {
			data := strings.Repeat("x", int(h.Size))
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	reg := func(name string, size int64) tar.Header {
		return tar.Header{Name: name, Size: size, Mode: 0o444, Typeflag: tar.TypeReg}
	}
	got, err := ReadContents(bytes.NewReader(tgz(reg("root.erofs", 3), reg("template.raw", 5))), "base-x.tar.gz", "")
	want := []Inner{{Name: "root.erofs", SHA256: sum("xxx"), Size: 3}, {Name: "template.raw", SHA256: sum("xxxxx"), Size: 5}}
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("a tar: %v, %v", got, err)
	}
	var one bytes.Buffer
	zw := gzip.NewWriter(&one)
	_, _ = zw.Write([]byte("modules"))
	_ = zw.Close()
	got, err = ReadContents(bytes.NewReader(one.Bytes()), "modules-full-x.erofs.gz", "modules-full.erofs")
	if err != nil || len(got) != 1 || got[0] != (Inner{Name: "modules-full.erofs", SHA256: sum("modules"), Size: 7}) {
		t.Errorf("one file: %v, %v", got, err)
	}
	many := make([]tar.Header, MaxContents+1)
	for i := range many {
		many[i] = reg(fmt.Sprintf("f%d", i), 0)
	}
	if _, _, err := hashUpTo(strings.NewReader("12345"), 4); err == nil {
		t.Error("a file past its bound hashed")
	}
	if _, err := ReadContents(bytes.NewReader([]byte("plain")), "modules-full-x.erofs.gz", "m"); err == nil {
		t.Error("one file that isn't gzip read")
	}
	if _, err := ReadContents(bytes.NewReader(one.Bytes()[:len(one.Bytes())-6]), "modules-full-x.erofs.gz", "m"); err == nil {
		t.Error("one file cut short read")
	}
	for name, data := range map[string][]byte{
		"a folder":     tgz(tar.Header{Name: "d/", Mode: 0o755, Typeflag: tar.TypeDir}),
		"a link":       tgz(tar.Header{Name: "l", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink}),
		"a path":       tgz(reg("../x", 1)),
		"a dot file":   tgz(reg(".x", 1)),
		"too many":     tgz(many...),
		"not gzip":     []byte("plain"),
		"a cut stream": tgz(reg("root.erofs", 3))[:20],
	} {
		if _, err := ReadContents(bytes.NewReader(data), "base-x.tar.gz", ""); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

// A bundle.txt is read whole, as bundle.sh writes it, and anything else
// is refused, saying why.
func TestParseBundleRecord(t *testing.T) {
	const good = "key 9f8e7d6c5b4a\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\n" +
		"snapshot 20261201T000000Z\nbusybox-static 1:1.37.0-6ubuntu1\ndeb linux-image 7.0.0-44.44 " + sumA + "\n"
	rec, err := ParseBundleRecord([]byte(good))
	if err != nil || rec.Key != "9f8e7d6c5b4a" || rec.PackageVersion != "7.0.0-44.44" || rec.Arch != "arm64" || rec.Busybox != "1:1.37.0-6ubuntu1" ||
		len(rec.Debs) != 1 || rec.Debs[0] != (BundleDeb{"linux-image", "7.0.0-44.44", sumA}) || rec.ABI() != "7.0.0-44" {
		t.Fatalf("%+v, %v", rec, err)
	}
	if (BundleRecord{Release: "x"}).ABI() != "" || !IsKey("9f8e7d6c5b4a") || IsKey("x") || !IsBundleWord("1:1.0") || IsBundleWord("a b") {
		t.Error("ABI, IsKey or IsBundleWord")
	}
	for name, data := range map[string]string{
		"too long":          strings.Repeat("x", MaxBundleRecord+1),
		"a blank line":      good + "\n",
		"an odd word":       strings.Replace(good, "arch arm64", "arch arm$64", 1),
		"a line twice":      good + "arch amd64\n",
		"a short deb":       good + "deb x 1\n",
		"an unknown line":   good + "colour blue\n",
		"two words":         strings.Replace(good, "arch arm64", "arch arm 64", 1),
		"not a kernel":      strings.Replace(good, "7.0.0-44-generic", "7.0.0-44-lowlatency", 1),
		"another version":   strings.Replace(good, "package-version 7.0.0-44.44", "package-version 7.0.0-45.45", 1),
		"a key that is not": strings.Replace(good, "9f8e7d6c5b4a", "9f8e", 1),
	} {
		if _, err := ParseBundleRecord([]byte(data)); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

// A base's release's tag is base-<serial>, written and read back, and
// nothing else reads as one.
func TestTag(t *testing.T) {
	if got := Tag(20261209031700); got != "base-20261209031700" {
		t.Errorf("Tag = %q", got)
	}
	for tag, want := range map[string]uint64{
		"base-1": 1, "base-41": 41, "base-20261209031700": 20261209031700,
		"base-0": 0, "base-01": 0, "base-": 0, "base-1a": 0, "v1.0.0": 0, "base-+1": 0, "base--1": 0,
		"base-99999999999999999999": 0, "Base-1": 0, "base-1\n": 0, "\tbase-1": 0,
	} {
		got, ok := ParseTag(tag)
		if got != want || ok != (want != 0) {
			t.Errorf("ParseTag(%q) = %d, %v", tag, got, ok)
		}
	}
}

// FuzzParse: no input panics; an index it takes reads back as the same
// index, its subject names its own format, serial and expiry, every file
// is named for its role, its entry's key and architecture, and every
// root's kernel is there.
func FuzzParse(f *testing.F) {
	f.Add(encode(good()))
	f.Add([]byte(`{"format":1}`))
	f.Add([]byte(`{"format":2}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		i, err := Parse(data)
		if err != nil {
			return
		}
		again, err := Parse(encode(i))
		if err != nil || again.Shape() != i.Shape() || again.Subject() != i.Subject() {
			t.Fatalf("took %q, which doesn't read back: %v", data, err)
		}
		if i.Subject() != fmt.Sprintf("%d %d %s", i.Format, i.Serial, i.Expires) || len(i.Files()) > MaxFiles {
			t.Fatalf("took %q as %+v", data, i)
		}
		for _, r := range i.Roots {
			if _, _, ok := i.Entry(r.Key, r.Arch); !ok {
				t.Fatalf("took %q, whose root %s has no kernel", data, r.Key)
			}
			for _, fl := range r.Files {
				if fl.Name != FileName(fl.Role, r.Key, r.Arch) {
					t.Fatalf("took %q, whose file %q isn't its root's", data, fl.Name)
				}
			}
		}
	})
}
