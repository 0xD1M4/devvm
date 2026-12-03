#!/bin/bash
# Install devvm's co-signer on this Linux machine, as root:
#   packaging/cosign/install.sh BINARY
# BINARY is devvm-cosign, built from the release tag you checked (go build -trimpath -o devvm-cosign
# ./cmd/devvm-cosign). It installs it as /usr/local/bin/devvm-cosign, makes the user devvm-cosign
# (with subordinate IDs for rootless podman), its folders /etc/devvm-cosign, /var/lib/devvm-cosign
# and /var/lib/devvm-cosign-build, and the systemd units beside this script, then says what's left: the
# config, the keys, devvm's checkout, the first state and the timer. It installs no package and
# starts nothing. Running it again replaces the binary and the units and keeps everything else.
# docs/content/docs/contributing/cosigner.md is the whole setup.
set -euo pipefail
die() { echo "install: $*" >&2; exit 1; }
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
user=devvm-cosign state=/var/lib/devvm-cosign build=/var/lib/devvm-cosign-build etc=/etc/devvm-cosign

case ${1:-} in
  -h | --help) awk 'NR > 1 && !/^#/ { exit } NR > 1 { sub(/^# ?/, ""); print }' "$0"; exit 0 ;;
esac
[[ $# == 1 ]] || die "usage: packaging/cosign/install.sh BINARY"
bin=$1
[[ -f $bin && -x $bin ]] || die "$bin isn't an executable file"
[[ $(uname -s) == Linux ]] || die "the co-signer runs on Linux"
((EUID == 0)) || die "run it as root (sudo), as it makes a user and installs systemd units"
command -v systemctl >/dev/null || die "needs systemd"

# What the co-signer runs, which this script never installs.
missing=()
for c in git bash curl ssh-keygen podman; do command -v "$c" >/dev/null || missing+=("$c"); done
((${#missing[@]} == 0)) || die "install ${missing[*]} first (dnf install or apt install)"
# A base's builds run in a KVM VM of QEMU's, in bubblewrap's sandbox, with passt's network, and keep
# their builder images with skopeo; arm64's run under qemu-user inside it, whose handler the VM
# registers itself.
for c in qemu-system-x86_64 passt skopeo bwrap; do
  command -v "$c" >/dev/null || echo "install: no $c: the co-signer rebuilds releases without it, but bases need it (see the setup page)" >&2
done
[[ -c /dev/kvm ]] || echo "install: no /dev/kvm: the co-signer rebuilds releases without it, but bases need it" >&2

if ! id "$user" >/dev/null 2>&1; then
  useradd --system --user-group --home-dir "$state" --no-create-home --shell /usr/sbin/nologin "$user"
fi
# Rootless podman maps the container's users to subordinate IDs of the user's own: 65536 of them,
# from the first multiple of 65536 above every range another user has in /etc/subuid or
# /etc/subgid, so no two users' containers share an ID.
if ! grep -q "^$user:" /etc/subuid || ! grep -q "^$user:" /etc/subgid; then
  from=$(cat /etc/subuid /etc/subgid 2>/dev/null |
    awk -F: -v u="$user" '$1 != u && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ && $2 + $3 > end { end = $2 + $3 }
      END { end = end < 100000 ? 100000 : end; print int((end + 65535) / 65536) * 65536 }')
  grep -q "^$user:" /etc/subuid || usermod --add-subuids "$from-$((from + 65535))" "$user"
  grep -q "^$user:" /etc/subgid || usermod --add-subgids "$from-$((from + 65535))" "$user"
fi

# The config is readable by the co-signer's user, for devvm-cosign retry and ack; the keys in it
# are root's alone, and reach the service as systemd's credentials.
install -d -m 0750 -o root -g "$user" "$etc"
# The state folder, which no build's container can reach, and the build folder, all the containers
# and the podman service write: its HOME, with podman's config and storage.
install -d -m 0700 -o "$user" -g "$user" "$state" "$state/src" "$state/stage" "$state/cache" \
  "$state/src-base" "$state/stage-base" "$state/images" "$build" "$build/work" \
  "$build/.config" "$build/.local" "$build/.local/share" "$build/.local/share/containers"
install -m 0755 -o root -g root "$bin" /usr/local/bin/devvm-cosign
rm -f /etc/systemd/system/devvm-cosign.service
for u in devvm-cosign@.service devvm-cosign.timer devvm-cosign-releases.timer devvm-cosign-podman.service devvm-cosign-failed.service; do
  install -m 0644 -o root -g root "$here/$u" "/etc/systemd/system/$u"
done
if [[ -f $etc/base.key ]]; then
  install -d -m 0755 /etc/systemd/system/devvm-cosign@.service.d
  install -m 0644 -o root -g root "$here/devvm-cosign-base.conf" /etc/systemd/system/devvm-cosign@.service.d/base.conf
fi
systemctl daemon-reload

cat <<EOF
Installed /usr/local/bin/devvm-cosign and its units. What's left, as the setup page says:
  1. $etc/config.toml (root's, group $user, mode 0640), and its key files, root's, mode 0600;
     with a base key, run this script again to load it, and for its builds, the VM that
     packaging/cosign/build-vm.sh makes, in $state/vm, root's, mode 0644, pinned in [base.vm]
  2. devvm's checkout at the release tag you checked, where the config says
  3. systemctl start devvm-cosign@check devvm-cosign@init, and read what they did with
     journalctl -u devvm-cosign@check -u devvm-cosign@init
  4. systemctl enable --now devvm-cosign.timer devvm-cosign-releases.timer
EOF
