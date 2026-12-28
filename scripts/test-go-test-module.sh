#!/usr/bin/env bash
# Proves scripts/go-test-module.sh caches only tests whose inputs Go can see.
# A fixture module has a plain package, a package whose test runs a shell script
# through os/exec, a package listed as uncached, and a package behind a real
# engine build tag. Editing the script must fail the exec test on the next run,
# which a plain cached `go test` would hide.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
runner="$repo/scripts/go-test-module.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mod="$work/mod"
mkdir -p "$mod/plain" "$mod/execs" "$mod/listed" "$mod/engine"

cat >"$mod/go.mod" <<'EOF'
module example.com/fixture

go 1.22
EOF
cat >"$mod/plain/plain_test.go" <<'EOF'
package plain

import "testing"

func TestPlain(t *testing.T) {}
EOF
printf '#!/bin/sh\nexit 0\n' >"$mod/execs/check.sh"
cat >"$mod/execs/execs_test.go" <<'EOF'
package execs

import (
	"os/exec"
	"testing"
)

func TestScript(t *testing.T) {
	if out, err := exec.Command("sh", "check.sh").CombinedOutput(); err != nil {
		t.Fatalf("check.sh: %v %s", err, out)
	}
}
EOF
cat >"$mod/listed/listed_test.go" <<'EOF'
package listed

import "testing"

func TestListed(t *testing.T) {}
EOF
cat >"$mod/engine/engine_test.go" <<'EOF'
//go:build schema_verify

package engine

import "testing"

func TestEngine(t *testing.T) {}
EOF
list="$work/uncached.txt"
printf '# fixture\n%s  # reaches a subprocess through package code\n' "$mod/listed" >"$list"

run() {
  GO_TEST_UNCACHED_PACKAGES_FILE="$list" GO_TEST_RACE=0 "$runner" "$mod" "$@" 2>&1
}

expect() {
  local name=$1 output=$2 pkg=$3 want=$4
  local line
  line=$(printf '%s\n' "$output" | grep -E "example.com/fixture/$pkg\b" || true)
  case "$want" in
    cached) [[ "$line" == *"(cached)"* ]] ;;
    run) [[ "$line" == ok* && "$line" != *"(cached)"* ]] ;;
    fail) [[ "$line" == FAIL* ]] ;;
  esac || {
    printf '%s: package %s should be %s, got: %s\nfull output:\n%s\n' "$name" "$pkg" "$want" "$line" "$output" >&2
    exit 1
  }
}

unset GO_TEST_COUNT GO_TEST_CACHE GO_TEST_FLAGS GO_TAG_FLAGS
run >/dev/null
out=$(run)
expect "second run" "$out" plain cached
expect "second run" "$out" execs run
expect "second run" "$out" listed run

out=$(GO_TEST_CACHE=0 run)
expect "GO_TEST_CACHE=0" "$out" plain run

out=$(GO_TEST_COUNT=2 run)
expect "GO_TEST_COUNT=2" "$out" plain run

GO_TAG_FLAGS=-tags=schema_verify run ./engine >/dev/null
out=$(GO_TAG_FLAGS=-tags=schema_verify run ./engine)
expect "real engine tag" "$out" engine run

GO_TAG_FLAGS=-tags=nomsgpack run ./plain >/dev/null
out=$(GO_TAG_FLAGS=-tags=nomsgpack run ./plain)
expect "default tag" "$out" plain cached

# The hazard: a plain cached go test keeps passing after the script breaks.
(cd "$mod" && go test ./execs >/dev/null)
printf '#!/bin/sh\nexit 3\n' >"$mod/execs/check.sh"
hidden=$(cd "$mod" && go test ./execs 2>&1)
if [[ "$hidden" != *"(cached)"* ]]; then
  printf 'expected plain go test to serve the stale cached pass, got:\n%s\n' "$hidden" >&2
  exit 1
fi
if out=$(run ./execs); then
  printf 'go-test-module.sh passed after check.sh broke:\n%s\n' "$out" >&2
  exit 1
fi
expect "edited script" "$out" execs fail

# Two checkouts whose test binaries are identical and whose files outside the module differ: the pass cached in one
# must not answer for the other.
for checkout in good bad; do
  mkdir -p "$work/$checkout/scripts" "$work/$checkout/mod"
  cp "$repo/scripts/go-test-module.sh" "$repo/scripts/go-flags.sh" "$repo/scripts/go-test-uncached-packages.txt" "$work/$checkout/scripts/"
  cp "$mod/go.mod" "$work/$checkout/mod/"
  cat >"$work/$checkout/mod/outside_test.go" <<'EOF'
package outside

import (
	"os"
	"testing"
)

func TestOutside(t *testing.T) {
	if got, err := os.ReadFile("../input.txt"); err != nil || string(got) != "good" {
		t.Fatalf("input.txt: %q %v", got, err)
	}
}
EOF
  printf '%s' "$checkout" >"$work/$checkout/input.txt"
done
GO_TEST_RACE=0 "$work/good/scripts/go-test-module.sh" "$work/good/mod" >/dev/null
if out=$(GO_TEST_RACE=0 "$work/bad/scripts/go-test-module.sh" "$work/bad/mod" 2>&1); then
  printf 'a checkout was served the cached pass of another one:\n%s\n' "$out" >&2
  exit 1
fi

echo 'go-test-module.sh caches only tests whose inputs Go tracks.'
