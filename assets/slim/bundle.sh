#!/bin/bash
# bundle.sh DEBS ARCHIVE OUT TIME [full]: a slim base's kernel bundle, from the .deb files in DEBS that apt
# checked against the snapshot of TIME's signed lists (linux-image-generic, which names the kernel, and
# linux-image-unsigned, linux-modules, both linux-headers and busybox-static, one each), into OUT;
# ARCHIVE is the snapshot's InRelease files and lists that devvm gave the build, as the snapshot serves
# them (dists/<suite>/InRelease, dists/<suite>/main/binary-<arch>/Packages):
#   kernel         arm64: the uncompressed Image cut out of the package's EFI zboot vmlinuz; amd64: its bzImage
#   initrd         mkinitrd.sh's, of initrd-init, busybox and the modules EROFS and overlayfs need
#   modules.erofs  the subset's modules (subset.txt), decompressed and depmod'ed, as an lz4hc EROFS
#                  image labelled devvm-mods, with devvm/release, devvm/package-version, devvm/key,
#                  devvm/snapshot and devvm/archive, ARCHIVE's InRelease files and main lists for this
#                  architecture, from which devvm-kmod installs the kernel's headers
#   modules-full.erofs  with full only: every module, as the subset's image is made
#   config         the kernel's config
#   modules.map    "CONFIG_X module SET" for each option the headers' Kbuild files build a module of,
#                  SET subset when the subset has the module, else full
#   bundle.txt     its key, the kernel's package version and release, the architecture, the snapshot,
#                  busybox-static's version and each .deb's package, version and SHA-256
# Every time in them is the time of the kernel's own file in its package, so the same packages and
# files make the same bytes. Its key, which devvm works out again on the host from its own copies of
# these files, is the first 12 hex digits of the SHA-256 of its manifest (manifest).
# bundle.sh --manifest VERSION ARCH TIME BUSYBOX prints the manifest alone, which devvm's tests
# compare with the one its Go code writes.
set -euo pipefail
umask 022
export LC_ALL=C
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

die() {
  echo "devvm: bundle.sh: $*" >&2
  exit 1
}

# one PATTERN: the one .deb in DEBS whose name matches PATTERN.
one() {
  local f found=
  for f in "$debs"/$1; do
    [[ -e $f ]] || continue
    [[ -z $found ]] || die "two packages match $1"
    found=$f
  done
  [[ -n $found ]] || die "no package matches $1"
  printf '%s\n' "$found"
}

# manifest VERSION ARCH TIME BUSYBOX: what the bundle's key hashes, as devvm's Go code writes it too
# (image.Bundle): the kernel's package version, the architecture, the snapshot, busybox-static's
# version, and the SHA-256 of each of the bundle's recipe's files.
manifest() {
  local f
  printf 'package-version %s\narch %s\nsnapshot %s\nbusybox-static %s\n' "$1" "$2" "$3" "$4"
  for f in bundle.sh subset.txt initrd-init mkinitrd.sh; do
    printf 'file %s %s\n' "$f" "$(sha256sum "$here/$f" | cut -d' ' -f1)"
  done
}

