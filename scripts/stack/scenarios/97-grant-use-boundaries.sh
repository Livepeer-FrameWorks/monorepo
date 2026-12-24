#!/usr/bin/env bash
# stack-scenario: manual
# staging: disruptive, pauses cell A's Foghorns for a few seconds and stops Commodore for about a minute; its exit trap or the dead-man timer restores them
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# When an edge may admit a new viewer on its saved playback grant: only when
# the request never reached Foghorn, or Foghorn answered that it cannot decide.
#   A. Both Foghorn replicas of cell A are paused. The control stream stays
#      open, so a new request is sent and gets no answer: the edge answers 503
#      and admits nothing on the grant.
#   B. Commodore is stopped while Foghorn runs. Foghorn decides on the cell's
#      signed authority, or answers use-grant when that cannot answer, so a new
#      viewer is admitted either way and never answered 503.
# Catches: a slow Foghorn's refusals bypassed by the grant; a control-plane
# outage turned into a viewer outage.
# Manual: the pause and the outage interrupt every other scenario.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg python3 || finish
PAUSED=0 STOPPED=0
S=$(create_stream "stack-grant-boundaries-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
UUID=$(echo "$S" | jq -r '.streamId // empty')
[ -n "$SID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "create grant stream: $S"; finish; }
IN=$(internal_name_of "$UUID")
cleanup() {
  [ "$PAUSED" = 1 ] && stack_ctl unpause "${FOGHORN_A_SERVICES[@]}"
  [ "$STOPPED" = 1 ] && stack_ctl start "${COMMODORES[@]}" && await_api
  [ -z "${PUB:-}" ] || kill "$PUB" 2>/dev/null
  delete_stream "$SID"
}
trap cleanup EXIT
# Foghorn pushes a stream's grant to an edge with the first viewer it admits
# there, once per stream per control connection. The liveness check below is
# usually that first viewer (its /play redirect lands on the publishing edge),
# so the log window opens before it.
START_TS=$(utc_now)
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900) || { fail "grant stream publisher was not admitted"; finish; }
eventually 90 "grant stream is live" media_at "$FOGHORN_A_URL" "$PB" || finish

MASTER="$EDGE_A_URL/hls/$PB/index.m3u8"
first_viewer() { [ -n "$(hls_session_url "$MASTER")" ]; }
eventually 30 "a first viewer plays from the publishing edge" first_viewer || finish
grant_held() { [ -n "$(log_runtime_json "$START_TS" "$IN" 'select(.msg == "Playback grant applied") | .time' "$STACK_EDGE_A_SERVICE")" ]; }
eventually 30 "the publishing edge holds the stream's grant" grant_held || finish

edge_status() { curl -s -m 20 -o /dev/null -w '%{http_code}' "$MASTER"; }
admitted_on_grant_since() {
  [ -n "$(log_json "$1" 'select(.msg == "PLAY_REWRITE admitted on the playback grant") | .time' "$STACK_EDGE_A_SERVICE")" ]
}

log "A. pause ${FOGHORN_A_SERVICES[*]}"
PAUSE_TS=$(utc_now)
PAUSED=1
stack_ctl_or_finish pause "${FOGHORN_A_SERVICES[@]}"
code=$(edge_status)
check "a new viewer asked of a paused Foghorn is answered 503 (got $code)" [ "$code" = 503 ]
nothing_admitted_on_grant_since() { ! admitted_on_grant_since "$1"; }
check "the edge admitted nothing on the grant while Foghorn held the request" nothing_admitted_on_grant_since "$PAUSE_TS"
stack_ctl_or_finish unpause "${FOGHORN_A_SERVICES[@]}"
PAUSED=0
eventually 60 "viewers resolve again after the pause" media_at "$FOGHORN_A_URL" "$PB"

log "B. stop ${COMMODORES[*]}"
STOP_TS=$(utc_now)
STOPPED=1
stack_ctl_or_finish stop "${COMMODORES[@]}"
admitted() { [ "$(edge_status)" = 200 ]; }
eventually 30 "a new viewer is admitted on the edge while Commodore is stopped" admitted
code=$(edge_status)
check "a new viewer is never answered 503 while Commodore is stopped (got $code)" [ "$code" != 503 ]
if admitted_on_grant_since "$STOP_TS"; then
  echo "    admitted on the edge's grant after a use-grant answer"
else
  echo "    admitted by Foghorn on the cell's signed authority"
fi
stack_ctl_or_finish start "${COMMODORES[@]}"
STOPPED=0
finish
