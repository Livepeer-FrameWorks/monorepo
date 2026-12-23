#!/usr/bin/env bash
# Unit checks for scripts/stack/staging-adapter.sh against a stubbed ssh, so
# they need no deployment: the journal reads a scenario asks for reach
# journalctl in a form it accepts.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-adapter-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

mkdir -p "$work/bin"
cat >"$work/bin/ssh" <<'EOF'
#!/usr/bin/env bash
# Stub: records the remote command line and, like ssh without -n, reads its stdin.
printf '%s\n' "$*" >>"$FIXTURE_DIR/ssh-calls"
case " $* " in *" -n "*) ;; *) cat >/dev/null ;; esac
if [ -n "${FIXTURE_FAIL_UNIT:-}" ]; then
  case "$*" in *"$FIXTURE_FAIL_UNIT"*) exit 1 ;; esac
fi
if [ -n "${FIXTURE_JOURNAL:-}" ]; then cat "$FIXTURE_JOURNAL"; fi
EOF
chmod +x "$work/bin/ssh"
printf '%s\n' 'edge|ops@10.0.0.23|frameworks-helmsman.service' >"$work/service-map.txt"

journal_since() { # journal_since <since>: the --since value journalctl was given
  : >"$work/ssh-calls"
  (
    export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STAGING_SERVICE_MAP_FILE="$work/service-map.txt"
    # shellcheck source=scripts/stack/staging-adapter.sh
    . "$here/staging-adapter.sh"
    stack_logs --since "$1" edge >/dev/null
  )
  sed -nE 's/.*--since ([^ ]+).*/\1/p' "$work/ssh-calls"
}
# docker compose logs takes a bare duration ("10m") as "that long ago";
# journalctl refuses it ("Failed to parse timestamp: 10m") and needs "-10m".
relative_is_signed() { [ "$(journal_since 10m)" = -10m ]; }
expect "a relative since (10m) reaches journalctl as -10m" relative_is_signed
absolute_unchanged() { [ "$(journal_since 2026-10-22T09:00:00.123Z)" = 2026-10-22T09:00:00.123Z ]; }
expect "an absolute since reaches journalctl unchanged" absolute_unchanged

# A service with several rows (replicas, or an edge's Helmsman, Mist and
# Caddy units) is read on every row, not only the first.
printf '%s\n' 'edge|ops@10.0.0.23|frameworks-helmsman.service' 'edge|ops@10.0.0.23|frameworks-mistserver.service' \
  'edge|ops@10.0.0.23|frameworks-caddy.service' >"$work/service-map.txt"
units_read() { # units_read <adapter function call...>: the units the reads reached
  : >"$work/ssh-calls"
  (
    export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STAGING_SERVICE_MAP_FILE="$work/service-map.txt"
    # shellcheck source=scripts/stack/staging-adapter.sh
    . "$here/staging-adapter.sh"
    "$@" >/dev/null
  )
  grep -oE 'frameworks-[a-z]+\.service' "$work/ssh-calls" | tr '\n' ' '
}
every_unit() { [ "$(units_read "$@")" = "frameworks-helmsman.service frameworks-mistserver.service frameworks-caddy.service " ]; }
expect "stack_logs reads every unit of a service" every_unit stack_logs --since 10m edge
expect "log_json_at reads every unit of a service" every_unit log_json_at 10m '.' edge

mist_api_is_refused() (
  export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STAGING_SERVICE_MAP_FILE="$work/service-map.txt"
  # lib.sh's version, which the adapter replaces.
  mist_api() { echo '{"active_streams":{}}'; }
  # shellcheck source=scripts/stack/staging-adapter.sh
  . "$here/staging-adapter.sh"
  : >"$work/ssh-calls"
  local rc=0
  mist_api edge '{"active_streams":{}}' >"$work/mist-out" 2>"$work/mist-err" || rc=$?
  [ "$rc" = 2 ] && [ ! -s "$work/mist-out" ] && [ ! -s "$work/ssh-calls" ] && grep -q 'no Mist API login' "$work/mist-err"
)
expect "a Mist API command is refused, not read as an empty response" mist_api_is_refused

