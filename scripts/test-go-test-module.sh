#!/usr/bin/env bash
# Proves scripts/go-test-module.sh caches only tests whose inputs Go can see.
# A fixture module has a plain package, a package whose test runs a shell script
# through os/exec, a package that starts it from its own code, and a package
# behind a real engine build tag. Editing the script must fail both on the next run,
# which a plain cached `go test` would hide.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
runner="$repo/scripts/go-test-module.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mod="$work/mod"
mkdir -p "$mod/plain" "$mod/execs" "$mod/runs" "$mod/engine"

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
cat >"$mod/runs/runs.go" <<'EOF'
package runs

import "os/exec"

func Check() error { return exec.Command("sh", "../execs/check.sh").Run() }
EOF
cat >"$mod/runs/runs_test.go" <<'EOF'
package runs

import "testing"

func TestCheck(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
}
EOF
cat >"$mod/engine/engine_test.go" <<'EOF'
//go:build schema_verify

package engine

import "testing"

func TestEngine(t *testing.T) {}
EOF

run() {
  GO_TEST_RACE=0 "$runner" "$mod" "$@" 2>&1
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
expect "second run" "$out" runs run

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
if out=$(run ./runs); then
  printf 'go-test-module.sh passed the package that runs check.sh after it broke:\n%s\n' "$out" >&2
  exit 1
fi
expect "edited script" "$out" runs fail

# A checkout whose module has a test that reads a file outside it. Every state of that file decides the next result:
# in this checkout after an edit, and in another checkout that builds the identical test binary.
make_checkout() {
  local checkout=$1
  mkdir -p "$checkout/scripts" "$checkout/mod/outside"
  cp "$repo/scripts/go-test-module.sh" "$repo/scripts/go-flags.sh" "$checkout/scripts/"
  cp "$mod/go.mod" "$checkout/mod/"
  cat >"$checkout/mod/outside/outside_test.go" <<'EOF'
package outside

import (
	"os"
	"testing"
)

func TestOutside(t *testing.T) {
	got, err := os.ReadFile("../../input.txt")
	if err != nil || string(got) != "good" {
		t.Fatalf("input.txt: %q %v", got, err)
	}
	if _, err := os.Stat("../../forbidden.txt"); err == nil {
		t.Fatal("forbidden.txt exists")
	}
}
EOF
  printf good >"$checkout/input.txt"
  # Both checkouts share this content, and no other run of this script has it, so its cached results do not count.
  printf '%s' "$work" >"$checkout/run-id.txt"
  git -C "$checkout" init -q
  git -C "$checkout" add .
  commit "$checkout"
}
commit() {
  git -C "$1" -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false -c core.hooksPath=/dev/null commit -qam state
}
expect_outside() {
  local name=$1 checkout=$2 want=$3 out
  out=$(GO_TEST_RACE=0 "$checkout/scripts/go-test-module.sh" "$checkout/mod" 2>&1) || true
  expect "$name" "$out" outside "$want"
}

unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
one="$work/one" two="$work/two"
make_checkout "$one"
make_checkout "$two"
expect_outside "first run" "$one" run
expect_outside "unchanged checkout" "$one" cached
printf bad >"$one/input.txt"
expect_outside "edited tracked file outside the module" "$one" fail
printf good >"$one/input.txt"
expect_outside "restored file" "$one" cached
: >"$one/forbidden.txt"
expect_outside "new untracked file outside the module" "$one" fail
rm "$one/forbidden.txt"
rm "$one/input.txt"
expect_outside "deleted file outside the module" "$one" fail
printf bad >"$one/input.txt"
commit "$one"
expect_outside "committed change outside the module" "$one" fail
printf good >"$one/input.txt"
: >"$one/other.txt"
expect_outside "another file changed" "$one" run
git -C "$one" add .
commit "$one"
expect_outside "commit of tested content" "$one" cached
: >"$one/mod/note.txt"
expect_outside "file inside the module that no test reads" "$one" cached
printf bad >"$two/input.txt"
expect_outside "other checkout with a different file" "$two" fail

# Without a repository the files outside the module are unknown, so nothing is cached.
rm -rf "$two/.git"
printf good >"$two/input.txt"
expect_outside "no repository" "$two" run
expect_outside "no repository again" "$two" run

echo 'go-test-module.sh reruns a test when a file it can read changes, inside or outside its module.'
