#!/bin/bash
# files.sh, as root, the slim base's build's first step: the files its other steps use, which follow
# this script on its standard input as a base64 tar stream, unpacked into /var/lib/devvm-build/files.
# bash reads a script from a pipe a byte at a time, so base64 reads what follows the script's last
# line: the guest's files (install.sh puts them in the root), build.sh's and bundle.sh's own files
# (packages.txt, subset.txt, initrd-init, mkinitrd.sh) and devvm's copy of Ubuntu's archive key.
# DEVVM_SLIM_TEST is the tests' harness: a folder that stands for /var/lib/devvm-build.
set -euo pipefail
s=${DEVVM_SLIM_TEST:-/var/lib/devvm-build}
f=$s/files
rm -rf "$f"
mkdir -p "$f"
chmod 755 "$s" "$f"
# The last line: the stream follows it, which base64 reads to its end, and bash never gets to.
base64 -d | tar -x -C "$f" --no-same-owner --no-same-permissions && chmod -R u=rwX,go=rX "$f"; exit $?
