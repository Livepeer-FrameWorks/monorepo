#!/usr/bin/env bash
# The shared collection and role cache: a second install of the same
# requirements copies from the cache instead of fetching, and changed
# requirements fetch again.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

checkout() { # checkout <dir>: a checkout with the script and the requirements
  mkdir -p "$1/scripts" "$1/ansible"
  cp "$repo/scripts/ansible-galaxy-cached.sh" "$1/scripts/"
  echo 'collections: [a]' >"$1/ansible/requirements.yml"
  echo 'collections: [a-from-github]' >"$1/ansible/requirements-github.yml"
}
# A stand-in for the Galaxy install: counts its runs and installs one file each.
# shellcheck disable=SC2016
install='echo run >>"$FIXTURE/fetches"; mkdir -p ansible/.cache/collections ansible/.cache/roles
  echo "$(<ansible/requirements.yml)" >ansible/.cache/collections/installed; echo role >ansible/.cache/roles/r'
export FIXTURE=$fixture ANSIBLE_GALAXY_CACHE=$fixture/cache
checkout "$fixture/one"
checkout "$fixture/two"

(cd "$fixture/one" && scripts/ansible-galaxy-cached.sh bash -c "$install") >/dev/null
(cd "$fixture/two" && scripts/ansible-galaxy-cached.sh bash -c "$install") >"$fixture/two.out"
[[ $(awk "END {print NR}" "$fixture/fetches") == 1 ]] || fail "a second checkout fetched the same requirements again"
[[ $(cat "$fixture/two/ansible/.cache/collections/installed") == 'collections: [a]' && -f $fixture/two/ansible/.cache/roles/r ]] ||
  fail "the second checkout did not get the cached collections and roles"
grep -qF 'Using the cached collections and roles' "$fixture/two.out" || fail "a cached install does not say so"

echo 'collections: [b]' >"$fixture/two/ansible/requirements.yml"
(cd "$fixture/two" && scripts/ansible-galaxy-cached.sh bash -c "$install") >/dev/null
[[ $(awk "END {print NR}" "$fixture/fetches") == 2 && $(cat "$fixture/two/ansible/.cache/collections/installed") == 'collections: [b]' ]] ||
  fail "changed requirements did not fetch again"

# A failed install caches nothing.
echo 'collections: [c]' >"$fixture/two/ansible/requirements.yml"
(cd "$fixture/two" && scripts/ansible-galaxy-cached.sh false) && fail "a failed install did not fail"
[[ $(find "$fixture/cache" -mindepth 1 -maxdepth 1 | awk "END {print NR}") == 2 ]] || fail "a failed install left a cache entry"

# Without ANSIBLE_GALAXY_CACHE the command runs as is.
(cd "$fixture/one" && ANSIBLE_GALAXY_CACHE='' scripts/ansible-galaxy-cached.sh bash -c "$install") >/dev/null
[[ $(awk "END {print NR}" "$fixture/fetches") == 3 ]] || fail "an install without the shared cache did not run its command"
echo 'PASS: shared Ansible collection and role cache'
