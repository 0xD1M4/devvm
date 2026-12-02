package state

import (
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"
)

// The current kernel bundle reads back as written; none made current is
// fs.ErrNotExist; a bundle that isn't a key is neither written nor read,
// as it names a folder.
func TestKernelPin(t *testing.T) {
	d := testDirs(t)
	if _, err := ReadKernelPin(d); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("none current: %v", err)
	}
	want := KernelPin{Current: "0123456789ab", Snapshot: "20261128T000000Z", Made: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)}
	if err := WriteKernelPin(d, want); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadKernelPin(d); err != nil || got.Current != want.Current || got.Snapshot != want.Snapshot || !got.Made.Equal(want.Made) {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
	var corrupt *CorruptError
	if err := WriteKernelPin(d, KernelPin{Current: "0123456789ab", Snapshot: "latest/../x"}); !errors.As(err, &corrupt) {
		t.Errorf("a snapshot that isn't a time: %v", err)
	}
	// The bundle it replaced is a key too, or none.
	if err := WriteKernelPin(d, KernelPin{Current: "0123456789ab", Replaced: "../x"}); !errors.As(err, &corrupt) {
		t.Errorf("a replaced bundle that isn't a key: written, %v", err)
	}
	if err := os.WriteFile(d.KernelPin(), []byte(`{"current": "0123456789ab", "replaced": "../x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKernelPin(d); !errors.As(err, &corrupt) {
		t.Errorf("a replaced bundle that isn't a key: read, %v", err)
	}
	if err := WriteKernelPin(d, KernelPin{Current: "0123456789ab", Replaced: "ba9876543210"}); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadKernelPin(d); err != nil || got.Replaced != "ba9876543210" {
		t.Errorf("the bundle it replaced: %+v, %v", got, err)
	}
	for _, bad := range []string{"", "../x", "0123456789AB", "0123456789abc"} {
		var corrupt *CorruptError
		if err := WriteKernelPin(d, KernelPin{Current: bad}); !errors.As(err, &corrupt) {
			t.Errorf("%q: written, %v", bad, err)
		}
		if err := os.WriteFile(d.KernelPin(), []byte(`{"current": "`+bad+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadKernelPin(d); !errors.As(err, &corrupt) {
			t.Errorf("%q: read, %v", bad, err)
		}
	}
}
