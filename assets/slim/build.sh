#!/bin/bash
# build.sh STEP [ARG], as root in a slim base's build VM, a VM of Ubuntu's pinned cloud image: each of
# the build's steps but the ones that run in the root it builds (base.sh and the features, in a
# chroot of it) and apt.sh's. In the recipe's order:
#   sources URL  the snapshot of Ubuntu's archive at URL as a source of its own, at priority 900, so
#                its signed lists decide every version, with apt.sh's sources (Ubuntu's archive and
#                any mirror) at apt's default 500 for the same files' bytes; nothing when replaying
#   tools        the build's own tools, from the same sources: mmdebstrap, erofs-utils, kmod, zstd, cpio
#   root TIME    mmdebstrap's minbase of Ubuntu with packages.txt, in root/, from those sources and
#                devvm's copy of the archive key alone, at the snapshot's TIME
#   enter        root/ made ready for a chroot: /proc, /sys and /dev, this VM's apt sources, lists and
#                package cache, so what installs there is recorded with the rest, and no services
#   bundle TIME [full]  the kernel's packages for linux-image-generic's release, from the same
#                sources, and bundle.sh's kernel bundle of them in out/, with its full set of modules
#                too when full is given
#   finish       the guest (install.sh), the root's own settings, and the check that apt can't put a
#                kernel in it
#   leave URL    root/ out of the chroot: its own apt sources (Ubuntu's archive, never the snapshot at
#                URL), no lists or packages; and this VM's lists down to the snapshot's (lists)
#   lists URL    this VM's lists down to the snapshot's at URL, which apt.sh end then gives back: a
#                kernel bundle's build alone, which makes no root, runs sources, tools, bundle and this
#   seal         the checks that the root holds nothing of the build or of anyone
#   seal-layer   as root in a slim layer's build VM, its last step and not a base's: what its boot
#                made of its identity out of its disk (scrub), then the seal's checks of that disk,
#                but for the build's user and home folder, which a layer keeps
#   image GIB    the root as an lz4hc EROFS image labelled devvm-root, with devvm/base-key, and the
#                template, an ext4 file system of GIB GiB labelled devvm-disk, in out/
#   out          a tar stream of out/ on standard output, the template sparse
# Every time in what it makes is the snapshot's (TIME), or for the bundle its kernel package's, so the
# same recipe makes the same bytes. DEVVM_IMAGE_KEY, which the backend exports, is base's key, which
# the image's devvm/base-key holds and the initrd checks against the kernel's command line.
# DEVVM_SLIM_TEST is the tests' harness: a folder that stands for /var/lib/devvm-build, its vm/ for
# the build VM's own / where a step reads or writes the VM's apt or CAs (V).
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive LC_ALL=C
umask 022
S=${DEVVM_SLIM_TEST:-/var/lib/devvm-build}
V=${DEVVM_SLIM_TEST:+$DEVVM_SLIM_TEST/vm}
F=$S/files ROOT=$S/root OUT=$S/out
P=$V/var/cache/devvm/packages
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
# don't have: with one in DEVVM_SNAPSHOT_URL, sources would say 76 for 75, and leave would delete
# every list, which the host then refuses, as the snapshot's InRelease files are missing.
listprefix() {
  local u=${1#*://}
  u=${u%/}
  printf '%s_' "${u//\//_}"
}

sources() {
  local url=$1 host f last=
  replaying && return 0
  [[ $url == https://* || $url == http://* ]] || die "not a snapshot's address: $url"
  host=${url#*://}
  host=${host%%/*}
  printf 'Types: deb\nURIs: %s\nSuites: %s\nComponents: main restricted universe multiverse\nSigned-By: %s\n' \
    "$url" "$suites" "$F/ubuntu-archive.gpg" > "$V/etc/apt/sources.list.d/$snapsrc"
  # Only the files apt reads, *.list and *.sources, in the C order apt reads them in.
  for f in "$V"/etc/apt/sources.list.d/*; do
    case $f in *.list | *.sources) last=${f##*/} ;; esac
  done
  [[ $last == "$snapsrc" ]] || die "apt reads $last after the snapshot's source, so it would download from the snapshot first"
  printf 'Package: *\nPin: origin "%s"\nPin-Priority: 900\n' "$host" > "$V/etc/apt/preferences.d/devvm-snapshot"
  apt-get update --error-on=any || unreached "$url" "$V/var/lib/apt/lists"
}

# unreached URL LISTS: apt's update failed, and LISTS is its lists' folder. A suite of the snapshot
# at URL missing there says the snapshot service failed (76), naming it; with each one there, it was
# Ubuntu's archive or the mirror (75, as apt.sh's).
unreached() {
  local s
  for s in $suites; do
    if [[ ! -f $2/$(listprefix "$1")dists_${s}_InRelease ]]; then
      echo "devvm: Ubuntu's snapshot service didn't give $s (above)" >&2
      exit 76
    fi
  done
  echo "devvm: Ubuntu's archive didn't answer (above)" >&2
  exit 75
}

tools() {
  apt-get install -y --no-install-recommends mmdebstrap erofs-utils e2fsprogs kmod zstd cpio
}

root() {
  local at=$1 f list
  local srcs=() opts=()
  epoch "$at"
  list=$(sed 's/#.*//' "$F/packages.txt" | xargs | tr ' ' ',')
  rm -rf "$ROOT" "$S/mm"
  mkdir -p "$S/mm"
  # This VM's sources as they are now, each checked with devvm's copy of the archive key.
  for f in /etc/apt/sources.list.d/*; do
    [[ -f $f ]] || continue
    sed "s|^Signed-By: .*|Signed-By: $F/ubuntu-archive.gpg|" "$f" > "$S/mm/${f##*/}"
    srcs+=("$S/mm/${f##*/}")
  done
  [[ ${#srcs[@]} -gt 0 ]] || die "apt has no sources"
  for f in /etc/apt/apt.conf.d/50devvm-*; do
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
  mmdebstrap --mode=root --variant=minbase --architectures="$(dpkg --print-architecture)" \
    --keyring="$F/ubuntu-archive.gpg" ${opts[@]+"${opts[@]}"} --skip=essential/unlink \
    --dpkgopt='path-exclude=/usr/share/doc/*' --dpkgopt='path-include=/usr/share/doc/*/copyright' \
    --dpkgopt='path-exclude=/usr/share/man/*' --dpkgopt='path-exclude=/usr/share/info/*' \
    --dpkgopt='path-exclude=/usr/share/locale/*' --dpkgopt='path-include=/usr/share/locale/locale.alias' \
    --dpkgopt='path-exclude=/usr/share/lintian/*' \
    --include="$list" \
    --setup-hook='if [ -f /etc/apt/preferences.d/devvm-snapshot ]; then mkdir -p "$1/etc/apt/preferences.d" && cp /etc/apt/preferences.d/devvm-snapshot "$1/etc/apt/preferences.d/"; fi' \
    --customize-hook='rm -f "$1/etc/apt/preferences.d/devvm-snapshot"' \
    --customize-hook='for s in 1 2 3 4 5 6 7 8; do mkdir -p "$1/usr/share/man/man$s"; done' \
    --customize-hook='for d in "$1"/var/cache/apt/archives/*.deb; do [ ! -e "$d" ] || cp "$d" /var/cache/apt/archives/; done' \
    resolute "$ROOT" "${srcs[@]}"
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

# download W PKG...: apt's download of each package into W/debs, from Ubuntu's archive (or the mirror
# before it) where it has the file, else from the snapshot service, naming each package the snapshot
# gave. When apt gets one from neither, the source it tried last says which failed: the snapshot
# service (76, as sources), or Ubuntu's archive or the mirror (75, as apt.sh's); a failure that
# reached no source, such as a package no list has, or the mirror method's own failure on this
# machine (an Err: line naming apt.sh's mirror+file: list), fails as the script. The snapshot is
# matched by its address without the scheme, so a redirect to https still counts as the snapshot.
download() {
  local w=$1 snap
  shift
  snap=$(sed -n 's/^URIs: *//p' "$V/etc/apt/sources.list.d/$snapsrc" 2>/dev/null || true)
  snap=${snap%/} snap=${snap#*://}
  if ! (cd "$w/debs" && apt-get download "$@") 2>&1 | tee "$w/download.log"; then
    if [[ -n $snap ]] && awk -v u="$snap" '{ s = $2; sub(/^[a-z]+:\/\//, "", s) }
      $1 ~ /^Err:/ && s == u { f = 1 } END { exit !f }' "$w/download.log"; then
      echo "devvm: Ubuntu's snapshot service didn't give the kernel's packages (above)" >&2
      exit 76
    fi
    if awk -v u="$snap" '{ s = $2; sub(/^[a-z]+:\/\//, "", s) }
      $1 ~ /^Err:/ && s != u && $2 ~ /^(https?|mirror\+https?):/ { f = 1 } END { exit !f }' "$w/download.log"; then
      echo "devvm: Ubuntu's archive didn't give the kernel's packages (above)" >&2
      exit 75
    fi
    die "apt didn't download the kernel's packages (above)"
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
  bash "$F/bundle.sh" "$w/debs" "$OUT" "$at" ${set:+"$set"}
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
      /^ +(\*\*\* )?[0-9][^ ]* -?[0-9]+$/ { n++; if ($NF != "-1") { print "devvm: " p " " $(NF-1) " has priority " $NF " in the root, not -1" > "/dev/stderr"; bad = 1 } }
      END { if (need && !n) print "devvm: apt has no version of " p > "/dev/stderr"; exit bad || (need && !n) }'
    ! chroot "$ROOT" apt-get install -s -q "$p" >/dev/null 2>&1 || die "apt could install $p in the root"
  done
  # No tldr pages (the cli-tools feature's tldr --update): tldr fetches them at its first use instead.
  rm -rf "$ROOT/etc/skel/.cache/tealdeer"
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
  rm -rf "$ROOT/etc/apt/sources.list.d" "$ROOT/etc/apt/sources.list" "$ROOT$S" "$ROOT/var/cache/devvm"
  mkdir -p "$ROOT/etc/apt/sources.list.d"
  # Ubuntu's archive, as the cloud image's own sources name it (apt.sh moved them aside).
  for f in /etc/apt/devvm-sources/sources.list.d/*.sources; do
    [[ -f $f ]] && cp "$f" "$ROOT/etc/apt/sources.list.d/"
  done
  compgen -G "$ROOT/etc/apt/sources.list.d/*.sources" >/dev/null || die "the cloud image has no apt sources to give the root"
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

image() {
  local gib=$1 key=${DEVVM_IMAGE_KEY:-} at
  [[ $key =~ ^[0-9a-f]{12}$ ]] || die "no image key"
  [[ $gib =~ ^[0-9]+$ ]] || die "not a size in GiB: $gib"
  at=$(sed -n 's/^snapshot //p' "$OUT/bundle.txt")
  epoch "$at"
  mkdir -p "$ROOT/devvm"
  echo "$key" > "$ROOT/devvm/base-key"
  # The root as a tar of its own order and times, so mkfs.erofs gets the same input from the same
  # recipe, whatever order the file system lists it in.
  tar -C "$ROOT" --sort=name --numeric-owner --mtime="@$SOURCE_DATE_EPOCH" --clamp-mtime \
    --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
    --xattrs --xattrs-include='*' --format=posix -cf "$S/root.tar" .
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

case ${1:-} in
  sources | root | leave | lists | image)
    [[ $# == 2 ]] || die "usage: build.sh $1 ARG"
    "$1" "$2"
    ;;
  bundle)
    [[ $# == 2 || $# == 3 ]] || die "usage: build.sh bundle TIME [full]"
    bundle "$2" "${3:-}"
    ;;
  tools | enter | finish | seal | out)
    [[ $# == 1 ]] || die "usage: build.sh $1"
    "$1"
    ;;
  seal-layer)
    [[ $# == 1 ]] || die "usage: build.sh $1"
    seal layer
    ;;
  *) die "usage: build.sh sources|tools|root|enter|bundle|finish|leave|lists|seal|seal-layer|image|out" ;;
esac
