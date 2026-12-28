#!/usr/bin/env bash
# Runs one Go module's unit tests with the Go test cache, except for packages
# whose tests start subprocesses.
#
# usage: go-test-module.sh <module-dir> [package patterns...]   (default ./...)
#
# Go's test cache keys a result on the files and env vars the test process itself
# opens and reads. A subprocess (ansible-playbook on role trees, sh/bash on repo
# scripts, git, docker) reads inputs the cache never sees, so a cached pass could
# survive an edit to them. Those packages always run with -count=1:
#   - every package whose test files, under the build tags and GOOS of this run,
#     import os/exec;
#   - every package listed in scripts/go-test-uncached-packages.txt, for tests
#     that reach a subprocess only through the package's own code.
#
# Environment:
#   GO_TAG_FLAGS   build tag flags (-tags=...), as the Makefile passes them
#   GO_TEST_FLAGS  extra go test flags
#   GO_TEST_COUNT  when set, -count=N for every package (repeat runs)
#   GO_TEST_CACHE  0 runs every package with -count=1
#   GO_TEST_RACE   0 drops -race
set -euo pipefail

if (( $# < 1 )); then
  echo "usage: $0 <module-dir> [package patterns...]" >&2
  exit 2
fi

set -f
# Each module resolves its siblings through replace directives; a go.work above
# the checkout would select other modules.
export GOWORK=off

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
GOFLAGS=$("$repo/scripts/go-flags.sh")
export GOFLAGS

# Worktrees build identical test binaries, and Go does not recheck files a test reads outside its module (the
# Makefile, ansible/, website_docs/), so one worktree's cached pass would answer for another whose files differ.
# Go keys every test result on GODEBUG, and the runtime ignores settings it does not know.
checkout=$(printf '%s' "$repo" | cksum | cut -d' ' -f1)
export GODEBUG="${GODEBUG:+$GODEBUG,}frameworkscheckout=$checkout"

module_dir=$(cd "$1" && pwd)
shift
if (( $# == 0 )); then
  set -- ./...
fi

# Word-split the flag strings the way the Makefile recipe line did; globbing is off.
# shellcheck disable=SC2206
flags=(${GO_TAG_FLAGS:-} ${GO_TEST_FLAGS:-})
if [[ "${GO_TEST_RACE:-1}" != 0 ]]; then
  flags+=(-race)
fi

listed=" "
while IFS= read -r line || [[ -n "$line" ]]; do
  line=${line%%#*}
  line=${line//[[:space:]]/}
  [[ -n "$line" ]] && listed+="$line "
done <"${GO_TEST_UNCACHED_PACKAGES_FILE:-$repo/scripts/go-test-uncached-packages.txt}"

cd "$module_dir"
# shellcheck disable=SC2206
tag_flags=(${GO_TAG_FLAGS:-})
listing=$(go list ${tag_flags[@]+"${tag_flags[@]}"} -f '{{.Dir}}|{{join .TestImports " "}} {{join .XTestImports " "}}' "$@")
cached=()
uncached=()
while IFS='|' read -r dir imports; do
  [[ -z "$dir" ]] && continue
  pkg=".${dir#"$module_dir"}"
  if [[ "$listed" == *" ${dir#"$repo"/} "* || " $imports " == *" os/exec "* ]]; then
    uncached+=("$pkg")
  else
    cached+=("$pkg")
  fi
done <<<"$listing"

# Every build tag beyond nomsgpack selects tests against a real engine (Docker
# images, Mist, Caddy, an EVM node), whose state the cache cannot see either.
real_engine_tags=0
for flag in ${tag_flags[@]+"${tag_flags[@]}"}; do
  for tag in $(printf '%s' "${flag#-tags=}" | tr ', ' '  '); do
    [[ "$tag" != -tags && "$tag" != nomsgpack ]] && real_engine_tags=1
  done
done

cached_count=()
if [[ -n "${GO_TEST_COUNT:-}" ]]; then
  cached_count=("-count=$GO_TEST_COUNT")
elif [[ "${GO_TEST_CACHE:-1}" == 0 || "$real_engine_tags" == 1 ]]; then
  cached_count=(-count=1)
fi

status=0
if (( ${#cached[@]} > 0 )); then
  go test ${flags[@]+"${flags[@]}"} ${cached_count[@]+"${cached_count[@]}"} "${cached[@]}" || status=1
fi
if (( ${#uncached[@]} > 0 )); then
  go test ${flags[@]+"${flags[@]}"} "-count=${GO_TEST_COUNT:-1}" "${uncached[@]}" || status=1
fi
exit "$status"
