package cosign

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/stubtest"
)

// git runs plain git in dir for a test, with an identity, and returns
// its output, trimmed.
func git(t *testing.T, dir string, stdin []byte, args ...string) string {
	t.Helper()
	cmd := stubtest.Git(t.Context(), append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// testTemplate is the tests' formula template, in the form of
// packaging/homebrew/devvm.rb.
const testTemplate = `# The tests' formula: @CLASS@ stays in a comment.
class @CLASS@ < Formula
  url "@URL_DARWIN_ARM64@"
  sha256 "@SHA256_DARWIN_ARM64@"
  url "@URL_LINUX_AMD64@"
  sha256 "@SHA256_LINUX_AMD64@"
  conflicts_with "@CONFLICTS@"
end
`

// changelog is a CHANGELOG.md with an entry for each of vs.
func changelog(vs ...string) []byte {
	b := "# Changelog\n\n"
	for _, v := range vs {
		b += "## " + v + "\n\n- What's new in " + v + ".\n\n"
	}
	return []byte(b)
}

// limited keeps its first bytes and notes the rest.
func TestLimited(t *testing.T) {
	l := limited{max: 4}
	for _, s := range []string{"ab", "cde", "f"} {
		if n, err := l.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write: %d %v", n, err)
		}
	}
	if l.String() != "abcd" || !l.over {
		t.Errorf("limited: %q %v", l.String(), l.over)
	}
}

// stubRelease is a release.sh that writes, into DEVVM_RELEASE_DIST, its
// arguments, the allowed signers git would verify the tag with, and
// whether it saw the co-signer's git environment, then a file of the
// build; or fails when FAIL is in its folder. Then it deletes the clone's
// .git, as a build's code could change it, so what the co-signer reads
// from the tag's commit after it runs would fail.
const stubRelease = `#!/bin/bash
set -eu
[[ ! -e "$(dirname "$0")/FAIL" ]] || { echo "the stub's build failed"; exit 3; }
if [[ $1 == --basebuild ]]; then
  # A devvm-basebuild whose key prints the test base's keys, or with
  # BADKEY beside this script, another bundle's.
  bundle=9f8e7d6c5b4a
  [[ ! -e "$(dirname "$0")/BADKEY" ]] || bundle=000000000bad
  mkdir "$3"
  printf '#!/bin/sh\ncase " $* " in *" --kernel "*) echo %s ;; *) echo 1a2b3c4d5e6f ;; esac\n' "$bundle" > "$3/devvm-basebuild"
  chmod 755 "$3/devvm-basebuild"
  exit 0
fi
mkdir -p "$DEVVM_RELEASE_DIST"
echo "$*" > "$DEVVM_RELEASE_DIST/args"
cat "$(git config --global gpg.ssh.allowedSignersFile)" > "$DEVVM_RELEASE_DIST/signers"
echo "${DEVVM_RELEASE_RUNTIME:-none} ${GIT_DIR:-none} ${DEVVM_RELEASE_SRC:-none}" > "$DEVVM_RELEASE_DIST/env"
git rev-parse "refs/tags/$2^{commit}" > "$DEVVM_RELEASE_DIST/commit"
echo "$(cd "$(dirname "$0")" && pwd -P) $(cd "$TMPDIR" && pwd -P)" > "$DEVVM_RELEASE_DIST/where"
rm -rf .git
`

// buildRepos is the co-signer's devvm checkout, with the stub
// release.sh, and devvm's repository, with main and the tag v1.2.3 on it,
// signed by key; and the checkout's commit.
func buildRepos(t *testing.T, key tagKey) (checkout, upstream, pinned string) {
	t.Helper()
	stubtest.NoGitRepo(t)
	checkout, upstream = t.TempDir(), t.TempDir()
	git(t, checkout, nil, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(checkout, "scripts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "scripts", "release.sh"), []byte(stubRelease), 0o755); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	git(t, checkout, nil, "add", ".")
	git(t, checkout, nil, "commit", "-q", "-m", "devvm")
	pinned = git(t, checkout, nil, "rev-parse", "HEAD")
	git(t, upstream, nil, "init", "-q", "-b", "main")
	for _, d := range []string{"packaging/homebrew", "cmd/devvm-basebuild", "scripts"} {
		if err := os.MkdirAll(filepath.Join(upstream, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string][]byte{
		"packaging/homebrew/devvm.rb": []byte(testTemplate), "CHANGELOG.md": changelog("1.2.3"),
		"cmd/devvm-basebuild/main.go": []byte("package main\n"),
		"scripts/base-builder.digest": []byte("# the builder\n" + testImage + "\n"),
	} {
		if err := os.WriteFile(filepath.Join(upstream, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, upstream, nil, "add", ".")
	git(t, upstream, nil, "commit", "-q", "-m", "release")
	tagObject(t, upstream, key, "v1.2.3", git(t, upstream, nil, "rev-parse", "HEAD"))
	return checkout, upstream, pinned
}

// tagObject makes tag name at commit in repo, signed by key.
func tagObject(t *testing.T, repo string, key tagKey, name, commit string) {
	t.Helper()
	obj := git(t, repo, key.sign(tagPayload(name, commit), "git"), "hash-object", "-t", "tag", "-w", "--stdin")
	git(t, repo, nil, "update-ref", "refs/tags/"+name, obj)
}

func newBuild(t *testing.T, checkout, upstream, pinned string, signers ...Signer) ReleaseBuild {
	t.Helper()
	var log bytes.Buffer
	return ReleaseBuild{
		Checkout: checkout, Commit: pinned, GitURL: upstream, Signers: signers, Runtime: "podman",
		Src: t.TempDir(), Work: t.TempDir(), Cache: t.TempDir(), Log: &log,
	}
}

// A build clones the pinned checkout, fetches the tag, checks it against
// the pinned signers, and runs the checkout's release.sh --tag with them
// as git's allowed signers, in an environment of its own.
func TestReleaseBuild(t *testing.T) {
	key := newTagKey(t)
	checkout, upstream, pinned := buildRepos(t, key)
	t.Setenv("GIT_DIR", "/nowhere")
	t.Setenv("DEVVM_RELEASE_SRC", "/elsewhere")
	// The checkout's own config names an fsmonitor, which git status
	// would run, and a hook.
	ran := filepath.Join(t.TempDir(), "ran")
	monitor := filepath.Join(t.TempDir(), "monitor")
	if err := os.WriteFile(monitor, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o700); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	git(t, checkout, nil, "config", "core.fsmonitor", monitor)
	git(t, checkout, nil, "config", "core.hooksPath", filepath.Dir(monitor))
	b := newBuild(t, checkout, upstream, pinned, key.signer())
	out := filepath.Join(t.TempDir(), "out")
	got, err := b.Build(t.Context(), "v1.2.3", out)
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, b.Log)
	}
	tag := got.Tag
	if string(got.Formula) != testTemplate || !bytes.Equal(got.Changelog, changelog("1.2.3")) {
		t.Errorf("the tag's template and changelog: %q, %q", got.Formula, got.Changelog)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("git ran the checkout's fsmonitor")
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(out, name)) //nolint:gosec // the test's own build
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	if read("args") != "--tag v1.2.3" || read("signers") != strings.TrimSpace(string(AllowedSigners([]Signer{key.signer()}))) ||
		read("env") != "podman none none" || read("commit") != tag.Commit || tag.Commit != git(t, upstream, nil, "rev-parse", "main") {
		t.Errorf("the build: %s %s %s %s, tag %+v", read("args"), read("signers"), read("env"), read("commit"), tag)
	}
	// release.sh and the clone it runs from are in the private folder,
	// which no container can write, and only its TMPDIR in the work
	// folder, which they can.
	src, _ := filepath.EvalSymlinks(b.Src)
	work, _ := filepath.EvalSymlinks(b.Work)
	if where := strings.Fields(read("where")); len(where) != 2 || !strings.HasPrefix(where[0], src+"/") || !strings.HasPrefix(where[1], work+"/") {
		t.Errorf("release.sh ran from %q, want its script in %s and its TMPDIR in %s", where, src, work)
	}
	if got.Object != git(t, upstream, nil, "rev-parse", "refs/tags/v1.2.3") {
		t.Errorf("the tag object: %s", got.Object)
	}
	for _, dir := range []string{b.Src, b.Work} {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s kept %v", dir, left)
		}
	}
}

// A build is refused before release.sh runs when the checkout isn't at
// its pinned commit or has changes, when the tag's signer isn't pinned,
// when the tag isn't on main, and when release.sh fails, with the end of
// its log.
// The checkout is root's, so git reads it as the co-signer's user only
// with it named safe: its worktree, for git status, and its .git, for the
// clone's upload-pack, which checks that path instead.
func TestCheckoutNamedSafe(t *testing.T) {
	stubtest.NoGitRepo(t)
	b := ReleaseBuild{Checkout: "/opt/devvm-cosign/devvm"}
	out, err := b.git(t.Context(), "", "config", "--get-all", "safe.directory")
	if got := strings.Fields(string(out)); err != nil || strings.Join(got, " ") != "/opt/devvm-cosign/devvm /opt/devvm-cosign/devvm/.git" {
		t.Errorf("safe.directory: %q, %v", got, err)
	}
}

func TestReleaseBuildRefused(t *testing.T) {
	key := newTagKey(t)
	for name, tc := range map[string]struct {
		change func(t *testing.T, checkout, upstream string, b *ReleaseBuild)
		want   string
	}{
		"another commit": {func(_ *testing.T, _, _ string, b *ReleaseBuild) { b.Commit = strings.Repeat("0", 40) }, "not the pinned"},
		"a changed checkout": {func(t *testing.T, checkout, _ string, _ *ReleaseBuild) {
			if err := os.WriteFile(filepath.Join(checkout, "scripts", "release.sh"), []byte("#!/bin/bash\n"), 0o755); err != nil { //nolint:gosec // a test's script
				t.Fatal(err)
			}
		}, "has changes"},
		"an untracked file": {func(t *testing.T, checkout, _ string, _ *ReleaseBuild) {
			if err := os.WriteFile(filepath.Join(checkout, "x"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "has changes"},
		"an unpinned signer": {func(t *testing.T, _, _ string, b *ReleaseBuild) { b.Signers = []Signer{newTagKey(t).signer()} }, "isn't a tag signer"},
		"off main": {func(t *testing.T, _, upstream string, _ *ReleaseBuild) {
			git(t, upstream, nil, "checkout", "-q", "-b", "side")
			git(t, upstream, nil, "commit", "-q", "--allow-empty", "-m", "side")
			tagObject(t, upstream, key, "v1.2.3", git(t, upstream, nil, "rev-parse", "HEAD"))
		}, "isn't on main"},
		"a tag object naming another tag": {func(t *testing.T, _, upstream string, _ *ReleaseBuild) {
			tagObject(t, upstream, key, "v1.2.4", git(t, upstream, nil, "rev-parse", "main"))
			git(t, upstream, nil, "update-ref", "refs/tags/v1.2.3", git(t, upstream, nil, "rev-parse", "refs/tags/v1.2.4"))
		}, "names the tag"},
		"a lightweight tag": {func(t *testing.T, _, upstream string, _ *ReleaseBuild) {
			git(t, upstream, nil, "update-ref", "refs/tags/v1.2.3", git(t, upstream, nil, "rev-parse", "main"))
		}, "isn't an annotated tag"},
		"no tag": {func(t *testing.T, _, upstream string, _ *ReleaseBuild) {
			git(t, upstream, nil, "update-ref", "-d", "refs/tags/v1.2.3")
		}, "fetching"},
		"release.sh failing": {func(t *testing.T, checkout, _ string, b *ReleaseBuild) {
			// The clone's release.sh sees FAIL beside it: the checkout's
			// ignored file, which a clone doesn't copy, so it's made in
			// the commit instead.
			if err := os.WriteFile(filepath.Join(checkout, "scripts", "FAIL"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			git(t, checkout, nil, "add", ".")
			git(t, checkout, nil, "commit", "-q", "-m", "fail")
			b.Commit = git(t, checkout, nil, "rev-parse", "HEAD")
		}, "release.sh --tag v1.2.3"},
	} {
		checkout, upstream, pinned := buildRepos(t, key)
		b := newBuild(t, checkout, upstream, pinned, key.signer())
		tc.change(t, checkout, upstream, &b)
		out := filepath.Join(t.TempDir(), "out")
		_, err := b.Build(t.Context(), "v1.2.3", out)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if name == "release.sh failing" && !strings.Contains(b.Log.(*bytes.Buffer).String(), "the stub's build failed") {
			t.Errorf("%s: the log has no end of release.sh's:\n%s", name, b.Log)
		}
		if _, err := os.Stat(out); name != "release.sh failing" && err == nil {
			t.Errorf("%s: release.sh ran", name)
		}
	}
}
