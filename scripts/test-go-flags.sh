#!/usr/bin/env bash
# Checks that Make and every script that runs Go on its own set -trimpath (scripts/go-flags.sh), and that no test
# looks for its files with runtime.Caller, whose paths do not exist under that flag.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() {
  echo "$1" >&2
  exit 1
}

unset GOFLAGS
[[ "$("$repo/scripts/go-flags.sh")" == -trimpath ]] || fail 'go-flags.sh does not add -trimpath to empty GOFLAGS'
[[ "$(GOFLAGS=-tags=x "$repo/scripts/go-flags.sh")" == '-tags=x -trimpath' ]] || fail 'go-flags.sh drops the GOFLAGS of its caller'
for kept in '-trimpath -tags=x' '-trimpath=false'; do
  [[ "$(GOFLAGS=$kept "$repo/scripts/go-flags.sh")" == "$kept" ]] || fail "go-flags.sh changes GOFLAGS='$kept'"
done

mkdir "$work/bin"
cat >"$work/bin/record" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "${GOFLAGS:-}" >>"$FLAGS_FILE"
STUB
chmod +x "$work/bin/record"
ln -s record "$work/bin/go"
ln -s record "$work/bin/golangci-lint"

# expect_flags NAME COMMAND...: every go and golangci-lint call of COMMAND gets -trimpath.
expect_flags() {
  local name=$1
  shift
  : >"$work/flags"
  PATH="$work/bin:$PATH" FLAGS_FILE="$work/flags" "$@" >"$work/output" 2>&1 || {
    cat "$work/output" >&2
    fail "$name failed"
  }
  [[ -s "$work/flags" ]] || fail "$name ran no Go command"
  if grep -vw -e -trimpath "$work/flags"; then
    fail "$name runs Go without -trimpath"
  fi
}

make=(env MAKEFLAGS= "${MAKE:-make}" -C "$repo" --no-print-directory GO_SERVICES=./api_network_observer)
for target in build-bin-helmsman lint-go; do
  expect_flags "make $target" "${make[@]}" "$target"
done
cd "$repo"
expect_flags lint-staged-go.sh env -u GIT_DIR -u GIT_INDEX_FILE scripts/lint-staged-go.sh pkg/version/version.go
expect_flags go-test-module.sh scripts/go-test-module.sh pkg ./version
expect_flags run-go-contract-test.sh env -u FRAMEWORKS_YUGABYTE_TEST_CONTAINER -u CONTRACT_COVERAGE_DIR \
  scripts/run-go-contract-test.sh pkg none ./version
expect_flags lint-report.sh env GO_SERVICES=./pkg REPORT_DIR="$work/reports" scripts/lint-report.sh

if callers=$(git grep --untracked -n 'runtime\.Caller(' -- '*_test.go' 'pkg/testutil/*.go'); then
  fail "runtime.Caller does not report a usable path under -trimpath; use pkg/testutil/sourcedir:
$callers"
fi

echo 'Make and the Go scripts build with -trimpath, and no test looks for files with runtime.Caller.'
