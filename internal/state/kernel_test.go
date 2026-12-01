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
	want := KernelPin{Current: "0123456789ab", Made: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)}
	if err := WriteKernelPin(d, want); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadKernelPin(d); err != nil || got.Current != want.Current || !got.Made.Equal(want.Made) {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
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