timestamp_is_raw() (
  export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STAGING_SERVICE_MAP_FILE="$work/service-map.txt"
  export FIXTURE_JOURNAL="$work/journal.jsonl"
  printf '%s\n' '{"__REALTIME_TIMESTAMP":"1793827948083859","MESSAGE":"{\"msg\":\"refused\"}"}' >"$FIXTURE_JOURNAL"
  . "$here/staging-adapter.sh"
  local stamp
  stamp=$(log_json_at 10m '.at' edge | sed -n 1p)
  [[ "$stamp" = 2026-11-04T*Z ]] && [[ "$stamp" != *'"'* ]]
)
expect "journal receive timestamps are raw strings usable in a later jq filter" timestamp_is_raw

partial_read_fails() (
  export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" FIXTURE_FAIL_UNIT=frameworks-mistserver.service
  export FIXTURE_JOURNAL="$work/partial-journal" STAGING_SERVICE_MAP_FILE="$work/partial-service-map"
  printf 'ordinary event\n' >"$FIXTURE_JOURNAL"
  cp "$work/service-map.txt" "$STAGING_SERVICE_MAP_FILE"
  printf 'edge-b|ops@10.0.0.24|frameworks-helmsman.service\n' >>"$STAGING_SERVICE_MAP_FILE"
  . "$here/staging-adapter.sh"
  if logs_since 10m edge edge-b >"$work/partial-read"; then return 1; fi
  [ -s "$work/partial-read" ]
)
expect "a partial failed journal read stays failed when another service is readable" partial_read_fails

first_plays_use_declared_services() (
  FAIL=0
  export STACK_FOGHORN_A_SERVICES='cell-a-one cell-a-two' STACK_FOGHORN_B_SERVICES=cell-b
  FOGHORN_A_URLS=http://cell-a FOGHORN_B_URLS=http://cell-b
  EDGE_A_RTMP=rtmp://edge-a EDGE_B_RTMP=rtmp://edge-b
  need() { :; }
  utc_now() { printf '2026-11-04T21:00:00Z\n'; }
  seq() { printf '1\n'; }
  sleep() { :; }
  log() { :; }
  pass() { :; }
  fail() { FAIL=$((FAIL + 1)); }
  check() { shift; "$@" || fail; }
  eventually() { shift 2; "$@"; }
  finish() { [ "$FAIL" = 0 ]; }
  create_stream() { printf '%s\n' '{"id":"stream","streamId":"uuid","playbackId":"playback","streamKey":"fixture"}'; }
  delete_stream() { :; }
  internal_name_of() { printf 'internal\n'; }
  publish() { printf '9999999\n'; }
  media_at() { :; }
  location_at() { printf 'http://edge/media\n'; }
  segment_fetch() { printf '200 188\n'; }
  valid_services() {
    local service
    for service in "$@"; do
      case "$service" in cell-a-one | cell-a-two | cell-b) ;; *) return 1 ;; esac
    done
  }
  log_json() { shift 2; valid_services "$@"; }
  log_has() { shift 2; [ "$#" = 3 ] && valid_services "$@"; }
  sed '\|^\. .*../lib\.sh"$|d' "${STACK_FIRST_PLAY_FIXTURE_SOURCE:-$here/scenarios/23-cross-cell-first-plays.sh}" >"$work/first-play-scenario.sh"
  . "$work/first-play-scenario.sh"
)
expect "first cross-cell plays read the declared cells' logs" first_plays_use_declared_services

psql_needs_only_ssh() ( # a runner without psql still runs pg scenarios on staging
  mkdir -p "$work/nopsql"
  ln -sf "$work/bin/ssh" "$work/nopsql/ssh"
  BLOCKED=0
  blocked() { BLOCKED=$((BLOCKED + 1)); }
  eval "$(sed -n '/^need() {/,/^}/p' "$here/lib.sh")"
  # shellcheck source=scripts/stack/staging-adapter.sh
  . "$here/staging-adapter.sh"
  PATH="$work/nopsql"
  need psql && [ "$BLOCKED" = 0 ]
)
expect "a runner without psql runs staging pg queries over ssh" psql_needs_only_ssh

