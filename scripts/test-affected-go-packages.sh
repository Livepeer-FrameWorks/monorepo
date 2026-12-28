#!/usr/bin/env bash
# Proves scripts/affected-go-packages.py selects a changed package, its
# dependents in other modules (also when only a _test.go file imports it), the
# tests that name a changed non-Go file, and a whole module on a go.mod change,
# and nothing else.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
selector=${AFFECTED_SELECTOR:-$repo/scripts/affected-go-packages.py}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fx="$work/repo"
mkdir -p "$fx"/a/{leaf,mid,other} "$fx"/b/{user,lone} "$fx/data"

printf 'module example.com/a\n\ngo 1.22\n' >"$fx/a/go.mod"
printf 'package leaf\n\nfunc V() int { return 1 }\n' >"$fx/a/leaf/leaf.go"
printf 'package mid\n\nimport "example.com/a/leaf"\n\nfunc V() int { return leaf.V() }\n' >"$fx/a/mid/mid.go"
printf 'package other\n\nfunc V() int { return 2 }\n' >"$fx/a/other/other.go"
cat >"$fx/a/other/other_test.go" <<'EOF'
package other

import (
	"os"
	"testing"
)

func TestReadsConfig(t *testing.T) { _, _ = os.ReadFile("../../data/config.json") }
EOF
printf '{}\n' >"$fx/data/config.json"
printf '# notes\n' >"$fx/data/NOTES.md"

cat >"$fx/b/go.mod" <<'EOF'
module example.com/b

go 1.22

require example.com/a v0.0.0

replace example.com/a => ../a
EOF
printf 'package user\n\nfunc V() int { return 3 }\n' >"$fx/b/user/user.go"
cat >"$fx/b/user/user_test.go" <<'EOF'
package user

import (
	"testing"

	"example.com/a/leaf"
)

func TestLeaf(t *testing.T) { _ = leaf.V() }
EOF
printf 'package lone\n\nfunc V() int { return 4 }\n' >"$fx/b/lone/lone.go"

git -C "$fx" init -q -b master
git -C "$fx" -c user.name=t -c user.email=t@example.com add -A
git -C "$fx" -c user.name=t -c user.email=t@example.com commit -qm base
git -C "$fx" checkout -qb work

check() {
  local name=$1 want=$2 got
  got=$(python3 "$selector" --repo "$fx" 2>/dev/null)
  if [[ "$got" != "$want" ]]; then
    printf '%s: selection differs\nwant:\n%s\ngot:\n%s\n' "$name" "$want" "$got" >&2
    exit 1
  fi
}

check "no change" ""

printf 'package leaf\n\nfunc V() int { return 5 }\n' >"$fx/a/leaf/leaf.go"
git -C "$fx" -c user.name=t -c user.email=t@example.com commit -qam "change leaf"
check "committed leaf change" "a a/leaf
a a/mid
b b/user"

printf '{"k": 1}\n' >"$fx/data/config.json"
check "uncommitted file a test names" "a a/leaf
a a/mid
a a/other
b b/user"

printf '# changed\n' >"$fx/data/NOTES.md"
check "file no test names" "a a/leaf
a a/mid
a a/other
b b/user"

printf '\n' >>"$fx/b/go.mod"
check "go.mod marks its module" "a a/leaf
a a/mid
a a/other
b b/lone
b b/user"

# In a remote-dev workspace the synced base decides, not the clone's own master.
git -C "$fx" add -A
git -C "$fx" -c user.name=t -c user.email=t@example.com commit -qm "a commit of the synced master"
git -C "$fx" update-ref refs/frameworks/synced-base HEAD
check "synced base" ""

echo 'affected-go-packages.py selects changed packages and their test-time dependents.'
