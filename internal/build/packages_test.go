package build

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// tarEntry is one entry of a test's tar stream: a file, or with link set,
// a symlink.
type tarEntry struct {
	name, data, link string
}

func tarOf(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.data)), Typeflag: tar.TypeReg}
		if e.link != "" {
			h = &tar.Header{Name: e.name, Linkname: e.link, Typeflag: tar.TypeSymlink}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// untar reads a tar stream into its files' names and contents.
func untar(t *testing.T, data []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = string(b)
	}
}

func sumOf(data string) string {
	s := sha256.Sum256([]byte(data))
	return hex.EncodeToString(s[:])
}

// deb is a package's file and its entry in apt's lists, as a build gives
// them back.
type deb struct{ name, file string }

func (d deb) sum() string { return sumOf(d.file) }

func (d deb) entry() string { return d.entryAt("1.0-1ubuntu1") }

// pkg is d as a set records it.
func (d deb) pkg() state.Package {
	return state.Package{Name: d.name, Version: "1.0-1ubuntu1", Arch: "arm64", SHA256: d.sum(), Size: int64(len(d.file)), Entry: d.entry()}
}

// entryAt is d's entry as version.
func (d deb) entryAt(version string) string {
	return "Package: " + d.name + "\nArchitecture: arm64\nVersion: " + version + "\nDepends: libc6 (>= 2.34),\n libfoo\n" +
		"Filename: pool/main/" + d.name + ".deb\nSize: " + strconv.Itoa(len(d.file)) + "\nSHA256: " + d.sum() + "\n"
}

// archiveFixture is one of testdata/archive's files: a test archive key
// (archive.gpg, standing in for Ubuntu's); package lists: the debs these
// tests use, git's, curl's, libc's, an old git's and a new git's, all
// 1.0-1ubuntu1 (Packages), git 1.0-1ubuntu1.1 (Packages-newer), and
// openssl and git 1.0-1ubuntu0.1 (Packages-security); and InRelease files,
// clearsigned by that key with gpg (gpg --quick-gen-key rsa2048, then
// --export-options export-minimal --export and --clearsign --digest-algo
// SHA512; the private key wasn't kept). resolute-updates lists Packages
// (InRelease; InRelease-old, dated before the pinned release) or
// Packages-newer (InRelease-newer), resolute Packages (InRelease-release),
// resolute-backports Packages-newer (InRelease-backports), and
// resolute-security Packages-security as arm64's main, with an empty
// universe and an amd64 list (InRelease-security) or that amd64 list
// alone (InRelease-security-amd64).
func archiveFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "archive", name)) //nolint:gosec // the test's own files
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// signedLists is the InRelease files and package lists a recording's
// build gives back with its debs: resolute-updates' and
// resolute-security's.
func signedLists(t *testing.T) []tarEntry {
	t.Helper()
	return append([]tarEntry{
		{name: "./1.InRelease", data: string(archiveFixture(t, "InRelease"))},
		{name: "./2.Packages", data: string(archiveFixture(t, "Packages"))},
	}, securityLists(t)...)
}

// securityLists is resolute-security's InRelease and package list.
func securityLists(t *testing.T) []tarEntry {
	t.Helper()
	return []tarEntry{
		{name: "./11.InRelease", data: string(archiveFixture(t, "InRelease-security"))},
		{name: "./12.Packages", data: string(archiveFixture(t, "Packages-security"))},
	}
}

// given is what a recording's build gives back for debs, with the
// archive's signed lists.
func given(t *testing.T, debs ...deb) []byte {
	t.Helper()
	return tarOf(t, givenEntries(t, debs...)...)
}

func givenEntries(t *testing.T, debs ...deb) []tarEntry {
	t.Helper()
	var list strings.Builder
	entries := []tarEntry{{name: "./", data: ""}}
	for _, d := range debs {
		list.WriteString(d.entry() + "\n")
		entries = append(entries, tarEntry{name: "./" + d.sum() + ".deb", data: d.file})
	}
	entries[0] = tarEntry{name: "./Packages", data: list.String()}
	return append(entries, signedLists(t)...)
}

