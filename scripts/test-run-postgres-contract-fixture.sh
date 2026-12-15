#!/usr/bin/env bash
# Proves scripts/run-postgres-contract-fixture.sh hands the command a loopback
# DSN of a server it started from the pinned image, waits for the final server,
# keeps the command's exit status, removes the server on every exit, and leaves
# an existing DSN alone. A stub docker records the calls.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture="$repo/scripts/run-postgres-contract-fixture.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
cat >"$work/bin/docker" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$DOCKER_LOG"
case "$1" in
  exec)
    count=$(($(cat "$DOCKER_STATE" 2>/dev/null || echo 0) + 1))
    echo "$count" >"$DOCKER_STATE"
    (( count >= 3 ))
    ;;
  port) echo "127.0.0.1:54321" ;;
esac
STUB
chmod +x "$work/bin/docker"
export DOCKER_LOG="$work/docker.log" DOCKER_STATE="$work/state"
unset FRAMEWORKS_POSTGRES_TEST_DSN FRAMEWORKS_POSTGRES_TEST_IMAGE

fail() {
  echo "$1" >&2
  [[ -f "$DOCKER_LOG" ]] && cat "$DOCKER_LOG" >&2
  exit 1
}

got=$(PATH="$work/bin:$PATH" "$fixture" sh -c 'printf %s "$FRAMEWORKS_POSTGRES_TEST_DSN"' | tail -n 1)
[[ "$got" == "postgres://postgres:harness@127.0.0.1:54321/postgres?sslmode=disable" ]] || fail "unexpected DSN: $got"
digest=$(awk '/name: postgresql/ { active = 1; next } active && /digest:/ { print $2; exit }' "$repo/config/infrastructure.yaml")
grep -q "^run -d .* -p 127.0.0.1::5432 .*@${digest} " "$DOCKER_LOG" || fail "server not started from the pinned image on loopback"
[[ $(grep -c '^exec ' "$DOCKER_LOG") == 3 ]] || fail "did not wait for the final server"
grep -q '^rm -fv fw-postgres-contract-' "$DOCKER_LOG" || fail "server not removed after success"

: >"$DOCKER_LOG"
rm -f "$DOCKER_STATE"
if PATH="$work/bin:$PATH" "$fixture" sh -c 'exit 7' >/dev/null 2>&1; then
  fail "command failure was not passed on"
else
  status=$?
fi
[[ "$status" == 7 ]] || fail "exit status $status, want 7"
grep -q '^rm -fv fw-postgres-contract-' "$DOCKER_LOG" || fail "server not removed after failure"

: >"$DOCKER_LOG"
got=$(FRAMEWORKS_POSTGRES_TEST_DSN=postgres://given PATH="$work/bin:$PATH" "$fixture" sh -c 'printf %s "$FRAMEWORKS_POSTGRES_TEST_DSN"')
[[ "$got" == "postgres://given" ]] || fail "existing DSN replaced: $got"
[[ ! -s "$DOCKER_LOG" ]] || fail "started a server although a DSN was given"

echo 'run-postgres-contract-fixture.sh starts, hands over and removes its server.'
