#!/usr/bin/env bash
# Runs an ansible/.cache install command (make ansible-galaxy-install) through
# a cache shared by checkouts, keyed by the hash of the requirements files, as
# CI's ansible-galaxy-deps action does with its cache. Galaxy and the GitHub
# fallback are fetched on every install otherwise: the roles install with
# --force, and every remotedev job starts from a fresh tree. Without
# ANSIBLE_GALAXY_CACHE the command runs as is.
#
#   ANSIBLE_GALAXY_CACHE=<dir> scripts/ansible-galaxy-cached.sh <command...>
set -uo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
cache_root=${ANSIBLE_GALAXY_CACHE:-}
[[ -n $cache_root ]] || exec "$@"

target=$repo/ansible/.cache
key=$(cat "$repo/ansible/requirements.yml" "$repo/ansible/requirements-github.yml" | sha256sum | cut -c1-16)
entry=$cache_root/$key
if [[ -f $entry/complete ]]; then
  mkdir -p "$target" &&
    rm -rf -- "$target/collections" "$target/roles" &&
    cp -a -- "$entry/collections" "$entry/roles" "$target/" || exit 1
  echo "=== Using the cached collections and roles $key ($entry) ==="
  exit 0
fi

"$@" || exit
mkdir -p "$cache_root" || exit 0
staging=$(mktemp -d "$cache_root/.incoming.XXXXXX") || exit 0
# The entry appears whole or not at all: an empty directory claims it, and
# the finished copy is renamed over that claim.
if cp -a -- "$target/collections" "$target/roles" "$staging/" && touch "$staging/complete" &&
  mkdir -- "$entry" 2>/dev/null; then
  if mv -f -- "$staging/collections" "$staging/roles" "$entry/" && mv -f -- "$staging/complete" "$entry/complete"; then
    echo "=== Cached the collections and roles as $key ($entry) ==="
  else
    rm -rf -- "$entry"
  fi
fi
# Another checkout cached the same requirements first, or the copy failed.
rm -rf -- "$staging"
exit 0
