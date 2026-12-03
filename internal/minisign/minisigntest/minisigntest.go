// Package minisigntest signs as minisign does, with key pairs a test
// makes, for the tests of what checks a signature: internal/minisign's,
// devvm upgrade's (upgradetest) and the CLI tests' release server.
package minisigntest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"

	"golang.org/x/crypto/blake2b"
)

// A Key is a minisign key pair of the test's own.
type Key struct {
	id   [8]byte
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

// NewKey makes a key pair.
func NewKey() Key {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	k := Key{pub: pub, priv: priv}
	copy(k.id[:], pub[:8])
	return k
}

// WithID is k with the key ID id, as another key pair that minisign gave
// the same ID would have.
func (k Key) WithID(id [8]byte) Key {
	k.id = id
	return k
}

// Public is the public key's base64 line, as minisign -P takes it.
func (k Key) Public() string {
	raw := append(append([]byte("Ed"), k.id[:]...), k.pub...)
	return base64.StdEncoding.EncodeToString(raw)
}

// SecretFile is k's secret key file, as minisign -G -W writes one with no
// password: an untrusted comment, then base64 of the algorithm, no KDF,
// BLAKE2b's name, a zero salt and limits, the key ID, the secret key and
// a zero checksum, which minisign leaves for a key it doesn't encrypt.
func (k Key) SecretFile() []byte {
	raw := append([]byte("Ed\x00\x00B2"), make([]byte, 32+8+8)...)
	raw = append(append(append(raw, k.id[:]...), k.priv...), make([]byte, blake2b.Size256)...)
	return []byte("untrusted comment: minisign secret key\n" + base64.StdEncoding.EncodeToString(raw) + "\n")
}

// Sign returns a minisign signature file for data, prehashed (ED), with
// trusted as its trusted comment, as minisign -S -t writes it.
func (k Key) Sign(data []byte, trusted string) []byte {
	sum := blake2b.Sum512(data)
	sig := ed25519.Sign(k.priv, sum[:])
	global := ed25519.Sign(k.priv, append(bytes.Clone(sig), trusted...))
	line := append(append([]byte("ED"), k.id[:]...), sig...)
	return []byte("untrusted comment: signature from minisign secret key\n" +
		base64.StdEncoding.EncodeToString(line) + "\n" +
		"trusted comment: " + trusted + "\n" +
		base64.StdEncoding.EncodeToString(global) + "\n")
}
