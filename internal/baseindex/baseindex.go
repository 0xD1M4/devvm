// Package baseindex is the one owner of the published base's index,
// base-index.json: its format, what's well formed, its bounds and its
// dates, the trusted comment its signatures carry (Subject), the shape
// two indexes of one unchanged base share, and the names of a base's
// releases and files. devvm-basebuild writes its entries (Fragment), the
// co-signer reads and signs it, and devvm reads it once two of three
// signatures vouched for it, all through this package, so the three
// can't read one index two ways; the structure test keeps the index's
// name and schema here. It imports the standard library alone.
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
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Name is the index's file, in each base's release, beside its
// signatures (minisign.SigName).
const Name = "base-index.json"

// Format is the index's format this devvm reads and writes. An index of
// any other is ErrFormat: a format devvm doesn't know is a base that
// isn't for it, not a broken one.
const Format = 1

// The index's bounds, which every reader holds it to.
const (
	// MaxSize is the most an index may be, which a reader reads no
	// further than.
	MaxSize = 1 << 20
	// MaxFiles is the most files an index may list: two recipes on two
	// architectures, with their bundles, need 16.
	MaxFiles = 128
	// MaxContents is the most files a published file may hold: the
	// record's InRelease files, lists and set, with room to spare.
	MaxContents = 64
	// MaxFileSize is the most a published file may be, and MaxInnerSize
	// the most a file inside one may be (the template is 4 GiB, sparse).
	MaxFileSize  = 2 << 30
	MaxInnerSize = 64 << 30
	// MaxExpiry is the most an index's expiry may be after its serial's
	// time: a base is signed for 30 days.
	MaxExpiry = 31 * 24 * time.Hour
	// SerialAhead is the most a serial may be ahead of the reader's
	// clock. Without a bound, one stolen key could have a base signed
	// under a serial in the year 9999, and every reader that saw it would
	// refuse every later base, whatever keys were rotated.
	SerialAhead = time.Hour
)

// The roles of a base's files: a root's base (its root and template)
// and record (what it was built from), and a kernel bundle's kernel and
// full set of modules.
const (
	RoleBase        = "base"
	RoleRecord      = "record"
	RoleKernel      = "kernel"
	RoleModulesFull = "modules-full"
)

// ErrFormat is an index of a format this devvm doesn't read.
var ErrFormat = errors.New("a format this devvm doesn't read")

// An Index is a published base's index: for one snapshot of Ubuntu's
// archive, a root for each recipe and architecture it's built for, and
// the kernel bundles they name, each with its files; a serial that only
// goes up, and the day it expires.
type Index struct {
	// Format is the index's format (Format).
	Format int `json:"format"`
	// Serial is when CI wrote the index, YYYYMMDDHHMMSS in UTC: its
	// release is base-<serial> (Tag). One sequence for every format.
	Serial uint64 `json:"serial"`
	// Expires is the last day the index is taken, YYYY-MM-DD in UTC:
	// from the start of the next day it's refused.
	Expires string `json:"expires"`
	// Snapshot is the snapshot.ubuntu.com time its packages are from, as
	// that archive's URLs write it (20261209T000000Z).
	Snapshot string   `json:"snapshot"`
	Roots    []Root   `json:"roots"`
	Kernels  []Kernel `json:"kernels"`
}

// A Root is a slim base's root on one architecture, by its root's key,
// which devvm works out for the snapshot from its own recipe, and the
// key of the kernel bundle it boots.
type Root struct {
	Key    string `json:"key"`
	Arch   string `json:"arch"`
	Kernel string `json:"kernel"`
	// Tag and Commit are the devvm release tag whose recipe built it, and
	// its commit, for people and for the co-signer's rebuild; devvm
	// trusts neither. A fragment has neither: CI fills them in.
	Tag    string `json:"tag,omitempty"`
	Commit string `json:"commit,omitempty"`
	Files  []File `json:"files"`
}

// A Kernel is a kernel bundle on one architecture, by its key, which
// devvm works out from these fields and its own copies of the bundle's
// files (image.NewBundle).
type Kernel struct {
	Key            string `json:"key"`
	Arch           string `json:"arch"`
	PackageVersion string `json:"package_version"`
	Release        string `json:"release"`
	Busybox        string `json:"busybox"`
	Files          []File `json:"files"`
}

