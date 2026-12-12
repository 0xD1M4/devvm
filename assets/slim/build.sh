#!/bin/bash
# build.sh STEP [ARG], as root in a slim base's build VM, a VM of Ubuntu's pinned cloud image: each of
# the build's steps but the ones that run in the root it builds (base.sh and the features, in a
# chroot of it) and apt.sh's. In the recipe's order:
#   sources URL  the snapshot of Ubuntu's archive at URL as a source of its own, at priority 900, so
#                its signed lists decide every version, with apt.sh's sources (Ubuntu's archive and
#                any mirror) at apt's default 500 for the same files' bytes, and its InRelease
#                files and lists from devvm (SNAP), not the snapshot service; nothing when replaying
#   tools        the build's own tools, from the same sources, each with every package it needs held
#                at the snapshot's version, so a build VM of any cloud image, or a container, runs the
#                same programs and libraries for every step that writes a byte
#   root TIME    mmdebstrap's minbase of Ubuntu with packages.txt, in root/, from those sources and
#                devvm's copy of the archive key alone, at the snapshot's TIME
#   enter        root/ made ready for a chroot: /proc, /sys and /dev, this VM's apt sources, lists and
#                package cache, so what installs there is recorded with the rest, and no services
#   bundle TIME [full]  the kernel's packages for linux-image-generic's release, from the same
#                sources, and bundle.sh's kernel bundle of them in out/, with its full set of modules
#                too when full is given
#   finish       the guest (install.sh), the root's own settings, and the check that apt can't put a
#                kernel in it
#   leave URL    root/ out of the chroot: its own apt sources, devvm's file of Ubuntu's archive for
#                its architecture (never the snapshot at URL), no lists or packages; and this VM's
#                lists down to the snapshot's (lists)
#   lists URL    this VM's lists down to the snapshot's at URL, which apt.sh end then gives back: a
#                kernel bundle's build alone, which makes no root, runs sources, tools, bundle and this
#   seal         the checks that the root holds nothing of the build or of anyone
#   seal-layer   as root in a slim layer's build VM, its last step and not a base's: what its boot
#                made of its identity out of its disk (scrub), then the seal's checks of that disk,
#                but for the build's user and home folder, which a layer keeps
#   image GIB    the root as an lz4hc EROFS image labelled devvm-root, with devvm/base-key, and the
#                template, an ext4 file system of GIB GiB labelled devvm-disk, in out/
#   out          a tar stream of out/ on standard output, the template sparse
#   pack         what a published base holds of out/, in publish/: devvm-basebuild's, after the
#                recipe, and no step of it
# Every time in what it makes is the snapshot's (TIME), or for the bundle its kernel package's, so the
# same recipe makes the same bytes on any builder. DEVVM_ROOT_KEY, which the builder exports, is the
# root's key, which the root's devvm/base-key holds and the initrd checks against the kernel's
# command line.
# DEVVM_SLIM_TEST is the tests' harness: a folder that stands for /var/lib/devvm-build, its vm/ for
# the build VM's own / where a step reads or writes the VM's apt or CAs (V).
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive LC_ALL=C
umask 022
S=${DEVVM_SLIM_TEST:-/var/lib/devvm-build}
V=${DEVVM_SLIM_TEST:+$DEVVM_SLIM_TEST/vm}
F=$S/files ROOT=$S/root OUT=$S/out
P=$V/var/cache/devvm/packages
# The snapshot's InRelease files and package lists, which devvm gives the build with its packages'
# input, laid out as the snapshot serves them (dists/<suite>/InRelease, dists/<suite>/main/
# binary-arm64/Packages), so apt in the build VM reads none from the snapshot service (sources).
SNAP=$P/snapshot
suites="resolute resolute-updates resolute-security"
# The snapshot's apt source. apt reads sources.list.d's files in C order, and it downloads a package
# that more than one source lists with the same bytes from the first of them, then from the next
# once that one has failed apt's tries (a timeout is tried again, a missing file isn't). The
# snapshot's sorts last, after Ubuntu's archive (and the mirror before it), which apt.sh begin wrote
# under the cloud image's own names, so a package comes from the snapshot service only when the
# archive no longer lists its version or doesn't give it. The snapshot's lists still decide every
# version (its priority, 900), and devvm checks each file against them either way.
snapsrc=zz-devvm-snapshot.sources

die() {
  echo "devvm: build.sh: $*" >&2
  exit 1
}

# epoch TIME: SOURCE_DATE_EPOCH, the snapshot's TIME (20261128T000000Z) in seconds.
epoch() {
  [[ $1 =~ ^([0-9]{4})([0-9]{2})([0-9]{2})T([0-9]{2})([0-9]{2})([0-9]{2})Z$ ]] || die "not a snapshot's time: $1"
  SOURCE_DATE_EPOCH=$(date -u -d "${BASH_REMATCH[1]}-${BASH_REMATCH[2]}-${BASH_REMATCH[3]} ${BASH_REMATCH[4]}:${BASH_REMATCH[5]}:${BASH_REMATCH[6]}" +%s)
  export SOURCE_DATE_EPOCH
}

# replaying: whether apt.sh begin gave apt only the packages this key recorded.
replaying() { [[ -f $P/in/Packages ]]; }

