#!/usr/bin/env bash
# A remote-dev workspace keeps syncing after origin tags a release candidate again: its fetch takes origin's tag.
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
eval "$(grep -E '^workspace_fetch=' "$repo/scripts/remote-dev.sh")"

git init -q "$fixture/origin"
git -C "$fixture/origin" -c user.name=t -c user.email=t@t commit -q --allow-empty -m first
git -C "$fixture/origin" tag v1.0.0-rc1
git clone -q "$fixture/origin" "$fixture/workspace"
git -C "$fixture/origin" -c user.name=t -c user.email=t@t commit -q --allow-empty -m second
git -C "$fixture/origin" tag -f v1.0.0-rc1 >/dev/null

if ! (cd "$fixture/workspace" && $workspace_fetch) >"$fixture/fetch.log" 2>&1; then
  echo "FAIL: the workspace fetch refused origin's re-tagged release candidate:" >&2
  cat "$fixture/fetch.log" >&2
  exit 1
fi
want=$(git -C "$fixture/origin" rev-parse v1.0.0-rc1)
got=$(git -C "$fixture/workspace" rev-parse v1.0.0-rc1)
if [[ $got != "$want" ]]; then
  echo "FAIL: the workspace kept the earlier v1.0.0-rc1 ($got), origin has $want" >&2
  exit 1
fi
echo "ok: a workspace follows a re-tagged release candidate"