resource_evidence() (
  local STACK_VERIFY_CLI=$work/bin/cli gitops=$work/gitops cluster=staging STACK_CLI_CONTEXT=staging STACK_STATE_DIR=$work
  cat >"$work/bin/cli" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "--context staging --gitops-dir "*' --cluster staging cluster diagnose resources')
    echo 'Host: staging-broker'
    echo '[FAIL]   Disk /: 99% used'
    exit 1 ;;
  *'cluster status --evidence'*|*'cluster edges rollout status --evidence') echo '{}' ;;
  *) exit 2 ;;
esac
EOF
  chmod +x "$work/bin/cli"
  eval "$(sed -n '/^capture_deployment_evidence() {/,/^}/p' "$here/verify-target.sh")"
  for point in before after; do
    capture_deployment_evidence "$point" 2>"$work/$point.err" || return 1
    jq -e '.services_exit == 0 and .edges_exit == 0 and .resources_exit == 1' "$work/evidence-$point.json" >/dev/null || return 1
    grep -q 'Disk /: 99% used' "$work/resources-$point.log" || return 1
    grep -q "resources-$point.log" "$work/$point.err" || return 1
    grep -q 'staging-broker .*Disk /: 99% used' "$work/$point.err" || return 1
  done
)
expect "staging reports disk failures before and after the suite without interrupting independent checks" resource_evidence

# operator-cli.sh closes a scenario's own sign-up on staging, and nothing else.
cat >"$work/bin/opcli" <<'EOF'
#!/usr/bin/env bash
printf '%s|%s\n' "$FW_USER_TOKEN" "$*" >>"$FIXTURE_DIR/opcli-calls"
case "$*" in *'tenants get'*) echo '{"tenant":{"id":"t","name":"My Org"}}' ;; *deactivate*) exit "${FIXTURE_CLOSE_RC:-0}" ;; esac
EOF
chmod +x "$work/bin/opcli"
retire() ( # retire <email> <tenant of it> <users of the tenant>
  export STACK_TARGET=staging STACK_VERIFY_CLI="$work/bin/opcli" STACK_CLI_CONTEXT=staging FIXTURE_DIR="$work"
  found=$2 members=$3
  session_token() { echo operator-jwt; }
  blocked() { echo "blocked: $1"; }
  finish() { exit 2; }
  pg() { case "$2" in *max\(tenant_id*) printf '%s' "$found" ;; *) printf '%s' "$members" ;; esac; }
  : >"$work/opcli-calls"
  # shellcheck source=scripts/stack/operator-cli.sh
  . "$here/operator-cli.sh"
  retire_signup "$1" >/dev/null 2>&1
)
tenant_id=0a1b2c3d-0000-4000-8000-000000000001
closes_own() {
  retire qa+ladder-1@example.test "$tenant_id" 1 &&
    grep -qF "operator-jwt|--context staging admin tenants deactivate $tenant_id --yes --tenant-name My Org" "$work/opcli-calls"
}
expect "a scenario's own sign-up tenant is closed as the operator" closes_own
closes_nothing() { ! retire "$@" && ! grep -q deactivate "$work/opcli-calls"; }
expect "a tenant with other users is never closed" closes_nothing qa+ladder-1@example.test "$tenant_id" 2
expect "the mailbox's own address is no sign-up address" closes_nothing qa@example.test "$tenant_id" 1
expect "an unreadable tenant is reported, not skipped" closes_nothing qa+ladder-1@example.test '' ''
never_signed_up() { retire qa+ladder-1@example.test none '' && [ ! -s "$work/opcli-calls" ]; }
expect "an address that never signed up needs no closing" never_signed_up
close_refused() { ! FIXTURE_CLOSE_RC=1 retire qa+ladder-1@example.test "$tenant_id" 1; }
expect "a refused closing fails the clean-up" close_refused

if [ "$failures" -gt 0 ]; then
  echo "staging adapter checks: $failures failed"
  exit 1
fi
echo "staging adapter checks: ok"
