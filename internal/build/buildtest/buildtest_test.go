package buildtest

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/fstest"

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
