package state

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// What this machine accepted of the published base reads back as written;
// none accepted is fs.ErrNotExist; a record whose fields aren't one's is
// neither written nor read, nor is a file that isn't JSON, so a damaged
// record fails closed rather than reading as none, which would let an
// older base back in.
func TestPublished(t *testing.T) {
	d := testDirs(t)
	if _, err := ReadPublished(d); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("none accepted: %v", err)
	}
	want := Published{
		Serial: 20261209031700, Snapshot: "20261209T000000Z", Index: strings.Repeat("a", 64),
		Read: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
	}
	if err := WritePublished(d, want); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPublished(d); err != nil || got.Serial != want.Serial || got.Snapshot != want.Snapshot || got.Index != want.Index || !got.Read.Equal(want.Read) {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
	// No snapshot yet: an index accepted, but none downloaded.
	none := want
	none.Snapshot = ""
	if err := WritePublished(d, none); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPublished(d); err != nil || got.Snapshot != "" || got.Serial != want.Serial {
		t.Errorf("no snapshot: %+v, %v", got, err)
	}
	for name, change := range map[string]func(*Published){
		"no serial":             func(p *Published) { p.Serial = 0 },
		"a snapshot that isn't": func(p *Published) { p.Snapshot = "latest" },
		"an index that isn't":   func(p *Published) { p.Index = "x" },
	} {
		p := want
		change(&p)
		var corrupt *CorruptError
		if err := WritePublished(d, p); !errors.As(err, &corrupt) {
			t.Errorf("%s: written, %v", name, err)
		}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d.Published(), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPublished(d); !errors.As(err, &corrupt) {
			t.Errorf("%s: read, %v", name, err)
		}
	}
	for name, data := range map[string]string{"not JSON": "{", "empty": "", "a list": "[]"} {
		if err := os.WriteFile(d.Published(), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		var corrupt *CorruptError
		if _, err := ReadPublished(d); !errors.As(err, &corrupt) {
			t.Errorf("%s: read, %v", name, err)
		}
	}
}
