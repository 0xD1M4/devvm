package kernel

import (
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
)

// A stopped slim VM's kernel at its start: a new VM boots the current
// bundle, one that has it stays, and one that doesn't moves, falling back
// to the kernel it had. One with DKMS modules is asked first, and so is
// one whose kernel didn't boot it before, DKMS or not; a change of
// module set alone is a move too.
func TestDecide(t *testing.T) {
	a, b := Boot{Bundle: "aaaaaaaaaaaa"}, Boot{Bundle: "bbbbbbbbbbbb"}
	bFull := Boot{Bundle: b.Bundle, Full: true}
	for _, c := range []struct {
		name string
		k    InVM
		want Boot
		move Move
	}{
		{"a new VM", InVM{}, b, Move{Boot: b}},
		{"a new VM with DKMS", InVM{DKMS: true}, b, Move{Boot: b}},
		{"already there", InVM{Boot: b, DKMS: true}, b, Move{Boot: b}},
		{"a move", InVM{Boot: a}, b, Move{Boot: b, From: a}},
		{"a move back", InVM{Boot: b, Previous: a}, a, Move{Boot: a, From: b}},
		{"a move with DKMS", InVM{Boot: a, DKMS: true}, b, Move{Boot: b, From: a, Ask: AskDKMS}},
		{"a kernel that didn't boot", InVM{Boot: a, Failed: b}, b, Move{Boot: b, From: a, Ask: AskFailed}},
		{"another kernel than the one that didn't", InVM{Boot: a, Failed: b}, bFull, Move{Boot: bFull, From: a}},
		{"the full set", InVM{Boot: b}, bFull, Move{Boot: bFull, From: b}},
		{"the full set with DKMS", InVM{Boot: b, DKMS: true}, bFull, Move{Boot: bFull, From: b, Ask: AskDKMS}},
		// A move on trial whose checks failed: the VM's kernel is its
		// previous, and the failed one is asked about.
		{"checks failed", InVM{Boot: b, Previous: a, Unchecked: true, Failed: b}, b, Move{Boot: b, From: a, Ask: AskFailed}},
		{"checks failed, back", InVM{Boot: b, Previous: a, Unchecked: true, Failed: b}, a, Move{Boot: a}},
		{"a start cut short", InVM{Boot: b, Previous: a, Unchecked: true}, b, Move{Boot: b, From: a}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := Decide(c.k, c.want)
			if got != c.move {
				t.Fatalf("Decide = %+v, want %+v", got, c.move)
			}
			if got.Moves() != !c.move.From.IsZero() {
				t.Errorf("Moves = %v", got.Moves())
			}
			own := c.k.Settled().Boot
			stay, back := got.Stay(), got
			if got.Moves() {
				back = Move{Boot: own}
			}
			if stay != back {
				t.Errorf("Stay = %+v, want %+v", stay, back)
			}
			fb, ok := got.FallBack()
			if ok != got.Moves() || ok && fb != (Move{Boot: own}) {
				t.Errorf("FallBack = %+v, %v", fb, ok)
			}
			if got.Changes() != got.Moves() {
				t.Errorf("Changes = %v", got.Changes())
			}
		})
	}
	// A switch to its kernel's subset changes its modules, and is kept
	// when it stays or falls back.
	sw := Move{Boot: b, From: a, Switched: true}
	if !(Move{Boot: a, Switched: true}).Changes() || sw.Stay() != (Move{Boot: a, Switched: true}) {
		t.Errorf("switched: %+v", sw.Stay())
	}
	if fb, _ := sw.FallBack(); fb != (Move{Boot: a, Switched: true}) {
		t.Errorf("switched fallback: %+v", fb)
	}
}

// Booting a kernel keeps the one before as the previous, and forgets
// that kernel's failure; booting the same one changes nothing else. A
// move is on trial until its checks pass: one that fails them is recorded
// as failed, and the VM's kernel is still the one it moved from, its
// previous, as is one whose start was cut short before the checks.
func TestBooted(t *testing.T) {
	a, b := Boot{Bundle: "aaaaaaaaaaaa"}, Boot{Bundle: "bbbbbbbbbbbb"}
	if got := (InVM{}).Booted(Move{Boot: a}); got != (InVM{Boot: a}) {
		t.Errorf("first boot: %+v", got)
	}
	trial := InVM{Boot: b, Previous: a, Unchecked: true, DKMS: true}
	if got := (InVM{Boot: a, Failed: b, DKMS: true}).Booted(Move{Boot: b, From: a}); got != trial {
		t.Errorf("a move: %+v", got)
	}
	if got := (InVM{Boot: b, Previous: a}).Booted(Move{Boot: b}); got != (InVM{Boot: b, Previous: a}) {
		t.Errorf("the same: %+v", got)
	}
	if got := (InVM{Boot: a, Failed: b}).Booted(Move{Boot: a}); got != (InVM{Boot: a, Failed: b}) {
		t.Errorf("a fallback keeps the failure: %+v", got)
	}
	// Checked: its own; failed: settled on its previous.
	if got := trial.Checked(); got != (InVM{Boot: b, Previous: a, DKMS: true}) || got.Settled() != got {
		t.Errorf("checked: %+v", got)
	}
	failed := trial.ChecksFailed()
	if failed != (InVM{Boot: b, Previous: a, Unchecked: true, Failed: b, DKMS: true}) {
		t.Errorf("checks failed: %+v", failed)
	}
	if got := failed.Settled(); got != (InVM{Boot: a, Failed: b, DKMS: true}) {
		t.Errorf("settled after its checks failed: %+v", got)
	}
	if got := trial.Settled(); got != (InVM{Boot: a, DKMS: true}) {
		t.Errorf("settled after a start cut short: %+v", got)
	}
	if got := (InVM{Boot: a}).ChecksFailed(); got != (InVM{Boot: a}) {
		t.Errorf("checks failed on its own kernel: %+v", got)
	}
	// Starting on the kernel it moved from, after its checks failed.
	if got := failed.Booted(Move{Boot: a}); got != (InVM{Boot: a, Failed: b, DKMS: true}) {
		t.Errorf("the fallback's boot: %+v", got)
	}
}

