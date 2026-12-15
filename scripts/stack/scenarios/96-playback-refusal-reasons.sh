#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# A playback request Foghorn refuses reaches Mist as a denial with its reason,
# not as an unavailable handler that players retry every second.
# Measures: the edge's answer to a new request for a deleted stream, and the
#   reason Foghorn gave for it.
# Catches: refusals from the cell's signed authority answered as 503.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg || finish
S=$(create_stream "stack-refusal-reasons-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "create refusal stream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 180) || {
  fail "refusal stream publisher was not admitted"
  delete_stream "$SID"
  finish
}
trap 'kill "$PUB" 2>/dev/null; delete_stream "$SID"' EXIT
eventually 90 "refusal stream is live" media_at "$FOGHORN_A_URL" "$PB" || finish

kill "$PUB" 2>/dev/null
DELETE_TS=$(utc_now)
delete_stream "$SID"

# A request without a session token is always Foghorn's decision, so each
# attempt is one PLAY_REWRITE forwarded for the deleted stream.
edge_status() { curl -s -m 10 -o /dev/null -w '%{http_code}' "$EDGE_A_URL/hls/$PB/index.m3u8"; }
refused_with_reason() {
  local code
  code=$(edge_status)
  if [ "$code" = 503 ]; then
    echo "deleted stream returned a retryable 503" >&2
    return 2
  fi
  [ "$code" = 404 ] || return 1
  [ -n "$(log_json "$DELETE_TS" 'select(.msg == "MistServer trigger refused" and .trigger_type == "PLAY_REWRITE" and ((.error // "") | tostring | contains("stream_deleted"))) | .time' "${FOGHORN_A_SERVICES[@]}")" ]
}
eventually 60 "a new request for the deleted stream is denied as stream_deleted" refused_with_reason
code=$(edge_status)
check "the edge keeps returning 404 for the deleted stream (got $code)" [ "$code" = 404 ]
finish
