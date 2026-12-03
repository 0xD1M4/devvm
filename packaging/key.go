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
	"strings"
)

// files is this folder, the keys among it once they exist.
//
//go:embed *
var files embed.FS

// MinisignKey is the old release key's public half, as minisign -P takes
// it (minisign.pub's second line), or "" when this build has none.
func MinisignKey() string { return publicKey("minisign.pub") }

// Key is the public half of the key in keys/name, such as release-ci.pub
// (minisign.KeyFile), as minisign -P takes it, or "" when this build has
// none.
func Key(name string) string { return publicKey("keys/" + name) }

// Placeholder is whether the key in keys/name is a placeholder: a key
// marked PLACEHOLDER in its comment, a stand-in whose secret half nobody
// holds, which scripts/release.sh refuses to build a release with, and
// which no devvm trusts. None is committed: keys/ has no key until the
// real ones are made.
func Placeholder(name string) bool {
	b, err := files.ReadFile("keys/" + name)
	return err == nil && placeholder(b)
}

// placeholder is whether a key file, as minisign writes one, is marked
// PLACEHOLDER in its comment, its first line.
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
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		return ""
	}
	return strings.TrimSpace(lines[1])
}