// A File is a published file: its role, its name (FileName), the
// release that holds it, this index's or an earlier one's (Tag; none in a
// fragment), its SHA-256 and size, and every file inside it, in order.
type File struct {
	Role     string  `json:"role"`
	Name     string  `json:"name"`
	Tag      string  `json:"tag,omitempty"`
	SHA256   string  `json:"sha256"`
	Size     int64   `json:"size"`
	Contents []Inner `json:"contents"`
}

// An Inner is a file inside a published file: its name, SHA-256 and size.
type Inner struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// A Fragment is the index's entries that one build of devvm-basebuild
// writes for its architecture (index-ARCH.json), which CI makes the index
// of: its root and bundle, with no serial, expiry or tags.
type Fragment struct {
	Snapshot string   `json:"snapshot"`
	Roots    []Root   `json:"roots"`
	Kernels  []Kernel `json:"kernels"`
}

// The forms of the index's fields.
var (
	hexSum     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	entryKey   = regexp.MustCompile(`^[0-9a-f]{12}$`)
	commitSum  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	releaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-[a-z]+\.(0|[1-9][0-9]{0,8}))?$`)
	// version is a Debian package's version or a kernel's release: they
	// go into the bundle's key's manifest, a line each.
	version = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+~:_-]{0,63}$`)
	// innerName is a file's name inside a published file: no folder, no
	// leading dot.
	innerName = regexp.MustCompile(`^[A-Za-z0-9_+-][A-Za-z0-9._+-]{0,127}$`)
)

// Arches are the architectures a base is published for, in the order an
// index lists them.
func Arches() []string { return []string{"arm64", "amd64"} }

// The layouts of the index's times.
const (
	serialTime   = "20060102150405"
	snapshotTime = "20060102T150405Z"
)

// TagPrefix starts a base's release's tag, base-<serial>.
const TagPrefix = "base-"

// Tag is the tag of serial's release, base-<serial>.
func Tag(serial uint64) string { return TagPrefix + strconv.FormatUint(serial, 10) }

