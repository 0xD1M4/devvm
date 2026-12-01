#!/bin/bash
# mkinitrd.sh INIT BUSYBOX MODULES OUT: the slim base's initrd, a gzipped newc cpio archive at OUT.
# It holds busybox (a static build) with a link for each applet the init uses, INIT (initrd-init)
# as /init, and from MODULES, a kernel's modules folder with uncompressed .ko files and depmod's
# modules.dep, erofs.ko and overlay.ko with every module they need, listed deepest first in
# /modules, which is the order the init loads them in. The same inputs give the same bytes:
# every file is root's, with a fixed mode and SOURCE_DATE_EPOCH's time, the archive is sorted and
# numbered by GNU cpio's --reproducible, and gzip leaves out the name and time. The kernel bundle's
# build runs it, with GNU cpio, gzip and GNU touch.
set -euo pipefail
[[ $# == 4 ]] || { echo "usage: mkinitrd.sh INIT BUSYBOX MODULES OUT" >&2; exit 2; }
init=$1 busybox=$2 modules=$3 out=$4
: "${SOURCE_DATE_EPOCH:?mkinitrd.sh needs SOURCE_DATE_EPOCH}"
[[ $SOURCE_DATE_EPOCH =~ ^[0-9]+$ ]] || { echo "mkinitrd.sh: SOURCE_DATE_EPOCH isn't a number" >&2; exit 2; }

# The applets initrd-init runs, each a link to busybox; tests check the init needs no other.
applets=(cat dd insmod mount od poweroff sh sleep switch_root tr umount)

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p "$stage"/{bin,dev,lib/modules,proc,root,sys}
cp "$busybox" "$stage/bin/busybox"
for a in "${applets[@]}"; do ln -s busybox "$stage/bin/$a"; done
cp "$init" "$stage/init"

# dep MODULE: modules.dep's list of what MODULE (a path in MODULES) needs.
dep() {
  local line
  while IFS= read -r line; do
    if [[ ${line%%:*} == "$1" ]]; then
      printf '%s\n' "${line#*:}"
      return 0
    fi
  done < "$modules/modules.dep"
  echo "mkinitrd.sh: $1 isn't in modules.dep" >&2
  return 1
}
# find_module NAME: the path in MODULES of NAME.ko.
find_module() {
  local line p
  while IFS= read -r line; do
    p=${line%%:*}
    if [[ $p == */"$1".ko ]]; then
      printf '%s\n' "$p"
      return 0
    fi
  done < "$modules/modules.dep"
  echo "mkinitrd.sh: no $1.ko in modules.dep" >&2
  return 1
}
# add MODULE: MODULE after everything it needs, each once.
listed=' '
add() {
  local d deps
  case $listed in *" $1 "*) return 0 ;; esac
  deps=$(dep "$1")
  for d in $deps; do add "$d"; done
  case $1 in *.ko) ;; *) echo "mkinitrd.sh: $1 isn't an uncompressed module" >&2; return 1 ;; esac
  cp "$modules/$1" "$stage/lib/modules/"
  printf '%s\n' "${1##*/}" >> "$stage/modules"
  listed="$listed$1 "
}
: > "$stage/modules"
for m in erofs overlay; do
  p=$(find_module "$m")
  add "$p"
done

find "$stage" -type d -exec chmod 755 {} +
find "$stage" -type f -exec chmod 644 {} +
chmod 755 "$stage/init" "$stage/bin/busybox"
find "$stage" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +
(cd "$stage" && find . -mindepth 1 -printf '%P\n' | LC_ALL=C sort | cpio --quiet -o -H newc --reproducible -R 0:0) |
  gzip -9 -n > "$out"
