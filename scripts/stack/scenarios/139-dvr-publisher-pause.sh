#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: exclusive
# services: bridge chandler cli commodore edge foghorn livepeer
# RTMP publishers stop sending audio and video while their connection stays
# open and the buffer stays online without them. Mist erases the publisher's
# audio and video after 50 s unfed, which ends the recording's writer. One
# publisher resumes on the same connection: the same recording continues with
# the media that follows. The other never resumes: its recording ends with the
# segments it holds once the publisher leaves. Neither stream gets a second
# recording, and no recording fails.
# Catches: prod 2026-12-23..27, 4 of 9 failed recordings with no playable
# segments (edge-eu-1). Helmsman reported the ended writer with the source
# still live, Foghorn recorded the session afresh on a source without media, and
# that recording failed once the idle publisher's connection closed.
# In production the buffer stayed online because Livepeer renditions were still
# written from a transcode backlog. The stack transcodes faster than real time,
# so its buffer would shut down 12 s into the pause (the live inputtimeout) and
# never reach that state. These publishers reach the same state by another
# route: they keep sending an onTextData tag every second, which keeps the
# buffer online on the RTMP metadata track while the audio and video are gone.
# Either way the buffer is online, holds no source audio or video, and the
# writer has ended. Helmsman's unit tests cover the backlog route.
# The metadata-track and no-source-A/V setup checks read the edge's Mist API,
# because only Mist's health report marks which tracks a process derived: the
# platform's track list (GraphQL trackListConnection, the CLI's stream health)
# drops that mark. A staging run has no Mist login, so it skips those two
# checks, logs that the state was not verified there and pauses for the same
# time; the stack run proves the same publisher reaches the state. The outcome
# checks read only Foghorn's database and run on both targets.
# On the stack, the edge's Helmsman restarts during the hold, so the publisher's
# returning media and the source's end reach a Helmsman that took the writerless
# recordings back from Foghorn's restart answer. Staging skips the restart to
# stay safe.
# Verdict: a FAIL that names "setup:" means the run never reached that state
# and ends the scenario before any outcome is judged; it says nothing about the
# recording. Only FAILs that name "outcome:" judge the recording.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq psql python3 seq || finish
PUBS=()
cleanup() { for p in "${PUBS[@]}"; do kill "$p" 2>/dev/null; done; }
trap cleanup EXIT

declare -A INTERNAL PUB
for role in resume ends; do
  S=$(create_stream "stack-dvr-publisher-pause-$role-$(date +%s)" true)
  KEY=$(jq -r '.streamKey // empty' <<<"$S")
  [ -n "$KEY" ] || { fail "setup: createStream: $S"; finish; }
  INTERNAL[$role]=$(internal_name_of_key "$KEY")
  PUB[$role]=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900 120 pausable) ||
    { fail "setup: the $role publisher was not admitted"; finish; }
  PUBS+=("${PUB[$role]}")
done