if [[ ${1:-} == --manifest && $# == 5 ]]; then
  manifest "$2" "$3" "$4" "$5"
  exit 0
fi
[[ $# == 4 || $# == 5 && $5 == full ]] || { echo "usage: bundle.sh DEBS ARCHIVE OUT TIME [full]" >&2; exit 2; }
debs=$1 lists=$2 out=$3 at=$4 set=${5:-}

image=$(one 'linux-image-unsigned-*.deb')
busybox_deb=$(one 'busybox-static_*.deb')
ver=$(dpkg-deb -f "$image" Version)
pkg=$(dpkg-deb -f "$image" Package)
rel=${pkg#linux-image-unsigned-}
[[ $rel =~ ^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+-generic$ ]] || die "not a kernel release: $rel"
abi=${rel%-generic}
one "linux-modules-$rel"'_*.deb' >/dev/null
one "linux-headers-$rel"'_*.deb' >/dev/null
one "linux-headers-$abi"'_*.deb' >/dev/null
arch=$(dpkg --print-architecture)
busybox=$(dpkg-deb -f "$busybox_deb" Version)
key=$(manifest "$ver" "$arch" "$at" "$busybox" | sha256sum | cut -c1-12)

w=$(mktemp -d)
trap 'rm -rf "$w"' EXIT
for d in "$debs"/*.deb; do dpkg-deb -x "$d" "$w/x"; done
vmlinuz=$w/x/boot/vmlinuz-$rel
[[ -f $vmlinuz ]] || die "linux-image-unsigned-$rel has no /boot/vmlinuz-$rel"
SOURCE_DATE_EPOCH=$(stat -c %Y "$vmlinuz")
export SOURCE_DATE_EPOCH
mods=$w/x/usr/lib/modules/$rel
[[ -d $mods ]] || mods=$w/x/lib/modules/$rel
[[ -d $mods ]] || die "linux-modules-$rel has no modules folder"
mkdir -p "$out"
rm -f "$out/kernel" "$out/initrd" "$out/modules.erofs" "$out/modules-full.erofs" "$out/config" "$out/modules.map" "$out/bundle.txt"

# archive DIR: the snapshot's InRelease files and its main lists for this architecture, from ARCHIVE,
# into DIR/devvm/archive as the snapshot serves them: devvm-kmod's apt reads the kernel's headers'
# lists from there, checking them against Ubuntu's archive key itself, so it needs the snapshot
# service for none of them. A suite with no InRelease fails the bundle, as devvm sends all three.
archive() {
  local s
  for s in resolute resolute-updates resolute-security; do
    [[ -f $lists/dists/$s/InRelease ]] || die "the build has no InRelease of the snapshot's $s"
    mkdir -p "$1/devvm/archive/dists/$s/main/binary-$arch"
    cp "$lists/dists/$s/InRelease" "$1/devvm/archive/dists/$s/InRelease"
    [[ ! -f $lists/dists/$s/main/binary-$arch/Packages ]] ||
      cp "$lists/dists/$s/main/binary-$arch/Packages" "$1/devvm/archive/dists/$s/main/binary-$arch/Packages"
  done
}

# uuid SEED: a UUID made from SEED, the same for the same SEED.
uuid() {
  local h
  h=$(printf '%s' "$1" | sha256sum | cut -c1-32)
  printf '%s-%s-4%s-8%s-%s\n' "${h:0:8}" "${h:8:4}" "${h:13:3}" "${h:17:3}" "${h:20:12}"
}

# --- the kernel ---
case $arch in
  arm64)
    # The EFI zboot header: "zimg" at 4, the payload's offset at 8 and its size at 12 (le32), its
    # compression at 24. dd with byte counts, as tail | head failed under pipefail when head left early.
    le32() { od -An -tu4 -j "$1" -N4 "$vmlinuz" | tr -d ' '; }
    [[ $(dd if="$vmlinuz" bs=1 skip=4 count=4 2>/dev/null) == zimg ]] || die "vmlinuz-$rel isn't EFI zboot"
    [[ $(dd if="$vmlinuz" bs=1 skip=24 count=4 2>/dev/null) == zstd ]] || die "vmlinuz-$rel's payload isn't zstd"
    dd if="$vmlinuz" iflag=skip_bytes,count_bytes skip="$(le32 8)" count="$(le32 12)" status=none | zstd -dq > "$out/kernel"
    [[ $(dd if="$out/kernel" bs=1 skip=56 count=4 2>/dev/null) == ARMd ]] || die "the kernel has no arm64 magic"
    ;;
  amd64) cp "$vmlinuz" "$out/kernel" ;;
  *) die "no kernel bundle for $arch" ;;
esac
cp "$w/x/boot/config-$rel" "$out/config"

# --- the modules: decompressed, as kmod loads them, and depmod'ed here ---
full=$w/full/lib/modules/$rel
mkdir -p "$full"
cp -a "$mods/." "$full/"
find "$full" -name '*.ko.zst' -print0 | sort -z | xargs -0 -r -n 64 zstd -dq --rm
depmod -b "$w/full" "$rel"

# The subset: subset.txt's patterns, then each chosen module's dependencies from modules.dep until
# nothing more comes; an excluded module among them fails the bundle.
inc=() exc=()
while IFS= read -r l || [[ -n $l ]]; do
  l=${l%%#*}
  l=${l%"${l##*[![:space:]]}"}
  [[ -n $l ]] || continue
  if [[ $l == !* ]]; then exc+=("${l#!}"); else inc+=("$l"); fi
done < "$here/subset.txt"
(
  cd "$full"
  for p in ${inc[@]+"${inc[@]}"}; do
    find kernel -path "kernel/$p" -name '*.ko'
    find kernel -path "kernel/$p/*" -name '*.ko'
  done
) | sort -u > "$w/sel.0"
cp "$w/sel.0" "$w/sel"
for p in ${exc[@]+"${exc[@]}"}; do
  # grep's 1 is no line left, which is fine; 2 is an error.
  grep -v -e "^kernel/$p\$" -e "^kernel/$p/" "$w/sel" > "$w/sel.t" || [[ $? == 1 ]]
  mv "$w/sel.t" "$w/sel"
done
while :; do
  n=$(wc -l < "$w/sel")
  awk -F': *' 'NR == FNR { want[$0] = 1; next } ($1 in want) { print $1; k = split($2, d, " "); for (i = 1; i <= k; i++) print d[i] }' \
    "$w/sel" "$full/modules.dep" | sort -u > "$w/sel.n"
  mv "$w/sel.n" "$w/sel"
  [[ $(wc -l < "$w/sel") -ne $n ]] || break
done
for p in ${exc[@]+"${exc[@]}"}; do
  if grep -q -e "^kernel/$p\$" -e "^kernel/$p/" "$w/sel"; then
    die "the subset needs an excluded module: $(grep -e "^kernel/$p\$" -e "^kernel/$p/" "$w/sel" | head -n 1)"
  fi
done
sub=$w/sub/lib/modules/$rel
mkdir -p "$sub"
(cd "$full" && tar -cf - --files-from="$w/sel") | tar -xf - -C "$sub"
for f in modules.order modules.builtin modules.builtin.modinfo modules.builtin.ranges; do
  [[ -f $full/$f ]] || continue
  # modules.order: the chosen modules' lines, none being grep's 1, not an error.
  if [[ $f == modules.order ]]; then grep -Fx -f "$w/sel" "$full/$f" > "$sub/$f" || [[ $? == 1 ]]; else cp "$full/$f" "$sub/$f"; fi
done
depmod -b "$w/sub" "$rel"
mkdir -p "$sub/devvm"
echo "$ver" > "$sub/devvm/package-version"
echo "$rel" > "$sub/devvm/release"
echo "$key-subset" > "$sub/devvm/key"
# devvm-kmod installs the kernel's headers from the snapshot it came from, by its lists.
echo "$at" > "$sub/devvm/snapshot"
archive "$sub"
mkfs.erofs --quiet -T"$SOURCE_DATE_EPOCH" -U"$(uuid "devvm-mods $key subset")" -L devvm-mods --all-root -x -1 \
  -zlz4hc,12 -C65536 "$out/modules.erofs" "$sub"
echo "devvm: the subset has $(wc -l < "$w/sel") of $(find "$full" -name '*.ko' | wc -l) modules" >&2

# --- the initrd ---
bb=$w/x/usr/bin/busybox
[[ -f $bb ]] || bb=$w/x/bin/busybox
[[ -f $bb ]] || die "busybox-static has no busybox"
bash "$here/mkinitrd.sh" "$here/initrd-init" "$bb" "$full" "$out/initrd"

# --- each option the kernel's Kbuild files build a module of, by the module's name ---
hdr=$w/x/usr/src/linux-headers-$abi
[[ -d $hdr ]] || die "linux-headers-$abi has no /usr/src/linux-headers-$abi"
find "$full" -name '*.ko' | sed 's|.*/||; s|\.ko$||' | sort -u > "$w/names"
sed 's|.*/||; s|\.ko$||' "$w/sel" | sort -u > "$w/subnames"
find "$hdr" \( -name Makefile -o -name Kbuild \) -print0 | sort -z | xargs -0 -r cat |
  sed -n 's/^obj-\$(\(CONFIG_[A-Za-z0-9_]*\))[[:space:]]*[:+]\{0,1\}=[[:space:]]*\(.*\)$/\1 \2/p' |
  awk 'FILENAME == ARGV[1] { have[$0] = 1; next } FILENAME == ARGV[2] { sub_[$0] = 1; next }
    { for (i = 2; i <= NF; i++) { m = $i; if (m !~ /\.o$/) continue; sub(/\.o$/, "", m); if (m in have) print $1, m, ((m in sub_) ? "subset" : "full") } }' \
    "$w/names" "$w/subnames" - | sort -u > "$out/modules.map"

# --- the full set, only when asked for: every module, as the subset's image is made ---
if [[ $set == full ]]; then
  mkdir -p "$full/devvm"
  echo "$ver" > "$full/devvm/package-version"
  echo "$rel" > "$full/devvm/release"
  echo "$key-full" > "$full/devvm/key"
  echo "$at" > "$full/devvm/snapshot"
  archive "$full"
  mkfs.erofs --quiet -T"$SOURCE_DATE_EPOCH" -U"$(uuid "devvm-mods $key full")" -L devvm-mods --all-root -x -1 \
    -zlz4hc,12 -C65536 "$out/modules-full.erofs" "$full"
fi

# --- the record ---
{
  echo "key $key"
  echo "package-version $ver"
  echo "release $rel"
  echo "arch $arch"
  echo "snapshot $at"
  echo "busybox-static $busybox"
  for d in "$debs"/*.deb; do
    echo "deb $(dpkg-deb -f "$d" Package) $(dpkg-deb -f "$d" Version) $(sha256sum "$d" | cut -d' ' -f1)"
  done
} > "$out/bundle.txt"
