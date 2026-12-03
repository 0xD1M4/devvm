package cosign

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/devvmhq/devvm/internal/baseindex"
)

// The bounds on a CI artifact: its zip, everything it unzips to together,
// and how many files it holds (a manifest's files, the manifest and its
// signature), a base's index's being the more.
const (
	maxArtifact      = 4 << 30
	maxArtifactFiles = max(maxFiles, baseindex.MaxFiles) + 2
)

// A staged file is one of CI's files, unzipped from its artifact into the
// co-signer's stage folder, which no build can write: its path, and the
// size and SHA-256 of what was written there.
type staged struct {
	path string
	size int64
	sum  string
}

// read is the staged file's bytes, at most maxBytes.
func (s staged) read(maxBytes int64) ([]byte, error) {
	if s.size > maxBytes {
		return nil, fmt.Errorf("%s is over %d bytes", filepath.Base(s.path), maxBytes)
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	if sha256Hex(data) != s.sum {
		return nil, fmt.Errorf("%s changed after it was unzipped", filepath.Base(s.path))
	}
	return data, nil
}

// fetchArtifact downloads repo's artifact a into dir, a new, empty folder
// of the stage, checked against GitHub's digest when it has one, and
// unzips it there (unzip).
func (c Client) fetchArtifact(ctx context.Context, repo string, a Artifact, dir string) (map[string]staged, error) {
	if a.Expired {
		return nil, fmt.Errorf("CI's artifact %s has expired: run the release workflow again", a.Name)
	}
	if a.Size > maxArtifact {
		return nil, fmt.Errorf("CI's artifact %s is %d bytes, over %d", a.Name, a.Size, int64(maxArtifact))
	}
	zipPath := filepath.Join(dir, ".artifact.zip")
	f, err := os.OpenFile(zipPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the co-signer's own stage folder
	if err != nil {
		return nil, err
	}
	sum, err := c.DownloadArtifact(ctx, repo, a, maxArtifact, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("downloading CI's artifact %s: %w", a.Name, err)
	}
	if a.Digest != "" && a.Digest != "sha256:"+sum {
		return nil, fmt.Errorf("CI's artifact %s has the SHA-256 %s, not GitHub's digest %s", a.Name, sum, a.Digest)
	}
	files, err := unzip(zipPath, dir)
	if rerr := os.Remove(zipPath); err == nil {
		err = rerr
	}
	return files, err
}

// unzip unzips the zip at path into dir, refusing anything but a flat
// list of regular files: at most maxArtifactFiles, each once, each named
// as a manifest names a file (no folder, no leading dot, no link), stored
// or deflated, together no more than maxArtifact bytes, each no more than
// the size its header gives, which the zip's own CRC-32 checks too. Each
// file is made new (never one that's there), and hashed as it's written.
func unzip(path, dir string) (map[string]staged, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("CI's artifact isn't a zip: %w", err)
	}
	defer zr.Close()
	if len(zr.File) > maxArtifactFiles {
		return nil, fmt.Errorf("CI's artifact holds %d files, over %d", len(zr.File), maxArtifactFiles)
	}
	files := map[string]staged{}
	var total uint64
	for _, f := range zr.File {
		switch {
		case !fileName.MatchString(f.Name):
			return nil, fmt.Errorf("CI's artifact holds %q, which isn't a file's name a manifest can list", f.Name)
		case !f.Mode().IsRegular():
			return nil, fmt.Errorf("CI's artifact's %s isn't a regular file (%s)", f.Name, f.Mode())
		case f.Method != zip.Store && f.Method != zip.Deflate:
			return nil, fmt.Errorf("CI's artifact's %s is compressed with method %d, not stored or deflated", f.Name, f.Method)
		case files[f.Name] != (staged{}):
			return nil, fmt.Errorf("CI's artifact holds %s twice", f.Name)
		}
		total += f.UncompressedSize64
		if total > maxArtifact {
			return nil, fmt.Errorf("CI's artifact unzips to more than %d bytes", int64(maxArtifact))
		}
		s, err := unzipFile(f, filepath.Join(dir, f.Name)) //nolint:gosec // G305: fileName, checked above, has no folder and no leading dot
		if err != nil {
			return nil, fmt.Errorf("unzipping CI's %s: %w", f.Name, err)
		}
		files[f.Name] = s
	}
	return files, nil
}

// unzipFile writes f to path, a new file, at most the size f's header
// gives.
func unzipFile(f *zip.File, path string) (staged, error) {
	r, err := f.Open()
	if err != nil {
		return staged{}, err
	}
	defer r.Close()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the co-signer's own stage folder, named as a manifest names a file
	if err != nil {
		return staged{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(r, int64(f.UncompressedSize64)+1)) //nolint:gosec // bounded by maxArtifact above
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return staged{}, err
	case uint64(n) != f.UncompressedSize64: //nolint:gosec // n is never negative
		return staged{}, errors.New("its size isn't the one its header gives")
	}
	return staged{path: path, size: n, sum: hex.EncodeToString(h.Sum(nil))}, nil
}
