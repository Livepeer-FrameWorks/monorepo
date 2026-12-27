#!/usr/bin/env bash
# stack-scenario: default
# staging: disruptive, reloads one edge's MistController eight times as an update does; publishers and viewers stay connected
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# A Mist update reloads the controller while every publisher and viewer stays
# connected. The new controller must not answer that no stream runs, and the
# publisher keeps the ingest session it had.
# One reload proves little: the wrong answer exists only until the controller's
# first statistics pass, so the scenario reloads several times. Helmsman asks for
# the stream list as soon as its controller socket reconnects, inside that time.
# Measures: stream lists without a stream while one is live; the open ingest
# session and the publisher after each reload; media for a new viewer at the end.
# Catches: a controller that lists no streams right after its reload, and a
# Foghorn that ends connected publishers' sessions on one such list.
. "$(dirname "$0")/../lib.sh"

RELOADS=${STACK_MIST_RELOADS:-8}
need ffmpeg jq curl || finish

SID="" PUB=""
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

S=$(create_stream "stack-mist-reload-$(date +%s)" false)
SID=$(jq -r '.id // empty' <<<"$S")
PB=$(jq -r '.playbackId // empty' <<<"$S")
IN=$(internal_name_of "$(jq -r '.streamId // empty' <<<"$S")")
[ -n "$SID" ] && [ -n "$PB" ] || { fail "createStream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$(jq -r '.streamKey' <<<"$S")" 640x360 15 900) ||
  { PUB=""; fail 'publisher admitted'; finish; }
eventually 90 'the stream is live' media_at "${FOGHORN_A_URLS%% *}" "$PB" || finish
G1=$(open_generation "$FOGHORN_A_DB" "$IN" | head -1)
[ -n "$G1" ] || { fail 'the live stream has an open ingest session'; finish; }

# The oldest MistController is the angel, which passes the signal to the controller it runs.
# shellcheck disable=SC2016 # expanded on the edge
reload_mist() { stack_exec_root "$STACK_EDGE_A_SERVICE" sh -c 'kill -USR1 "$(pgrep -o -x MistController)"'; }
stream_lists() { # stream_lists <since>: the size of every stream list Helmsman read since then
  log_json "$1" 'select(.msg == "Found active streams via Mist API") | .count' "$(helmsman_logs_of "$STACK_EDGE_A_SERVICE")"
}
LISTED=0 EMPTY=0 LOST=0
for i in $(seq "$RELOADS"); do
  FROM=$(utc_now)
  reload_mist || { fail "reload $i of the edge's Mist"; finish; }
  sleep 6
  counts=$(stream_lists "$FROM")
  LISTED=$((LISTED + $(grep -c . <<<"$counts")))
  EMPTY=$((EMPTY + $(grep -cx 0 <<<"$counts")))
  now=$(open_generation "$FOGHORN_A_DB" "$IN" | head -1)
  echo "    reload $i: stream lists $(tr '\n' ' ' <<<"$counts")| ingest session ${now:-none}"
  [ "$now" = "$G1" ] || LOST=$((LOST + 1))
done
check "Helmsman read the stream list after the reloads ($LISTED times)" test "$LISTED" -ge "$RELOADS"
check "no stream list was empty while the stream was live ($EMPTY were)" test "$EMPTY" -eq 0
check "the publisher kept its ingest session through $RELOADS reloads (lost after $LOST)" test "$LOST" -eq 0
check 'the publisher stayed connected' kill -0 "$PUB"
eventually 60 'a new viewer gets media after the reloads' media_at "${FOGHORN_A_URLS%% *}" "$PB"
finish
