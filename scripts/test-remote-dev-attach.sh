#!/usr/bin/env bash
# The client may run on macOS, where wc pads byte counts with spaces.
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export fixture
cat >"$fixture/wc" <<'WC'
#!/usr/bin/env bash
printf '%8d\n' "$(command -p wc "$@")"
WC
cat >"$fixture/ssh" <<'SSH'
#!/usr/bin/env bash
request=${!#}
case $request in
  *"remote-dev-jobs attach fixture 0 ") printf 'one\n'; exit 255 ;;
  *"remote-dev-jobs attach fixture 4 ") printf 'two\n'; touch "$fixture/ended" ;;
  *"remote-dev-jobs exitcode fixture ")
    if [[ -e $fixture/ended ]]; then echo 'exit 3'; else echo running; fi ;;
  *) echo "unexpected resume request: ${request##*remote-dev-jobs }" >&2; touch "$fixture/ended"; exit 1 ;;
esac
SSH
chmod +x "$fixture/ssh" "$fixture/wc"
status=0
PATH="$fixture:$PATH" REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  bash "$repo/scripts/remote-dev.sh" attach fixture >"$fixture/log" || status=$?
if [[ $status != 3 || $(<"$fixture/log") != $'one\ntwo' ]]; then
  echo "FAIL: expected both log lines exactly once and status 3, got status $status" >&2
  cat "$fixture/log" >&2
  exit 1
fi
echo 'PASS: remote log resumes at the unpadded byte offset'
