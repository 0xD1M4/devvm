package cosign

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/minisign"
)

// The manifests the co-signer signs, and their bounds: what CI uploads is
// read only up to these, so a draft can't make it hold more. A base's
// index's are baseindex's.
const (
	sumsName    = "SHA256SUMS"
	indexName   = baseindex.Name
	maxManifest = 1 << 20
	maxSig      = 4 << 10
	maxFiles    = 64
	legacySig   = "SHA256SUMS.minisig"
)

// A Manifest is what a draft's files are checked against: SHA256SUMS
// for a release, base-index.json for a base. It's signed whole, with the
// trusted comment its kind gives its subject.
type Manifest struct {
	Kind minisign.Kind
	// Name is the manifest's file, and Subject what its signatures'
	// trusted comment names: a release's version, or a base's format,
	// serial and expiry.
	Name, Subject string
	// Data is the manifest's bytes, as downloaded: what's checked and
	// signed, never anything read again.
	Data []byte
	// Files are the files it lists, by name, each with its SHA-256.
	Files map[string]string
}

// fileName is a release or base file's name as a manifest may list it:
// no folder, no leading dot, nothing a URL would need to escape.
var fileName = regexp.MustCompile(`^[A-Za-z0-9_+-][A-Za-z0-9._+-]{0,127}$`)

// reserved is whether a manifest may not list name: a manifest's own,
// or a signature's, which the co-signer uploads beside it, so a listed
// file can never stand in for one.
func reserved(name string) bool {
	return name == sumsName || name == indexName || strings.HasSuffix(name, ".minisig")
}

// hexSum is a SHA-256 as SHA256SUMS and the index write it.
var hexSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseSums reads a release's SHA256SUMS, as GoReleaser and release.sh
// write it: a line for each file, its SHA-256 then two spaces and its
// name, each name once, and nothing else.
func ParseSums(version string, data []byte) (Manifest, error) {
	if len(data) > maxManifest {
		return Manifest{}, fmt.Errorf("%s is over %d bytes", sumsName, maxManifest)
	}
	m := Manifest{Kind: minisign.Release, Name: sumsName, Subject: version, Data: data, Files: map[string]string{}}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return Manifest{}, fmt.Errorf("%s doesn't end with a line", sumsName)
	}
	for _, line := range strings.Split(string(data[:len(data)-1]), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || !hexSum.MatchString(sum) || !fileName.MatchString(name) {
			return Manifest{}, fmt.Errorf("%s has a line that isn't a SHA-256 and a file's name: %q", sumsName, line)
		}
		if _, dup := m.Files[name]; dup {
			return Manifest{}, fmt.Errorf("%s lists %s twice", sumsName, name)
		}
		if reserved(name) {
			return Manifest{}, fmt.Errorf("%s lists %s, a manifest's or a signature's name, which only the co-signer uploads", sumsName, name)
		}
		m.Files[name] = sum
	}
	if len(m.Files) > maxFiles {
		return Manifest{}, fmt.Errorf("%s lists %d files, over %d", sumsName, len(m.Files), maxFiles)
	}
	return m, nil
}

// ParseIndex reads a base's index and checks it, at now, as baseindex
// has it: its form (parseIndex), and its dates against the co-signer's
// own clock, with no tolerance (Index.Check): a serial no more than an
// hour ahead, an expiry not passed and at most 31 days after its serial
// and now, and a snapshot no more than maxAge old and not ahead of now.
func ParseIndex(data []byte, now time.Time, maxAge time.Duration) (baseindex.Index, Manifest, error) {
	i, m, err := parseIndex(data)
	if err != nil {
		return baseindex.Index{}, Manifest{}, err
	}
	if err := i.Check(now, maxAge, 0); err != nil {
		return baseindex.Index{}, Manifest{}, err
	}
	return i, m, nil
}

// indexSubject is the subject of the index data, whatever its expiry and
// snapshot's age, or "" when it isn't an index: what an old signature of
// the co-signer's on it names.
func indexSubject(data []byte) string {
	_, m, err := parseIndex(data)
	if err != nil {
		return ""
	}
	return m.Subject
}

// parseIndex reads a base's index and checks its form (baseindex.Parse),
// whatever its dates, and makes its manifest: every file it lists, by
// name, each a name a manifest may list (fileName, reserved), with its
// SHA-256. An index of a format the co-signer doesn't read is refused.
func parseIndex(data []byte) (baseindex.Index, Manifest, error) {
	i, err := baseindex.Parse(data)
	if err != nil {
		return baseindex.Index{}, Manifest{}, err
	}
	m := Manifest{Kind: minisign.Base, Name: indexName, Subject: i.Subject(), Data: data, Files: map[string]string{}}
	for _, f := range i.Files() {
		if !fileName.MatchString(f.Name) || reserved(f.Name) {
			return baseindex.Index{}, Manifest{}, fmt.Errorf("%s lists %q, which a manifest can't", indexName, f.Name)
		}
		m.Files[f.Name] = f.SHA256
	}
	return i, m, nil
}

// sha256Hex is data's SHA-256, in hex, as a manifest writes it.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sortedKeys is m's keys, sorted: a manifest's files, in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// errVersion is a release's version that isn't one release.sh builds.
var errVersion = errors.New("not a release's version, x.y.z or x.y.z-<word>.N")

// A version is a release's, x.y.z, or a prerelease's, x.y.z-<word>.N, as
// release.sh takes them.
type version struct {
	n    [3]uint64
	word string
	pre  uint64
	raw  string
}

// parseVersion reads v as release.sh's valid_version does.
func parseVersion(v string) (version, error) {
	m := regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-([a-z]+)\.(0|[1-9][0-9]{0,8}))?$`).FindStringSubmatch(v)
	if m == nil {
		return version{}, fmt.Errorf("%q: %w", v, errVersion)
	}
	var out version
	out.raw = v
	for i := range 3 {
		out.n[i] = digits(m[i+1])
	}
	if m[4] != "" {
		out.word, out.pre = m[4], digits(m[5])
	}
	return out, nil
}

// digits is the number that s, nine decimal digits at most, writes.
func digits(s string) uint64 {
	var n uint64
	for i := range len(s) {
		n = n*10 + uint64(s[i]-'0')
	}
	return n
}

// prerelease is whether v is a prerelease's.
func (v version) prerelease() bool { return v.word != "" }

// compare is -1, 0 or 1 as v is older than, the same as or newer than o:
// numbers as numbers, a prerelease before its release, words as text,
// then their numbers, as publish.sh's newer orders them.
func (v version) compare(o version) int {
	if c := slices.Compare(v.n[:], o.n[:]); c != 0 {
		return c
	}
	switch {
	case v.prerelease() != o.prerelease():
		if v.prerelease() {
			return -1
		}
		return 1
	case v.word != o.word:
		return strings.Compare(v.word, o.word)
	}
	return cmp.Compare(v.pre, o.pre)
}
