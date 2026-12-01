#!/bin/bash
# layer-check.sh, as root in a slim layer's build VM once the layer's script has run: what the layer
# put of the kernel's into the image is refused, as it would be the build VM's kernel's, which a VM
# made from the layer doesn't boot. That's a file under /usr/lib/modules newer than the modules
# image's own (DKMS's build, depmod, a headers package's build link), a modules folder of another
# kernel, a module registered with DKMS, and an installed linux-image-*, linux-modules-* or
# linux-headers-* package. It names each and exits 77, which the backend reports as
# layer_kernel_output: DKMS belongs in the project's VM, whose kernel builds it.
# DEVVM_SLIM_TEST is the tests' harness: its root/ stands for / and its bin/ is the whole PATH.
set -euo pipefail
if [[ -n ${DEVVM_SLIM_TEST-} ]]; then
  R=$DEVVM_SLIM_TEST/root PATH=$DEVVM_SLIM_TEST/bin
else
  R='' PATH=/usr/sbin:/usr/bin
fi
export PATH LC_ALL=C
rel=$(uname -r)
mods=$R/usr/lib/modules
found=()

for d in "$mods"/*; do
  [[ -e $d || -L $d ]] || continue
  [[ ${d##*/} == "$rel" ]] || found+=("${d#"$R"}, another kernel's modules")
done
# Every file of the modules image has its time; the mark is the shim's, at this boot.
if [[ -f $mods/$rel/devvm/release ]]; then
  while IFS= read -r -d '' f; do
    found+=("${f#"$R"}")
  done < <(find "$mods/$rel" -mindepth 1 -newer "$mods/$rel/devvm/release" ! -name .devvm-kmod-new -print0)
fi
while IFS= read -r -d '' d; do
  found+=("${d#"$R"}, a module registered with DKMS")
done < <(find "$R/var/lib/dkms" -mindepth 1 -maxdepth 1 -type d -print0 2>/dev/null)
while read -r p s; do
  [[ $s != installed ]] || found+=("the package $p")
done < <(dpkg-query -W -f='${Package} ${db:Status-Status}\n' 'linux-image-*' 'linux-modules-*' 'linux-headers-*' 2>/dev/null || true)

((${#found[@]} == 0)) && exit 0
for f in "${found[@]}"; do
  echo "devvm-layer-check: the layer left $f" >&2
done
exit 77