// ParseTag is the serial that a base's release's tag, base-<serial>,
// names: digits alone, with no leading zero.
func ParseTag(tag string) (uint64, bool) {
	s, ok := strings.CutPrefix(tag, TagPrefix)
	if !ok || s == "" || s[0] == '0' || len(s) > 18 || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// FileName is the name of the published file of role for the entry key
// on arch: <role>-<key>-<arch>, then .erofs.gz for the full set of
// modules, a file of its own, and .tar.gz for the rest.
func FileName(role, key, arch string) string {
	ext := ".tar.gz"
	if role == RoleModulesFull {
		ext = ".erofs.gz"
	}
	return role + "-" + key + "-" + arch + ext
}

// SerialTime is the time serial names, YYYYMMDDHHMMSS in UTC, or false
// when it names none.
func SerialTime(serial uint64) (time.Time, bool) {
	s := strconv.FormatUint(serial, 10)
	t, err := time.Parse(serialTime, s)
	return t, err == nil && t.Format(serialTime) == s
}

// ReadFormat reads data's format alone, before anything else of it is,
// so a newer format whose other fields this devvm doesn't know is told
// apart from a broken index: data must be one JSON object, whose format
// is a number from 1.
func ReadFormat(data []byte) (int, error) {
	if len(data) > MaxSize {
		return 0, fmt.Errorf("%s is over %d bytes", Name, MaxSize)
	}
	var v struct {
		Format int `json:"format"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&v); err != nil {
		return 0, fmt.Errorf("reading %s: %w", Name, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("%s holds more than one value", Name)
	}
	if v.Format < 1 {
		return 0, fmt.Errorf("%s has no format", Name)
	}
	return v.Format, nil
}

// Parse reads data, an index, and checks its form: its format first
// (ReadFormat; another than Format is ErrFormat), then the fields it
// knows and no others, each key once, a serial that's a time, an expiry,
// a snapshot no later than the serial, and its entries (entries). Its
// dates against a clock are Check's.
func Parse(data []byte) (Index, error) {
	f, err := ReadFormat(data)
	if err != nil {
		return Index{}, err
	}
	if f != Format {
		return Index{}, fmt.Errorf("%s is format %d: %w", Name, f, ErrFormat)
	}
	if err := uniqueKeys(data); err != nil {
		return Index{}, fmt.Errorf("reading %s: %w", Name, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var i Index
	if err := dec.Decode(&i); err != nil {
		return Index{}, fmt.Errorf("reading %s: %w", Name, err)
	}
	serial, okSerial := SerialTime(i.Serial)
	exp, expErr := time.Parse(time.DateOnly, i.Expires)
	snap, snapErr := time.Parse(snapshotTime, i.Snapshot)
	switch {
	case !okSerial:
		return Index{}, fmt.Errorf("%s's serial isn't a time, YYYYMMDDHHMMSS: %d", Name, i.Serial)
	case expErr != nil || exp.Format(time.DateOnly) != i.Expires:
		return Index{}, fmt.Errorf("%s's expiry isn't YYYY-MM-DD: %q", Name, i.Expires)
	case snapErr != nil || snap.Format(snapshotTime) != i.Snapshot:
		return Index{}, fmt.Errorf("%s's snapshot isn't a snapshot.ubuntu.com time, YYYYMMDDTHHMMSSZ: %q", Name, i.Snapshot)
	case snap.After(serial):
		return Index{}, fmt.Errorf("%s's snapshot %s is after its serial %d", Name, i.Snapshot, i.Serial)
	}
	if err := i.entries(); err != nil {
		return Index{}, fmt.Errorf("%s: %w", Name, err)
	}
	return i, nil
}

// entries checks i's roots and kernels: at least one root, each root's
// kernel there on its architecture and each kernel some root's, every file
// well formed for its entry (file), each name once, and no more than
// MaxFiles. A name holds its entry's key and architecture, and every
// entry has a file of a role it must have, so names once is each root and
// each kernel once by its key and architecture too.
func (i Index) entries() error {
	if len(i.Roots) == 0 {
		return errors.New("no roots")
	}
	if n := len(i.Files()); n > MaxFiles {
		return fmt.Errorf("%d files, over %d", n, MaxFiles)
	}
	names := map[string]bool{}
	kernels := map[string]bool{}
	for _, k := range i.Kernels {
		if err := i.kernel(k, names); err != nil {
			return fmt.Errorf("the kernel %s on %s: %w", k.Key, k.Arch, err)
		}
		kernels[k.Key+" "+k.Arch] = true
	}
	named := map[string]bool{}
	for _, r := range i.Roots {
		if err := i.root(r, names); err != nil {
			return fmt.Errorf("the root %s on %s: %w", r.Key, r.Arch, err)
		}
		if !kernels[r.Kernel+" "+r.Arch] {
			return fmt.Errorf("the root %s on %s boots the kernel %s, which it doesn't list on %s", r.Key, r.Arch, r.Kernel, r.Arch)
		}
		named[r.Kernel+" "+r.Arch] = true
	}
	for _, k := range i.Kernels {
		if !named[k.Key+" "+k.Arch] {
			return fmt.Errorf("the kernel %s on %s, which no root boots", k.Key, k.Arch)
		}
	}
	return nil
}

// root checks r: its key, architecture, kernel's key, release tag and
// commit, and its files, a base and a record.
func (i Index) root(r Root, names map[string]bool) error {
	switch {
	case !entryKey.MatchString(r.Key) || !slices.Contains(Arches(), r.Arch) || !entryKey.MatchString(r.Kernel):
		return fmt.Errorf("not a root's key, architecture and kernel: %q %q %q", r.Key, r.Arch, r.Kernel)
	case !releaseTag.MatchString(r.Tag) || !commitSum.MatchString(r.Commit):
		return fmt.Errorf("not a release's tag and commit: %q %q", r.Tag, r.Commit)
	}
	return i.files(r.Files, r.Key, r.Arch, []string{RoleBase, RoleRecord}, nil, names)
}

// kernel checks k: its key, architecture and versions, and its files, a
// kernel and perhaps a full set of modules.
func (i Index) kernel(k Kernel, names map[string]bool) error {
	switch {
	case !entryKey.MatchString(k.Key) || !slices.Contains(Arches(), k.Arch):
		return fmt.Errorf("not a kernel's key and architecture: %q %q", k.Key, k.Arch)
	case !version.MatchString(k.PackageVersion) || !version.MatchString(k.Release) || !version.MatchString(k.Busybox):
		return fmt.Errorf("not a kernel's versions: %q %q %q", k.PackageVersion, k.Release, k.Busybox)
	}
	return i.files(k.Files, k.Key, k.Arch, []string{RoleKernel}, []string{RoleModulesFull}, names)
}

// files checks an entry's files: each role of need once, each of may at
// most once, and no other, each file well formed (file) and named for
// its role, key and arch, each name once in the index (names).
func (i Index) files(fs []File, key, arch string, need, may []string, names map[string]bool) error {
	seen := map[string]bool{}
	for _, f := range fs {
		switch {
		case !slices.Contains(need, f.Role) && !slices.Contains(may, f.Role):
			return fmt.Errorf("a file whose role isn't one of %q: %q", slices.Concat(need, may), f.Role)
		case seen[f.Role]:
			return fmt.Errorf("two files of the role %s", f.Role)
		case f.Name != FileName(f.Role, key, arch):
			return fmt.Errorf("the %s file %q, not %s", f.Role, f.Name, FileName(f.Role, key, arch))
		case names[f.Name]:
			return fmt.Errorf("%s twice", f.Name)
		}
		if err := i.file(f); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		seen[f.Role], names[f.Name] = true, true
	}
	for _, r := range need {
		if !seen[r] {
			return fmt.Errorf("no %s file", r)
		}
	}
	return nil
}

// file checks f's tag, a base's release no newer than i's own, its
// SHA-256 and size, and its contents: one at least, at most MaxContents,
// each named once, with a SHA-256 and a size within MaxInnerSize.
func (i Index) file(f File) error {
	n, ok := ParseTag(f.Tag)
	switch {
	case !ok || n > i.Serial:
		return fmt.Errorf("its tag %q isn't a base's release of %d or before", f.Tag, i.Serial)
	case !hexSum.MatchString(f.SHA256) || f.Size <= 0 || f.Size > MaxFileSize:
		return fmt.Errorf("not a file's SHA-256 and size: %q %d", f.SHA256, f.Size)
	case len(f.Contents) == 0 || len(f.Contents) > MaxContents:
		return fmt.Errorf("%d files inside, not 1 to %d", len(f.Contents), MaxContents)
	}
	inner := map[string]bool{}
	for _, c := range f.Contents {
		if !innerName.MatchString(c.Name) || inner[c.Name] || !hexSum.MatchString(c.SHA256) || c.Size < 0 || c.Size > MaxInnerSize {
			return fmt.Errorf("a file inside it that isn't one: %+v", c)
		}
		inner[c.Name] = true
	}
	return nil
}

// objectKey is how every key of the index's objects is written: lower
// case ASCII, as Go's decoder matches a field in any case, the Kelvin
// sign and the long s among them, so "Serial" would fill serial too.
var objectKey = regexp.MustCompile(`^[a-z0-9_]+$`)

// uniqueKeys checks that no object in data, JSON, has a key twice, which
// Go's decoder would take the last of where another reader may take the
// first, and that every key is objectKey's form, so no two spellings of
// one key can be two keys to another reader.
func uniqueKeys(data []byte) error {
	type object struct {
		keys map[string]bool
		key  bool // whether its next token is a key, or its end
	}
	var stack []*object // nil for an array
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		top := (*object)(nil)
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.key {
			if k, ok := tok.(string); ok {
				if !objectKey.MatchString(k) {
					return fmt.Errorf("the key %q, which isn't lower case: Go reads keys in any case", k)
				}
				if top.keys[k] {
					return fmt.Errorf("the key %q twice in one object", k)
				}
				top.keys[k], top.key = true, false
				continue
			}
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &object{keys: map[string]bool{}, key: true})
			continue
		case json.Delim('['):
			stack = append(stack, nil)
			continue
		case json.Delim('}'), json.Delim(']'):
			// Token never returns an end that nothing opened, but should
			// it, it's refused rather than read past.
			if len(stack) == 0 {
				return errors.New("an end with nothing open")
			}
			stack = stack[:len(stack)-1]
		}
		// A value ended: its object's next token is a key.
		if len(stack) > 0 && stack[len(stack)-1] != nil {
			stack[len(stack)-1].key = true
		}
	}
}

// Subject is what i's signatures' trusted comment names after its kind:
// its format, serial and expiry, so every field that decides whether a
// reader takes it is signed in the comment as well as in the file, and
// must agree.
func (i Index) Subject() string {
	return strconv.Itoa(i.Format) + " " + strconv.FormatUint(i.Serial, 10) + " " + i.Expires
}

// Check checks the dates of i, an index Parse took, at now: its serial
// no more than SerialAhead ahead; its expiry not passed, at most
// MaxExpiry after its serial and ahead of now; its snapshot not ahead
// and at most maxAge old. skew, the reader's tolerance for its own
// clock, loosens the expiry's and the snapshot's bounds. The snapshot's
// bound is what keeps users off an old base: the expiry alone doesn't, as
// an unchanged base is re-signed with a new serial and expiry, so a
// stolen CI key could otherwise keep users on one snapshot for as long as
// it signs.
func (i Index) Check(now time.Time, maxAge, skew time.Duration) error {
	serial, _ := SerialTime(i.Serial)
	exp, _ := time.Parse(time.DateOnly, i.Expires)
	snap, _ := time.Parse(snapshotTime, i.Snapshot)
	clock := now.UTC().Format(time.RFC3339)
	switch {
	case serial.After(now.Add(SerialAhead)):
		return fmt.Errorf("%s's serial %d is more than an hour ahead of this machine's clock, %s", Name, i.Serial, clock)
	case !exp.AddDate(0, 0, 1).Add(skew).After(now):
		return fmt.Errorf("%s expired at the end of %s (this machine's clock is at %s)", Name, i.Expires, clock)
	case exp.Sub(serial) > MaxExpiry:
		return fmt.Errorf("%s expires on %s, more than 31 days after its serial %d", Name, i.Expires, i.Serial)
	case exp.Sub(now) > MaxExpiry+skew:
		return fmt.Errorf("%s expires on %s, more than 31 days after this machine's clock, %s", Name, i.Expires, clock)
	case snap.After(now.Add(skew)):
		return fmt.Errorf("%s's snapshot %s is ahead of this machine's clock, %s", Name, i.Snapshot, clock)
	case now.Sub(snap) > maxAge+skew:
		return fmt.Errorf("%s's snapshot %s is more than %d days old, so the base would miss the updates since (this machine's clock is at %s)", Name, i.Snapshot, int(maxAge.Hours()/24), clock)
	}
	return nil
}

// Shape is the SHA-256 of i with its serial and expiry left out: what
// two indexes of one unchanged base share.
func (i Index) Shape() string {
	i.Serial, i.Expires = 0, ""
	data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Files is every file i lists: each root's, then each kernel's.
func (i Index) Files() []File {
	var fs []File
	for _, r := range i.Roots {
		fs = append(fs, r.Files...)
	}
	for _, k := range i.Kernels {
		fs = append(fs, k.Files...)
	}
	return fs
}

// FileOf is the file of role among files, an entry's, which Parse makes
// sure is there; a zero File when it isn't.
func FileOf(files []File, role string) File {
	for _, f := range files {
		if f.Role == role {
			return f
		}
	}
	return File{}
}

// ReadContents is each file inside a published file, read from r, the
// file's bytes, named name: in order, a tar in gzip's (.tar.gz), or a
// gzip's one file (the full set of modules, .erofs.gz), which it names
// one. Each is a regular file, named as an index may name it, within
// MaxInnerSize, and there are at most MaxContents. What a builder writes
// into its index and what the co-signer checks it against are read this
// one way.
func ReadContents(r io.Reader, name, one string) ([]Inner, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(name, ".tar.gz") {
		sum, n, err := hashInner(zr)
		return []Inner{{Name: one, SHA256: sum, Size: n}}, err
	}
	var out []Inner
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch {
		case len(out) == MaxContents:
			return nil, fmt.Errorf("more than %d files", MaxContents)
		case h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse:
			return nil, fmt.Errorf("%q isn't a file", h.Name)
		case !innerName.MatchString(h.Name):
			return nil, fmt.Errorf("%q isn't a file's name an index may give", h.Name)
		}
		sum, n, err := hashInner(tr)
		if err != nil {
			return nil, err
		}
		out = append(out, Inner{Name: h.Name, SHA256: sum, Size: n})
	}
}

// hashInner is the SHA-256 and size of what r gives, no more than
// MaxInnerSize.
func hashInner(r io.Reader) (string, int64, error) { return hashUpTo(r, MaxInnerSize) }

// hashUpTo is the SHA-256 and size of what r gives, no more than limit
// bytes.
func hashUpTo(r io.Reader, limit int64) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, limit+1))
	if err != nil {
		return "", 0, err
	}
	if n > limit {
		return "", 0, fmt.Errorf("a file inside is over %d bytes", limit)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// A BundleRecord is what a kernel bundle's bundle.txt says it was made of
// (assets/slim/bundle.sh): its key, the kernel's package version and
// release, the architecture, the snapshot and busybox-static's version,
// and each .deb's package, version and SHA-256. devvm and the co-signer
// read it alike (ParseBundleRecord).
type BundleRecord struct {
	Key, PackageVersion, Release, Arch, Snapshot, Busybox string
	Debs                                                  []BundleDeb
}

// A BundleDeb is one of the .deb files a bundle was made of.
type BundleDeb struct{ Name, Version, Sum string }

// MaxBundleRecord is the most of a bundle.txt that's read: a few lines of
// its own and one for each of its handful of packages.
const MaxBundleRecord = 64 << 10

var (
	// kernelRelease is a kernel release a bundle is of: 7.0.0-44-generic,
	// with its ABI, 7.0.0-44.
	kernelRelease = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+-[0-9]+)-generic$`)
	recordWord    = regexp.MustCompile(`^[A-Za-z0-9.+:~_-]+$`)
)

// ParseBundleRecord reads a bundle.txt: a line each of "key",
// "package-version", "release", "arch", "snapshot" and "busybox-static"
// with its value, and "deb NAME VERSION SHA256" lines, every word of a
// package's characters. Anything else, a line twice, a release that isn't
// a kernel's whose package version starts with its ABI, or a key that
// isn't one, is an error saying why.
func ParseBundleRecord(data []byte) (BundleRecord, error) {
	if len(data) > MaxBundleRecord {
		return BundleRecord{}, fmt.Errorf("it's over %d KiB", MaxBundleRecord>>10)
	}
	var rec BundleRecord
	seen := map[string]bool{}
	fields := map[string]*string{
		"key": &rec.Key, "package-version": &rec.PackageVersion, "release": &rec.Release,
		"arch": &rec.Arch, "snapshot": &rec.Snapshot, "busybox-static": &rec.Busybox,
	}
	for line := range strings.Lines(string(data)) {
		f := strings.Fields(line)
		if len(f) < 2 {
			return BundleRecord{}, fmt.Errorf("a line that isn't one: %q", strings.TrimSuffix(line, "\n"))
		}
		for _, w := range f[1:] {
			if !recordWord.MatchString(w) {
				return BundleRecord{}, fmt.Errorf("it has %q", w)
			}
		}
		if f[0] != "deb" && seen[f[0]] {
			return BundleRecord{}, fmt.Errorf("it has two %s lines", f[0])
		}
		seen[f[0]] = true
		switch p, ok := fields[f[0]]; {
		case f[0] == "deb" && len(f) == 4:
			rec.Debs = append(rec.Debs, BundleDeb{f[1], f[2], f[3]})
		case len(f) != 2:
			return BundleRecord{}, fmt.Errorf("a line that isn't one: %q", strings.Join(f, " "))
		case ok:
			*p = f[1]
		default:
			return BundleRecord{}, fmt.Errorf("it has %q", f[0])
		}
	}
	m := kernelRelease.FindStringSubmatch(rec.Release)
	switch {
	case m == nil:
		return BundleRecord{}, fmt.Errorf("its release isn't a kernel's: %q", rec.Release)
	case !strings.HasPrefix(rec.PackageVersion, m[1]+"."):
		return BundleRecord{}, fmt.Errorf("the kernel's package version %s isn't release %s's", rec.PackageVersion, rec.Release)
	case !entryKey.MatchString(rec.Key):
		return BundleRecord{}, fmt.Errorf("its key isn't one: %q", rec.Key)
	}
	return rec, nil
}

// IsKey is whether s is an entry's key, a root's or a bundle's: 12 hex
// digits.
func IsKey(s string) bool { return entryKey.MatchString(s) }

// IsBundleWord is whether s is a word a bundle.txt may hold: a package's
// name or version's characters.
func IsBundleWord(s string) bool { return recordWord.MatchString(s) }

// ABI is the kernel's ABI, its release without its flavour: 7.0.0-44.
func (rec BundleRecord) ABI() string {
	if m := kernelRelease.FindStringSubmatch(rec.Release); m != nil {
		return m[1]
	}
	return ""
}

// Entry is the root of key on arch, and the kernel it boots, or false
// when i has none.
func (i Index) Entry(key, arch string) (Root, Kernel, bool) {
	for _, r := range i.Roots {
		if r.Key != key || r.Arch != arch {
			continue
		}
		for _, k := range i.Kernels {
			if k.Key == r.Kernel && k.Arch == arch {
				return r, k, true
			}
		}
	}
	return Root{}, Kernel{}, false
}
