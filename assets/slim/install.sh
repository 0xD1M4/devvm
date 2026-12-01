#!/bin/bash
# install.sh SRC ROOT: the slim base's guest files from SRC (this folder, as a build gets it) at
# their paths in the root being built at ROOT, each with its mode, the shim's mount points and
# devvm's folders made, and devvm's units enabled as systemctl enable would, with links in
# /etc/systemd/system. The initrd's files (initrd-init, mkinitrd.sh) and this script stay out.
set -euo pipefail
[[ $# == 2 ]] || { echo "usage: install.sh SRC ROOT" >&2; exit 2; }
src=$1 root=$2

# Each file: its name here, its path in the root, its mode.
files=(
  "overlay-init /usr/lib/devvm/overlay-init 755"
  "devvm-init /usr/lib/devvm/devvm-init 755"
  "devvm-kmod /usr/lib/devvm/devvm-kmod 755"
  "devvm-ro.shutdown /usr/lib/systemd/system-shutdown/devvm-ro.shutdown 755"
  "devvm-init.service /usr/lib/systemd/system/devvm-init.service 644"
  "devvm-lima-boot.service /usr/lib/systemd/system/devvm-lima-boot.service 644"
  "devvm-kmod.service /usr/lib/systemd/system/devvm-kmod.service 644"
  "sshd-keys.conf /etc/ssh/sshd_config.d/00-devvm-keys.conf 644"
  "eth0.network /etc/systemd/network/10-eth0.network 644"
  "vsock.conf /etc/modprobe.d/devvm-vsock.conf 644"
  "kernel.pref /etc/apt/preferences.d/devvm-kernel 644"
  "journald.conf /etc/systemd/journald.conf.d/devvm.conf 644"
)
# Each unit and the target that wants it.
units=(
  "devvm-init.service sysinit.target"
  "devvm-lima-boot.service multi-user.target"
  "devvm-kmod.service multi-user.target"
)

for f in "${files[@]}"; do
  read -r name to mode <<< "$f"
  mkdir -p "$root${to%/*}"
  cp "$src/$name" "$root$to"
  chmod "$mode" "$root$to"
done
# The shim's mount points are on the read-only root, so the shim never writes to it.
mkdir -p "$root/usr/lib/devvm/mnt/disk" "$root/usr/lib/devvm/mnt/root" "$root/usr/lib/devvm/mnt/mods" \
  "$root/var/lib/devvm" "$root/etc/ssh/devvm"
chmod 755 "$root/usr/lib/devvm/mnt/disk" "$root/usr/lib/devvm/mnt/root" "$root/usr/lib/devvm/mnt/mods" \
  "$root/var/lib/devvm" "$root/etc/ssh/devvm"
for u in "${units[@]}"; do
  read -r unit target <<< "$u"
  mkdir -p "$root/etc/systemd/system/$target.wants"
  ln -sfn "/usr/lib/systemd/system/$unit" "$root/etc/systemd/system/$target.wants/$unit"
done
