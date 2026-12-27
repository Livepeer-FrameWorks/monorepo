#!/bin/sh
# stage-mist-tree.sh <install-prefix> <out.tar.gz|->
# Stages a MistServer install prefix as the native release tree (bin/, lib/,
# share/) that edge/stage-dist.sh consumes, for EDGE_DEV_MIST_TAR. lib/ carries
# every shared library the binaries load from outside the C runtime.
set -eu
prefix=$1
out=$2
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p "$stage/bin" "$stage/lib" "$stage/share"
cp -a "$prefix/bin/." "$stage/bin/"
if [ -d "$prefix/lib" ]; then cp -a "$prefix/lib/." "$stage/lib/"; fi
if [ -d "$prefix/share" ]; then cp -a "$prefix/share/." "$stage/share/"; fi
# mktemp makes a directory only its owner can enter, and unpacking applies the
# archive's modes, which cp -a took from the prefix: on the edge, root unpacks the tree and Mist's own user runs it.
chmod 755 "$stage" "$stage/bin" "$stage/lib" "$stage/share"
for bin in "$stage"/bin/*; do ldd "$bin" 2>/dev/null || true; done |
  awk '$2 == "=>" && $3 ~ /^\// { print $3 }' | sort -u |
  while read -r lib; do
    name=${lib##*/}
    case "$name" in
      libc.so.* | libm.so.* | libdl.so.* | libpthread.so.* | librt.so.* | ld-linux*) continue ;;
    esac
    [ -e "$stage/lib/$name" ] || cp -L "$lib" "$stage/lib/$name"
  done
# The edge starts MistController without a loader path, so each binary finds
# lib/ through its own DT_RPATH, as in the fork's release build. Without it,
# MistProcAV and MistProcThumbs exit 127 on a host that lacks libva, libvpl,
# dav1d or SVT-AV1. DT_RPATH, unlike DT_RUNPATH, also applies to the
# libraries those libraries load.
command -v patchelf >/dev/null || { echo "stage-mist-tree: patchelf is required to point the binaries at lib/" >&2; exit 1; }
multiarch="$(uname -m)-linux-gnu"
for bin in "$stage"/bin/*; do
  [ -f "$bin" ] && [ ! -L "$bin" ] || continue
  patchelf --print-rpath "$bin" >/dev/null 2>&1 || continue
  patchelf --force-rpath --set-rpath "\$ORIGIN/../lib:\$ORIGIN/../lib/$multiarch" "$bin"
done
# Every library outside the C runtime must now resolve inside the tree with no
# loader path: one that resolves on the build host only would be missing on
# the edge.
unbundled=$(
  for bin in "$stage"/bin/*; do
    env -i PATH="$PATH" ldd "$bin" 2>/dev/null |
      awk -v bin="${bin##*/}" -v lib="$stage/lib/" '
        $2 == "=>" {
          if ($1 ~ /^(libc\.so|libm\.so|libdl\.so|libpthread\.so|librt\.so|ld-linux)/) next
          path = $3
          gsub("/bin/\\.\\./lib/", "/lib/", path)
          if (path == "not" || index(path, lib) != 1) print bin ": " $1 " => " $3
        }'
  done
)
if [ -n "$unbundled" ]; then
  echo "stage-mist-tree: libraries that do not load from the tree's lib/:" >&2
  echo "$unbundled" >&2
  exit 1
fi
if [ "$out" = - ]; then
  tar -C "$stage" -czf - .
else
  tar -C "$stage" -czf "$out" .
fi
