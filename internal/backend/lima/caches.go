package lima

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// cacheRecent is how long an entry of Lima's cache is left alone after it
// changed: a build may be downloading into it.
const cacheRecent = time.Hour

// DevvmCache lists the entries of Lima's download cache that hold one of
// Ubuntu's cloud images as devvm downloads them for base (its series,
// from its address, a dated release) that a build of devvm's left there
// and none needs now: one an image record of devvm's names, whose image
// devvm has its own copy of, and that Lima's own templates don't name
// (devvmEntry). One no record names may be the user's own Lima's, so it
// stays. Lima keeps each download in by-url-sha256/<the SHA-256 of its
// address>, with the address in url: an entry whose url doesn't hash to
// its name is never one, and nor is anything else in the cache (your own
// downloads). Lima copies a VM's disk out of the cache when it makes
// the VM, so no VM needs an entry. devvm's own copies of the cloud images
// (Dirs.UbuntuImages) are listed too: one no record names and that isn't
// the image pinned now (ownEntry). A pin that can't be read fails it, as
// the image it names may be one of them.
func (l *housekeeping) DevvmCache(context.Context) ([]backend.CacheEntry, error) {
	c := l.cache()
	keep, err := c.recordedURLs()
	if err != nil {
		return nil, err
	}
	kept, err := l.ownKept(keep)
	if err != nil {
		return nil, err
	}
	own, err := c.ownImages(kept)
	if err != nil {
		return nil, err
	}
	out, err := l.limaEntries(c, keep)
	if err != nil {
		return nil, err
	}
	return append(out, own...), nil
}

// limaEntries are devvm's entries in Lima's download cache (DevvmCache):
// none when there's no cache folder, or no cache.
func (l *housekeeping) limaEntries(c limaCache, keep recorded) ([]backend.CacheEntry, error) {
	var out []backend.CacheEntry
	dir, derr := l.downloadCache()
	if derr != nil {
		return out, nil //nolint:nilerr // no cache folder: devvm's own copies alone
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	}
	tmpl, err := c.templated(l.templates())
	if err != nil {
		// None of Lima's entries is freed: say why, as nothing else does.
		_, _ = fmt.Fprintf(l.LogWriter(), "lima: freeing none of Lima's cache, as its templates (%q) can't be read: %v\n", l.templates(), err)
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if url, ok := c.devvmEntry(p, keep, tmpl); ok {
			out = append(out, backend.CacheEntry{What: "Ubuntu's cloud image " + ubuntu.ReleaseDate(url), Path: p, Size: platform.Du(p)})
		}
	}
	return out, nil
}

