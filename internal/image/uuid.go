package image

import (
	"crypto/sha256"
	"encoding/hex"
)

// A slim base's file systems are made with UUIDs of their keys
// (assets/slim/build.sh's uuid, and bundle.sh's): the root's and the
// template's of the root's key, the modules images' of the bundle's, so a
// file system names the key it was built under, and one put under another
// key is told apart.

// SeedUUID is the UUID build.sh's uuid makes from seed: the first 16
// bytes of its SHA-256, the version nibble 4 and the variant nibble 8.
func SeedUUID(seed string) [16]byte {
	sum := sha256.Sum256([]byte(seed))
	h := []byte(hex.EncodeToString(sum[:16]))
	h[12], h[16] = '4', '8'
	var u [16]byte
	_, _ = hex.Decode(u[:], h) // hex it just encoded
	return u
}

// RootUUID is the UUID of the root of key's EROFS image.
func RootUUID(key string) [16]byte { return SeedUUID("devvm-root " + key) }

// DiskUUID is the UUID of the template of the root of key, an ext4 file
// system.
func DiskUUID(key string) [16]byte { return SeedUUID("devvm-disk " + key) }

// ModulesUUID is the UUID of the kernel bundle of key's modules image:
// set is subset or full.
func ModulesUUID(key, set string) [16]byte { return SeedUUID("devvm-mods " + key + " " + set) }
