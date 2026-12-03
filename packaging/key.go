// Package packaging embeds what devvm's releases are packaged with, for
// devvm upgrade: the public halves of the release keys, in keys/, two of
// which sign each release's SHA256SUMS, and minisign.pub, the old release
// key's, which also signs it while releases bridge from that one key to
// the three (scripts/release.sh); and the base keys, in keys/ too, two of
// which sign each published base's index. It's embedded with the rest of
// this folder, so a build without a key still builds, and has no such
// key.
package packaging

import (
	"embed"
	"io/fs"
	"strings"
)

// files is this folder, the keys among it once they exist.
//
//go:embed *
var files embed.FS

// MinisignKey is the old release key's public half, as minisign -P takes
// it (minisign.pub's second line), or "" when this build has none.
func MinisignKey() string { return publicKey("minisign.pub") }

// Trusted is the public half of the key in keys/name that devvm trusts,
// such as release-ci.pub (minisign.KeyFile), as minisign -P takes it, or
// "" when this build has none or it's a placeholder, which nobody holds
// the secret half of. devvm's key checks and devvm-basebuild's read the
// keys through it.
func Trusted(name string) string { return trusted(files, name) }

// trusted is Trusted for the files of fsys.
func trusted(fsys fs.FS, name string) string {
	b, err := fs.ReadFile(fsys, "keys/"+name)
	if err != nil || placeholder(b) {
		return ""
	}
	return keyLine(b)
}

// placeholder is whether a key file, as minisign writes one, is marked
// PLACEHOLDER in its comment, its first line: a stand-in whose secret half
// nobody holds, which scripts/release.sh refuses to build a release with,
// and which no devvm trusts (Trusted). None is committed: keys/ has no key
// until the real ones are made.
func placeholder(file []byte) bool {
	first, _, _ := strings.Cut(string(file), "\n")
	return strings.Contains(first, "PLACEHOLDER")
}

// publicKey is the second line of the minisign public key file at path,
// or "" when there's none.
func publicKey(path string) string {
	b, err := files.ReadFile(path)
	if err != nil {
		return ""
	}
	return keyLine(b)
}

// keyLine is the second line of b, a minisign public key file, or "" when
// it isn't two lines.
func keyLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		return ""
	}
	return strings.TrimSpace(lines[1])
}