// A first build of base records what it downloaded: each file in the
// cache under its SHA-256, the set under base's key, the mirror from
// config.toml sent first. A later build of the same key replays the set:
// the files from the cache, apt's entries naming them, nothing taken back.
// An archive's list gives each wanted package's signed entry and each
// package's newest version, and is refused when it isn't there or a line
// runs over the cap; a package file is kept only with the SHA-256 asked
// for.
func TestReadArchiveListAndKeep(t *testing.T) {
	dir := t.TempDir()
	sum := strings.Repeat("a", 64)
	list := filepath.Join(dir, "Packages")
	write(t, list, "Package: a\nVersion: 1.0\nSHA256: "+sum+"\n\nPackage: a\nVersion: 1.2\n\nPackage: a\nVersion: 1.1\n")
	l, err := readArchiveList(list, map[string]int64{sum: 1})
	if err != nil || l.entries[sum] == "" || l.newest["a"] != "1.2" {
		t.Errorf("the list: %+v, %v", l, err)
	}
	if _, err := readArchiveList(filepath.Join(dir, "none"), nil); err == nil {
		t.Error("a list that isn't there")
	}
	write(t, list, "Package: a\n"+strings.Repeat("x", maxArchiveLine+1)+"\n")
	if _, err := readArchiveList(list, nil); err == nil {
		t.Error("a line over the cap")
	}
	// A package file whose content has another SHA-256 is refused.
	tk := &taken{dir: dir}
	if _, err := tk.keep(strings.NewReader("deb"), sum); err == nil {
		t.Error("a package of another SHA-256")
	}
	body := sha256.Sum256([]byte("deb"))
	if n, err := tk.keep(strings.NewReader("deb"), hex.EncodeToString(body[:])); err != nil || n != 3 {
		t.Errorf("a package: %d, %v", n, err)
	}
}

// realPackages is three entries of Ubuntu's own lists, as they are: hello
// and zstd from resolute's main for arm64, and pikchr-cli from noble's
// universe for amd64, whose X-Cargo-Built-Using is an empty field and a
// continuation line.
const realPackages = `Package: hello
Priority: optional
Section: devel
Installed-Size: 144
Maintainer: Ubuntu Developers <ubuntu-devel-discuss@lists.ubuntu.com>
Architecture: arm64
Version: 2.10-5build1
Replaces: hello-debhelper (<< 2.9), hello-traditional
Depends: libc6 (>= 2.38)
Conflicts: hello-traditional
Breaks: hello-debhelper (<< 2.9)
Filename: pool/main/h/hello/hello_2.10-5build1_arm64.deb
Size: 25642
MD5sum: 5276dae3e036e157ee255991777013e1
SHA1: fe49cfda19fd8ba8eafa6656d51465b4581da8f6
SHA256: 8ab9e5cf329e88413dd502edd5e0907550132470ecb926d500d0d23a30c735d8
SHA512: 2a2f73154daa2cf5f6e39e4665dc47122b9a6f7c0c70181b3ca6674485b40a0f43c2aed3fd2b620b964e4b119163ec3279f9f5399a8ebce24f644e5a3caac20a
Homepage: https://www.gnu.org/software/hello/
Description: example package based on GNU hello
Description-md5: c4a4aec43084cfb4a44c959b27e3a6d6
Original-Maintainer: Santiago Vila <sanvila@debian.org>
Origin: Ubuntu
Bugs: https://bugs.launchpad.net/ubuntu/+filebug

Package: zstd
Source: libzstd
Priority: optional
Section: utils
Installed-Size: 1728
Maintainer: Ubuntu Developers <ubuntu-devel-discuss@lists.ubuntu.com>
Architecture: arm64
Version: 1.5.7+dfsg-3
Depends: libc6 (>= 2.38), libgcc-s1 (>= 3.3.1), liblz4-1 (>= 1.8.0), liblzma5 (>= 5.1.1alpha+20120614), libstdc++6 (>= 14), zlib1g (>= 1:1.1.4)
Filename: pool/main/libz/libzstd/zstd_1.5.7+dfsg-3_arm64.deb
Size: 596442
MD5sum: e84c9c283da072313b34b3b7b59d79d9
SHA1: f0bac0b2f0227c274efeb0d533f5a7a4e2a54046
SHA256: 6b52d6d48ca352454b70178c21e0d3fb3c2f5c35c7e404aa4efff1914dfb361a
SHA512: fd1d4dd1c04e33c4777f21a7389ce8733b6c143e6263c071d690416aecba0e059ae5126b3c3b6ba1a1cac11a0d153babcf62e95a72b2c1b060da5ec48040904c
Homepage: https://github.com/facebook/zstd
Description: fast lossless compression algorithm -- CLI tool
Description-md5: d2e4d40bb07cc70b5a32d3b4a9b5f53d
Original-Maintainer: RPM packaging team <team+pkg-rpm@tracker.debian.org>
Multi-Arch: foreign
Commands: zstd
Origin: Ubuntu
Bugs: https://bugs.launchpad.net/ubuntu/+filebug

Package: pikchr-cli
Architecture: amd64
Version: 0.1.2+0.1.3-4
Built-Using: rustc (= 1.75.0+dfsg0ubuntu1-0ubuntu1)
Multi-Arch: allowed
Priority: optional
Section: universe/graphics
Source: rust-pikchr (0.1.3-4)
Origin: Ubuntu
Maintainer: Ubuntu Developers <ubuntu-devel-discuss@lists.ubuntu.com>
Original-Maintainer: Jonas Smedegaard <dr@jones.dk>
Bugs: https://bugs.launchpad.net/ubuntu/+filebug
Installed-Size: 972
Depends: libc6 (>= 2.38), libgcc-s1 (>= 4.2)
Filename: pool/universe/r/rust-pikchr/pikchr-cli_0.1.2+0.1.3-4_amd64.deb
Size: 359642
MD5sum: d1a980c113c39d6c3b2408e0b6d44eda
SHA1: 8a50147f8ad4c6789022763a90c2eca301f41b63
SHA256: ce9be539931f757eb3c14667ead38f12fe9b4c18cfe20f16e974b063033d4516
SHA512: dec66c52b034fdcac7e86ccc9bf5254096a573d423d47eb3e5650a3621e87d94ac892d6b7d38855f5da6f29672f53fdfb699f32f66fcefc1e70335b554f48af0
Homepage: https://github.com/kinnison/pikchr
Description: PIC-like diagramming language to SVG converter - CLI tool
X-Cargo-Built-Using:
 rust-libc (= 0.2.152-1), rustc (= 1.75.0+dfsg0ubuntu1-0ubuntu1),
Description-md5: 64f808ea15aa332e67c6592ba935dd53

`

