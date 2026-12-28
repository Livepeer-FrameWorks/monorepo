#!/usr/bin/env bash
# Runs one Go module's unit tests with the Go test cache, so a test reruns when
# something it reads has changed.
#
# usage: go-test-module.sh <module-dir> [package patterns...]   (default ./...)
#
# Go keys a cached result on the test binary, the env vars the test reads and the
# files it opens inside its own module. This script covers the inputs Go leaves
# out:
#   - Files outside the module (the Makefile, ansible/, another module's
#     sources). Every result is also keyed on the tracked and untracked files of
#     the checkout outside the module. Files git ignores, repositories nested in
#     the checkout, and files outside it are not part of the key.
#   - Files a subprocess reads (ansible-playbook on role trees, sh on repo
#     scripts, git, docker). A package that imports os/exec, in its code or its
#     tests under the build tags and GOOS of this run, always runs with -count=1.
#     A subprocess started only through another package is not recognised.
#   - Real engines. A run with a build tag beyond nomsgpack is never cached.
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

cd "$module_dir"
# shellcheck disable=SC2206
tag_flags=(${GO_TAG_FLAGS:-})
listing=$(go list ${tag_flags[@]+"${tag_flags[@]}"} -f '{{.Dir}}|{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}' "$@")
cached=()
uncached=()
while IFS='|' read -r dir imports; do
  [[ -z "$dir" ]] && continue
  pkg=".${dir#"$module_dir"}"
  if [[ " $imports " == *" os/exec "* ]]; then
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

# Prints a hash of the path, mode and content of every tracked and untracked file outside the module. A commit or a
# staged change of the same content does not alter it. Fails when the checkout is not a git repository.
outside_module_state() (
  set -o pipefail
  # A git hook exports its own index and git directory.
  unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
  export GIT_OPTIONAL_LOCKS=0
  cd "$repo"
  [[ "$(git rev-parse --show-prefix)" == "" ]] || return 1
  outside=(.)
  [[ "$module_dir" == "$repo"/* ]] && outside+=(":(exclude,literal)${module_dir#"$repo"/}")
  {
    git -c core.quotePath=false ls-files -s -- "${outside[@]}" || return 1
    # Files that differ from the index, one "mode blob stage<TAB>path" line each like the listing above, which they
    # replace. A deleted file has the mode 0.
    changed=$(git -c core.quotePath=false diff --no-ext-diff --name-only -- "${outside[@]}" &&
      git -c core.quotePath=false ls-files --others --exclude-standard -- "${outside[@]}") || return 1
    while IFS= read -r file; do
      [[ -n "$file" ]] || continue
      # Git quotes a name with a control character or a quote, which then names no file here.
      [[ "$file" != \"* ]] || return 1
      if [[ -L "$file" ]]; then
        printf '120000 %s 0\t%s\n' "$(readlink "$file" | tr -d '\n' | git hash-object --stdin)" "$file"
      elif [[ -f "$file" ]]; then
        mode=100644
        [[ -x "$file" ]] && mode=100755
        printf '%s %s 0\t%s\n' "$mode" "$(git hash-object -- "$file")" "$file"
      else
        printf '0 0 0\t%s\n' "$file"
      fi
    done <<<"$changed"
  } | LC_ALL=C awk -F '\t' '{ state[$2] = $1 } END { for (path in state) if (state[path] !~ /^0 /) print state[path] "\t" path }' |
    LC_ALL=C sort | git hash-object --stdin
)

cached_count=()
if [[ -n "${GO_TEST_COUNT:-}" ]]; then
  cached_count=("-count=$GO_TEST_COUNT")
elif [[ "${GO_TEST_CACHE:-1}" == 0 || "$real_engine_tags" == 1 ]]; then
  cached_count=(-count=1)
elif state=$(outside_module_state); then
  # Go keys every test result on GODEBUG, and the runtime ignores settings it does not know.
  export GODEBUG="${GODEBUG:+$GODEBUG,}frameworksoutsidemodule=$state"
else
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
