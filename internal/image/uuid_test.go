package image

import (
	"encoding/hex"
	"strings"
	"testing"
)

// SeedUUID makes the UUIDs build.sh's uuid does, worked out by the shell
// function itself: the root's of a key, and a bundle's subset's.
func TestSeedUUID(t *testing.T) {
	for got, want := range map[[16]byte]string{
		RootUUID("0123456789ab"):              "a2bc4e16-5cb3-4874-8394-10095ce63e3f",
		ModulesUUID("abcdefabcdef", "subset"): "e406f668-83c9-41b8-8f5c-5e7438bb3f6b",
	} {
		if s := hex.EncodeToString(got[:]); s != strings.ReplaceAll(want, "-", "") {
			t.Errorf("got %s, want %s", s, want)
		}
	}
	if RootUUID("0123456789ab") == DiskUUID("0123456789ab") || ModulesUUID("k", "subset") == ModulesUUID("k", "full") {
		t.Error("two file systems of one key with one UUID")
	}
}
