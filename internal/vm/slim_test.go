package vm

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// keyOverlay is devvm's files with Ubuntu's archive key a test key's.
type keyOverlay struct {
	fs.FS
	key string // the keyring file
}

func (o keyOverlay) Open(name string) (fs.File, error) {
	if name == ubuntu.ArchiveKeyring {
		return os.Open(o.key)
	}
	return o.FS.Open(name)
}

// slimArchive gives e a made-up Ubuntu archive for a slim base's build
// (buildtest.Slim), signed by a test key that stands in for Ubuntu's, and
// f what a slim base's build gives back from it: its packages and its
// files. It returns the archive, its snapshots in snapshotsIn(e).
func slimArchive(t *testing.T, e *Env, f *backendtest.Fake) buildtest.Slim {
	t.Helper()
	dir := t.TempDir()
	s := buildtest.Slim{Key: ubuntutest.NewKey(), Arch: runtime.GOARCH, At: "20261128T000000Z", Assets: e.Assets, TemplateSize: backend.SlimTemplateGiB << 30}
	if _, err := s.Snapshot(filepath.Join(dir, "snapshot")); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "archive.gpg")
	if err := os.WriteFile(key, s.Key.Keyring, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := s.Files()
	if err != nil {
		t.Fatal(err)
	}
	e.Assets = keyOverlay{FS: e.Assets, key: key}
	e.SnapshotURL, e.SnapshotAt = "file://"+filepath.Join(dir, "snapshot"), s.At
	f.PackagesOut, f.SlimOut = s.Packages(), s.Out(files)
	return s
}

// snapshotsIn is the folder e's made-up snapshots are in (slimArchive).
func snapshotsIn(e *Env) string { return strings.TrimPrefix(e.SnapshotURL, "file://") }
