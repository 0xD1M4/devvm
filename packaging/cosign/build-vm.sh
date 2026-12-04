#!/bin/bash
# Make the co-signer's base build VM, once, as the co-signer's maintainer:
#   packaging/cosign/build-vm.sh OUT
# OUT is a folder that doesn't exist yet. It gets vmlinuz, initrd.img and root.ext4: Ubuntu 26.04's
# minbase with its generic kernel, podman, skopeo and qemu-user with binfmt's handlers, made with
# mmdebstrap from Ubuntu's archive in a --privileged podman container of scripts/base-builder.digest's
# image, and SHA256SUMS. Copy the three files to /var/lib/devvm-cosign/vm, root's, mode 0644, and pin
# each SHA-256 in [base.vm] of the co-signer's config: the co-signer checks them before each build,
# and never writes the root (QEMU's snapshot=on). Nothing in it is a secret, and it's made from the
# archive as it is today, so its bytes aren't the same twice: what's pinned is what you made.
#
# The VM does one thing at boot (devvm-cosign-build.service): it formats its scratch disk (serial
# devvm-scratch) and puts podman's storage on it, unpacks the tar on its input disk (devvm-in) into
# /build/in, runs /build/in/run.sh as root in /build with its network up, then writes a tar of
# status (run.sh's exit status), log (the last 64 MiB of its output) and out/ (/build/out) on its output disk
# (devvm-out), and powers off. Its console is ttyS0, where the job's output streams while it runs.
set -euo pipefail
die() { echo "build-vm: $*" >&2; exit 1; }
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
[[ $# == 1 ]] || die "usage: packaging/cosign/build-vm.sh OUT"
out=$1
[[ $out == /* && ! -e $out && ! -L $out ]] || die "OUT isn't an absolute path that doesn't exist yet: '$out'"
command -v podman >/dev/null || die "needs podman"
image=$(grep -v '^#' "$here/../../scripts/base-builder.digest" | sed -n '/./p' | tail -1)
[[ $image =~ @sha256:[0-9a-f]{64}$ ]] || die "scripts/base-builder.digest names no image by its digest"
mkdir -p "$out"

# In the container, as root: mmdebstrap's root, its kernel and initrd, and the root as an ext4 image.
podman run --rm -i --privileged -v "$out:/out:z" "$image" bash -s <<'CONTAINER'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -q -y --no-install-recommends mmdebstrap e2fsprogs ca-certificates
a=http://archive.ubuntu.com/ubuntu
[[ $(dpkg --print-architecture) == amd64 ]] || a=http://ports.ubuntu.com/ubuntu-ports
mmdebstrap --variant=minbase --components=main,universe \
  --include=systemd-sysv,systemd-resolved,udev,kmod,linux-image-generic,initramfs-tools,podman,skopeo,nftables,qemu-user,qemu-user-binfmt,ca-certificates,e2fsprogs,tar,iproute2,uidmap \
  --customize-hook='printf "[Match]\nName=en*\n\n[Network]\nDHCP=yes\n" > "$1/etc/systemd/network/80-dhcp.network"' \
  --customize-hook='ln -sf /run/systemd/resolve/stub-resolv.conf "$1/etc/resolv.conf"' \
  --customize-hook='echo devvm-build > "$1/etc/hostname"' \
  --customize-hook='cat > "$1/usr/local/sbin/devvm-cosign-build" <<"GUEST"
#!/bin/bash
# The build VM'"'"'s one job: see packaging/cosign/build-vm.sh.
set -u
d=/dev/disk/by-id
job() {
  set -e
  mkdir -p /build/in /build/out /build/work /build/containers /var/lib/containers
  mount --bind /build/containers /var/lib/containers
  tar -xf "$d/virtio-devvm-in" -C /build/in
  cd /build
  bash /build/in/run.sh
}
mkdir -p /run/result /build
# The whole log goes on the scratch disk, not in /run'"'"'s memory, and only its last 64 MiB comes
# back, as the co-signer reads no more: a noisy build keeps its result. The job writes a file,
# never a pipe, so nothing it leaves running holds the VM up. tail streams the file to the console
# while the job runs, so a VM stopped at its time limit shows what it was doing: tail, not the job,
# waits on the console, and the host keeps the console'"'"'s last 64 KiB. The log comes back whole in
# the tar, so it is never copied to the console again at the end.
if mkfs.ext4 -q -F -L scratch "$d/virtio-devvm-scratch" && mount "$d/virtio-devvm-scratch" /build; then
  : > /build/full.log
  tail -n +1 -F /build/full.log > /dev/ttyS0 2>/dev/null < /dev/null &
  t=$!
  ( job ) >> /build/full.log 2>&1 < /dev/null
  echo $? > /run/result/status
  sleep 1
  kill "$t" 2>/dev/null
  tail -c 67108864 /build/full.log > /run/result/log
else
  echo 1 > /run/result/status
  echo "devvm-cosign-build: the scratch disk would not mount" | tee /run/result/log > /dev/ttyS0
fi
mkdir -p /build/out
tar -C /run/result -cf "$d/virtio-devvm-out" status log -C /build out
sync
systemctl poweroff --force --force
GUEST
chmod 755 "$1/usr/local/sbin/devvm-cosign-build"' \
  --customize-hook='printf "[Unit]\nDescription=the co-signer'"'"'s base build\nWants=network-online.target\nAfter=network-online.target\n\n[Service]\nType=oneshot\nExecStart=/usr/local/sbin/devvm-cosign-build\n\n[Install]\nWantedBy=multi-user.target\n" > "$1/etc/systemd/system/devvm-cosign-build.service"' \
  --customize-hook='chroot "$1" systemctl enable devvm-cosign-build.service systemd-networkd.service systemd-networkd-wait-online.service systemd-resolved.service' \
  --customize-hook='chroot "$1" passwd -l root' \
  --customize-hook='cp -L "$1"/boot/vmlinuz /out/vmlinuz && cp -L "$1"/boot/initrd.img /out/initrd.img' \
  resolute /root/rootfs \
  "deb $a resolute main universe" "deb $a resolute-updates main universe" "deb $a resolute-security main universe"
mkfs.ext4 -q -L devvm-build -d /root/rootfs /out/root.ext4 6G
cd /out && sha256sum vmlinuz initrd.img root.ext4 > SHA256SUMS
CONTAINER
cat "$out/SHA256SUMS"
echo "==> $out: copy vmlinuz, initrd.img and root.ext4 to /var/lib/devvm-cosign/vm, and pin their SHA-256s in [base.vm]"