// A bundle's record reads as bundle.sh writes it, and anything else is
// refused: a line it doesn't know, a line twice, a word with other
// characters, a release that isn't a kernel's or isn't its package
// version's, a key that isn't one, and one too long.
func TestParseRecord(t *testing.T) {
	good := "key 0123456789ab\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\n" +
		"snapshot 20261128T000000Z\nbusybox-static 1:1.37.0-6ubuntu3\n" +
		"deb linux-image-unsigned-7.0.0-44-generic 7.0.0-44.44 " + strings.Repeat("a", 64) + "\n"
	rec, err := ParseRecord([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Key != "0123456789ab" || rec.PackageVersion != "7.0.0-44.44" || rec.Release != "7.0.0-44-generic" || rec.ABI() != "7.0.0-44" ||
		rec.Arch != "arm64" || rec.Snapshot != "20261128T000000Z" || rec.Busybox != "1:1.37.0-6ubuntu3" || len(rec.Debs) != 1 {
		t.Errorf("read %+v", rec)
	}
	for name, data := range map[string]string{
		"an unknown line":   good + "other x\n",
		"twice":             good + "arch amd64\n",
		"a word":            strings.Replace(good, "arch arm64", "arch arm$64", 1),
		"a short line":      good + "arch\n",
		"a long deb":        good + "deb a b c d\n",
		"not a release":     strings.Replace(good, "release 7.0.0-44-generic", "release 7.0.0-44-lowlatency", 1),
		"another version's": strings.Replace(good, "package-version 7.0.0-44.44", "package-version 7.0.0-45.45", 1),
		"no key":            strings.Replace(good, "key 0123456789ab\n", "", 1),
		"too long":          good + strings.Repeat("deb a b c\n", 8000),
	} {
		if _, err := ParseRecord([]byte(data)); !errors.Is(err, ErrRecord) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A kept bundle is sound when its record is its own, its kernel and
// initrd are what Lima boots on the architecture, and its modules image's
// head is zero; a damaged or missing file of any isn't.
func TestSound(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	key := "0123456789ab"
	kernelHead := make([]byte, 0x240)
	copy(kernelHead, "MZ")
	copy(kernelHead[0x38:], "ARMd")
	var initrd bytes.Buffer
	zw := gzip.NewWriter(&initrd)
	if _, err := zw.Write([]byte("init")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	good := map[string][]byte{
		paths.KernelRecordFile:  []byte("key " + key + "\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\nsnapshot 20261128T000000Z\nbusybox-static 1\n"),
		paths.KernelImageFile:   kernelHead,
		paths.KernelInitrdFile:  initrd.Bytes(),
		paths.KernelModulesFile: make([]byte, 2048),
	}
	write := func(files map[string][]byte) {
		t.Helper()
		if err := os.MkdirAll(d.Kernel(key), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range files {
			if err := os.WriteFile(d.KernelFile(key, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(good)
	if err := Sound(d, key, "arm64"); err != nil {
		t.Fatalf("a good bundle: %v", err)
	}
	if err := Sound(d, key, "amd64"); err == nil {
		t.Error("another architecture's kernel")
	}
	for name := range good {
		write(good)
		if err := os.WriteFile(d.KernelFile(key, name), []byte{1}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Sound(d, key, "arm64"); err == nil {
			t.Errorf("a damaged %s", name)
		}
		if err := os.Remove(d.KernelFile(key, name)); err != nil {
			t.Fatal(err)
		}
		if err := Sound(d, key, "arm64"); err == nil {
			t.Errorf("no %s", name)
		}
	}
}

// A kept bundle's record is read through its own folder's name, must be
// that bundle's, and a link isn't followed; a message names the bundle
// by its version, or its key when the record can't be read.
func TestReadRecord(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	key := "0123456789ab"
	rec := "key " + key + "\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\nsnapshot 20261128T000000Z\nbusybox-static 1\n"
	if err := os.MkdirAll(d.Kernel(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.KernelFile(key, paths.KernelRecordFile), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadRecord(d, key); err != nil || got.PackageVersion != "7.0.0-44.44" {
		t.Fatalf("ReadRecord = %+v, %v", got, err)
	}
	if v := Version(d, key); v != "7.0.0-44.44" {
		t.Errorf("Version = %q", v)
	}
	other := "bbbbbbbbbbbb"
	if err := os.MkdirAll(d.Kernel(other), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(d.KernelFile(key, paths.KernelRecordFile), filepath.Join(d.Kernel(other), paths.KernelRecordFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(d, other); err == nil {
		t.Error("read through a link")
	}
	if err := os.Remove(filepath.Join(d.Kernel(other), paths.KernelRecordFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.KernelFile(other, paths.KernelRecordFile), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(d, other); !errors.Is(err, ErrRecord) {
		t.Errorf("another bundle's record: %v", err)
	}
	if v := Version(d, "cccccccccccc"); v != "cccccccccccc" {
		t.Errorf("Version of a missing record = %q", v)
	}
}
