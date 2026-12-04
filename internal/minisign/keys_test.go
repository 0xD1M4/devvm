package minisign

import (
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
)

// signers are a kind's three test keys, by role.
type signers map[Role]minisigntest.Key

func newSigners() signers {
	return signers{CI: minisigntest.NewKey(), Cosign: minisigntest.NewKey(), Recovery: minisigntest.NewKey()}
}

// public is their public keys, as NewKeys takes them.
func (s signers) public() map[Role]string {
	pub := map[Role]string{}
	for r, k := range s {
		pub[r] = k.Public()
	}
	return pub
}

// sign is the signature files of manifest that the roles given make,
// each with comment.
func (s signers) sign(manifest []byte, comment string, roles ...Role) map[Role][]byte {
	sigs := map[Role][]byte{}
	for _, r := range roles {
		sigs[r] = s[r].Sign(manifest, comment)
	}
	return sigs
}

func (s signers) keys(t testing.TB, kind Kind) Keys {
	t.Helper()
	ks, err := NewKeys(kind, s.public())
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

// The names a kind's comment, its signatures and its keys' files have:
// the kind and its subject in the comment, the role in each signature's
// name, beside the manifest, and the kind and role in a key's file.
func TestNames(t *testing.T) {
	for got, want := range map[string]string{
		Release.Comment("0.3.0"):              "devvm-release 0.3.0",
		LegacyComment("0.2.0"):                "devvm 0.2.0",
		Base.Comment("1 41 2026-12-01"):       "devvm-base 1 41 2026-12-01",
		SigName("SHA256SUMS", CI):             "SHA256SUMS.ci.minisig",
		SigName("SHA256SUMS", Cosign):         "SHA256SUMS.cosign.minisig",
		SigName("SHA256SUMS", Recovery):       "SHA256SUMS.recovery.minisig",
		SigName("base-index.json", Recovery):  "base-index.json.recovery.minisig",
		KeyFile(Release, CI):                  "release-ci.pub",
		KeyFile(Base, Cosign):                 "base-cosign.pub",
		strings.Join(roleNames(Roles()), " "): "ci cosign recovery",
	} {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// KeysIn is a kind's keys that a source of key files has, by role: each
// role's file of that kind is asked for, and a role whose file gives none
// has no entry.
func TestKeysIn(t *testing.T) {
	files := map[string]string{"base-ci.pub": "RWci", "base-recovery.pub": "RWrec", "release-cosign.pub": "RWrel"}
	got := KeysIn(Base, func(name string) string { return files[name] })
	if len(got) != 2 || got[CI] != "RWci" || got[Recovery] != "RWrec" {
		t.Errorf("base keys: %v", got)
	}
	if got := KeysIn(Release, func(string) string { return "" }); len(got) != 0 {
		t.Errorf("no files: %v", got)
	}
}

func roleNames(rs []Role) []string {
	var names []string
	for _, r := range rs {
		names = append(names, string(r))
	}
	return names
}

// A kind's keys are three different minisign keys, one for each role: a
// key missing, not minisign's, another role's or one with another role's
// key ID is refused, naming its role and kind, and so is a kind devvm has
// no keys for.
func TestNewKeys(t *testing.T) {
	s := newSigners()
	if _, err := NewKeys(Release, s.public()); err != nil {
		t.Fatal(err)
	}
	if _, err := NewKeys(Base, s.public()); err != nil {
		t.Fatal(err)
	}
	clash := minisigntest.NewKey().WithID([8]byte{1, 2, 3, 4, 5, 6, 7, 8})
	for _, tc := range []struct {
		name string
		kind Kind
		edit func(map[Role]string)
		want string
	}{
		{"no co-signer's key", Release, func(p map[Role]string) { delete(p, Cosign) }, "release cosign key"},
		{"an empty key", Release, func(p map[Role]string) { p[Recovery] = "" }, "release recovery key"},
		{"not a key", Base, func(p map[Role]string) { p[CI] = "nope" }, "base ci key"},
		{"the same key twice", Release, func(p map[Role]string) { p[Recovery] = p[CI] }, "release recovery key"},
		{"the same key ID", Release, func(p map[Role]string) {
			p[CI] = clash.Public()
			p[Cosign] = minisigntest.NewKey().WithID([8]byte{1, 2, 3, 4, 5, 6, 7, 8}).Public()
		}, "release cosign key"},
		{"a fourth role", Release, func(p map[Role]string) { p["legacy"] = minisigntest.NewKey().Public() }, "release legacy key"},
		{"no kind", "", func(map[Role]string) {}, "no kind"},
	} {
		pub := s.public()
		tc.edit(pub)
		_, err := NewKeys(tc.kind, pub)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: NewKeys = %v, want an error naming %q", tc.name, err, tc.want)
		}
	}
}

// A manifest checks out when any two of its three roles signed it, each
// with its own role's key and with the kind and subject as its trusted
// comment; one signature, two by one key, a signature checked against
// another role's key, another subject or kind, a changed manifest and the
// zero Keys don't.
func TestKeysCheck(t *testing.T) {
	s := newSigners()
	ks := s.keys(t, Release)
	manifest := []byte("abc123  devvm-0.3.0-darwin-arm64.tar.gz\n")
	good := Release.Comment("0.3.0")
	for _, roles := range [][]Role{{CI, Cosign}, {CI, Recovery}, {Cosign, Recovery}, {CI, Cosign, Recovery}} {
		if err := ks.Check(manifest, s.sign(manifest, good, roles...), "0.3.0"); err != nil {
			t.Errorf("%v: %v", roles, err)
		}
	}
	// Two good ones and a third that doesn't check out still pass.
	sigs := s.sign(manifest, good, CI, Recovery)
	sigs[Cosign] = []byte("nope\n")
	if err := ks.Check(manifest, sigs, "0.3.0"); err != nil {
		t.Errorf("two of three with a bad third: %v", err)
	}
	other := minisigntest.NewKey()
	for _, tc := range []struct {
		name     string
		sigs     map[Role][]byte
		manifest []byte
		subject  string
		keys     Keys
	}{
		{"none", map[Role][]byte{}, manifest, "0.3.0", ks},
		{"one", s.sign(manifest, good, Cosign), manifest, "0.3.0", ks},
		{"one key's signature twice", map[Role][]byte{CI: s[CI].Sign(manifest, good), Cosign: s[CI].Sign(manifest, good)}, manifest, "0.3.0", ks},
		{"one signature in two roles", func() map[Role][]byte {
			sig := s[Recovery].Sign(manifest, good)
			return map[Role][]byte{Recovery: sig, CI: sig}
		}(), manifest, "0.3.0", ks},
		{"another key's", map[Role][]byte{CI: s[CI].Sign(manifest, good), Cosign: other.Sign(manifest, good)}, manifest, "0.3.0", ks},
		{"another version", s.sign(manifest, Release.Comment("0.3.1"), CI, Cosign), manifest, "0.3.0", ks},
		{"another kind", s.sign(manifest, Base.Comment("0.3.0"), CI, Cosign), manifest, "0.3.0", ks},
		{"the old release key's comment", s.sign(manifest, "devvm 0.3.0", CI, Cosign), manifest, "0.3.0", ks},
		{"one comment right", map[Role][]byte{CI: s[CI].Sign(manifest, good), Cosign: s[Cosign].Sign(manifest, "devvm 0.3.0")}, manifest, "0.3.0", ks},
		{"the manifest changed", s.sign(manifest, good, CI, Cosign), append([]byte("x"), manifest...), "0.3.0", ks},
		{"the other kind's keys", s.sign(manifest, good, CI, Cosign), manifest, "0.3.0", s.keys(t, Base)},
		{"no keys", s.sign(manifest, good, CI, Cosign), manifest, "0.3.0", Keys{}},
		{"a role that isn't one", map[Role][]byte{CI: s[CI].Sign(manifest, good), "legacy": s[Cosign].Sign(manifest, good)}, manifest, "0.3.0", ks},
	} {
		if err := tc.keys.Check(tc.manifest, tc.sigs, tc.subject); err == nil {
			t.Errorf("%s: checked out", tc.name)
		}
	}
}

// Two roles' keys that are one key count once: Keys never holds such a
// pair, as NewKeys refuses it, but Check counts signers, not roles.
func TestKeysCheckCountsSigners(t *testing.T) {
	s := newSigners()
	ks := s.keys(t, Release)
	ks.keys[Cosign] = ks.keys[CI]
	manifest := []byte("m\n")
	sigs := map[Role][]byte{CI: s[CI].Sign(manifest, Release.Comment("1.0.0")), Cosign: s[CI].Sign(manifest, Release.Comment("1.0.0"))}
	if err := ks.Check(manifest, sigs, "1.0.0"); err == nil {
		t.Error("one key's two signatures checked out")
	}
}

// FuzzKeysCheck: whatever each role's signature file, the manifest and the subject asked for,
// a manifest checks out only when it's the one signed, the subject is the one signed, and at
// least two roles' files are each a signature of it by that role's own key (FuzzCheck holds
// one key's check to what its holder signed).
func FuzzKeysCheck(f *testing.F) {
	s := newSigners()
	ks := s.keys(f, Release)
	manifest := []byte("abc123  devvm-0.3.0-darwin-arm64.tar.gz\n")
	good := Release.Comment("0.3.0")
	signed := map[Role][]byte{CI: s[CI].Sign(manifest, good), Cosign: s[Cosign].Sign(manifest, good), Recovery: s[Recovery].Sign(manifest, good)}
	seeds := [][3]string{
		{string(signed[CI]), string(signed[Cosign]), ""},
		{"", string(signed[Cosign]), string(signed[Recovery])},
		{string(signed[CI]), "nope\n", ""},
		{string(signed[CI]), string(signed[CI]), string(signed[CI])},
		{strings.ReplaceAll(string(signed[CI]), "\n", "\r\n"), string(signed[Recovery]) + "\n", ""},
	}
	for _, seed := range seeds {
		for _, subject := range []string{"0.3.0", "0.3.0\r", "0.3.1", ""} {
			f.Add(manifest, seed[0], seed[1], seed[2], subject)
		}
	}
	f.Fuzz(func(t *testing.T, m []byte, ci, cosign, recovery, subject string) {
		sigs := map[Role][]byte{}
		genuine := 0
		for r, sig := range map[Role]string{CI: ci, Cosign: cosign, Recovery: recovery} {
			if sig == "" {
				continue
			}
			sigs[r] = []byte(sig)
			if own, err := ParsePublicKey(s[r].Public()); err == nil && own.Check(manifest, []byte(sig), good) == nil {
				genuine++
			}
		}
		if ks.Check(m, sigs, subject) == nil && (string(m) != string(manifest) || subject != "0.3.0" || genuine < 2) {
			t.Fatalf("checked out %q for %q with %d of the signatures made", m, subject, genuine)
		}
	})
}

// Verify checks a manifest whose subject the reader doesn't know yet, as
// devvm checks a base's index before it decodes it: two of three roles'
// signatures, each with its own role's key, whose trusted comments are
// one comment of the kind, which it returns the subject of. One
// signature, one key in two roles, another kind's or another key's
// signature, two different comments among those counted, a changed
// manifest and the zero Keys check nothing out.
func TestKeysVerify(t *testing.T) {
	s := newSigners()
	ks := s.keys(t, Base)
	m := []byte("index\n")
	good := Base.Comment("1 20261209031700 2027-01-08")
	for _, roles := range [][]Role{{CI, Cosign}, {CI, Recovery}, {Cosign, Recovery}, {CI, Cosign, Recovery}} {
		got, err := ks.Verify(m, s.sign(m, good, roles...))
		if err != nil || got != "1 20261209031700 2027-01-08" {
			t.Errorf("%v: %q, %v", roles, got, err)
		}
	}
	// A third signature that doesn't verify at all isn't counted.
	sigs := s.sign(m, good, CI, Recovery)
	sigs[Cosign] = []byte("nope\n")
	if got, err := ks.Verify(m, sigs); err != nil || got != "1 20261209031700 2027-01-08" {
		t.Errorf("two of three with a bad third: %q, %v", got, err)
	}
	other := minisigntest.NewKey()
	for _, tc := range []struct {
		name string
		sigs map[Role][]byte
		m    []byte
		keys Keys
	}{
		{"none", map[Role][]byte{}, m, ks},
		{"one", s.sign(m, good, Cosign), m, ks},
		{"one key's signature in two roles", map[Role][]byte{CI: s[CI].Sign(m, good), Cosign: s[CI].Sign(m, good)}, m, ks},
		{"another key's", map[Role][]byte{CI: s[CI].Sign(m, good), Cosign: other.Sign(m, good)}, m, ks},
		{"two comments", map[Role][]byte{CI: s[CI].Sign(m, good), Cosign: s[Cosign].Sign(m, Base.Comment("1 20261209031701 2027-01-08"))}, m, ks},
		{"a third comment among three", map[Role][]byte{
			CI: s[CI].Sign(m, good), Cosign: s[Cosign].Sign(m, good), Recovery: s[Recovery].Sign(m, Base.Comment("1 20261209031701 2027-01-08")),
		}, m, ks},
		{"another kind's comment", s.sign(m, Release.Comment("1 20261209031700 2027-01-08"), CI, Cosign), m, ks},
		{"an empty comment first", map[Role][]byte{CI: s[CI].Sign(m, ""), Cosign: s[Cosign].Sign(m, good)}, m, ks},
		{"no subject", s.sign(m, "devvm-base ", CI, Cosign), m, ks},
		{"the kind alone", s.sign(m, "devvm-base", CI, Cosign), m, ks},
		{"the release keys", s.sign(m, good, CI, Cosign), m, s.keys(t, Release)},
		{"the manifest changed", s.sign(m, good, CI, Cosign), []byte("index!\n"), ks},
		{"no keys", s.sign(m, good, CI, Cosign), m, Keys{}},
		{"a role that isn't one", map[Role][]byte{CI: s[CI].Sign(m, good), "legacy": s[Cosign].Sign(m, good)}, m, ks},
	} {
		if got, err := tc.keys.Verify(tc.m, tc.sigs); err == nil || got != "" {
			t.Errorf("%s: %q, %v", tc.name, got, err)
		}
	}
}

// FuzzKeysVerify: whatever each role's signature file and the manifest,
// Verify returns a subject only for the manifest signed, and only one
// that at least two roles' own keys signed it with.
func FuzzKeysVerify(f *testing.F) {
	s := newSigners()
	ks := s.keys(f, Base)
	m := []byte("index\n")
	signed := map[Role][]byte{}
	for _, r := range Roles() {
		signed[r] = s[r].Sign(m, Base.Comment("1 2 2027-01-01"))
	}
	f.Add(m, string(signed[CI]), string(signed[Cosign]), "")
	f.Add(m, string(signed[CI]), string(s[Cosign].Sign(m, Base.Comment("1 3 2027-01-01"))), string(signed[Recovery]))
	f.Add(m, string(signed[CI]), string(signed[CI]), "nope\n")
	f.Fuzz(func(t *testing.T, data []byte, ci, cosign, recovery string) {
		sigs := map[Role][]byte{}
		for r, sig := range map[Role]string{CI: ci, Cosign: cosign, Recovery: recovery} {
			if sig != "" {
				sigs[r] = []byte(sig)
			}
		}
		subject, err := ks.Verify(data, sigs)
		if err != nil {
			return
		}
		genuine := 0
		for r, sig := range sigs {
			if own, perr := ParsePublicKey(s[r].Public()); perr == nil && own.Check(data, sig, Base.Comment(subject)) == nil {
				genuine++
			}
		}
		if string(data) != string(m) || genuine < 2 {
			t.Fatalf("verified %q as %q with %d of its signatures", data, subject, genuine)
		}
	})
}

// CheckRole checks one role's signature with that role's key alone, and
// its trusted comment, so a builder can check another's before it signs
// too; another role's key, another subject, a role that isn't one and the
// zero Keys check nothing out.
func TestKeysCheckRole(t *testing.T) {
	s := newSigners()
	ks := s.keys(t, Base)
	m := []byte("index\n")
	sig := s[CI].Sign(m, Base.Comment("1 41 2026-12-31"))
	if err := ks.CheckRole(CI, m, sig, "1 41 2026-12-31"); err != nil {
		t.Errorf("CI's own signature: %v", err)
	}
	for name, err := range map[string]error{
		"another role's key": ks.CheckRole(Cosign, m, sig, "1 41 2026-12-31"),
		"another subject":    ks.CheckRole(CI, m, sig, "1 42 2026-12-31"),
		"another kind":       s.keys(t, Release).CheckRole(CI, m, sig, "1 41 2026-12-31"),
		"no role":            ks.CheckRole("admin", m, sig, "1 41 2026-12-31"),
		"the zero Keys":      Keys{}.CheckRole(CI, m, sig, "1 41 2026-12-31"),
	} {
		if err == nil {
			t.Errorf("%s: checked out", name)
		}
	}
}
