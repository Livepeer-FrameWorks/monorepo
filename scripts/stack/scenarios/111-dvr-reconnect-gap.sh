#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge commodore edge foghorn
# An RTMP encoder that drops and reconnects to the same stream a few seconds
# later, in the middle of a fixed DVR chapter: the recording continues on the
# same dvr_hash and its segment ledger holds a gap of the reconnect's length.
# The chapter must finalize with that gap (hasGaps) rather than fail, replay
# through every replica of both cells, and hold its recorded media.
# Catches: prod, 14 of 21 EU chapters of one tenant lost over 40 h. Each
# reconnect left a 3-4 s ledger gap; Helmsman refused any gap between
# consecutive segments as LEDGER_INCONSISTENT and Foghorn marked the chapter
# failed_permanent without a log line.
. "$(dirname "$0")/../lib.sh"

CHAPTER=120
# The publisher drops this long after the chapter's start and reconnects after
# RECONNECT_PAUSE seconds, the pause the prod encoder showed.
DROP_AFTER=40
RECONNECT_PAUSE=3
# A chapter holds the segments that start inside it (dvrpolicy.LongestSegmentDurationSeconds).
SEGMENT_SLACK=24
need ffmpeg jq curl python3 psql || finish
SINCE_LOG=$(utc_now)
PUB=''
cleanup() { [ -z "$PUB" ] || kill "$PUB" 2>/dev/null || true; }
trap cleanup EXIT

S=$(create_stream "stack-dvr-reconnect-gap-$(date +%s)" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
set_fixed_chapters "$SID" "$CHAPTER" || { fail "the stream saves ${CHAPTER}s fixed chapters"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 600) || { fail "publisher was not admitted"; finish; }
PUB_START=$(date +%s)
CHAPTER_START=$(next_chapter_boundary "$CHAPTER" $((PUB_START + 30)))
DROP_AT=$((CHAPTER_START + DROP_AFTER))
STOP_AT=$((CHAPTER_START + CHAPTER + 30))
echo "    chapter from $CHAPTER_START; drop at $DROP_AT; stop at $STOP_AT"

dvr_hash() {
  pg "$FOGHORN_A_DB" "SELECT artifact_hash FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID'
    AND artifact_type='dvr' AND stream_id='$UUID' ORDER BY created_at"
}
has_dvr() { DVR=$(dvr_hash); [ -n "$DVR" ]; }
eventually 60 "the stream records" has_dvr || finish
FIRST_DVR=$DVR

log "encoder drops at $DROP_AT and reconnects ${RECONNECT_PAUSE}s later"
sleep_until "$DROP_AT"
stop_publisher "$PUB" || { fail "publisher did not stop"; finish; }
PUB=''
sleep "$RECONNECT_PAUSE"
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 600) || { fail "reconnecting publisher was not admitted"; finish; }
RECONNECTED=$(date +%s)
echo "    reconnected after $((RECONNECTED - DROP_AT))s"
[ $((RECONNECTED - CHAPTER_START)) -lt $((CHAPTER - 30)) ] ||
  { blocked "the reconnect took until $RECONNECTED, too late inside the chapter"; finish; }

# ledger_gap_ms: the largest space between consecutive segments that start in
# the chapter, in ms.
ledger_gap_ms() {
  pg "$FOGHORN_A_DB" "SELECT COALESCE(max(gap), 0) FROM (
      SELECT s.media_start_ms - lag(s.media_end_ms) OVER (ORDER BY s.media_start_ms) AS gap
      FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
      WHERE a.tenant_id='$STACK_TENANT_ID' AND s.artifact_hash='$FIRST_DVR'
        AND s.media_start_ms >= $((CHAPTER_START * 1000)) AND s.media_start_ms < $(((CHAPTER_START + CHAPTER) * 1000))) g"
}
reconnect_gap_recorded() { GAP_MS=$(ledger_gap_ms); [ "${GAP_MS:-0}" -gt 1000 ]; }
eventually 90 "the reconnect left a recording gap in the chapter's ledger" reconnect_gap_recorded || finish
echo "    ledger gap: ${GAP_MS} ms"
check "the reconnect continued the same recording" [ "$(dvr_hash)" = "$FIRST_DVR" ]
sweep_allow dvr "dvr $FIRST_DVR" "has gaps" "the publisher reconnects mid-chapter on purpose; the chapter carries the gap"

sleep_until "$STOP_AT"
stop_publisher "$PUB" || fail "publisher did not stop"
PUB=''

dvr_id() { pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND dvr_hash='$FIRST_DVR'"; }
DVR_ID=$(dvr_id)
[ -n "$DVR_ID" ] || { fail "resolve the recording's id"; finish; }
gap_chapter() {
  gql 'query($d:ID!){dvrRecording(id:$d){chapters(page:{first:50}){nodes{chapterId state hasGaps playbackId startMs endMs lastFailureReason}}}}' \
    "$(jq -cn --arg d "$DVR_ID" '{d:$d}')" |
    jq -c --argjson lo $((CHAPTER_START * 1000)) --argjson hi $(((CHAPTER_START + SEGMENT_SLACK) * 1000)) \
      '[.data.dvrRecording.chapters.nodes[]? | select(.startMs >= $lo and .startMs < $hi)][0] // empty'
}
# A failed chapter stops the wait at once: master failed it within seconds of
# the recording's stop.
gap_chapter_settled() {
  C=$(gap_chapter)
  echo "    chapter: $(jq -c '{id:.chapterId[0:8],state,hasGaps,lastFailureReason}' <<<"${C:-null}")"
  json_has "$C" '.state | startswith("FAILED")' && return 2
  json_has "$C" '.state == "FINALIZED" or .state == "FROZEN" or .state == "RECLAIMED"'
}
eventually 600 "the chapter with the reconnect gap finalizes instead of failing" gap_chapter_settled || finish
check "the finalized chapter reports its recording gap" json_has "$C" '.hasGaps == true'
CHAPTER_ID=$(jq -r '.chapterId' <<<"$C")
PB=$(jq -r '.playbackId // empty' <<<"$C")
[ -n "$PB" ] || { fail "the finalized chapter has a playback id"; finish; }
no_failed_chapter_log() { log_absent "$SINCE_LOG" "DVR chapter failed.*$CHAPTER_ID" "${FOGHORN_SERVICES[@]}"; }
check "Foghorn logged no failure for the chapter" no_failed_chapter_log

log "replay"
every_replica "the gap chapter replays" "$PB" media_at
# The media span runs from the first segment's start to the last one's end, the
# gap included. The replay holds at least the recorded media and at most the
# whole span, whether the player keeps the gap as a timestamp jump or not.
SPAN=$(jq -r '((.endMs - .startMs) / 1000) | floor' <<<"$C")
GAP_S=$(((GAP_MS + 999) / 1000))
WANT=$((SPAN - GAP_S / 2))
TOL=$((GAP_S / 2 + GAP_S % 2 + 4))
echo "    span ${SPAN}s, gap ${GAP_S}s: replay between $((WANT - TOL))s and $((WANT + TOL))s"
gap_chapter_length() { full_length "$1" "$2" "$WANT" "$TOL"; }
every_replica "the gap chapter replays its recorded media" "$PB" gap_chapter_length
delete_stream "$SID"
finish
