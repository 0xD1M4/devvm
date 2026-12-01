package state

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"strings"
	"testing"
	"time"
)

// The pinned snapshot reads back as written; none pinned is
// fs.ErrNotExist; a pin whose fields aren't a pin's is neither written nor
// read, as they go into base's key and the build's apt sources.
func TestSnapshotPin(t *testing.T) {
	d := testDirs(t)
	if _, err := ReadSnapshotPin(d); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("none pinned: %v", err)
	}
	want := SnapshotPin{
		Time: "20261128T000000Z",
		InRelease: map[string]string{
			"resolute": strings.Repeat("a", 64), "resolute-updates": strings.Repeat("b", 64), "resolute-security": strings.Repeat("c", 64),
		},
		Pinned: time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC),
	}
	if err := WriteSnapshotPin(d, want); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSnapshotPin(d); err != nil || got.Time != want.Time || !maps.Equal(got.InRelease, want.InRelease) || !got.Pinned.Equal(want.Pinned) {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
	for name, change := range map[string]func(*SnapshotPin){
		"a time that isn't one": func(p *SnapshotPin) { p.Time = "latest" },
		"a time with a path":    func(p *SnapshotPin) { p.Time = "20261128T000000Z/../x" },
		"no InRelease":          func(p *SnapshotPin) { p.InRelease = nil },
		"a suite with a path":   func(p *SnapshotPin) { p.InRelease = map[string]string{"../resolute": strings.Repeat("a", 64)} },
		"a SHA-256 with more":   func(p *SnapshotPin) { p.InRelease = map[string]string{"resolute": strings.Repeat("a", 64) + `"`} },
	} {
		p := want
		change(&p)
		var corrupt *CorruptError
		if err := WriteSnapshotPin(d, p); !errors.As(err, &corrupt) {
			t.Errorf("%s: written, %v", name, err)
		}
		// Each field as it changed, the others as they were.
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d.SnapshotPin(), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSnapshotPin(d); !errors.As(err, &corrupt) {
			t.Errorf("%s: read, %v", name, err)
		}
	}
}
