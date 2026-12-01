package buildtest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// Out's template reads back through Go's tar as a file of its size, its
// superblock at 1024 and zeros everywhere else.
func TestOutTemplateIsSparse(t *testing.T) {
	assets := fstest.MapFS{}
	for _, f := range image.BundleFiles() {
		assets["slim/"+f] = &fstest.MapFile{Data: []byte(f)}
	}
	s := Slim{Key: ubuntutest.NewKey(), Arch: "arm64", At: "20261128T000000Z", Assets: assets, TemplateSize: 64 << 20}
	files, err := s.Files()
	if err != nil {
		t.Fatal(err)
	}
	out := s.Out(files)
	if len(out) > 64<<10 {
		t.Errorf("the stream is %d bytes", len(out))
	}
	tr := tar.NewReader(bytes.NewReader(out))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatal("no template")
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name != "./template.raw" {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]byte, 64<<20)
		copy(want[1024:], Ext4Super("devvm-disk", 64<<20))
		if h.Size != 64<<20 || !bytes.Equal(b, want) {
			t.Errorf("the template: %d bytes, %d read", h.Size, len(b))
		}
		return
	}
}

// A bundle's build alone gives back the bundle's files without the root
// or a template, with the full set's image when it's asked for.
func TestBundleOut(t *testing.T) {
	assets := fstest.MapFS{}
	for _, f := range image.BundleFiles() {
		assets["slim/"+f] = &fstest.MapFile{Data: []byte(f)}
	}
	s := Slim{Key: ubuntutest.NewKey(), Arch: "arm64", At: "20261128T000000Z", Assets: assets}
	for _, full := range []bool{false, true} {
		files, err := s.Bundle(full)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		tr := tar.NewReader(bytes.NewReader(BundleOut(files)))
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, h.Name)
		}
		want := []string{"./bundle.txt", "./config", "./initrd", "./kernel", "./modules.erofs", "./modules.map"}
		if full {
			want = []string{"./bundle.txt", "./config", "./initrd", "./kernel", "./modules-full.erofs", "./modules.erofs", "./modules.map"}
		}
		if !slices.Equal(names, want) {
			t.Errorf("full %v: %q, want %q", full, names, want)
		}
	}
}

// The live archive has each pocket with updates, its InRelease naming its
// gzipped list for the architecture, which names the kernel.
func TestLive(t *testing.T) {
	s := Slim{Key: ubuntutest.NewKey(), Arch: "arm64"}
	dir := t.TempDir()
	if err := s.Live(dir, "7.0.0-45", "7.0.0-45.45", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, suite := range []string{"resolute-updates", "resolute-security"} {
		in, err := os.ReadFile(filepath.Join(dir, "dists", suite, "InRelease")) //nolint:gosec // the test's own folder
		if err != nil || !bytes.Contains(in, []byte(" main/binary-arm64/Packages.gz\n")) {
			t.Errorf("%s's InRelease: %v", suite, err)
		}
		gz, err := os.ReadFile(filepath.Join(dir, "dists", suite, "main", "binary-arm64", "Packages.gz")) //nolint:gosec // the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			t.Fatal(err)
		}
		list, err := io.ReadAll(zr)
		if err != nil || !bytes.Contains(list, []byte("Depends: linux-image-7.0.0-45-generic\n")) {
			t.Errorf("%s's list: %s, %v", suite, list, err)
		}
	}
}
