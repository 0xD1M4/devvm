package ubuntu

import (
	"errors"
	"strings"
	"testing"
)

// Newer orders versions as dpkg does, and for none, takes any version.
func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"1.0", "", true}, {"1.0_1", "", false}, {"1.1", "1.0", true}, {"1.0", "1.0", false}, {"1.0_1", "1.0", false}} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// A list's entries come one at a time with their fields, a continuation
// line its field's and an empty value read; a line that's neither, and an
// entry over its cap, are ErrEntry.
func TestEntries(t *testing.T) {
	list := "Package: git\nVersion: 1:2.51\nDescription: a\n more\nEmpty:\n\n\nPackage: vim\nVersion: 9\n"
	var got []string
	err := Entries(strings.NewReader(list), 1<<10, 1<<10, func(_ string, f map[string]string) error {
		got = append(got, f["Package"]+"="+f["Version"]+"|"+f["Description"]+"|"+f["Empty"])
		return nil
	})
	if err != nil || strings.Join(got, ",") != "git=1:2.51|a|,vim=9||" {
		t.Errorf("Entries: %q, %v", got, err)
	}
	if err := Entries(strings.NewReader("Package: x\nnot a field\n"), 1<<10, 1<<10, func(string, map[string]string) error { return nil }); !errors.Is(err, ErrEntry) {
		t.Errorf("a line that isn't a field: %v", err)
	}
	if err := Entries(strings.NewReader("Package: "+strings.Repeat("x", 2000)+"\n"), 1<<12, 1<<10, func(string, map[string]string) error { return nil }); !errors.Is(err, ErrEntry) {
		t.Errorf("an entry over its cap: %v", err)
	}
	stop := errors.New("stop")
	if err := Entries(strings.NewReader(list), 1<<10, 1<<10, func(string, map[string]string) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("each's error: %v", err)
	}
}
