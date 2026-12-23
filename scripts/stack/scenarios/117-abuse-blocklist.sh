#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, adds a platform-wide blocklist entry for the runner's own address, which would lock the run out
# concurrency: exclusive
# services: bridge cli commodore edge foghorn periscope
# Operator abuse tools, run with the real CLI as the fixture platform operator:
#   A. `admin streams stop` disconnects a live push publisher: its Foghorn
#      ingest session ends while the publisher still had minutes to send.
#   B. `admin streams block` refuses the stream's next publish; `unblock`
#      admits it again.
#   C. `admin blocklist add --type publisher_cidr` with this runner's address
#      refuses a publish with a valid stream key, and Periscope counts the
#      refusal with reason `blocked`; `blocklist remove` admits it again.
# Catches: an operator stop that never reaches the edge, a block that the
# media cells do not enforce, a publisher network block Foghorn ignores or
# counts under another reason.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'adds platform-wide blocklist entries'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
CLI="$STACK_REPO/bin/cli"
WORK="$STACK_STATE_DIR/abuse-blocklist-$(date +%s)"
mkdir -p "$WORK"
SID='' PUB='' ENTRY=''
cleanup() {
  [ -z "$PUB" ] || stop_publisher "$PUB"
  [ -z "$ENTRY" ] || operator_cli admin blocklist remove "$ENTRY" --reason 'stack cleanup' >/dev/null 2>&1
  [ -z "$SID" ] || operator_cli admin streams unblock "$SID" --reason 'stack cleanup' >/dev/null 2>&1
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$WORK/cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the fixture operator'; finish; }
OPERATOR_TOKEN=$(awk '$6=="access_token"{print $7}' "$WORK/cookies" | tail -1)
[ -n "$OPERATOR_TOKEN" ] || { fail 'operator login returned no access token'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"
operator_cli() { FW_USER_TOKEN="$OPERATOR_TOKEN" "$CLI" "$@"; }

STREAM=$(create_stream stack-abuse-blocklist false)
SID=$(echo "$STREAM" | jq -r '.id // empty')
UUID=$(echo "$STREAM" | jq -r '.streamId // empty')
KEY=$(echo "$STREAM" | jq -r '.streamKey // empty')
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $STREAM"; finish; }
# An empty internal name would turn every session and refusal check into a pass.
INTERNAL=$(internal_name_of "$UUID")
[ -n "$INTERNAL" ] || { fail "no internal name for stream $UUID"; finish; }
# moderated <description> <expected text> <cli args...>: runs an operator
# command and passes when its output names the expected result.
moderated() {
  local what=$1 want=$2 out
  shift 2
  out=$(operator_cli "$@" 2>&1)
  if grep -qF "$want" <<<"$out"; then pass "$what"; else fail "$what: $out"; fi
}

log "A. an operator stop disconnects the live publisher"
if PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 320x240 10 600); then
  session_gone() { [ -z "$(open_generation "$FOGHORN_A_DB" "$INTERNAL")" ]; }
  moderated "streams stop queues the disconnect" 'Disconnect queued' admin streams stop "$SID" --reason 'stack takedown'
  eventually 60 "the stopped publisher's ingest session ends" session_gone
  stop_publisher "$PUB"
  PUB=''
else
  fail 'the publisher was never admitted'
  PUB=''
fi

log "B. an operator block refuses the next publish"
# The Relay ID the API hands out and the stream UUID both name the stream.
moderated "streams block blocks the stream" 'Blocked stream' admin streams block "$SID" --reason 'stack piracy'
check "a publish to the blocked stream is refused" publish_refused "$FOGHORN_A_DB" "$INTERNAL" "$EDGE_A_RTMP" "$KEY"
moderated "streams unblock lifts the block" 'Unblocked stream' admin streams unblock "$UUID" --reason 'stack appeal'
if PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 320x240 10 30); then
  pass 'the unblocked stream is admitted again'
  stop_publisher "$PUB"
  PUB=''
else
  fail 'the unblocked stream was not admitted again'
  PUB=''
fi

log "C. a publisher network block refuses a valid key"
RUNNER=$(runner_address) || { fail 'no runner address'; finish; }
SINCE=$(date -u +'%Y-%m-%d %H:%M:%S')
ADDED=$(operator_cli admin blocklist add --type publisher_cidr --value "$RUNNER" --reason 'stack pirate network' --output json 2>&1)
ENTRY=$(jq -r '.entry.id // empty' <<<"$ADDED" 2>/dev/null)
if [ -n "$ENTRY" ]; then
  pass "blocklist add stored $RUNNER"
  # Foghorn reloads the blocklist every 15 seconds.
  sleep 20
  check "a publish from the blocked network is refused" publish_refused "$FOGHORN_A_DB" "$INTERNAL" "$EDGE_A_RTMP" "$KEY"
  blocked_counted() {
    [ "$(ch "SELECT sum(refusal_count) FROM periscope.ingest_refusals WHERE reason = 'blocked' AND timestamp >= toDateTime('$SINCE') - 60")" -ge 1 ] 2>/dev/null
  }
  eventually 120 "Periscope counts the refusal with reason blocked" blocked_counted
  check "blocklist remove deletes the entry" grep -q 'Removed publisher_cidr' \
    <<<"$(operator_cli admin blocklist remove "$ENTRY" --reason 'stack cleanup' 2>&1)"
  ENTRY=''
  sleep 20
  if PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 320x240 10 30); then
    pass 'a publish from the unblocked network is admitted'
    stop_publisher "$PUB"
    PUB=''
  else
    fail 'a publish from the unblocked network was not admitted'
    PUB=''
  fi
else
  fail "blocklist add: $ADDED"
fi

finish
