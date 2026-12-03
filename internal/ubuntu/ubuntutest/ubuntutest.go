// Package ubuntutest signs as Ubuntu's archive does, with an RSA key a
// test makes, standing in for Ubuntu's archive key: for the tests of what
// checks the archive's InRelease files outside internal/ubuntu (a slim
// base's snapshot and packages, and the CLI tests' snapshot archive).
package ubuntutest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A Key is an RSA key pair of the test's own, as OpenPGP's packets have
// it.
type Key struct {
	priv *rsa.PrivateKey
	// Keyring is the public key as a keyring of one packet, which stands
	// in for Ubuntu's archive key (ubuntu.ArchiveKeyring).
	Keyring []byte
}

// OpenPGP's numbers this uses.
const (
	tagSignature = 2
	tagPublicKey = 6
	pubRSA       = 1
	sigText      = 0x01
	hashSHA512   = 10
	subCreated   = 2
)

// NewKey makes a key pair.
func NewKey() Key {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	body := []byte{4, 0, 0, 0, 0, pubRSA}
	body = append(body, mpi(priv.N.Bytes())...)
	body = append(body, mpi(big.NewInt(int64(priv.E)).Bytes())...)
	return Key{priv: priv, Keyring: packet(tagPublicKey, body)}
}

// Clearsign is text clearsigned by k at created, as gpg --clearsign writes
// it: lines starting with a dash escaped, and the signature, SHA-512 over
// RSA, over the lines joined by CR LF without trailing whitespace.
func (k Key) Clearsign(text string, created time.Time) []byte {
	var lines, out []string
	for line := range strings.Lines(strings.TrimSuffix(text, "\n")) {
		line = strings.TrimSuffix(line, "\n")
		lines = append(lines, strings.TrimRight(line, " \t"))
		if strings.HasPrefix(line, "-") {
			line = "- " + line
		}
		out = append(out, line)
	}
	sub := binary.BigEndian.AppendUint32([]byte{5, subCreated}, uint32(created.Unix())) //nolint:gosec // a test's time, after 1970
	signed := append([]byte{4, sigText, pubRSA, hashSHA512}, be16(len(sub))...)
	signed = append(signed, sub...)
	d := sha512.New()
	d.Write([]byte(strings.Join(lines, "\r\n")))
	d.Write(signed)
	d.Write(append([]byte{4, 0xff, 0, 0}, be16(len(signed))...))
	digest := d.Sum(nil)
	value, err := rsa.SignPKCS1v15(rand.Reader, k.priv, crypto.SHA512, digest)
	if err != nil {
		panic(err)
	}
	body := append(append(signed, 0, 0), digest[:2]...)
	body = append(body, mpi(value)...)
	sig := packet(tagSignature, body)
	return []byte("-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n" + strings.Join(out, "\n") + "\n" +
		"-----BEGIN PGP SIGNATURE-----\n\n" + base64.StdEncoding.EncodeToString(sig) + "\n=" +
		base64.StdEncoding.EncodeToString(crc24(sig)) + "\n-----END PGP SIGNATURE-----\n")
}

// InRelease is suite's InRelease, dated date, listing each of lists (by
// its path, main/binary-arm64/Packages: its content) with its SHA-256 and
// size, clearsigned by k at date.
func (k Key) InRelease(suite string, date time.Time, lists map[string][]byte) []byte {
	var b strings.Builder
	b.WriteString("Origin: Ubuntu\nLabel: Ubuntu\nSuite: " + suite + "\nCodename: resolute\nDate: " +
		date.UTC().Format(time.RFC1123) + "\nArchitectures: amd64 arm64\nComponents: main restricted universe multiverse\nSHA256:\n")
	paths := make([]string, 0, len(lists))
	for p := range lists {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		sum := sha256.Sum256(lists[p])
		b.WriteString(" " + hex.EncodeToString(sum[:]) + " " + strconv.Itoa(len(lists[p])) + " " + p + "\n")
	}
	return k.Clearsign(b.String(), date)
}

// mpi is b as an OpenPGP MPI: its bit count, then its bytes without
// leading zeros, which big.Int drops, as a random key's numbers only
// sometimes have them.
func mpi(b []byte) []byte {
	n := new(big.Int).SetBytes(b)
	return append(be16(n.BitLen()), n.Bytes()...)
}

// packet is a new-format packet with a 5-byte length.
func packet(tag byte, body []byte) []byte {
	out := []byte{0xc0 | tag, 255, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(out[2:], uint32(len(body))) //nolint:gosec // a test's packet, under 4 GiB
	return append(out, body...)
}

func be16(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) } //nolint:gosec // a test's lengths, under 64 KiB

// crc24 is OpenPGP's armor checksum, as its 3 bytes.
func crc24(data []byte) []byte {
	const init, poly = 0xB704CE, 0x1864CFB
	c := uint32(init)
	for _, b := range data {
		c ^= uint32(b) << 16
		for range 8 {
			c <<= 1
			if c&0x1000000 != 0 {
				c ^= poly
			}
		}
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], c&0xFFFFFF)
	return b[1:]
}