// DeleteCache deletes entries DevvmCache listed, each one checked again.
func (l *housekeeping) DeleteCache(_ context.Context, entries []backend.CacheEntry) error {
	dir, _ := l.downloadCache() // "" when there's none: then only devvm's own
	c := l.cache()
	keep, err := c.recordedURLs()
	if err != nil {
		return err
	}
	kept, err := l.ownKept(keep)
	if err != nil {
		return err
	}
	tmpl, _ := c.templated(l.templates()) // nil frees none of Lima's: DevvmCache said why
	for _, e := range entries {
		ok := false
		switch filepath.Dir(e.Path) {
		case dir:
			_, ok = c.devvmEntry(e.Path, keep, tmpl)
		case l.Dirs.UbuntuImages():
			ok = c.ownEntry(e.Path, kept)
		}
		if ok {
			if err := os.RemoveAll(e.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// ownKept are the SHA-256s of the cloud images devvm keeps its copies of:
// those records name (keep's digests), and the one pinned now, which the
// next build of base needs. A pin that can't be read is its error: never
// a pin that isn't there.
func (l *housekeeping) ownKept(keep recorded) (map[string]bool, error) {
	kept := maps.Clone(keep.digests)
	p, ok, err := l.pin()
	if err != nil {
		return nil, err
	}
	if ok {
		kept[strings.TrimPrefix(p.Digest, "sha256:")] = true
	}
	return kept, nil
}

// ownImages lists devvm's copies of cloud images that ownEntry frees.
func (l limaCache) ownImages(kept map[string]bool) ([]backend.CacheEntry, error) {
	entries, err := os.ReadDir(l.dirs.UbuntuImages())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var out []backend.CacheEntry
	for _, e := range entries {
		p := filepath.Join(l.dirs.UbuntuImages(), e.Name())
		if l.ownEntry(p, kept) {
			sum, _, _ := strings.Cut(e.Name(), ".")
			out = append(out, backend.CacheEntry{What: "devvm's copy of Ubuntu's cloud image " + sum[:12], Path: p, Size: platform.Du(p)})
		}
	}
	return out, nil
}

// ownEntry reports whether path, in devvm's copies of the cloud images,
// is one to free: a regular file named for a SHA-256 (with .img, .part
// for a download that stopped, or .import for a copy out of Lima's cache
// that did), unchanged for an hour, whose image isn't in kept. A stopped
// download or copy of a kept image goes too once the image itself is
// there, as no build goes on from it.
func (l limaCache) ownEntry(path string, kept map[string]bool) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || time.Since(fi.ModTime()) < cacheRecent {
		return false
	}
	name := filepath.Base(path)
	for _, ext := range []string{".img", ".img.part", ".img.import"} {
		if sum, ok := strings.CutSuffix(name, ext); ok {
			return ubuntu.IsSHA256(sum) && (!kept[sum] || ext != ".img" && regular(l.dirs.UbuntuImage(sum)))
		}
	}
	return false
}

// limaCache tells devvm's entries in Lima's download cache apart.
type limaCache struct {
	dirs      paths.Dirs
	ubuntuURL string
}

func (l *housekeeping) cache() limaCache { return limaCache{dirs: l.Dirs, ubuntuURL: l.UbuntuURL} }

// cloudURLs matches the addresses devvm downloads Ubuntu's cloud image
// from, for any dated release, anywhere in a text; cloudURL matches one
// alone.
func (l limaCache) cloudURLs() string {
	base := cmp.Or(l.ubuntuURL, ubuntu.DefaultURL)
	return regexp.QuoteMeta(strings.TrimRight(base, "/")) +
		`/release-[0-9]{8}/ubuntu-` + regexp.QuoteMeta(ubuntu.Version) + `-server-cloudimg-(arm64|amd64)\.img`
}

func (l limaCache) cloudURL() *regexp.Regexp { return regexp.MustCompile(`^` + l.cloudURLs() + `$`) }

// templateMax is the largest of Lima's templates devvm reads.
const templateMax = 1 << 20

// templated is the cloud images of devvm's address that the installed
// Lima's own templates name (in dir, and its folders such as _images),
// which Lima's own VMs start from; nil, and why, when they can't all be
// read, as then any of those images may be one.
func (l limaCache) templated(dir string) (map[string]bool, error) {
	files, err := templateFiles(dir)
	if err != nil {
		return nil, err
	}
	urls := map[string]bool{}
	re := regexp.MustCompile(l.cloudURLs())
	for _, p := range files {
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi.Size() > templateMax {
			// Not a template devvm can read whole.
			return nil, fmt.Errorf("lima: template %s is over %d bytes", p, templateMax)
		}
		data, err := os.ReadFile(p) //nolint:gosec // Lima's own templates, read only
		if err != nil {
			return nil, err
		}
		for _, u := range re.FindAllString(string(data), -1) {
			urls[u] = true
		}
	}
	return urls, nil
}

// templateFiles are the .yaml files in dir and its folders, one deep, as
// Lima keeps its templates (_images/ubuntu-26.04.yaml); an error when dir
// is "" or can't be read.
func templateFiles(dir string) ([]string, error) {
	if dir == "" {
		return nil, errors.New("lima: no templates folder")
	}
	top, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range top {
		p := filepath.Join(dir, e.Name())
		if !e.IsDir() {
			files = append(files, p)
			continue
		}
		sub, err := os.ReadDir(p)
		if err != nil {
			return nil, err
		}
		for _, s := range sub {
			files = append(files, filepath.Join(p, s.Name()))
		}
	}
	return slices.DeleteFunc(files, func(f string) bool { return !strings.HasSuffix(f, ".yaml") }), nil
}

// templates is the installed Lima's templates folder (Templates), "" when
// it can't be found.
func (l *housekeeping) templates() string {
	if l.Templates == nil {
		return ""
	}
	return l.Templates()
}

// limaTemplates is the templates folder of the limactl on PATH, beside
// its binary as Lima finds it (<prefix>/bin/limactl and
// <prefix>/share/lima/templates), "" when there's none.
func limaTemplates() string {
	path, err := exec.LookPath("limactl")
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Join(filepath.Dir(filepath.Dir(path)), "share", "lima", "templates")
}

// devvmEntry reports whether a cache entry is devvm's to free, with its
// address: a folder, unchanged for an hour, whose url hashes to its name
// and is devvm's address for a cloud image that a record of devvm's
// names, so a build of base that had Lima download it left it, and that
// devvm has its own copy of (Dirs.UbuntuImage), which builds use
// instead. Never one no record names, which may be the user's own Lima's,
// or one Lima's own templates name (tmpl, nil when they can't be read).
func (l limaCache) devvmEntry(path string, keep recorded, tmpl map[string]bool) (string, bool) {
	if tmpl == nil {
		return "", false
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || time.Since(fi.ModTime()) < cacheRecent {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(path, "url")) //nolint:gosec // Lima's cache, read only
	if err != nil {
		return "", false
	}
	url := strings.TrimSpace(string(data))
	sum := sha256.Sum256([]byte(url))
	if hex.EncodeToString(sum[:]) != filepath.Base(path) || !l.cloudURL().MatchString(url) {
		return "", false
	}
	if d, ok := keep.urls[url]; !ok || !regular(l.dirs.UbuntuImage(d)) || tmpl[url] {
		return "", false
	}
	return url, true
}

// recorded is the cloud images devvm's image records name: each address,
// with its image's SHA-256, and each SHA-256.
type recorded struct {
	urls    map[string]string
	digests map[string]bool
}

// recordedURLs are the cloud images devvm's image records name: a base's
// record keeps its image as ubuntu.Image.String writes it, and a --from
// base's a digest alone, which only keeps a copy of that SHA-256.
func (l limaCache) recordedURLs() (recorded, error) {
	recs, err := state.Images(l.dirs)
	if err != nil {
		return recorded{}, err
	}
	keep := recorded{urls: map[string]string{}, digests: map[string]bool{}}
	for _, rec := range recs {
		if img, ok := ubuntu.ParseImage(rec.Digest); ok {
			keep.urls[img.URL] = img.Sum()
			keep.digests[img.Sum()] = true
		} else if d, ok := strings.CutPrefix(rec.Digest, "sha256:"); ok && ubuntu.IsSHA256(d) {
			keep.digests[d] = true
		}
	}
	return keep, nil
}
