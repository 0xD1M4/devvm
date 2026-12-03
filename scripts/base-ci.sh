#!/bin/bash
# The steps of CI's base workflow (.github/workflows/base.yml) that are git's and Go's toolchain's
# rather than devvm-basebuild's, which decides and writes everything else:
#   scripts/base-ci.sh go LOCK DIR
#                               installs the Go that LOCK, a mise.lock, pins for this machine into
#                               DIR/go, a folder that doesn't exist yet, from the URL LOCK names
#                               (Go's own downloads, https://dl.google.com/go/), checked against the
#                               SHA-256 LOCK gives, then prints its bin folder; no action of anyone's
#                               installs it, and nothing is cached
#   scripts/base-ci.sh recipes DIR TAG…
#                               for each release tag TAG, newest first: release.sh --ci-tag's checks
#                               (signed by a key in DEVVM_RELEASE_SIGNERS, annotated, naming itself,
#                               on main), and a tag that fails them is passed over, saying so on
#                               stderr, as nothing of it is used; then, when the tag's commit has
#                               cmd/devvm-basebuild and the three base keys, its own devvm-basebuild
#                               built from it with this machine's Go into DIR, and a line "TAG COMMIT
#                               PATH" on stdout; a tag without them can't build a base, or its devvm
#                               couldn't check one, and is passed over, saying so on stderr, as is
#                               one whose devvm-basebuild doesn't build
# Each tag's devvm-basebuild works out its own root's key, so a tag's recipe is never read with
# another's code. The tests set DEVVM_RELEASE_TEST_FILE_URLS to the folder of their own tarballs, the
# one folder LOCK's download may then name by file:// URL, as release.sh's do.
set -euo pipefail
umask 022
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
die() { echo "base-ci: $*" >&2; exit 1; }
sha256() { { sha256sum "$1" 2>/dev/null || shasum -a 256 "$1"; } | cut -c1-64; }

# platform: this machine as mise.lock names its platforms.
platform() {
  local os arch
  case $(uname -s) in Linux) os=linux ;; Darwin) os=macos ;; *) die "no Go for $(uname -s) in mise.lock" ;; esac
  case $(uname -m) in x86_64 | amd64) arch=x64 ;; aarch64 | arm64) arch=arm64 ;; *) die "no Go for $(uname -m) in mise.lock" ;; esac
  echo "$os-$arch"
}

# install_go LOCK DIR: go's checksum and URL for this platform, from LOCK's [tools.go."platforms.P"]
# table, the download checked, and unpacked into DIR.
install_go() {
  local lock=$1 dir=$2 p sum url file
  [[ -f $lock ]] || die "no $lock"
  [[ $dir == /* && ! -e $dir && ! -L $dir ]] || die "go's folder isn't an absolute path that doesn't exist yet: '$dir'"
  p=$(platform)
  # The table's checksum and url lines, until the next table.
  read -r sum url < <(awk -v t="[tools.go.\"platforms.$p\"]" '
    $0 == t { on = 1; next }
    /^\[/ { on = 0 }
    on && $1 == "checksum" { gsub(/"/, "", $3); s = $3 }
    on && $1 == "url" { gsub(/"/, "", $3); u = $3 }
    END { print s, u }' "$lock")
  [[ $sum =~ ^sha256:[0-9a-f]{64}$ ]] || die "$lock has no SHA-256 for go on $p"
  sum=${sum#sha256:}
  case $url in
    https://dl.google.com/go/go*.tar.gz) ;;
    file://*)
      [[ -n ${DEVVM_RELEASE_TEST_FILE_URLS:-} && $url == "file://${DEVVM_RELEASE_TEST_FILE_URLS%/}/"* && $url != *..* ]] ||
        die "$lock's go for $p isn't one of Go's downloads: '$url'" ;;
    *) die "$lock's go for $p isn't one of Go's downloads: '$url'" ;;
  esac
  mkdir -p "$dir"
  file=$dir/go.tar.gz
  curl -fsSL --proto '=https,file' --retry 3 -o "$file" "$url" || die "couldn't download $url"
  [[ $(sha256 "$file") == "$sum" ]] || die "$url isn't the go $lock pins: its SHA-256 is $(sha256 "$file"), not $sum"
  tar -xzf "$file" -C "$dir" || die "couldn't unpack $url"
  rm "$file"
  [[ -x $dir/go/bin/go ]] || die "$url holds no go/bin/go"
  echo "$dir/go/bin"
}

# recipes DIR TAG…: each tag that can build a base, checked, with its own devvm-basebuild in DIR.
recipes() {
  local dir=$1 tag commit r missing work
  shift
  [[ $dir == /* ]] || die "recipes' folder isn't an absolute path: '$dir'"
  mkdir -p "$dir"
  cd "$root"
  work=$(mktemp -d "${TMPDIR:-/tmp}/devvm-base-ci.XXXXXX")
  # Not local: the trap reads it once recipes has returned.
  trees=$work
  trap 'rm -rf "$trees"; git worktree prune' EXIT
  for tag in "$@"; do
    if ! commit=$(scripts/release.sh --ci-tag "$tag"); then
      echo "base-ci: $tag doesn't pass release.sh --ci-tag's checks (above), so nothing of it is used: passed over" >&2
      continue
    fi
    if ! git cat-file -e "$commit:cmd/devvm-basebuild/main.go" 2>/dev/null; then
      echo "base-ci: $tag has no devvm-basebuild, so it can't build a base: passed over" >&2
      continue
    fi
    missing=
    for r in ci cosign recovery; do
      git cat-file -e "$commit:packaging/keys/base-$r.pub" 2>/dev/null || missing+=" base-$r.pub"
    done
    if [[ -n $missing ]]; then
      echo "base-ci: $tag has no$missing in packaging/keys, so its devvm couldn't check a base: passed over" >&2
      continue
    fi
    git worktree add -q --detach "$work/$tag" "$commit" || die "couldn't check out $tag"
    if ! (cd "$work/$tag" && CGO_ENABLED=0 go build -trimpath -o "$dir/devvm-basebuild-$tag" ./cmd/devvm-basebuild); then
      echo "base-ci: $tag's devvm-basebuild doesn't build (above): passed over" >&2
      git worktree remove --force "$work/$tag"
      continue
    fi
    git worktree remove --force "$work/$tag"
    printf '%s %s %s\n' "$tag" "$commit" "$dir/devvm-basebuild-$tag"
  done
}

case ${1:-} in
  go)
    [[ $# == 3 ]] || die "go needs a mise.lock and a folder: go LOCK DIR"
    install_go "$2" "$3" ;;
  recipes)
    [[ $# -ge 2 ]] || die "recipes needs a folder: recipes DIR TAG…"
    shift
    recipes "$@" ;;
  *) die "unknown command '${1:-}' (go LOCK DIR, recipes DIR TAG…)" ;;
esac
