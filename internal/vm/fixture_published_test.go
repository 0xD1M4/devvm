package vm

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// Every release's frozen state has no published.json, which reads as no
// published base accepted, so the first index it checks is held to its
// signatures and dates alone, then its serial recorded there: whatever it
// says of this devvm (here, no root for it), an older index is refused
// from then on.
func TestFixturesPublished(t *testing.T) {
	for _, c := range fixtureCopies(t) {
		t.Run(c.name(), func(t *testing.T) {
			if _, err := state.ReadPublished(c.dirs); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("published.json: %v", err)
			}
			srv := buildtest.NewBaseServer(t)
			if err := os.MkdirAll(c.dirs.TrustedCAs(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(c.dirs.TrustedCAs(), "base-server.pem"), srv.CA(), 0o600); err != nil {
				t.Fatal(err)
			}
			keys := buildtest.NewBaseSigners()
			i := otherRootIndex()
			data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
			files := keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign)
			files[baseindex.Name] = data
			srv.Publish(baseindex.Tag(i.Serial), files)
			e := &build.Env{
				Dirs: c.dirs, Assets: assets.FS, Arch: "arm64", Reporter: &msg.Fake{}, BaseURL: srv.URL, BaseKeys: keys.Public(),
				Now: func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
			}
			_, err := build.PublishedBases{Env: e}.Newest(t.Context())
			if pe, ok := errors.AsType[*build.PublishedError](err); !ok || pe.Reason != build.PublishedNone {
				t.Fatalf("Newest = %v, want no root for this devvm", err)
			}
			// Its serial: its snapshot waits for a download that took it.
			if got, err := state.ReadPublished(c.dirs); err != nil || got.Serial != i.Serial || got.Snapshot != "" {
				t.Errorf("published.json: %+v, %v", got, err)
			}
		})
	}
}

// otherRootIndex is a good index whose one root is no devvm's.
func otherRootIndex() baseindex.Index {
	const serial = 20261209031700
	tag := baseindex.Tag(serial)
	file := func(role, key string) baseindex.File {
		return baseindex.File{
			Role: role, Name: baseindex.FileName(role, key, "amd64"), Tag: tag, SHA256: strings.Repeat("a", 64), Size: 1,
			Contents: []baseindex.Inner{{Name: "inner", SHA256: strings.Repeat("b", 64), Size: 1}},
		}
	}
	return baseindex.Index{
		Format: 1, Serial: serial, Expires: "2027-01-08", Snapshot: "20261209T000000Z",
		Roots: []baseindex.Root{{
			Key: "abcdefabcdef", Arch: "amd64", Kernel: "0123456789ab", Tag: "v0.2.1", Commit: strings.Repeat("c", 40),
			Files: []baseindex.File{file(baseindex.RoleBase, "abcdefabcdef"), file(baseindex.RoleRecord, "abcdefabcdef")},
		}},
		Kernels: []baseindex.Kernel{{
			Key: "0123456789ab", Arch: "amd64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
			Files: []baseindex.File{file(baseindex.RoleKernel, "0123456789ab")},
		}},
	}
}