dvrs() { # dvrs <internal name>: "hash|status|segments" per recording, oldest first
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash, a.status, (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash)
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr'
      AND a.stream_internal_name IN ('$1', 'live+$1') ORDER BY a.created_at"
}
# source_tracks <internal name>: the ingest edge's tracks of the stream that no
# process derived, as "<type> <codec>", from Mist's own health report; prints
# nothing when the stream is not active. Video carries a width, audio a channel
# count, and Mist's RTMP input writes FLV data tags to a JSON metadata track.
source_tracks() {
  local response
  response=$(mist_api edge '{"active_streams":{"longform":true,"fields":["health"]}}') || return
  jq -r --arg prefix "live+$1" '.active_streams // {} | to_entries[] | select(.key | startswith($prefix))
      | "active", (.value.health // {} | to_entries[] | .value
        | select(type=="object" and (.codec // "") != "" and (.source // "") == "")
        | (if (.width // 0) > 0 then "video" elif (.channels // 0) > 0 then "audio" elif .codec == "JSON" then "meta" else "other" end) + " " + .codec)' \
    <<<"$response" 2>/dev/null || :
}
holds_metadata_track() { grep -q '^meta JSON$' <<<"$(source_tracks "$1")"; }
# online_without_av <internal name>: the stream is active, its metadata track
# is there and it holds no source audio or video.
online_without_av() {
  local tracks
  tracks=$(source_tracks "$1")
  echo "    ${1:0:8} source tracks: $(tr '\n' ' ' <<<"${tracks:-<not active>}")"
  grep -qx active <<<"$tracks" && grep -q '^meta JSON$' <<<"$tracks" && ! grep -Eq '^(video|audio) ' <<<"$tracks"
}

both_recording() { grep -Eq '\|recording\|[1-9]' <<<"$(dvrs "${INTERNAL[resume]}")" && grep -Eq '\|recording\|[1-9]' <<<"$(dvrs "${INTERNAL[ends]}")"; }
eventually 120 "setup: both streams' recordings hold a segment" both_recording || finish
# 1 on the stack, where the edge's Mist API is readable.
MIST_READABLE=0
[ "${STACK_TARGET:-stack}" = stack ] && MIST_READABLE=1
if [ "$MIST_READABLE" = 1 ]; then
  for role in resume ends; do
    eventually 30 "setup: the $role stream holds a JSON metadata track" holds_metadata_track "${INTERNAL[$role]}" || finish
  done
fi
# Helmsman counts a recording's segments on its 30 s progress tick; a writer
# that ends before it counted one is recreated, not held.
sleep 40
FIRST_RESUME=$(dvrs "${INTERNAL[resume]}" | head -1 | cut -d'|' -f1)
FIRST_ENDS=$(dvrs "${INTERNAL[ends]}" | head -1 | cut -d'|' -f1)

log "both publishers stop their audio and video; their data tags go on"
kill -USR1 "${PUB[resume]}" "${PUB[ends]}"
PAUSED_AT=$(date +%s)
# Mist erases a track after 50 s unfed; Helmsman checks its writers every 5 s,
# and the writers ended with the erase.
if [ "$MIST_READABLE" = 1 ]; then
  for role in resume ends; do
    eventually 90 "setup: the $role stream stays active without source audio or video" online_without_av "${INTERNAL[$role]}" || finish
  done
  sleep 15
  for role in resume ends; do
    what="setup: the $role stream is still active without source audio or video"
    if online_without_av "${INTERNAL[$role]}"; then pass "$what"; else fail "$what"; finish; fi
  done
  log "the edge's Helmsman restarts while both recordings have no writer"
  if helmsman_ctl restart "$STACK_EDGE_A_SERVICE"; then pass "setup: the edge's Helmsman restarted during the hold"; else fail "setup: the edge's Helmsman restarted during the hold"; finish; fi
  sleep 20
else
  log "staging has no Mist login: the metadata track and the buffer online without source audio or video are not verified here"
  sleep 75
fi
log "the resume publisher sends audio and video again, $(($(date +%s) - PAUSED_AT))s into the pause"
kill -USR2 "${PUB[resume]}"
RESUMED_AT=$(date +%s)

after_resume() { # after_resume: segments of the first recording written after the resume
  pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.dvr_segments WHERE artifact_hash='$FIRST_RESUME' AND created_at > to_timestamp($RESUMED_AT)"
}
# Ends at 3 segments after the resume, or at once on a second recording.
continued_or_replaced() { [ "$(after_resume)" -ge 3 ] || [ "$(dvrs "${INTERNAL[resume]}" | grep -c .)" -gt 1 ]; }
eventually 120 "outcome: the resumed media reaches a recording" continued_or_replaced
for role in resume ends; do
  rows=$(dvrs "${INTERNAL[$role]}")
  echo "    $role recordings: $(tr '\n' ' ' <<<"$rows")"
  check "outcome: the $role stream has one recording" [ "$(grep -c . <<<"$rows")" = 1 ]
  check "outcome: no $role recording failed" bash -c "! grep -q '|failed|' <<<\"\$1\"" _ "$rows"
done
check "outcome: the paused recording records the media that follows the pause" [ "$(after_resume)" -ge 3 ]

stop_publisher "${PUB[resume]}" || fail "the resume publisher did not stop"
stop_publisher "${PUB[ends]}" || fail "the ends publisher did not stop"
settled() { # settled <hash>: the recording reached a completed state
  grep -Eq '^completed' <<<"$(pg "$FOGHORN_A_DB" "SELECT status FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1'")"
}
eventually 300 "outcome: the resumed recording completes" settled "$FIRST_RESUME"
eventually 300 "outcome: the recording whose publisher never resumed completes" settled "$FIRST_ENDS"
for role in resume ends; do
  check "outcome: the $role stream still has one recording and none failed" bash -c \
    '[ "$(grep -c . <<<"$1")" = 1 ] && ! grep -q "|failed|" <<<"$1"' _ "$(dvrs "${INTERNAL[$role]}")"
done

# A pause leaves one gap in the segment ledger. Check both ends against the
# publisher's clock before identifying the affected chapter to the sweep.
paused_chapter() {
  local row
  row=$(pg "$FOGHORN_A_DB" "WITH spans AS (
      SELECT lag(s.media_end_ms) OVER (ORDER BY s.media_start_ms) AS stopped, s.media_start_ms AS resumed
      FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash=s.artifact_hash
      WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_hash='$FIRST_RESUME'
    ), gaps AS (SELECT * FROM spans WHERE resumed - stopped > 1000)
    SELECT c.chapter_id, c.playback_artifact_hash, coalesce(c.actual_media_start_ms,c.start_ms)/1000
    FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash=c.artifact_hash
    JOIN gaps g ON c.start_ms <= g.stopped AND c.end_ms > g.resumed
    WHERE a.tenant_id='$STACK_TENANT_ID' AND c.artifact_hash='$FIRST_RESUME'
      AND c.has_gaps AND c.state IN ('finalized','frozen','reclaimed')
      AND (SELECT count(*) FROM gaps)=1
      AND abs(g.stopped - $((PAUSED_AT * 1000))) <= 5000
      AND abs(g.resumed - $((RESUMED_AT * 1000))) <= 5000") || return 1
  [[ "$row" != *$'\n'* ]] || return 2
  IFS='|' read -r CHAPTER PLAYBACK_HASH START <<<"$row"
  [[ "$CHAPTER" =~ ^[[:xdigit:]-]{12,}$ && "$PLAYBACK_HASH" =~ ^[[:alnum:]]+$ && "$START" =~ ^[0-9]+$ ]]
}

# The publisher has a two-second GOP and thumbnail cues are two seconds apart.
# Include one second for rounding. Other holes in this same chapter still fail.
cue_time() {
  printf '(%s)[.][0-9]s' "$(seq -s '|' "$(($1 - 5))" "$(($1 + 5))")"
}
eventually 300 "outcome: the chapter has exactly the publisher's pause in its ledger" paused_chapter || finish
sweep_allow dvr "dvr $FIRST_RESUME" "^chapter ${CHAPTER:0:12} .* has gaps$" "the encoder stopped sending audio and video"
sweep_allow artifacts "chapter $PLAYBACK_HASH" \
  "^[0-9]+[.][0-9]s hole between cues at $(cue_time "$((PAUSED_AT - START))") and $(cue_time "$((RESUMED_AT - START))") " \
  "the encoder sent no pictures during the measured pause"
finish
