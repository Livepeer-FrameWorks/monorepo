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

# A synced workspace is told where the change starts: the merge base with this
# checkout's master, which can be ahead of the origin the workspace fetches.
mkdir "$fixture/bin"
printf '#!/usr/bin/env bash\nprintf "%%s\\n" "${!#}" >>"%s/ssh.log"\n' "$fixture" >"$fixture/bin/ssh"
printf '#!/usr/bin/env bash\n' >"$fixture/bin/rsync"
chmod +x "$fixture/bin/ssh" "$fixture/bin/rsync"
git init -q -b master "$fixture/checkout"
git -C "$fixture/checkout" remote add origin "$fixture/origin"
git -C "$fixture/checkout" -c user.name=t -c user.email=t@t commit -q --allow-empty -m "landed, not pushed"
base=$(git -C "$fixture/checkout" rev-parse HEAD)
git -C "$fixture/checkout" -c user.name=t -c user.email=t@t switch -q -c change
git -C "$fixture/checkout" -c user.name=t -c user.email=t@t commit -q --allow-empty -m change
(cd "$fixture/checkout" && PATH="$fixture/bin:$PATH" REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  bash "${REMOTE_DEV_SCRIPT:-$repo/scripts/remote-dev.sh}" sync slot >/dev/null)
if ! grep -q "update-ref refs/frameworks/synced-base $base\$" "$fixture/ssh.log"; then
  echo "FAIL: sync did not record the change's base $base in the workspace" >&2
  exit 1
fi
echo "ok: a sync records where the change starts"