// Ubuntu's own lists read as they are, for legacy base's recording as
// much as a slim base's: each entry whole, its continuation lines
// included, and each package's version, whether a blank line or two ends
// an entry. (The shared reader went over every entry of resolute's and
// resolute-updates' main for arm64 and noble's main for arm64 and
// universe for amd64, some 82,000 of them, and refused none.)
func TestReadArchiveListReal(t *testing.T) {
	list := filepath.Join(t.TempDir(), "Packages")
	write(t, list, strings.Replace(realPackages, "\n\nPackage: zstd", "\n\n\nPackage: zstd", 1))
	const hello, zstd, pikchr = "8ab9e5cf329e88413dd502edd5e0907550132470ecb926d500d0d23a30c735d8",
		"6b52d6d48ca352454b70178c21e0d3fb3c2f5c35c7e404aa4efff1914dfb361a", "ce9be539931f757eb3c14667ead38f12fe9b4c18cfe20f16e974b063033d4516"
	l, err := readArchiveList(list, map[string]int64{hello: 25642, zstd: 596442, pikchr: 359642})
	if err != nil {
		t.Fatal(err)
	}
	for pkg, v := range map[string]string{"hello": "2.10-5build1", "zstd": "1.5.7+dfsg-3", "pikchr-cli": "0.1.2+0.1.3-4"} {
		if l.newest[pkg] != v {
			t.Errorf("%s: %q, want %q", pkg, l.newest[pkg], v)
		}
	}
	if e := l.entries[pikchr]; !strings.HasPrefix(e, "Package: pikchr-cli\n") || !strings.Contains(e, "\n rust-libc (= 0.2.152-1), rustc") || !strings.HasSuffix(e, "Description-md5: 64f808ea15aa332e67c6592ba935dd53\n") {
		t.Errorf("pikchr-cli's entry:\n%s", e)
	}
	if !strings.HasPrefix(l.entries[hello], "Package: hello\n") || !strings.HasPrefix(l.entries[zstd], "Package: zstd\n") {
		t.Errorf("the entries: %q", l.entries)
	}
}

