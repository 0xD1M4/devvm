package assets

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"testing"
)

// Every devvm/ file the guest reads of a modules image, the shim's meta
// and devvm-kmod's snapshot, is one bundle.sh writes into it: a missing
// one would power every VM off, or fail every DKMS rebuild.
func TestModulesImageFiles(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("slim/" + name) //nolint:gosec // the repo's own files
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	written := map[string]bool{}
	for _, m := range regexp.MustCompile(`> "\$sub/devvm/([a-z-]+)"`).FindAllStringSubmatch(read("bundle.sh"), -1) {
		written[m[1]] = true
	}
	var needed []string
	for _, m := range regexp.MustCompile(`(?m)^\s*meta [a-z_]+ ([a-z-]+)$`).FindAllStringSubmatch(read("overlay-init"), -1) {
		needed = append(needed, m[1])
	}
	for _, m := range regexp.MustCompile(`"\$mods/devvm/([a-z-]+)"`).FindAllStringSubmatch(read("devvm-kmod"), -1) {
		needed = append(needed, m[1])
	}
	if len(needed) < 4 {
		t.Fatalf("read only %q: the patterns no longer match the scripts", needed)
	}
	for _, n := range needed {
		if !written[n] {
			t.Errorf("the guest reads devvm/%s, which bundle.sh doesn't write (it writes %q)", n, slices.Sorted(maps.Keys(written)))
		}
	}
}
