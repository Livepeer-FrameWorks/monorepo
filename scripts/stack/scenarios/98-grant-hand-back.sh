#!/usr/bin/env bash
# stack-scenario: manual
# staging: disruptive, stops Commodore for about 2 minutes, so no API or sign-in works; its exit trap or the dead-man timer starts it
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# A viewer admitted on the edge's saved playback grant because Foghorn
# answered use-grant, while the edge's control stream stayed up, is handed
# back to Foghorn as soon as Foghorn decides that stream's triggers itself
# again, and is not re-run while Foghorn still cannot decide.
#   1. Commodore is stopped. New viewers of a live stream are asked until one
#      session is admitted on the grant after a use-grant answer (Helmsman log
#      "USER_NEW admitted on the playback grant", grant_basis=use_grant). If
#      Foghorn decides every viewer on the cell's signed authority instead,
#      there is nothing to hand back and the scenario is BLOCKED.
#   2. That viewer keeps playing. While Commodore is still stopped, no hand-back
#      is logged for it.
#   3. Commodore starts; a new viewer request is decided by Foghorn. Helmsman
#      logs "Handing sessions admitted on the playback grant back to Foghorn"
#      with the held session's ID, and the held viewer still plays afterwards
#      without being admitted on the grant again.
# Catches: a use-grant session that stays unaccounted until the edge
# reconnects; a hand-back that loops while Foghorn cannot decide.
# Manual: the Commodore stop interrupts every other scenario.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg python3 || finish
STOPPED=0 HOLDER=''
S=$(create_stream "stack-grant-hand-back-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
UUID=$(echo "$S" | jq -r '.streamId // empty')
[ -n "$SID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "create hand-back stream: $S"; finish; }
IN=$(internal_name_of "$UUID")
cleanup() {
  [ "$STOPPED" = 1 ] && stack_ctl start "${COMMODORES[@]}"
  [ -z "$HOLDER" ] || kill "$HOLDER" 2>/dev/null
  [ -z "${PUB:-}" ] || kill "$PUB" 2>/dev/null
  delete_stream "$SID"
}
trap cleanup EXIT
# Foghorn pushes a stream's grant to an edge with the first viewer it admits
# there, once per stream per control connection. The liveness check below is
# usually that first viewer (its /play redirect lands on the publishing edge),
# so the log window opens before it.
START_TS=$(utc_now)
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900) || { fail "hand-back stream publisher was not admitted"; finish; }
eventually 90 "hand-back stream is live" media_at "$FOGHORN_A_URL" "$PB" || finish

MASTER="$EDGE_A_URL/hls/$PB/index.m3u8"
first_viewer() { [ -n "$(hls_session_url "$MASTER")" ]; }
eventually 30 "a first viewer plays from the publishing edge" first_viewer || finish
grant_held() { [ -n "$(log_runtime_json "$START_TS" "$IN" 'select(.msg == "Playback grant applied") | .time' "$STACK_EDGE_A_SERVICE")" ]; }
eventually 30 "the publishing edge holds the stream's grant" grant_held || finish

log "1. stop ${COMMODORES[*]} and look for a viewer admitted after a use-grant answer"
STOP_TS=$(utc_now)
STOPPED=1
stack_ctl_or_finish stop "${COMMODORES[@]}"
SESSION='' SESSION_URL=''
use_grant_session_since() {
  log_json "$1" 'select(.msg == "USER_NEW admitted on the playback grant" and .grant_basis == "use_grant") | .session_id' "$STACK_EDGE_A_SERVICE" | tail -1
}
for _ in $(seq 1 20); do
  url=$(hls_session_url "$MASTER")
  sleep 2
  SESSION=$(use_grant_session_since "$STOP_TS")
  if [ -n "$SESSION" ] && [ -n "$url" ]; then
    SESSION_URL=$url
    break
  fi
done
if [ -z "$SESSION" ]; then
  blocked "Foghorn decided every viewer on the cell's signed authority while Commodore was stopped; no use-grant session to hand back"
  finish
fi
pass "viewer session $SESSION was admitted on the grant after a use-grant answer"

# The held viewer keeps requesting its media playlist so its session stays.
( while :; do curl -s -m 8 -o /dev/null "$SESSION_URL"; sleep 2; done ) &
HOLDER=$!

log "2. no hand-back while Foghorn still cannot decide"
HELD_TS=$(utc_now)
sleep 40
handed_back_since() {
  log_json "$1" 'select(.msg == "Handing sessions admitted on the playback grant back to Foghorn") | (.session_ids // [])[]' "$STACK_EDGE_A_SERVICE" | grep -qxF "$SESSION"
}
not_handed_back_since() { ! handed_back_since "$1"; }
check "the session is not handed back while Commodore is stopped" not_handed_back_since "$HELD_TS"

log "3. start ${COMMODORES[*]}; Foghorn decides the stream again"
stack_ctl_or_finish start "${COMMODORES[@]}"
STOPPED=0
DECIDED_TS=$(utc_now)
decided_by_foghorn() {
  hls_session_url "$MASTER" >/dev/null
  [ -n "$(log_json "$DECIDED_TS" 'select(.msg == "PLAY_REWRITE resolved by Foghorn" or .msg == "USER_NEW approved by Foghorn") | .time' "$STACK_EDGE_A_SERVICE")" ]
}
eventually 90 "Foghorn decides a new viewer of the stream again" decided_by_foghorn || finish
eventually 30 "the session admitted on the grant is handed back to Foghorn" handed_back_since "$DECIDED_TS"
# The re-check is spread over 30 seconds; after it the viewer was re-decided
# by Foghorn, not admitted on the grant again.
sleep 35
held_plays() { [ "$(curl -s -m 8 -o /dev/null -w '%{http_code}' "$SESSION_URL")" = 200 ]; }
check "the handed-back viewer still plays after Foghorn re-decided it" held_plays
readmitted_on_grant() {
  [ -n "$(log_json "$DECIDED_TS" "select(.msg == \"USER_NEW admitted on the playback grant\" and .session_id == \"$SESSION\") | .time" "$STACK_EDGE_A_SERVICE")" ]
}
not_readmitted() { ! readmitted_on_grant; }
check "the handed-back viewer was not admitted on the grant again" not_readmitted
finish