# listprefix URL: the start of the names apt gives the lists it fetches from URL. apt also
# %-escapes some characters ("_", "~", "%" and more), which the snapshot service's addresses
# don't have: with one in DEVVM_SNAPSHOT_URL, sources would give apt the snapshot's lists under
# names apt doesn't read, and leave would delete every list, which the host then refuses, as the
# snapshot's InRelease files are missing.
listprefix() {
  local u=${1#*://}
  u=${u%/}
  printf '%s_' "${u//\//_}"
}

# origin URL: the origin apt gives a source at URL, which a pin names: its host, without a port.
origin() {
  local h=${1#*://}
  h=${h%%/*}
  printf '%s' "${h%:*}"
}

sources() {
  local url=$1 host f last='' rel s prefix lists=$V/var/lib/apt/lists
  replaying && return 0
  [[ $url == https://* || $url == http://* ]] || die "not a snapshot's address: $url"
  for s in $suites; do
    [[ -f $SNAP/dists/$s/InRelease ]] || die "devvm gave the build no InRelease of the snapshot's $s"
  done
  host=$(origin "$url")
  printf 'Types: deb\nURIs: %s\nSuites: %s\nComponents: main restricted universe multiverse\nSigned-By: %s\n' \
    "$url" "$suites" "$F/ubuntu-archive.gpg" > "$V/etc/apt/sources.list.d/$snapsrc"
  # Only the files apt reads, *.list and *.sources, in the C order apt reads them in.
  for f in "$V"/etc/apt/sources.list.d/*; do
    case $f in *.list | *.sources) last=${f##*/} ;; esac
  done
  [[ $last == "$snapsrc" ]] || die "apt reads $last after the snapshot's source, so it would download from the snapshot first"
  printf 'Package: *\nPin: origin "%s"\nPin-Priority: 900\n' "$host" > "$V/etc/apt/preferences.d/devvm-snapshot"
  # The snapshot's InRelease files and lists that devvm checked against Ubuntu's archive key and
  # sent, under the names apt gives the snapshot's: apt reads the lists it has as it reads those an
  # update fetched, so no update reads one from the snapshot service, which has stalled for minutes.
  mkdir -p "$lists"
  prefix=$(listprefix "$url")
  for f in "$SNAP"/dists/*/InRelease "$SNAP"/dists/*/*/binary-*/Packages; do
    [[ -f $f ]] || continue
    rel=${f#"$SNAP"/}
    cp "$f" "$lists/$prefix${rel//\//_}"
  done
}

# The builder's tools that write the bytes of what the build makes, or read them: each is held, with
# every package it needs, at the snapshot's version (tools).
toolset=(mmdebstrap apt dpkg perl-base tar gzip coreutils findutils sed grep mawk cpio zstd kmod e2fsprogs erofs-utils)

# The tools' pin. apt takes the first pin in preferences.d's files, in C order, that matches a source,
# so this one sorts before the snapshot's own (devvm-snapshot, 900) and any of the cloud image's.
toolspin=00devvm-tools

# tools_source: where the build's tools come from: the snapshot's address, as sources wrote it, or,
# replaying, the recorded packages' local source, as apt.sh begin wrote it. Without the snapshot's
# source the build fails, as nothing would hold the tools at its versions.
tools_source() {
  local u
  if replaying; then
    printf 'file:%s/in' "$P"
    return 0
  fi
  u=$(sed -n 's/^URIs: *//p' "$V/etc/apt/sources.list.d/$snapsrc" 2>/dev/null || true)
  [[ -n $u ]] || die "the build's tools have no snapshot to come from: $V/etc/apt/sources.list.d/$snapsrc names none"
  printf '%s' "$u"
}

# candidate PKG SRC: the version apt installs of PKG, "(none)" or nothing when it has none, and fails
# unless that version is SRC's at priority 1001: under tools' pin, the snapshot's, or what a replay
# recorded, even when what's installed is newer. A pin that didn't take leaves apt a newer version
# installed, which no source of the snapshot lists, so the check doesn't rest on apt's candidate. A
# replay has only the packages its recording downloaded, so a package of the closure that the
# recording's builder had already, at the snapshot's version, isn't there: it passes when it's
# installed and apt's candidate, as the recording left it.
candidate() {
  local replay=
  replaying && replay=1
  apt-cache policy "$1" | awk -v src="$2" -v replay="$replay" '
    # A phased update is a version of the snapshot like any other: apt marks it after its priority.
    { sub(/ \(phased [0-9]+%\)$/, "") }
    /^  Candidate: / { want = $2; next }
    /^ \*\*\* / || /^     [^ ]/ {
      cur = $(NF - 1) == want && $NF == 1001
      if ($1 == "***" && $2 == want) installed = 1
      next
    }
    $2 == src || $2 == src "/" { listed = 1; if (cur && $1 == 1001) ok = 1 }
    END { print want; exit !(ok || (replay && !listed && installed)) }'
}

# not_snapshot PKG VERSION SRC: the build fails, as apt has no VERSION of PKG, or one that isn't SRC's.
not_snapshot() {
  [[ -n $2 && $2 != "(none)" ]] || die "apt has no version of $1, which the build's tools need"
  die "apt would install $1 $2, which isn't from the snapshot at $3, so the build's tools wouldn't be the snapshot's"
}

# pin_tools SRC: every package of SRC's origin, the snapshot's host (or, replaying, the recorded
# packages' local source, whose origin is empty) at priority 1001, which apt needs before it goes
# down to an older version than the one installed; the snapshot's own 900 only picks versions among
# those not older. tools takes it out again, so nothing else in the build VM gets it.
pin_tools() {
  local host=
  replaying || host=$(origin "$1")
  printf 'Package: *\nPin: origin "%s"\nPin-Priority: 1001\n' "$host" > "$V/etc/apt/preferences.d/$toolspin"
}

# closure: each package installed that the toolset needs, itself included, one a line.
closure() {
  apt-cache depends --recurse --installed --no-recommends --no-suggests --no-conflicts --no-breaks \
    --no-replaces --no-enhances "${toolset[@]}" | sed -n 's/:.*//; /^[a-z0-9]/p' | sort -u
}

# tools: the toolset installed, then each package of its closure moved to its candidate, the
# snapshot's version (candidate), up or down, until every one is there, checked with dpkg-query: a
# cloud image or a container newer or older than the snapshot then runs the same tools. A package
# that won't get there, or whose candidate isn't the snapshot's, fails the build, naming it.
# needrestart, which a cloud image has, restarts nothing meanwhile, as its ssh and network carry the
# build.
# tools_install PKG=VERSION...: apt installs them, its output kept, so a download that failed says
# which source didn't give it (unfetched), as the root's and the kernel's do: a pin older than
# Ubuntu's archive's packages needs the snapshot service for those.
tools_install() {
  mkdir -p "$S"
  if ! apt-get install -y --no-install-recommends --allow-downgrades "$@" 2>&1 | tee "$S/tools.log"; then
    unfetched "$S/tools.log" "the build's tools" "apt didn't install the build's tools (above)"
  fi
}

tools() {
  local p have want round src
  local moves=()
  export NEEDRESTART_SUSPEND=1
  src=$(tools_source)
  pin_tools "$src"
  for p in "${toolset[@]}"; do
    want=$(candidate "$p" "$src") || not_snapshot "$p" "$want" "$src"
    moves+=("$p=$want")
  done
  tools_install "${moves[@]}"
  for round in 1 2 3 4; do
    moves=()
    for p in $(closure); do
      want=$(candidate "$p" "$src") || not_snapshot "$p" "$want" "$src"
      have=$(dpkg-query -W -f='${Version}' "$p" 2>/dev/null || true)
      [[ $have == "$want" ]] || moves+=("$p=$want")
    done
    if [[ ${#moves[@]} == 0 ]]; then
      rm -f "$V/etc/apt/preferences.d/$toolspin"
      return 0
    fi
    [[ $round -lt 4 ]] || die "the build's tools aren't the snapshot's: ${moves[*]}"
    tools_install "${moves[@]}"
  done
}

root() {
  local at=$1 f list
  local srcs=() opts=()
  epoch "$at"
  list=$(sed 's/#.*//' "$F/packages.txt" | xargs | tr ' ' ',')
  rm -rf "$ROOT" "$S/mm"
  mkdir -p "$S/mm"
  # This VM's sources as they are now, each checked with devvm's copy of the archive key.
  for f in "$V"/etc/apt/sources.list.d/*; do
    [[ -f $f ]] || continue
    sed "s|^Signed-By: .*|Signed-By: $F/ubuntu-archive.gpg|" "$f" > "$S/mm/${f##*/}"
    srcs+=("$S/mm/${f##*/}")
  done
  [[ ${#srcs[@]} -gt 0 ]] || die "apt has no sources"
  for f in "$V"/etc/apt/apt.conf.d/50devvm-*; do
    [[ -f $f ]] && opts+=("--aptopt=$f")
  done
  if replaying; then
    # The recorded packages' flat folder names no suite, which mmdebstrap picks minbase's
    # Priority: required packages by: a Release for it says it's resolute's.
    printf 'Origin: Ubuntu\nLabel: Ubuntu\nSuite: resolute\nCodename: resolute\nArchitectures: %s all\n' \
      "$(dpkg --print-architecture)" > "$P/in/Release"
    apt-get update
    # mmdebstrap's own hook binds the file: folder into the root while it installs.
    opts+=(--hook-dir=/usr/share/mmdebstrap/hooks/file-mirror-automount)
  fi
  # essential/unlink kept: the essential packages' .deb files stay, so they're recorded too.
  # The man pages' folders stay, empty: the exclusions, which stay in the root's dpkg settings,
  # leave them out, and update-alternatives fails a package whose alternative names a man page
  # there, such as OpenJDK's java.1.gz.
  # mmdebstrap runs no apt-get update of its own (--skip=update), which would read the snapshot's
  # lists from the snapshot service: its first setup hook gives its apt this VM's lists of the
  # same sources, the archive's and the snapshot's that sources gave apt, or a replay's.
  # mmdebstrap exits 25 whatever failed, so apt's lines it passes on say whether a fetch did
  # (unfetched).
  if ! mmdebstrap --mode=root --variant=minbase --architectures="$(dpkg --print-architecture)" \
    --keyring="$F/ubuntu-archive.gpg" ${opts[@]+"${opts[@]}"} --skip=essential/unlink --skip=update \
    --setup-hook="mkdir -p \"\$1/var/lib/apt/lists\" && for f in $(printf '%q' "$V")/var/lib/apt/lists/*_*; do [ ! -f \"\$f\" ] || cp \"\$f\" \"\$1/var/lib/apt/lists/\" || exit 1; done" \
    --dpkgopt='path-exclude=/usr/share/doc/*' --dpkgopt='path-include=/usr/share/doc/*/copyright' \
    --dpkgopt='path-exclude=/usr/share/man/*' --dpkgopt='path-exclude=/usr/share/info/*' \
    --dpkgopt='path-exclude=/usr/share/locale/*' --dpkgopt='path-include=/usr/share/locale/locale.alias' \
    --dpkgopt='path-exclude=/usr/share/lintian/*' \
    --include="$list" \
    --setup-hook='if [ -f /etc/apt/preferences.d/devvm-snapshot ]; then mkdir -p "$1/etc/apt/preferences.d" && cp /etc/apt/preferences.d/devvm-snapshot "$1/etc/apt/preferences.d/"; fi' \
    --customize-hook='rm -f "$1/etc/apt/preferences.d/devvm-snapshot"' \
    --customize-hook='for s in 1 2 3 4 5 6 7 8; do mkdir -p "$1/usr/share/man/man$s"; done' \
    --customize-hook='for d in "$1"/var/cache/apt/archives/*.deb; do [ ! -e "$d" ] || cp "$d" /var/cache/apt/archives/; done' \
    resolute "$ROOT" "${srcs[@]}" 2>&1 | tee "$S/mm/mmdebstrap.log" >&2; then
    unfetched "$S/mm/mmdebstrap.log" "the root's packages" "mmdebstrap didn't make the root (above)"
  fi
}

# bind FROM TO: FROM bound at TO in the root.
bind() {
  mkdir -p "$ROOT$2"
  mount --bind "$1" "$ROOT$2"
}

enter() {
  mount -t proc proc "$ROOT/proc"
  mount -t sysfs sysfs "$ROOT/sys"
  bind /dev /dev
  bind /dev/pts /dev/pts
  bind /var/cache/apt/archives /var/cache/apt/archives
  bind /var/lib/apt/lists /var/lib/apt/lists
  bind /var/cache/devvm /var/cache/devvm
  bind "$F" "$F"
  rm -rf "$ROOT/etc/apt/sources.list.d" "$ROOT/etc/apt/sources.list"
  cp -a /etc/apt/sources.list.d "$ROOT/etc/apt/"
  [[ ! -f /etc/apt/preferences.d/devvm-snapshot ]] || cp /etc/apt/preferences.d/devvm-snapshot "$ROOT/etc/apt/preferences.d/"
  cp /etc/apt/apt.conf.d/50devvm-* "$ROOT/etc/apt/apt.conf.d/"
  rm -f "$ROOT/etc/resolv.conf"
  cp -L /etc/resolv.conf "$ROOT/etc/resolv.conf"
  printf '#!/bin/sh\nexit 101\n' > "$ROOT/usr/sbin/policy-rc.d"
  chmod 755 "$ROOT/usr/sbin/policy-rc.d"
}

# snapaddr: the snapshot's address as sources wrote it, without its scheme, so a redirect to https
# still counts as the snapshot; nothing when there's no snapshot's source (a replay).
snapaddr() {
  local u
  u=$(sed -n 's/^URIs: *//p' "$V/etc/apt/sources.list.d/$snapsrc" 2>/dev/null || true)
  u=${u%/}
  printf '%s' "${u#*://}"
}

# unfetched LOG WHAT FAILED: apt, or mmdebstrap's apt, failed with its output in LOG. Only apt's own
# summary, an E: line that it failed to fetch, says a fetch failed as a whole: without one, as when
# mmdebstrap fails in dpkg or a hook after its fetches, it fails as the script, saying FAILED,
# whatever Err: lines there are. apt tries each source that has a file in turn, the archive's (or
# the mirror's) before the snapshot's, prints Ign: for each but the last and Err: for the last,
# then the reason each gave, one indented line each. A reason that isn't an HTTP status, after an
# Err: line naming another server than the snapshot, or one naming another host than the
# snapshot's that apt couldn't resolve or connect to, says apt couldn't reach Ubuntu's archive or
# the mirror (75, as apt.sh's), whatever the snapshot did, as a machine that's offline fails both.
# Otherwise an Err: line naming the snapshot says the snapshot service failed to give WHAT (76, as
# sources), and one naming another server, which answered with an HTTP status, says Ubuntu's
# archive or the mirror did (75). A failure that reached no source, such as a package no list has,
# or the mirror method's own failure on this machine (an Err: line naming apt.sh's mirror+file:
# list), fails as the script.
unfetched() {
  local snap host
  snap=$(snapaddr)
  host=${snap%%/*}
  host=${host%%:*}
  awk '/^E: (Failed to fetch|Unable to fetch some archives)/ { f = 1 } END { exit !f }' "$1" || die "$3"
  if awk -v u="$snap" -v h="$host" 'e { if ($0 !~ /^ +[0-9][0-9][0-9] /) f = 1; e = 0 }
    !/^ / { r = 0 }
    r && match($0, /(resolving|resolve|connect to) '"'"'?[A-Za-z0-9.-]+/) {
      n = substr($0, RSTART, RLENGTH); sub(/.* '"'"'?/, "", n); if (n != h) f = 1 }
    { s = $2; sub(/^[a-z]+:\/\//, "", s) }
    $1 ~ /^Err:/ { r = 1 }
    $1 ~ /^Err:/ && s != u && $2 ~ /^(https?|mirror\+https?):/ { e = 1 } END { exit !f }' "$1"; then
    echo "devvm: Ubuntu's archive didn't give $2 (above)" >&2
    exit 75
  fi
  if [[ -n $snap ]] && awk -v u="$snap" '{ s = $2; sub(/^[a-z]+:\/\//, "", s) }
    $1 ~ /^Err:/ && s == u { f = 1 } END { exit !f }' "$1"; then
    echo "devvm: Ubuntu's snapshot service didn't give $2 (above)" >&2
    exit 76
  fi
  if awk -v u="$snap" '{ s = $2; sub(/^[a-z]+:\/\//, "", s) }
    $1 ~ /^Err:/ && s != u && $2 ~ /^(https?|mirror\+https?):/ { f = 1 } END { exit !f }' "$1"; then
    echo "devvm: Ubuntu's archive didn't give $2 (above)" >&2
    exit 75
  fi
  die "$3"
}

# download W PKG...: apt's download of each package into W/debs, from Ubuntu's archive (or the mirror
# before it) where it has the file, else from the snapshot service, naming each package the snapshot
# gave. When apt gets one from neither, the source it tried last says which failed (unfetched).
download() {
  local w=$1 snap
  shift
  snap=$(snapaddr)
  if ! (cd "$w/debs" && apt-get download "$@") 2>&1 | tee "$w/download.log"; then
    unfetched "$w/download.log" "the kernel's packages" "apt didn't download the kernel's packages (above)"
  fi
  [[ -z $snap ]] || awk -v u="$snap" '{ s = $2; sub(/^[a-z]+:\/\//, "", s) } $1 ~ /^Get:/ && s == u && NF >= 7 {
    print "devvm: " $5 " " $7 " came from Ubuntu'"'"'s snapshot service, as Ubuntu'"'"'s archive didn'"'"'t give it" }' "$w/download.log" >&2
}

bundle() {
  local at=$1 set=${2:-} abi w=$S/bundle
  [[ -z $set || $set == full ]] || die "not a set of modules: $set"
  rm -rf "$w"
  mkdir -p "$w/debs" "$OUT"
  chmod 755 "$w" "$w/debs"
  # apt downloads as its own user where it can write.
  ! id _apt >/dev/null 2>&1 || chown _apt "$w/debs"
  download "$w" linux-image-generic
  abi=$(dpkg-deb -f "$w"/debs/linux-image-generic_*.deb Depends | tr ',' '\n' |
    sed -n 's/^ *linux-image-\([0-9][0-9.]*-[0-9][0-9]*\)-generic\( .*\)\{0,1\}$/\1/p' | head -n 1)
  [[ -n $abi ]] || die "linux-image-generic names no kernel release"
  download "$w" "linux-image-unsigned-$abi-generic" "linux-modules-$abi-generic" \
    "linux-headers-$abi-generic" "linux-headers-$abi" busybox-static
  # Recorded with the rest by apt.sh end.
  cp "$w"/debs/*.deb /var/cache/apt/archives/
  bash "$F/bundle.sh" "$w/debs" "$SNAP" "$OUT" "$at" ${set:+"$set"}
  rm -rf "$w"
}

# release: the kernel's release, as the bundle's record has it.
release() { sed -n 's/^release \([0-9][0-9.]*-[0-9][0-9]*-generic\)$/\1/p' "$OUT/bundle.txt"; }

finish() {
  local rel p u
  rel=$(release)
  [[ -n $rel ]] || die "the bundle has no release"
  bash "$F/install.sh" "$F" "$ROOT"
  chroot "$ROOT" systemctl enable systemd-networkd.service systemd-resolved.service
  for u in systemd-networkd-wait-online.service systemd-binfmt.service e2scrub_all.timer e2scrub_reap.service \
    dpkg-db-backup.timer apt-daily.timer apt-daily-upgrade.timer systemd-timesyncd.service; do
    [[ ! -e $ROOT/usr/lib/systemd/system/$u ]] || chroot "$ROOT" systemctl mask "$u"
  done
  # apt can't put a kernel in the root. (Nor, then, the running kernel's linux-modules package,
  # which needs one: the full set of modules is devvm's own image, not apt's.)
  # Each version apt has of each, a line of its version and its priority, must be at -1. A replay's
  # lists hold only what was recorded, which the first two always are.
  for p in linux-image-generic "linux-image-unsigned-$rel" "linux-image-$rel" linux-generic; do
    chroot "$ROOT" apt-cache policy "$p" | awk -v p="$p" -v need="$([[ $p == linux-image-generic || $p == linux-image-unsigned-* ]] && echo 1)" '
      { sub(/ \(phased [0-9]+%\)$/, "") }
      /^ +(\*\*\* )?[0-9][^ ]* -?[0-9]+$/ { n++; if ($NF != "-1") { print "devvm: " p " " $(NF-1) " has priority " $NF " in the root, not -1" > "/dev/stderr"; bad = 1 } }
      END { if (need && !n) print "devvm: apt has no version of " p > "/dev/stderr"; exit bad || (need && !n) }'
    ! chroot "$ROOT" apt-get install -s -q "$p" >/dev/null 2>&1 || die "apt could install $p in the root"
  done
  # No tldr pages (the cli-tools feature's tldr --update): tldr fetches them at its first use instead.
  rm -rf "$ROOT/etc/skel/.cache/tealdeer"
  # Nothing of oh-my-bash's install (the omb feature) that differs from one build to the next: its
  # backup of /etc/skel/.bashrc, named by the time, and its clone's .git, whose index and logs hold
  # the builder's times and host name. It's pinned, so nothing updates it in a VM.
  rm -rf "$ROOT"/etc/skel/.bashrc.omb-backup-* "$ROOT/etc/skel/.oh-my-bash/.git"
  mkdir -p "$ROOT/etc/skel/.config/tealdeer"
  printf '[updates]\nauto_update = true\n' > "$ROOT/etc/skel/.config/tealdeer/config.toml"
  echo localhost > "$ROOT/etc/hostname"
  printf '127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n' > "$ROOT/etc/hosts"
  printf '# devvm: the root is an overlay that the shim mounts, and devvm-init adds Lima'"'"'s mounts below\n' > "$ROOT/etc/fstab"
  rm -f "$ROOT/usr/sbin/policy-rc.d"
  # What the build's installs leave that's the build's own: openssh-server's host keys, which every
  # VM would share (devvm-init makes each VM's), the machine ID, logs, backups and caches.
  rm -f "$ROOT"/etc/ssh/ssh_host_* "$ROOT/var/lib/dbus/machine-id" "$ROOT/var/lib/systemd/random-seed" \
    "$ROOT"/var/lib/dpkg/*-old "$ROOT"/var/cache/debconf/*-old "$ROOT"/etc/*- "$ROOT/etc/.resolv.conf.systemd-resolved.bak" \
    "$ROOT"/var/cache/apt/*.bin "$ROOT/var/cache/ldconfig/aux-cache" "$ROOT/root/.bash_history"
  : > "$ROOT/etc/machine-id"
  rm -rf "${ROOT:?}"/var/log/journal/* "${ROOT:?}"/tmp/* "${ROOT:?}"/var/tmp/*
  find "$ROOT/var/log" -type f -delete
}

leave() {
  local url=$1 m f
  for m in "$F" /var/cache/devvm /var/lib/apt/lists /var/cache/apt/archives /dev/pts /dev /sys /proc; do
    ! mountpoint -q "$ROOT$m" || umount "$ROOT$m"
  done
  # An empty /dev, where the initrd moves devtmpfs at boot: mmdebstrap makes device nodes there
  # where the builder may (a VM, rootful Docker) and not where it can't (rootless podman).
  ! mountpoint -q "$ROOT/dev" || die "the root's /dev is still mounted"
  find "$ROOT/dev" -mindepth 1 -delete
  rm -rf "$ROOT/etc/apt/sources.list.d" "$ROOT/etc/apt/sources.list" "$ROOT$S" "$ROOT/var/cache/devvm"
  mkdir -p "$ROOT/etc/apt/sources.list.d"
  # Ubuntu's archive for the root's architecture, from devvm's own file: never the builder's, which
  # differs from one cloud image or container to the next.
  f=$F/ubuntu-$(dpkg --print-architecture).sources
  [[ -f $f ]] || die "devvm has no apt sources for $(dpkg --print-architecture)"
  cp "$f" "$ROOT/etc/apt/sources.list.d/ubuntu.sources"
  # mmdebstrap keeps its --aptopt settings, the build's, in 99mmdebstrap.
  rm -f "$ROOT/etc/apt/preferences.d/devvm-snapshot" "$ROOT"/etc/apt/apt.conf.d/50devvm-* "$ROOT/etc/apt/apt.conf.d/99mmdebstrap"
  rm -rf "${ROOT:?}"/var/lib/apt/lists/* "${ROOT:?}"/var/cache/apt/archives/*.deb "${ROOT:?}"/var/cache/apt/*.bin
  rm -f "$ROOT/etc/resolv.conf"
  ln -s ../run/systemd/resolve/stub-resolv.conf "$ROOT/etc/resolv.conf"
  lists "$url"
}

# lists URL: this VM's lists down to the snapshot's at URL, which apt.sh end then gives back;
# nothing when replaying.
lists() {
  local keep f
  replaying && return 0
  keep=$(listprefix "$1")
  for f in "$V"/var/lib/apt/lists/*; do
    case ${f##*/} in lock | partial | "$keep"*) ;; *) rm -rf "$f" ;; esac
  done
}

# certlines [FILE...]: each PEM certificate in the files (or standard input), its base64 on a line
# of its own, however it was wrapped.
certlines() {
  awk '/-----BEGIN CERTIFICATE-----/ { c = ""; on = 1; next }
    /-----END CERTIFICATE-----/ { if (on) print c; on = 0; next }
    on { gsub(/[ \t\r]/, ""); c = c $0 }' "$@"
}

# whole LINK: whether LINK, in the root, ends at a file of the root's (an absolute link read as the
# root's), within 8 links, none named as devvm's CAs are (devvm-*).
whole() {
  local p=$1 t i=0
  while ((i++ < 8)); do
    if [[ ! -L $p ]]; then
      [[ -f $p ]]
      return
    fi
    t=$(readlink "$p")
    case $t in
      /*) p=$ROOT$t ;;
      *) p=${p%/*}/$t ;;
    esac
    case ${p##*/} in devvm-*) return 1 ;; esac
  done
  return 1
}

# scrub: what a slim layer's build VM's boot made of its identity, out of its own disk, which is the
# layer's: its ssh host keys, devvm-init's keys and its record of the VM's ID, the machine ID, the
# journal and systemd's credentials key, so each VM made from the layer gets its own at its first
# boot. journald stops writing to the disk first, and the machine ID systemd mounted over the empty
# file at the first boot, before committing it, goes.
scrub() {
  local r=$V
  rm -f "$r"/etc/ssh/ssh_host_* "$r/var/lib/devvm/vm-id" "$r/var/lib/systemd/credential.secret" "$r/var/lib/systemd/random-seed"
  find "$r/etc/ssh/devvm" -mindepth 1 -delete 2>/dev/null || true
  if [[ -z ${DEVVM_SLIM_TEST-} ]]; then
    journalctl --relinquish-var || die "journald didn't stop writing to the disk"
    while mountpoint -q /etc/machine-id; do
      umount /etc/machine-id || die "can't unmount the machine ID's mount"
    done
  fi
  find "$r/var/log/journal" -mindepth 1 -delete 2>/dev/null || true
  : > "$r/etc/machine-id"
  [[ -L $r/var/lib/dbus/machine-id || ! -e $r/var/lib/dbus/machine-id ]] || : > "$r/var/lib/dbus/machine-id"
  sync
}

# all_shipped: whether every CA in the system's bundle of the root is one that a file of the root's
# own ships, in /usr/share/ca-certificates or, but devvm's, /usr/local/share/ca-certificates: a slim
# layer's, whose build took your CAs out again, with nothing left to compare the bundle with.
all_shipped() {
  local ours c have
  [[ -f $ROOT/etc/ssl/certs/ca-certificates.crt ]] || return 0
  have=$(find "$ROOT/usr/share/ca-certificates" "$ROOT/usr/local/share/ca-certificates" -type f -name '*.crt' ! -name 'devvm-*' \
    -exec cat {} + 2>/dev/null | certlines || true)
  ours=$(certlines "$ROOT/etc/ssl/certs/ca-certificates.crt")
  while IFS= read -r c; do
    [[ -z $c ]] || grep -qxF -- "$c" <<<"$have" || return 1
  done <<<"$ours"
}

# seal [layer]: the checks that the root holds nothing of the build or of anyone; with layer, a slim
# layer's build VM's own disk, scrubbed first, which keeps the build's user and home folder.
seal() {
  local layer=${1:-} r=$ROOT what="the root" bad=0 u f c ours shipped
  if [[ -n $layer ]]; then
    ROOT=$V r=$V what="the layer's disk"
    scrub
  fi
  no() {
    echo "devvm: $what holds $*" >&2
    bad=1
  }
  if [[ -z $layer ]]; then
    [[ -z $(ls -A "$r/home" 2>/dev/null) ]] || no "something in /home"
    [[ -z $(ls -A "$r/dev" 2>/dev/null) ]] || no "something in /dev"
    while IFS= read -r u; do no "the user $u"; done < <(awk -F: '$3 >= 1000 && $3 != 65534 { print $1 }' "$r/etc/passwd")
  fi
  [[ -z $(ls -A "$r/root/.ssh" 2>/dev/null) ]] || no "something in /root/.ssh"
  [[ -z $(ls -A "$r/etc/ssh/devvm" 2>/dev/null) ]] || no "something in /etc/ssh/devvm"
  [[ ! -e $r/var/lib/devvm/vm-id && ! -L $r/var/lib/devvm/vm-id ]] || no "devvm-init's record of a VM's ID"
  [[ -z $(ls -A "$r/etc/skel/.ssh" 2>/dev/null) ]] || no "something in /etc/skel/.ssh"
  ! compgen -G "$r/etc/ssh/ssh_host_*" >/dev/null || no "ssh host keys"
  [[ ! -s $r/etc/machine-id && ! -s $r/var/lib/dbus/machine-id ]] || no "a machine ID"
  [[ -z $(find "$r/var/log/journal" -mindepth 1 2>/dev/null) ]] || no "a journal"
  ! grep -qiE '^[[:space:]]*(export[[:space:]]+)?(https?|ftp|all|no)_proxy=' "$r/etc/environment" 2>/dev/null || no "a proxy in /etc/environment"
  ! grep -rqiE '::proxy' "$r/etc/apt/apt.conf" "$r/etc/apt/apt.conf.d" 2>/dev/null || no "a proxy in apt's settings"
  for f in "$r/etc/apt/apt.conf.d/99mmdebstrap" "$r/etc/apt/preferences.d/devvm-snapshot" "$r/etc/ssl/devvm.pem" "$r/var/lib/devvm-ca" "$r/usr/sbin/policy-rc.d" "$r/etc/sudoers.d/devvm-build-proxy"; do
    [[ ! -e $f ]] || no "${f#"$r"}"
  done
  ! compgen -G "$r/etc/apt/apt.conf.d/50devvm-*" >/dev/null || no "the build's apt settings"
  ! compgen -G "$r/usr/local/share/ca-certificates/devvm-*" >/dev/null || no "a CA of the build's"
  ! compgen -G "$r/etc/ssl/certs/devvm-*" >/dev/null || no "a CA of the build's in /etc/ssl/certs"
  # Your CAs, which this VM trusts while it builds: none left in the root's bundle, but one the
  # root's own ca-certificates ships too; and every link in its /etc/ssl/certs whole in the root.
  # A layer's bundle holds only CAs its root ships.
  if [[ -n $layer ]]; then
    all_shipped || no "a CA in /etc/ssl/certs/ca-certificates.crt that none of its files ships"
  elif [[ -f $r/etc/ssl/certs/ca-certificates.crt ]] && compgen -G "$V/usr/local/share/ca-certificates/devvm-*.crt" >/dev/null; then
    ours=$(certlines "$r/etc/ssl/certs/ca-certificates.crt")
    shipped=$(find "$r/usr/share/ca-certificates" -type f -name '*.crt' -exec cat {} + 2>/dev/null | certlines || true)
    while IFS= read -r c; do
      if [[ -n $c ]] && grep -qxF -- "$c" <<<"$ours" && ! grep -qxF -- "$c" <<<"$shipped"; then
        no "a CA of yours in /etc/ssl/certs/ca-certificates.crt"
      fi
    done < <(certlines "$V"/usr/local/share/ca-certificates/devvm-*.crt)
  fi
  for f in "$r"/etc/ssl/certs/*; do
    [[ ! -L $f ]] || whole "$f" || no "${f#"$r"}, a link to no CA of its own"
  done
  ! grep -rqs snapshot.ubuntu.com "$r/etc/apt/sources.list" "$r/etc/apt/sources.list.d" || no "the snapshot in its apt sources"
  [[ $bad == 0 ]] || exit 1
}

# uuid SEED: a UUID made from SEED, the same for the same SEED.
uuid() {
  local h
  h=$(printf '%s' "$1" | sha256sum | cut -c1-32)
  printf '%s-%s-4%s-8%s-%s\n' "${h:0:8}" "${h:8:4}" "${h:13:3}" "${h:17:3}" "${h:20:12}"
}

# rootkey: DEVVM_ROOT_KEY, the root's key, which the builder exports.
rootkey() {
  [[ ${DEVVM_ROOT_KEY:-} =~ ^[0-9a-f]{12}$ ]] || die "no root key"
  printf '%s\n' "$DEVVM_ROOT_KEY"
}

image() {
  local gib=$1 key at
  key=$(rootkey)
  [[ $gib =~ ^[0-9]+$ ]] || die "not a size in GiB: $gib"
  at=$(sed -n 's/^snapshot //p' "$OUT/bundle.txt")
  epoch "$at"
  mkdir -p "$ROOT/devvm"
  # The root's key, where every kernel bundle's initrd looks for it (initrd-init), under the name it
  # has had since before the root had a key of its own, so a bundle's key stays as it was.
  echo "$key" > "$ROOT/devvm/base-key"
  # The root as a tar of its own order and times, so mkfs.erofs gets the same input from the same
  # recipe, whatever order the file system lists it in. Every xattr but SELinux's labels, which a
  # builder on an SELinux host, such as a container on Fedora, puts on each file it writes.
  tar -C "$ROOT" --sort=name --numeric-owner --mtime="@$SOURCE_DATE_EPOCH" --clamp-mtime \
    --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
    --xattrs --xattrs-include='*' --xattrs-exclude='security.selinux' --format=posix -cf "$S/root.tar" .
  rm -f "$OUT/root.erofs" "$OUT/template.raw"
  mkfs.erofs --quiet --tar=f -T"$SOURCE_DATE_EPOCH" -U"$(uuid "devvm-root $key")" -L devvm-root \
    -zlz4hc,12 -C65536 "$OUT/root.erofs" "$S/root.tar"
  rm -f "$S/root.tar"
  truncate -s "${gib}G" "$OUT/template.raw"
  E2FSPROGS_FAKE_TIME=$SOURCE_DATE_EPOCH mkfs.ext4 -q -F -L devvm-disk -U "$(uuid "devvm-disk $key")" \
    -O metadata_csum_seed \
    -E "lazy_itable_init=1,lazy_journal_init=1,nodiscard,assume_storage_prezeroed=1,hash_seed=$(uuid "devvm-disk-hash $key")" \
    "$OUT/template.raw"
}

out() {
  tar -C "$OUT" --sparse --format=gnu --numeric-owner -cf - .
}

# pack: what's published of out/, in publish/, the same bytes from the same files on any builder: the
# root and the template as base-ROOTKEY-ARCH.tar.gz, when out/ has them; the kernel bundle as
# kernel-BUNDLEKEY-ARCH.tar.gz; and its full set of modules, when out/ has it, as
# modules-full-BUNDLEKEY-ARCH.erofs.gz. Each tar's files are in a fixed order, root's with mode 0444
# and the snapshot's time, their holes found by reading them (raw), as file systems report holes
# their own way, then gzip, with no name or time.
pack() {
  local p=$S/publish arch bundle at key
  arch=$(dpkg --print-architecture)
  bundle=$(sed -n 's/^key //p' "$OUT/bundle.txt")
  at=$(sed -n 's/^snapshot //p' "$OUT/bundle.txt")
  [[ $bundle =~ ^[0-9a-f]{12}$ ]] || die "the bundle has no key"
  epoch "$at"
  rm -rf "$p"
  mkdir -p "$p"
  if [[ -f $OUT/root.erofs ]]; then
    key=$(rootkey)
    packed root.erofs template.raw > "$p/base-$key-$arch.tar.gz"
  fi
  packed kernel initrd modules.erofs config modules.map bundle.txt > "$p/kernel-$bundle-$arch.tar.gz"
  [[ ! -f $OUT/modules-full.erofs ]] || gzip -9 -n < "$OUT/modules-full.erofs" > "$p/modules-full-$bundle-$arch.erofs.gz"
}

# packed FILE...: the files of out/, in that order, as pack's tar in gzip on standard output.
packed() {
  tar -C "$OUT" --format=gnu --sparse --hole-detection=raw --numeric-owner --owner=0 --group=0 --mode=0444 \
    --mtime="@$SOURCE_DATE_EPOCH" -cf - "$@" | gzip -9 -n
}

case ${1:-} in
  sources | root | leave | lists | image)
    [[ $# == 2 ]] || die "usage: build.sh $1 ARG"
    "$1" "$2"
    ;;
  bundle)
    [[ $# == 2 || $# == 3 ]] || die "usage: build.sh bundle TIME [full]"
    bundle "$2" "${3:-}"
    ;;
  tools | enter | finish | seal | out | pack)
    [[ $# == 1 ]] || die "usage: build.sh $1"
    "$1"
    ;;
  seal-layer)
    [[ $# == 1 ]] || die "usage: build.sh $1"
    seal layer
    ;;
  *) die "usage: build.sh sources|tools|root|enter|bundle|finish|leave|lists|seal|seal-layer|image|out|pack" ;;
esac