func TestBasePackagesRecordThenReplay(t *testing.T) {
	b, f := testEnv(t)
	write(t, b.Dirs.ConfigFile(), "ubuntu-mirror = \"https://mirror.example/ubuntu\"\n")
	git, curl := deb{"git", "git's file"}, deb{"curl", "curl's file"}
	f.PackagesOut = given(t, git, curl)
	ctx := t.Context()
	if err := (Builds{b}).Build(ctx, "foo"); err != nil {
		t.Fatal(err)
	}
	if got := untar(t, f.PackagesSent); got["in/mirrors"] != "https://mirror.example/ubuntu\n" || len(got) != 1 {
		t.Errorf("a recording was sent %q", got)
	}
	key, err := b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	set, err := state.ReadPackageSet(b.Dirs, key)
	if err != nil || len(set.Packages) != 2 {
		t.Fatalf("set %+v, %v", set, err)
	}
	for _, d := range []deb{git, curl} {
		if data, err := os.ReadFile(b.Dirs.PackageFile(d.sum())); err != nil || string(data) != d.file {
			t.Errorf("%s in the cache: %q, %v", d.name, data, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(b.Dirs.Packages(), ".taken-*")); len(left) != 0 {
		t.Errorf("left %q", left)
	}

	// base is built again: its image gone, its set kept.
	f.ImageKeys = slices.DeleteFunc(f.ImageKeys, func(k string) bool { return k == key })
	if err := state.RemoveImage(b.Dirs, key); err != nil {
		t.Fatal(err)
	}
	f.PackagesOut = []byte("not a tar stream: a replay takes nothing back")
	if err := (Builds{b}).Build(ctx, "base"); err != nil {
		t.Fatal(err)
	}
	got := untar(t, f.PackagesSent)
	if got["in/"+git.sum()+".deb"] != git.file || got["in/"+curl.sum()+".deb"] != curl.file || len(got) != 3 {
		t.Errorf("a replay was sent %q", got)
	}
	list := got["in/Packages"]
	for _, d := range []deb{git, curl} {
		if !strings.Contains(list, "Package: "+d.name+"\n") || !strings.Contains(list, "Filename: ./"+d.sum()+".deb\n") {
			t.Errorf("the replay's list lacks %s:\n%s", d.name, list)
		}
	}
	if strings.Contains(list, "pool/") || !strings.Contains(list, "\n libfoo\n") {
		t.Errorf("the replay's list:\n%s", list)
	}
	if after, _ := state.ReadPackageSet(b.Dirs, key); after.Recorded != set.Recorded {
		t.Error("the replay recorded the set again")
	}
}

// A replay whose file is gone from the cache, or changed, fails before
// anything is built, naming the package.
func TestBasePackagesMissing(t *testing.T) {
	git := deb{"git", "git's file"}
	for name, change := range map[string]func(path string) error{
		"gone":    os.Remove,
		"changed": func(p string) error { return os.WriteFile(p, []byte("another file"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			b, f := testEnv(t)
			f.PackagesOut = given(t, git)
			if err := (Builds{b}).Build(t.Context(), "base"); err != nil {
				t.Fatal(err)
			}
			key, _ := b.Key(image.Base)
			f.ImageKeys = nil
			if err := change(b.Dirs.PackageFile(git.sum())); err != nil {
				t.Fatal(err)
			}
			builds := len(f.Methods())
			err := (Builds{b}).Build(t.Context(), "base")
			if msg.NamesOf(err) != "packages_missing name=git version=1.0-1ubuntu1" {
				t.Errorf("got %v", err)
			}
			if slices.Contains(f.Methods()[builds:], "BuildImage") {
				t.Error("built without its packages")
			}
			if _, err := state.ReadPackageSet(b.Dirs, key); err != nil {
				t.Errorf("the set: %v", err)
			}
		})
	}
}

// A recording keeps a file already in the cache only when its SHA-256 is
// still its name: a changed one is replaced with what the build gave
// back, which the run log notes.
func TestBasePackagesReplaceChanged(t *testing.T) {
	b, f := testEnv(t)
	var log bytes.Buffer
	fake(b).Log = &log
	git, curl := deb{"git", "git's file"}, deb{"curl", "curl's file"}
	write(t, b.Dirs.PackageFile(git.sum()), "a corrupted file")
	write(t, b.Dirs.PackageFile(curl.sum()), curl.file)
	f.PackagesOut = given(t, git, curl)
	if err := (Builds{b}).Build(t.Context(), "base"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []deb{git, curl} {
		if data, err := os.ReadFile(b.Dirs.PackageFile(d.sum())); err != nil || string(data) != d.file {
			t.Errorf("%s in the cache: %q, %v", d.name, data, err)
		}
	}
	want := "package cache: replaced " + b.Dirs.PackageFile(git.sum()) + " (git 1.0-1ubuntu1), which had changed\n"
	if log.String() != want {
		t.Errorf("the run log: %q", log.String())
	}
}

// What a build gives back that isn't exactly packages with their entries
// is refused, and none of it is kept: no set, nothing in the cache, no
// image record.
func TestBasePackagesRefused(t *testing.T) {
	git := deb{"git", "git's file"}
	list := git.entry() + "\n"
	sumName := "./" + git.sum() + ".deb"
	for name, out := range map[string][]tarEntry{
		"a symlink":            {{name: "./Packages", data: list}, {name: sumName, link: "/etc/passwd"}},
		"another name":         {{name: "./Packages", data: list}, {name: "./git.deb", data: git.file}},
		"a path":               {{name: "./Packages", data: list}, {name: "./../" + git.sum() + ".deb", data: git.file}},
		"another SHA-256":      {{name: "./Packages", data: list}, {name: sumName, data: "another file"}},
		"no file":              {{name: "./Packages", data: list}},
		"no entry":             {{name: "./Packages", data: ""}, {name: sumName, data: git.file}},
		"twice":                {{name: "./Packages", data: list + list}, {name: sumName, data: git.file}},
		"another size":         {{name: "./Packages", data: strings.Replace(list, "Size: 10", "Size: 11", 1)}, {name: sumName, data: git.file}},
		"a bad entry":          {{name: "./Packages", data: "Package: git\nnot a field\n"}, {name: sumName, data: git.file}},
		"two lists":            {{name: "./Packages", data: list}, {name: "./Packages", data: list}, {name: sumName, data: git.file}},
		"an entry without one": {{name: "./Packages", data: strings.Replace(list, "Version: 1.0-1ubuntu1\n", "", 1)}, {name: sumName, data: git.file}},
	} {
		t.Run(name, func(t *testing.T) {
			checkRefused(t, append(out, signedLists(t)...))
		})
	}
}

// checkRefused checks that a recording whose build gives back out is
// refused, and none of it is kept: no set, nothing in the cache, no image
// record.
func checkRefused(t *testing.T, out []tarEntry) {
	t.Helper()
	if err := keptNone(t, "", out); msg.IDOf(err) != "packages_refused" {
		t.Fatalf("got %v", err)
	}
}

// keptNone returns the error a recording whose build gives back out
// fails with, config.toml holding config, and checks that none of it is
// kept.
func keptNone(t *testing.T, config string, out []tarEntry) error {
	t.Helper()
	b, f := testEnv(t)
	if config != "" {
		write(t, b.Dirs.ConfigFile(), config)
	}
	f.PackagesOut = tarOf(t, out...)
	err := (Builds{b}).Build(t.Context(), "base")
	if err == nil {
		t.Fatal("kept")
	}
	t.Log(msg.NamesOf(err))
	key, _ := b.Key(image.Base)
	if _, err := state.ReadPackageSet(b.Dirs, key); err == nil {
		t.Error("a set was recorded")
	}
	if _, err := state.ReadImage(b.Dirs, key); err == nil {
		t.Error("the image was recorded")
	}
	if left, _ := os.ReadDir(b.Dirs.Packages()); len(left) != 0 {
		t.Errorf("the cache holds %v", left)
	}
	return err
}

// Each package a recording gives back must be one the archive's package
// lists give the SHA-256 of, each list one an InRelease signed by Ubuntu's
// archive key gives the SHA-256 of: a forged InRelease, a list it doesn't
// give, a package no list has or apt's entry for another package is
// refused, and nothing is kept.
func TestBasePackagesSigned(t *testing.T) {
	git := deb{"git", "git's file"}
	inRelease := string(archiveFixture(t, "InRelease"))
	packages := string(archiveFixture(t, "Packages"))
	files := func(debs ...deb) []tarEntry { return givenEntries(t, debs...)[:1+len(debs)] }
	withLists := func(in, list string, debs ...deb) []tarEntry {
		out := append(files(debs...), tarEntry{name: "./1.InRelease", data: in}, tarEntry{name: "./2.Packages", data: list})
		return append(out, securityLists(t)...)
	}
	for name, out := range map[string][]tarEntry{
		"a forged InRelease":      withLists(strings.Replace(inRelease, "Suite: resolute-updates", "Suite: resolute-security", 1), packages, git),
		"another signature":       withLists(strings.Replace(inRelease, "iQ", "iR", 1), packages, git),
		"not clearsigned":         withLists(inRelease[strings.Index(inRelease, "Origin:"):strings.Index(inRelease, "-----BEGIN PGP SIGNATURE")], packages, git),
		"a changed list":          withLists(inRelease, strings.Replace(packages, "libfoo", "libbar", 1), git),
		"a package no list has":   withLists(inRelease, packages, deb{"git", "a made-up git's file"}),
		"another package's entry": withLists(inRelease, packages, deb{"vim", "git's file"}),
		"no InRelease":            append(withLists(inRelease, packages, git), tarEntry{name: "./9.Packages", data: string(archiveFixture(t, "Packages-newer"))}),
		"a list twice":            append(withLists(inRelease, packages, git), tarEntry{name: "./2.Packages", data: packages}),
		"an InRelease twice":      append(withLists(inRelease, packages, git), tarEntry{name: "./1.InRelease", data: inRelease}),
		"a line over 1 MiB":       withLists(inRelease, packages+"Description: "+strings.Repeat("x", 1<<20)+"\n", git),
		"another list's name":     append(files(git), tarEntry{name: "./1.InRelease", data: inRelease}, tarEntry{name: "./lists/2.Packages", data: packages}),
	} {
		t.Run(name, func(t *testing.T) { checkRefused(t, out) })
	}

	// A good set is kept, each package with the archive's entry for it,
	// the release pocket's InRelease as old as the release.
	b, f := testEnv(t)
	f.PackagesOut = tarOf(t, append(withLists(inRelease, packages, git),
		tarEntry{name: "./3.InRelease", data: string(archiveFixture(t, "InRelease-release"))})...)
	if err := (Builds{b}).Build(t.Context(), "base"); err != nil {
		t.Fatal(err)
	}
	key, _ := b.Key(image.Base)
	set, err := state.ReadPackageSet(b.Dirs, key)
	if err != nil || len(set.Packages) != 1 {
		t.Fatalf("set %+v, %v", set, err)
	}
	if p := set.Packages[0]; p.Name != "git" || p.SHA256 != git.sum() || !strings.Contains(packages, p.Entry) {
		t.Errorf("kept %+v, not the archive's entry", p)
	}
}

// An InRelease signed by Ubuntu's archive key but older than the pinned
// cloud image's release, which a stale mirror serves, is refused, naming
// the mirror set, or Ubuntu's archive with none, and nothing is kept.
func TestBasePackagesStale(t *testing.T) {
	git := deb{"git", "git's file"}
	out := givenEntries(t, git)[:2]
	out = append(out,
		tarEntry{name: "./1.InRelease", data: string(archiveFixture(t, "InRelease-old"))},
		tarEntry{name: "./2.Packages", data: string(archiveFixture(t, "Packages"))})
	for config, want := range map[string]string{
		"": "packages_stale date=2026-01-01 release=" + testRelease + " suite=resolute-updates",
		"ubuntu-mirror = \"https://mirror.example/ubuntu-ports\"\n": "packages_stale_mirror date=2026-01-01 mirror=https://mirror.example/ubuntu-ports release=" +
			testRelease + " suite=resolute-updates",
	} {
		if got := msg.NamesOf(keptNone(t, config, out)); got != want {
			t.Errorf("%q: got %s, want %s", config, got, want)
		}
	}
}

// A recording must give back resolute-updates' and resolute-security's
// signed InRelease files, and every list a signed InRelease gives for the
// architecture its packages are listed for, but an empty one: else apt
// may have had a newer version of a package that devvm can't see. Lists
// for another architecture aren't needed.
func TestBasePackagesListsMissing(t *testing.T) {
	git := deb{"git", "git's file"}
	files := givenEntries(t, git)[:2]
	updates := []tarEntry{
		{name: "./1.InRelease", data: string(archiveFixture(t, "InRelease"))},
		{name: "./2.Packages", data: string(archiveFixture(t, "Packages"))},
	}
	release := []tarEntry{
		{name: "./5.InRelease", data: string(archiveFixture(t, "InRelease-release"))},
		{name: "./6.Packages", data: string(archiveFixture(t, "Packages"))},
	}
	security := securityLists(t)
	backports := []tarEntry{{name: "./7.InRelease", data: string(archiveFixture(t, "InRelease-backports"))}}
	for name, c := range map[string]struct {
		out  [][]tarEntry
		want string
	}{
		"no lists":                 {[][]tarEntry{files}, "resolute-updates"},
		"no resolute-security":     {[][]tarEntry{files, updates}, "resolute-security"},
		"no resolute-updates":      {[][]tarEntry{files, release, security}, "resolute-updates"},
		"resolute-security's list": {[][]tarEntry{files, updates, security[:1]}, "resolute-security"},
		"resolute-backports' list": {[][]tarEntry{files, updates, security, backports}, "resolute-backports"},
		// Another archive's InRelease (archive.ubuntu.com's, not ports'),
		// which has no lists for the packages' architecture.
		"another archive's resolute-security": {[][]tarEntry{
			files, updates,
			{{name: "./11.InRelease", data: string(archiveFixture(t, "InRelease-security-amd64"))}},
		}, "resolute-security"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := msg.NamesOf(keptNone(t, "", slices.Concat(c.out...))); got != "packages_lists_missing suite="+c.want {
				t.Errorf("got %s, want packages_lists_missing suite=%s", got, c.want)
			}
		})
	}
}

// A recorded package that a signed list of the release pocket,
// resolute-updates or resolute-security has a newer version of is
// refused, as apt would have installed that one; an older version there,
// or a newer one in resolute-backports, which apt installs only when
// asked, is fine, and so is the newer version itself.
func TestBasePackagesNewest(t *testing.T) {
	git, newer := deb{"git", "git's file"}, deb{"git", "a newer build"}
	release := []tarEntry{
		{name: "./5.InRelease", data: string(archiveFixture(t, "InRelease-release"))},
		{name: "./6.Packages", data: string(archiveFixture(t, "Packages"))},
	}
	updatesNewer := []tarEntry{
		{name: "./1.InRelease", data: string(archiveFixture(t, "InRelease-newer"))},
		{name: "./2.Packages", data: string(archiveFixture(t, "Packages-newer"))},
	}
	backports := []tarEntry{
		{name: "./7.InRelease", data: string(archiveFixture(t, "InRelease-backports"))},
		{name: "./8.Packages", data: string(archiveFixture(t, "Packages-newer"))},
	}
	recorded := func(d deb, version string) []tarEntry {
		return []tarEntry{{name: "./Packages", data: d.entryAt(version) + "\n"}, {name: "./" + d.sum() + ".deb", data: d.file}}
	}
	old := recorded(git, "1.0-1ubuntu1")
	err := keptNone(t, "", slices.Concat(old, release, updatesNewer, securityLists(t)))
	if got, want := msg.NamesOf(err), "packages_not_newest name=git newer=1.0-1ubuntu1.1 suite=resolute-updates version=1.0-1ubuntu1"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}

	for name, out := range map[string][]tarEntry{
		"the newer version":  slices.Concat(recorded(newer, "1.0-1ubuntu1.1"), release, updatesNewer, securityLists(t)),
		"newer in backports": slices.Concat(old, signedLists(t), release, backports),
		"older in -security": slices.Concat(old, signedLists(t)),
	} {
		t.Run(name, func(t *testing.T) {
			b, f := testEnv(t)
			f.PackagesOut = tarOf(t, out...)
			if err := (Builds{b}).Build(t.Context(), "base"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// checkNewest compares Debian versions, for the architectures that list
// a package only, and refuses a version that isn't one.
func TestCheckNewest(t *testing.T) {
	s := &signed{
		arches: map[string][]string{"a": {"arm64"}},
		newest: map[string]map[string]newest{
			"arm64": {"git": {"1:1.0", "resolute-security"}},
			"amd64": {"vim": {"9.0", "resolute-updates"}},
		},
	}
	for version, want := range map[string]string{
		"1:1.0":     "",
		"1:1.0+b1":  "",
		"2.0":       "packages_not_newest name=git newer=1:1.0 suite=resolute-security version=2.0",
		"1:1.0~rc1": "packages_not_newest name=git newer=1:1.0 suite=resolute-security version=1:1.0~rc1",
		"1.0_1":     "packages_refused why=git's version isn't one: \"1.0_1\"",
	} {
		set := state.PackageSet{Packages: []state.Package{{Name: "git", Version: version, SHA256: "a"}, {Name: "vim", Version: "1.0", SHA256: "a"}}}
		if got := msg.NamesOf(s.checkNewest(set)); got != want {
			t.Errorf("%s: got %q, want %q", version, got, want)
		}
	}
}

// gc's view of the cache: a set is kept while its key is base's as it is
// now or an image the backend has, and so are the files it names; the
// rest goes, files another set shares staying. A backend that can't list
// its images keeps everything.
func TestStalePackages(t *testing.T) {
	b, f := testEnv(t)
	ctx := t.Context()
	shared, old := deb{"libc6", "libc's file"}, deb{"git", "an old git's file"}
	f.PackagesOut = given(t, shared, old)
	if err := (Builds{b}).Build(ctx, "base"); err != nil {
		t.Fatal(err)
	}
	oldKey, _ := b.Key(image.Base)
	// A new base, its old image gone: its key is no longer current.
	f.Pinned = "release-20260201"
	f.PackagesOut = given(t, shared, deb{"git", "a new git's file"})
	b.Force = true
	f.ImageKeys = nil
	if err := (Builds{b}).Rebuild(ctx, "base"); err != nil {
		t.Fatal(err)
	}
	images := Images{b}
	s, err := images.Stale(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Sets, []string{oldKey}) || !slices.Equal(s.Files, []string{old.sum()}) || s.Size != int64(len(old.file)) {
		t.Fatalf("stale %+v; want %s's set and %s", s, oldKey, old.sum())
	}
	if err := images.DeletePackages(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.Dirs.PackageFile(old.sum())); err == nil {
		t.Error("the old git is still there")
	}
	if _, err := os.Stat(b.Dirs.PackageFile(shared.sum())); err != nil {
		t.Errorf("the shared file: %v", err)
	}
	if s, err := images.Stale(ctx, nil); err != nil || len(s.Sets)+len(s.Files) != 0 {
		t.Errorf("after: %+v, %v", s, err)
	}
	// A file gc planned to delete that a set has named since stays, and a
	// build's folder left over a day goes.
	write(t, b.Dirs.PackageFile(old.sum()), old.file)
	s = StalePackages{Files: []string{old.sum(), shared.sum()}}
	taken := filepath.Join(b.Dirs.Packages(), ".taken-left")
	write(t, filepath.Join(taken, "x.deb"), "x")
	day := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(taken, day, day); err != nil {
		t.Fatal(err)
	}
	// So does a slim base's build's folder of its files, and a new one
	// stays.
	slimLeft, slimNew := filepath.Join(b.Dirs.Images(), ".slim-left"), filepath.Join(b.Dirs.Images(), ".slim-new")
	write(t, filepath.Join(slimLeft, "root.erofs"), "x")
	write(t, filepath.Join(slimNew, "root.erofs"), "x")
	if err := os.Chtimes(slimLeft, day, day); err != nil {
		t.Fatal(err)
	}
	if err := images.DeletePackages(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(slimLeft); err == nil {
		t.Error("the old slim build's folder stayed")
	}
	if _, err := os.Stat(slimNew); err != nil {
		t.Errorf("a slim build's new folder went: %v", err)
	}
	if _, err := os.Stat(b.Dirs.PackageFile(shared.sum())); err != nil {
		t.Errorf("a file a set names went: %v", err)
	}
	if _, err := os.Stat(b.Dirs.PackageFile(old.sum())); err == nil {
		t.Error("a file no set names stayed")
	}
	if _, err := os.Stat(taken); err == nil {
		t.Error("the old build's folder stayed")
	}
	f.Errs = map[string]error{"Images": os.ErrPermission}
	write(t, b.Dirs.PackageSet("0123456789ab"), `{"packages": []}`)
	if s, err := images.Stale(ctx, nil); err != nil || len(s.Sets) != 0 {
		t.Errorf("unlisted: %+v, %v", s, err)
	}
}

// A kernel bundle's build's set stays, with the files it names, while its
// bundle is on this machine and gc doesn't delete it; with the bundle gone,
// or going, it goes. A base's set that no image has still goes.
func TestStalePackagesKernels(t *testing.T) {
	b, _ := testEnv(t)
	ctx := t.Context()
	const bundle, buildKey, baseKey = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc"
	kept, shared := deb{"linux-modules", "the kernel's modules"}, deb{"libc6", "libc's file"}
	for k, set := range map[string]state.PackageSet{
		buildKey: {Kernel: bundle, Packages: []state.Package{kept.pkg(), shared.pkg()}},
		baseKey:  {Packages: []state.Package{shared.pkg()}},
	} {
		if err := state.WritePackageSet(b.Dirs, k, set); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []deb{kept, shared} {
		write(t, b.Dirs.PackageFile(d.sum()), d.file)
	}
	write(t, b.Dirs.KernelFile(bundle, paths.KernelRecordFile), "x")
	images := Images{b}
	// Planned with the bundle going, which gc then kept (current since, or
	// a full set being built): the set and its files stay.
	planned, err := images.Stale(ctx, []string{bundle})
	if err != nil {
		t.Fatal(err)
	}
	if err := images.DeletePackages(ctx, planned); err != nil {
		t.Fatal(err)
	}
	if _, err := state.ReadPackageSet(b.Dirs, buildKey); err != nil {
		t.Errorf("the kept bundle's set went: %v", err)
	}
	if _, err := os.Stat(b.Dirs.PackageFile(kept.sum())); err != nil {
		t.Errorf("the kept bundle's file went: %v", err)
	}
	if err := state.WritePackageSet(b.Dirs, baseKey, state.PackageSet{Packages: []state.Package{shared.pkg()}}); err != nil {
		t.Fatal(err)
	}
	// In order: the last deletes the bundle.
	for _, c := range []struct {
		name      string
		gone      []string
		noBundle  bool
		sets      []string
		filesGone bool
	}{
		{"its bundle kept", nil, false, []string{baseKey}, false},
		{"its bundle going", []string{bundle}, false, []string{buildKey, baseKey}, true},
		{"its bundle gone", nil, true, []string{buildKey, baseKey}, true},
	} {
		name := c.name
		if c.noBundle {
			if err := os.RemoveAll(b.Dirs.Kernel(bundle)); err != nil {
				t.Fatal(err)
			}
		}
		s, err := images.Stale(ctx, c.gone)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(s.Sets)
		want := slices.Sorted(slices.Values(c.sets))
		if !slices.Equal(s.Sets, want) || (len(s.Files) == 2) != c.filesGone {
			t.Errorf("%s: stale %+v, want sets %v and the kernel's files gone %v", name, s, want, c.filesGone)
		}
	}
}

// A package set that can't be read is stale when no image needs it, but
// one that base's current key or an image the backend has needs fails gc's
// plan rather than letting its files go.
func TestStalePackagesUnreadable(t *testing.T) {
	b, f := testEnv(t)
	ctx := t.Context()
	current, err := b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	const old, held = "aaaaaaaaaaaa", "bbbbbbbbbbbb"
	write(t, b.Dirs.PackageSet(old), "not a set")
	s, err := Images{b}.Stale(ctx, nil)
	if err != nil || !slices.Equal(s.Sets, []string{old}) {
		t.Errorf("an unreadable set no image needs: %+v, %v", s, err)
	}
	for _, k := range []string{current, held} {
		write(t, b.Dirs.PackageSet(k), "not a set")
		f.ImageKeys = []string{held}
		if s, err := (Images{b}).Stale(ctx, nil); err == nil {
			t.Errorf("an unreadable set %s needs: %+v", k, s)
		}
		if err := os.Remove(b.Dirs.PackageSet(k)); err != nil {
			t.Fatal(err)
		}
	}
}

// Only base from the backend's own Ubuntu gets packages of devvm's: not a
// layer, and not a --from base, whose image's own sources it uses.
func TestBasePackagesOnlyForBase(t *testing.T) {
	digest, lookups := "sha256:"+strings.Repeat("a", 64), 0
	ubuntu, uf := testEnv(t)
	from, ff := fromEnv(t, &digest, &lookups)
	for name, c := range map[string]struct {
		b *Env
		f *backendtest.Fake
	}{"ubuntu": {ubuntu, uf}, "--from": {from, ff}} {
		if err := (Builds{c.b}).Build(t.Context(), "foo"); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, call := range c.f.Calls() {
			if call.Method == "BuildImage" {
				spec := call.Args[0].(backend.ImageSpec)
				got[spec.Image] = spec.Packages != nil
			}
		}
		if want := map[string]bool{"base": name == "ubuntu", "foo": false}; !maps.Equal(got, want) {
			t.Errorf("%s: packages %v, want %v", name, got, want)
		}
	}
}
