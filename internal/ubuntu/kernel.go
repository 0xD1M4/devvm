package ubuntu

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
)

// The daily check for a newer kernel for slim VMs reads Ubuntu's live
// archive, or your mirror of it: each pocket that carries kernel updates,
// its InRelease checked against Ubuntu's archive key, and its main
// component's Packages.gz for this machine's architecture, checked against
// the SHA-256 the InRelease gives, to find the kernel linux-image-generic
// depends on.

// ArchiveURL is Ubuntu's live archive for a Go architecture: the ports
// archive for arm64, the main one for amd64.
func ArchiveURL(arch string) string {
	if arch == "arm64" {
		return "http://ports.ubuntu.com/ubuntu-ports"
	}
	return "http://archive.ubuntu.com/ubuntu"
}

// kernelSuites are the pockets that carry Ubuntu's kernel updates.
func kernelSuites() []string { return RequiredSuites() }

// The most of a Packages.gz the check reads, and of what it holds: an
// updates pocket's main list for one architecture is a few MB.
const (
	listGzMax = 64 << 20
	listMax   = 512 << 20
)

// ErrNoKernel is an archive whose lists name no kernel linux-image-generic
// depends on.
var ErrNoKernel = errors.New("the archive names no kernel for linux-image-generic")

// dependsKernel is the kernel a linux-image-generic's Depends names:
// linux-image-7.0.0-45-generic, its ABI 7.0.0-45.
var dependsKernel = regexp.MustCompile(`^linux-image-([0-9]+\.[0-9]+\.[0-9]+-[0-9]+)-generic(?: \(.*\))?$`)

// Kernel is the newest kernel slim VMs could boot from the archive at
// archive ("" for ArchiveURL's), as its pockets with updates have it: the
// package version of the kernel that linux-image-generic depends on
// (linux-image-unsigned-<abi>-generic's, as a kernel bundle records it).
// A pocket whose InRelease is dated before notBefore, such as a mirror
// that stopped updating, is skipped, so it can't take the check back to
// an older kernel. An InRelease that isn't Ubuntu's, or a list whose
// SHA-256 isn't the one it gives, fails it.
func (f *Finder) Kernel(ctx context.Context, archive string, notBefore time.Time) (string, error) {
	base := strings.TrimRight(archive, "/")
	if base == "" {
		base = ArchiveURL(f.Arch)
	}
	var newest string
	for _, suite := range kernelSuites() {
		v, err := f.suiteKernel(ctx, base, suite, notBefore)
		if errors.Is(err, ErrNoKernel) {
			continue
		} else if err != nil {
			return "", err
		}
		if newest == "" {
			newest = v
		} else if c, err := CompareVersions(v, newest); err == nil && c > 0 {
			newest = v
		}
	}
	if newest == "" {
		return "", ErrNoKernel
	}
	return newest, nil
}

// suiteKernel is Kernel for one suite: ErrNoKernel for one whose list
// names none, or whose InRelease is older than notBefore.
func (f *Finder) suiteKernel(ctx context.Context, base, suite string, notBefore time.Time) (string, error) {
	u := base + "/dists/" + suite + "/InRelease"
	b, err := f.fetch(ctx, u)
	if err != nil {
		return "", err
	}
	r, err := VerifyRelease(f.Assets, b, f.Now())
	switch {
	case err != nil:
		return "", err
	case r.Suite != suite:
		return "", errors.New(u + " is " + r.Suite + "'s InRelease")
	case r.Date.Before(notBefore):
		return "", ErrNoKernel
	}
	path := "main/binary-" + f.Arch + "/Packages.gz"
	var list *List
	for i := range r.gz {
		if r.gz[i].Path == path {
			list = &r.gz[i]
		}
	}
	if list == nil {
		return "", ErrNoKernel
	}
	lu := base + "/dists/" + suite + "/" + path
	if list.Size > listGzMax {
		return "", errors.New(lu + " is over its cap")
	}
	var gz []byte
	err = fetch.Retry(ctx, retries, f.RetryDelay, func() (bool, error) {
		var err error
		gz, err = fetch.Get(ctx, f.Client, lu, listGzMax)
		return fetch.Transient(err), err
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(gz)
	if hex.EncodeToString(sum[:]) != list.SHA256 || int64(len(gz)) != list.Size {
		return "", errors.New(lu + " isn't the list its InRelease names")
	}
	return newestKernel(gz)
}

// newestKernel reads a gzipped Packages list, at most listMax of it, for
// the kernel linux-image-generic depends on, at its newest version: the
// version of linux-image-unsigned-<abi>-generic, or of the signed
// linux-image-<abi>-generic when the list has no unsigned one, both of
// one source package.
func newestKernel(gz []byte) (string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return "", err
	}
	versions := map[string]string{} // package: its newest version
	var generic, depends string
	pkg, ver, dep := "", "", ""
	end := func() {
		if pkg == "" {
			return
		}
		if old, ok := versions[pkg]; !ok || newer(ver, old) {
			versions[pkg] = ver
			if pkg == "linux-image-generic" {
				generic, depends = ver, dep
			}
		}
		pkg, ver, dep = "", "", ""
	}
	sc := bufio.NewScanner(io.LimitReader(zr, listMax))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			end()
		case strings.HasPrefix(line, "Package: "):
			pkg = strings.TrimSpace(strings.TrimPrefix(line, "Package: "))
		case strings.HasPrefix(line, "Version: "):
			ver = strings.TrimSpace(strings.TrimPrefix(line, "Version: "))
		case strings.HasPrefix(line, "Depends: ") && pkg == "linux-image-generic":
			dep = strings.TrimPrefix(line, "Depends: ")
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	end()
	if generic == "" {
		return "", ErrNoKernel
	}
	for d := range strings.SplitSeq(depends, ",") {
		m := dependsKernel.FindStringSubmatch(strings.TrimSpace(d))
		if m == nil {
			continue
		}
		for _, name := range []string{"linux-image-unsigned-" + m[1] + "-generic", "linux-image-" + m[1] + "-generic"} {
			if v, ok := versions[name]; ok {
				return v, nil
			}
		}
	}
	return "", ErrNoKernel
}

// newer reports whether version a is newer than b, as dpkg orders them; a
// version that can't be read isn't.
func newer(a, b string) bool {
	c, err := CompareVersions(a, b)
	return err == nil && c > 0
}
