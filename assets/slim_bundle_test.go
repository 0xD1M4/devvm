package assets

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every devvm/ file the guest reads of a modules image, the shim's meta
// and devvm-kmod's snapshot and its lists, is one bundle.sh writes into
// it, in the subset's image and the full set's alike: a missing one would
// power every VM off, or fail every DKMS rebuild.
func TestModulesImageFiles(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("slim/" + name) //nolint:gosec // the repo's own files
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	written := map[string]bool{}
	bundle := read("bundle.sh")
	for _, m := range regexp.MustCompile(`> "\$sub/devvm/([a-z-]+)"`).FindAllStringSubmatch(bundle, -1) {
		if strings.Contains(bundle, `> "$full/devvm/`+m[1]+`"`) {
			written[m[1]] = true
		}
	}
	// The snapshot's lists, a folder that archive copies into each image.
	if regexp.MustCompile(`(?m)^archive "\$sub"$`).MatchString(bundle) && regexp.MustCompile(`(?m)^\s*archive "\$full"$`).MatchString(bundle) {
		written["archive"] = true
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
