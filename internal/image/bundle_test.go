package image

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/devvmhq/devvm/assets"
)

// bundle is a kernel bundle's input with every field set.
func bundle(t *testing.T) Bundle {
	t.Helper()
	files := fstest.MapFS{}
	for _, f := range BundleFiles() {
		files["slim/"+f] = &fstest.MapFile{Data: []byte("the " + f + "\n")}
	}
	b, err := NewBundle(files, "7.0.0-44.44", "arm64", "20261128T000000Z", "1:1.37.0-7ubuntu1")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The bundle's manifest is what bundle.sh hashes: each input on a line of
// its own, then each of its recipe's files with its SHA-256; its key is
// the first 12 hex digits of the manifest's SHA-256.
func TestBundleManifest(t *testing.T) {
	b := bundle(t)
	want := "package-version 7.0.0-44.44\narch arm64\nsnapshot 20261128T000000Z\nbusybox-static 1:1.37.0-7ubuntu1\n"
	for _, f := range BundleFiles() {
		s := sha256.Sum256([]byte("the " + f + "\n"))
		want += "file " + f + " " + hex.EncodeToString(s[:]) + "\n"
	}
	if got := b.Manifest(); got != want {
		t.Errorf("manifest:\n%s\nwant:\n%s", got, want)
	}
	s := sha256.Sum256([]byte(want))
	if b.Key() != hex.EncodeToString(s[:])[:12] || !IsKey(b.Key()) {
		t.Errorf("key %q", b.Key())
	}
}

// Each of the bundle's inputs changes its key: the kernel's package
// version, the architecture, the snapshot, busybox-static's version and
// each file of its recipe.
func TestBundleKeyChanges(t *testing.T) {
	first := bundle(t).Key()
	for name, change := range map[string]func(b *Bundle){
		"the package version": func(b *Bundle) { b.PackageVersion = "7.0.0-45.45" },
		"the architecture":    func(b *Bundle) { b.Arch = "amd64" },
		"the snapshot":        func(b *Bundle) { b.Snapshot = "20261129T000000Z" },
		"busybox's version":   func(b *Bundle) { b.Busybox = "1:1.37.0-7ubuntu2" },
		"the subset's list":   func(b *Bundle) { b.Files[1].Sum = strings.Repeat("0", 64) },
	} {
		b := bundle(t)
		change(&b)
		if b.Key() == first {
			t.Errorf("%s: the same key", name)
		}
	}
}

// bundle.sh writes the same manifest as Go does, from devvm's own files,
// so the key the build gives back is the one devvm works out.
func TestBundleManifestAgrees(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("no sha256sum")
	}
	sub, err := fs.Sub(assets.FS, "slim")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "slim")
	if err := os.CopyFS(dir, sub); err != nil {
		t.Fatal(err)
	}
	args := []string{"7.0.0-44.44", "arm64", "20261128T000000Z", "1:1.37.0-7ubuntu1"}
	out, err := exec.CommandContext(t.Context(), "bash", append([]string{filepath.Join(dir, "bundle.sh"), "--manifest"}, args...)...).Output() //nolint:gosec // devvm's own script
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewBundle(assets.FS, args[0], args[1], args[2], args[3])
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != b.Manifest() {
		t.Errorf("bundle.sh:\n%s\nGo:\n%s", out, b.Manifest())
	}
}

// A bundle needs each of its recipe's files.
func TestNewBundleMissingFile(t *testing.T) {
	if _, err := NewBundle(fstest.MapFS{}, "7.0.0-44.44", "arm64", "20261128T000000Z", "1"); err == nil {
		t.Error("a bundle without its recipe's files")
	}
}
