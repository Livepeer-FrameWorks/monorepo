#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# A record:true stream (created with the WINDOW_SIZED default, then saved with
# CHAPTER_SECONDS fixed chapters through the public API, so the chapter length
# never depends on the tenant's plan window), pushed past one whole chapter and
# stopped: a chapter of exactly that interval closes at its boundary while the
# push runs, the stop closes a shorter tail, chapters finalize faster than real
# time, freeze with an accepted .dtsh, keep their id across the stop, announce
# recording.ready with the chapter's playback id, and replay through every
# replica of both cells.
# Catches: F9 (default not replayable), R1 (two inputs -> Mist crash), R2 (DTSH
# upload truncated, chapters never freeze), R4 (finalize pinned at 1x), N16
# (recording.ready at stop without a playback id; chapter id changed at stop),
# N8 (cross-cell chapter replay refused on non-leaders), the origin edge's relay
# fetching a fresh chapter's .dtsh from itself until its fetch deadline, a
# stalled publisher's session recorded afresh after Mist's buffer ended it (a
# failed recording on every such stop), and, on the stack only, a recording its
# edge lost mid-capture re-stopped forever because the edge's "no writer"
# answer was refused as a previous source writer's report, and a writer on
# another node whose pull of the stream was evaluated as a viewer.
. "$(dirname "$0")/../lib.sh"

CHAPTER=${CHAPTER_SECONDS:-120}
# The stop closes a tail this long after the first whole chapter: longer than
# the chapter sweeper's 60 s tick, so the whole chapter's boundary closes it
# before the stop does.
TAIL=90
# Each chapter holds the segments that start inside it, so its media span is
# within one segment of its interval (dvrpolicy.LongestSegmentDurationSeconds).
SEGMENT_SLACK=24
# Finalize runs unconstrained (R4): well under real time for a CHAPTER-long chapter.
FINALIZE_BOUND=${STACK_FINALIZE_BOUND_SECONDS:-$((CHAPTER / 2 + 90))}
# A playable chapter (DVRChapter.playableNow): finalized, frozen, or reclaimed,
# which the reclaim sweep makes a frozen chapter once its source segments are
# gone; playback uses the chapter artifact in all three.
PLAYABLE_CHAPTER='def playable: .state == "FINALIZED" or .state == "FROZEN" or .state == "RECLAIMED"; '

# boundary_closed_chapter <chapters json> <interval>: a playable chapter of the
# fixed interval that a later chapter follows, so its boundary closed it, and
# whose media spans the whole interval.
boundary_closed_chapter() {
  json_has "$1" "${PLAYABLE_CHAPTER}sort_by(.startMs) | .[0:-1] | any(playable and .mode == \"FIXED_INTERVAL\"
    and .intervalSeconds == $2 and (((.endMs - .startMs) / 1000) as \$s | \$s >= $2 - $SEGMENT_SLACK and \$s <= $2 + $SEGMENT_SLACK))"
}
# stop_closed_tail <chapters json> <interval>: the last chapter of the fixed
# interval is playable and shorter than the interval, so the stop closed it.
stop_closed_tail() {
  json_has "$1" "${PLAYABLE_CHAPTER}sort_by(.startMs) | length >= 2 and (last | playable and .mode == \"FIXED_INTERVAL\"
    and .intervalSeconds == $2 and ((.endMs - .startMs) / 1000) < $2)"
}
need ffmpeg jq curl python3 || finish
SINCE=$(date +%s)
LOG_SINCE=$(utc_now)
webhook_endpoint >/dev/null || fail "webhook endpoint at $RECEIVER_HOOK_URL"

S=$(create_stream "stack-recording-$(date +%s)" true)
SID=$(echo "$S" | jq -r '.id // empty')
UUID=$(echo "$S" | jq -r '.streamId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] || { fail "createStream: $S"; finish; }
check "record:true without settings defaults to WINDOW_SIZED" json_has "$S" '.dvrChapterMode == "WINDOW_SIZED"'
check "the stream saves ${CHAPTER}s fixed chapters" set_fixed_chapters "$SID" "$CHAPTER"
# Saving chapter settings publishes the stream's recording authority, which may
# refuse a connection while that is pending; publish_until_admitted retries.
# The publisher runs until this scenario stops it at STOP_AT.
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 854x480 15 $((2 * CHAPTER + 300))) || { fail "publisher was not admitted"; finish; }
PUB_START=$(date +%s)
trap 'kill "$PUB" 2>/dev/null' EXIT
# The first boundary at least 30 s after admission, so the recording runs
# before it; the chapter after it is whole, and the stop closes a TAIL-long one.
FULL_START=$(next_chapter_boundary "$CHAPTER" $((PUB_START + 30)))
STOP_AT=$((FULL_START + CHAPTER + TAIL))
echo "    whole chapter expected from $FULL_START; stop at $STOP_AT"
# A second recording whose publisher stops 5 s before its first chapter
# boundary: the writer outlives the publisher by Mist's resume window (about
# 15 s) and crosses the boundary with no media after it. The post-run sweep
# checks its chapters (scripts/stack/sweep.py, invariant "dvr"); staging left
# such a tail as an empty chapter FAILED_SOURCE_MISSING.
TAIL_S=$(create_stream "stack-recording-tail-$(date +%s)" true)
TAIL_SID=$(echo "$TAIL_S" | jq -r '.id // empty')
TAIL_KEY=$(echo "$TAIL_S" | jq -r '.streamKey // empty')
if [ -n "$TAIL_KEY" ] && set_fixed_chapters "$TAIL_SID" "$CHAPTER" &&
  TAIL_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$TAIL_KEY" 640x360 15 $((2 * CHAPTER + 300))); then
  TAIL_STOP=$(($(next_chapter_boundary "$CHAPTER" $(($(date +%s) + 30))) - 5))
  (
    sleep_until "$TAIL_STOP"
    kill "$TAIL_PUB" 2>/dev/null
  ) &
  TAIL_STOPPER=$!
  trap 'kill "$PUB" "$TAIL_PUB" "$TAIL_STOPPER" 2>/dev/null' EXIT
else
  fail "boundary-tail recording with ${CHAPTER}s fixed chapters"
fi

dvr_id() { pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID' ORDER BY created_at DESC LIMIT 1"; }
chapters() {
  local after="" next="" response page all='[]' count=0
  while :; do
    response=$(gql 'query($d:ID!,$a:String){dvrRecording(id:$d){chapters(page:{first:1,after:$a}){nodes{chapterId mode intervalSeconds state isCurrent playbackId segmentCount startMs endMs}pageInfo{hasNextPage endCursor}}}}' "$(jq -cn --arg d "$DVR" --arg a "$after" '{d:$d,a:(if $a=="" then null else $a end)}')")
    # A failed page names its response on stderr: an empty chapter list in the
    # log otherwise hides whether the API refused the query or found nothing.
    if ! echo "$response" | jq -e '.data.dvrRecording.chapters != null and ((.errors // []) | length)==0' >/dev/null 2>&1; then
      echo "    chapters(after=${after:-start}) failed: ${response:-no response}" | cut -c1-600 >&2
      return 1
    fi
    page=$(echo "$response" | jq -c '.data.dvrRecording.chapters.nodes')
    all=$(jq -cn --argjson old "$all" --argjson page "$page" '$old+$page')
    [ "$(echo "$response" | jq -r '.data.dvrRecording.chapters.pageInfo.hasNextPage')" = true ] || break
    next=$(echo "$response" | jq -r '.data.dvrRecording.chapters.pageInfo.endCursor // empty')
    if [ -z "$next" ] || [ "$next" = "$after" ]; then
      echo "    chapters(after=${after:-start}) failed: hasNextPage without a new endCursor" >&2
      return 1
    fi
    after=$next; count=$((count+1)); [ "$count" -lt 1000 ] || { echo "    chapters: more than 1000 pages" >&2; return 1; }
  done
  echo "$all"
}

has_dvr() { DVR=$(dvr_id); [ -n "$DVR" ]; }
eventually 60 "recording started automatically" has_dvr
eventually 60 "recording.started webhook" saw_event "$SINCE" recording.started
stream_recording_catalog() {
  local result
  result=$(gql 'query($s:ID!){stream(id:$s){recordings(page:{first:1}){nodes{id hash status}totalCount}}}' "$(jq -cn --arg s "$SID" '{s:$s}')")
  echo "$result" | jq -e --arg id "$DVR" '.data.stream.recordings.nodes | any(.id==$id and .hash!="" and .status!="registry" and .status!="unknown")' >/dev/null
}
eventually 60 "Stream.recordings returns the recording catalog without a metrics join" stream_recording_catalog


log "open chapter while live"
open_chapter() { OPEN_ID=$(chapters | jq -r '[.[] | select(.state=="OPEN")][0].chapterId // empty'); [ -n "$OPEN_ID" ]; }
eventually 60 "an OPEN chapter exists while live" open_chapter
FIRST_ID=$OPEN_ID
echo "    first open chapter: $FIRST_ID"

# The whole chapter's boundary closes it while the push still runs. Until it
# finalizes a chapter reports its scheduled start, after that its first media.
whole_chapter_closed_live() {
  kill -0 "$PUB" 2>/dev/null || return 1
  json_has "$(chapters)" "any(.startMs >= $((FULL_START * 1000)) and .startMs < $(((FULL_START + SEGMENT_SLACK) * 1000)) and .state != \"OPEN\")"
}
eventually $((STOP_AT - $(date +%s) - 5)) "the ${CHAPTER}s chapter from $FULL_START closes at its boundary while the push runs" whole_chapter_closed_live

log "stop at $STOP_AT"
sleep_until "$STOP_AT"
stop_publisher "$PUB" || fail "publisher did not stop"
STOPPED=$(date +%s)
PUSH=$((STOPPED - PUB_START))
eventually 60 "recording.stopped webhook" saw_event "$SINCE" recording.stopped
# Before any chapter finalizes, recording.ready must not have fired for this
# recording. The tail recording above stops earlier and announces its own.
if chapters | jq -e 'all(.state != "FINALIZED" and .state != "FROZEN")' >/dev/null; then
  no_early_ready() { ! saw_event "$SINCE" recording.ready "tostring | contains(\"$UUID\")"; }
  check "no recording.ready while chapters are still finalizing" no_early_ready
fi

# While a chapter is FINALIZING nothing of it is stored, so /play answers the
# retryable 503 on every replica: never a 500, and never a redirect to the node
# still writing the file. A 307 counts only once the chapter has finalized.
FINALIZING_PLAY_PROBES=0
FINALIZING_PLAY_BAD=""
probe_finalizing_play() {
  local pb base code state
  for pb in $(echo "$1" | jq -r '.[] | select(.state=="FINALIZING" and (.playbackId // "") != "") | .playbackId'); do
    for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
      code=$(play_status "$base" "$pb")
      FINALIZING_PLAY_PROBES=$((FINALIZING_PLAY_PROBES + 1))
      [ "$code" = 503 ] && continue
      state=$(chapters | jq -r --arg pb "$pb" '.[] | select(.playbackId==$pb) | .state')
      if [ "$code" = 307 ] && { [ "$state" = FINALIZED ] || [ "$state" = FROZEN ]; }; then
        continue
      fi
      FINALIZING_PLAY_BAD="$FINALIZING_PLAY_BAD $base:$pb:$code:$state"
    done
  done
}
all_final() {
  local c
  c=$(chapters)
  echo "    chapters: $(echo "$c" | jq -c 'map({id:.chapterId[0:8],state,segs:.segmentCount})')"
  probe_finalizing_play "$c"
  echo "$c" | jq -e 'length > 0 and all(.state == "FINALIZED" or .state == "FROZEN")' >/dev/null
}
eventually "$FINALIZE_BOUND" "every chapter FINALIZED within ${FINALIZE_BOUND}s of the stop" all_final
echo "    finalized after $(($(date +%s) - STOPPED))s; /play probes of FINALIZING chapters: $FINALIZING_PLAY_PROBES"
check "/play of a FINALIZING chapter answers 503 on every replica (bad:${FINALIZING_PLAY_BAD:- none})" [ -z "$FINALIZING_PLAY_BAD" ]
C=$(chapters)
check "the first chapter kept its id across the stop ($FIRST_ID)" json_has "$C" "any(.chapterId == \"$FIRST_ID\")"
FIRST_PB=$(echo "$C" | jq -r --arg id "$FIRST_ID" '.[] | select(.chapterId==$id) | .playbackId // empty')
check "the finalized chapter has a playback id" [ -n "$FIRST_PB" ]

log "freeze: .dtsh accepted, chapter frozen"
frozen() {
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT c.frozen_at IS NOT NULL, COALESCE(a.dtsh_synced,false), COALESCE(a.sync_status,'')
    FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
    WHERE c.chapter_id='$FIRST_ID' AND a.tenant_id='$STACK_TENANT_ID'")
  echo "    frozen|dtsh_synced|sync: $row"
  [ "$row" = "t|t|synced" ]
}
eventually 300 "first chapter frozen with its .dtsh synced" frozen
# The chapter's origin edge builds its .dtsh from its own canonical file. A
# resolve that names the edge itself as the chapter's peer-relay origin makes
# its relay fetch the sidecar from itself and stall to its fetch deadline.
no_self_sidecar_fetch() { log_absent "$LOG_SINCE" "relay dtsh fetch failed.*//$EDGE_A_HOST/internal/artifact/" edge; }
check "the origin edge never fetched a chapter .dtsh from its own relay" no_self_sidecar_fetch

chapter_thumbnails() {
  local hash published code
  hash=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(c.playback_artifact_hash,'') FROM foghorn.dvr_chapters c
    JOIN foghorn.artifacts source ON source.artifact_hash=c.artifact_hash
    WHERE c.chapter_id='$FIRST_ID' AND source.tenant_id='$STACK_TENANT_ID'")
  [ -n "$hash" ] || return 1
  published=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(has_thumbnails,false) FROM foghorn.artifacts
    WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$hash'")
  [ "$published" = t ] || { echo "    chapter $FIRST_ID thumbnails not published"; return 1; }
  code=$(curl -s -m 10 -o /dev/null -w '%{http_code}' "$CHANDLER_URL/assets/$hash/poster.jpg")
  echo "    chapter poster: HTTP $code"
  [ "$code" = 200 ]
}
eventually 240 "chapter thumbnails are accepted and Chandler serves the poster" chapter_thumbnails

log "recording.ready carries a chapter"
# recording.ready names the chapter that finalized first. That is the first
# chapter unless it is far longer than the next one, as with a long window.
CHAPTER_PBS=$(chapters | jq -c '[.[].playbackId // empty]')
eventually 60 "recording.ready with a chapter's playback id" saw_event "$SINCE" recording.ready \
  ".artifact.playbackId as \$p | $CHAPTER_PBS | any(. == \$p)"
ready_count=$(webhook_events "$SINCE" | awk -v s="$UUID" '$1=="recording.ready" && $3=="valid" && index($0, s) {print $2}' | sort -u | wc -l | tr -d ' ')
check "exactly one recording.ready event for this recording (got $ready_count)" [ "$ready_count" = 1 ]
for chapter in $(echo "$C" | jq -r '.[].chapterId'); do
  eventually 60 "recording.chapter_ready for $chapter" saw_event "$SINCE" recording.chapter_ready ".chapterId == \"$chapter\""
done
recording_capture_times() {
  gql 'query($d:ID!){dvrRecording(id:$d){id startedAt endedAt}}' "$(jq -cn --arg d "$DVR" '{d:$d}')" | jq -e '.data.dvrRecording | .startedAt != null and .endedAt != null and .endedAt >= .startedAt' >/dev/null
}
eventually 90 "the recording catalog projects its capture lifetime" recording_capture_times


log "replay"
[ -n "$FIRST_PB" ] && every_replica "chapter replays" "$FIRST_PB" media_at

# Every finalized chapter holds its whole interval: a finalize fed faster than
# its recorder used to lose the chapter's start to buffer eviction (N25).
log "chapters at full length"
while IFS=' ' read -r cid cpb clen; do
  [ -n "$cpb" ] || { fail "chapter $cid has no playback id"; continue; }
  chapter_full() { full_length "$1" "$2" "$clen"; }
  echo "    chapter ${cid:0:8}: expected ${clen}s"
  every_replica "chapter ${cid:0:8} replays its full ${clen}s" "$cpb" chapter_full
done < <(chapters | jq -r "$PLAYABLE_CHAPTER"'.[] | select(playable) | "\(.chapterId) \(.playbackId // "") \(((.endMs - .startMs) / 1000) | floor)"')
C=$(chapters)
F=$FAIL
check "a whole ${CHAPTER}s fixed chapter closed at its boundary before the stop" boundary_closed_chapter "$C" "$CHAPTER"
check "the stop closed a fixed chapter shorter than ${CHAPTER}s" stop_closed_tail "$C" "$CHAPTER"
# The chapters hold the whole ${PUSH}s push back to back: a segment that reached
# the ledger after its chapter was dispatched, or after the stop claimed the
# recording, is in no chapter.
echo "    chapter spans: $(echo "$C" | jq -c 'sort_by(.startMs) | map((.endMs - .startMs) / 1000)')"
check "the chapters hold the whole ${PUSH}s push without a hole" json_has "$C" \
  "${PLAYABLE_CHAPTER}sort_by(.startMs) | all(.[]; playable)
   and (map(.endMs - .startMs) | add) >= $(((PUSH - 2) * 1000))
   and ([range(1; length) as \$i | (.[\$i].startMs - .[\$i - 1].endMs) | fabs <= 1000] | all)"
if [ "$FAIL" -gt "$F" ]; then
  echo "    chapters (id, state, startMs, endMs, gap after the previous chapter's end in ms):"
  echo "$C" | jq -r 'sort_by(.startMs) | . as $c | range(0; length) as $i | $c[$i]
    | "      \(.chapterId[0:8]) \(.state) \(.startMs) \(.endMs) \(if $i == 0 then "-" else (.startMs - $c[$i - 1].endMs) end)"'
  echo "    segment ledger (offset from the first media ms, duration, status, recorded at):"
  pg "$FOGHORN_A_DB" "SELECT s.segment_name, s.media_start_ms - (EXTRACT(EPOCH FROM a.started_at) * 1000)::bigint, s.duration_ms, s.status, s.created_at
    FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
    WHERE s.artifact_hash = (SELECT artifact_hash FROM foghorn.dvr_chapters WHERE chapter_id = '$FIRST_ID') AND a.tenant_id = '$STACK_TENANT_ID'
    ORDER BY s.media_start_ms" | sed 's/^/      /'
fi

# Publishers that stall with their connection open: Mist's buffer reaches its
# input timeout, ends the recording, and closes the publisher about 2 s later.
# Helmsman reports the stopped recording on its 5 s push check, so for about
# half the streams the report reaches Foghorn while the session still looks
# live; several streams stall at once so the race is hit. No session may be
# recorded afresh on its gone source (staging rc11: a failed recording 30 s
# after such a stop).
STALLS=4
log "$STALLS stalled publishers end their streams without a failed recording"
STALL_INTERNALS=()
STALL_PUBS=()
trap 'kill "$PUB" 2>/dev/null; for p in "${STALL_PUBS[@]}"; do kill -CONT "$p" 2>/dev/null; kill "$p" 2>/dev/null; done' EXIT
for i in $(seq 1 "$STALLS"); do
  SN=$(create_stream "stack-recording-stall-$i-$(date +%s)" true)
  KN=$(echo "$SN" | jq -r '.streamKey // empty')
  [ -n "$KN" ] || { fail "createStream: $SN"; finish; }
  STALL_INTERNALS+=("$(internal_name_of_key "$KN")")
  if ! STALL_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KN" 854x480 15 600); then
    fail "stalled publisher $i was not admitted"
    finish
  fi
  STALL_PUBS+=("$STALL_PUB")
done
stall_dvrs() { # stall_dvrs <internal name>: "status|segments" per recording, oldest first
  pg "$FOGHORN_A_DB" "SELECT a.status, (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash)
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr'
      AND a.stream_internal_name IN ('$1', 'live+$1') ORDER BY a.created_at"
}
stalls_recording() {
  local n
  for n in "${STALL_INTERNALS[@]}"; do stall_dvrs "$n" | grep -Eq '^recording\|[1-9]' || return 1; done
}
eventually 120 "every stalled stream's recording holds a segment" stalls_recording
# Helmsman counts a recording's segments on its 30 s progress tick, and a writer
# that vanishes before it counted one is recreated rather than reported stopped.
sleep 40
for p in "${STALL_PUBS[@]}"; do kill -STOP "$p"; done
stalls_closed() {
  local n open
  for n in "${STALL_INTERNALS[@]}"; do
    open=$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_internal_name IN ('$n', 'live+$n') AND ended_at IS NULL")
    [ "$open" = 0 ] || return 1
  done
}
eventually 120 "Mist ends every stalled publisher's session" stalls_closed
# A fresh recording on a gone source fails once Helmsman's push retries run out.
sleep 75
STALL_BAD=""
for n in "${STALL_INTERNALS[@]}"; do
  rows=$(stall_dvrs "$n" | tr '\n' ' ')
  echo "    recordings of ${n:0:8}: $rows"
  [ "$(stall_dvrs "$n" | wc -l | tr -d ' ')" = 1 ] && ! stall_dvrs "$n" | grep -q '^failed|' || STALL_BAD="$STALL_BAD ${n:0:8}"
done
check "ending a stalled publisher started no second recording and left no failed one (bad:${STALL_BAD:- none})" [ -z "$STALL_BAD" ]
for p in "${STALL_PUBS[@]}"; do
  kill -CONT "$p" 2>/dev/null
  kill "$p" 2>/dev/null
done

# A recording whose edge loses it mid-capture: Helmsman is down while its writer
# dies and the recording's files go, so the restarted Helmsman holds no job and
# no layout for it. Each stop Foghorn sends then reaches a node that runs no
# writer for the recording; that answer must settle the recording from the
# segment ledger and clear the stop obligation (staging: the answer was refused
# as a previous source writer's report and the stop re-sent every 20 s for
# hours).
log "an edge that loses a recording mid-capture settles it"
if [ "${STACK_TARGET:-stack}" = staging ]; then
  echo "    skipped on staging: the fault stops an edge's Helmsman and removes its recording files"
  finish
fi
STORE=${STACK_EDGE_STORAGE_DIR:-/data/storage}
LOST_PUB=""
LOST_EDGE=""
HELMSMAN_DOWN=0
trap 'kill "$PUB" 2>/dev/null; [ -n "$LOST_PUB" ] && kill "$LOST_PUB" 2>/dev/null; [ "$HELMSMAN_DOWN" = 1 ] && stack_exec "$LOST_EDGE" /command/s6-svc -u /run/service/helmsman' EXIT
SL=$(create_stream "stack-recording-lost-$(date +%s)" true)
KL=$(echo "$SL" | jq -r '.streamKey // empty')
LOST_UUID=$(echo "$SL" | jq -r '.streamId // empty')
[ -n "$KL" ] && [ -n "$LOST_UUID" ] || { fail "createStream: $SL"; finish; }
LOST_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KL" 640x360 15 600) || { fail "lost-recording publisher was not admitted"; finish; }
lost_row() { # "hash|status|stop obligation|uploaded segments|recording node" of the stream's newest recording
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash || '|' || COALESCE(a.status,'') || '|' || COALESCE(a.dvr_start_dispatch->>'state','') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash AND s.status = 'uploaded') || '|' ||
      COALESCE(a.dvr_start_dispatch->>'node_id','')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$LOST_UUID'
    ORDER BY a.created_at DESC LIMIT 1"
}
lost_uploading() { LOST=$(lost_row); [[ "$LOST" =~ ^[a-z0-9]+\|recording\|[^|]*\|[1-9][0-9]*\| ]]; }
eventually 120 "the lost recording uploads a segment" lost_uploading || finish
LOST_HASH=${LOST%%|*}
LOST_NODE=${LOST##*|}
for svc in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  [ "$(stack_exec "$svc" printenv NODE_ID 2>/dev/null)" = "$LOST_NODE" ] && LOST_EDGE=$svc
done
[ -n "$LOST_EDGE" ] || { fail "no edge service runs recording node $LOST_NODE"; finish; }
echo "    recording $LOST_HASH on $LOST_EDGE ($LOST_NODE)"
# A writer on another node pulls the stream with its own source credential, so
# the ingest edge admits that pull as the writer's, not as a viewer.
if [ "$LOST_EDGE" != "$STACK_EDGE_A_SERVICE" ]; then
  LOST_INTERNAL=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(stream_internal_name,'') FROM foghorn.artifacts WHERE artifact_hash='$LOST_HASH'")
  writer_pull_admitted() {
    [ -n "$LOST_INTERNAL" ] && [ -n "$(log_json "$LOG_SINCE" "select(.msg == \"Admitting DTSC connection as accepted origin pull\" and .dest_node == \"$LOST_NODE\" and ((.internal_name // \"\") | contains(\"$LOST_INTERNAL\")))" "${FOGHORN_SERVICES[@]}")" ]
  }
  check "the ingest edge admitted the writer's pull of $LOST_INTERNAL as that pull" writer_pull_admitted
fi
FAULT_AT=$(utc_now)
HELMSMAN_DOWN=1
stack_exec "$LOST_EDGE" /command/s6-svc -wd -T 30000 -d /run/service/helmsman || { fail "stop Helmsman on $LOST_EDGE"; finish; }
kill "$LOST_PUB" 2>/dev/null
LOST_PUB=""
# The writer is the Mist output whose push target names the recording; Mist
# does not restart a push Helmsman started, and Helmsman is down. The shell
# itself names the hash in its own command line, so it skips its own pid.
stack_exec "$LOST_EDGE" sh -c "for p in /proc/[0-9]*; do [ \"\${p#/proc/}\" = \"\$\$\" ] && continue; tr '\\0' ' ' <\"\$p/cmdline\" 2>/dev/null | grep -q '$LOST_HASH' && kill -9 \"\${p#/proc/}\"; done; rm -rf $STORE/dvr/*/$LOST_HASH" ||
  { fail "kill the writer and remove recording $LOST_HASH on $LOST_EDGE"; finish; }
check "no file of recording $LOST_HASH is left on $LOST_EDGE" stack_exec "$LOST_EDGE" sh -c "! ls -d $STORE/dvr/*/$LOST_HASH >/dev/null 2>&1"
stack_exec "$LOST_EDGE" /command/s6-svc -u /run/service/helmsman || { fail "start Helmsman on $LOST_EDGE"; finish; }
HELMSMAN_DOWN=0
# Foghorn's recovery drain re-sends an owed stop once it is two minutes old, on a one-minute scan.
lost_settled() {
  LOST=$(lost_row)
  echo "    recording|status|obligation|uploaded|node: $LOST"
  [[ "$LOST" =~ ^[a-z0-9]+\|(completed|completed_partial|failed)\|\| ]]
}
eventually 360 "the lost recording reaches a terminal state with no stop obligation" lost_settled
SETTLED_AT=$(utc_now)
# A recording that held uploaded segments keeps them: it finalizes from the ledger.
finalized_from_ledger() { [[ "$LOST" =~ \|completed(_partial)?\|\|[1-9] ]]; }
check "the lost recording finalized from its uploaded segments ($LOST)" finalized_from_ledger
fenced_reports() { log_json "$FAULT_AT" "select(.dvr_hash == \"$LOST_HASH\" and .msg == \"FinalizeDVR failed\")" "${FOGHORN_SERVICES[@]}"; }
no_fenced_reports() { [ -z "$(fenced_reports)" ]; }
check "Foghorn refused no stop report of the lost recording ($(fenced_reports | wc -l | tr -d ' ') refused)" no_fenced_reports
# Past one more drain scan no stop of the settled recording reaches the edge.
sleep 70
stops_after_settle() { log_json "$SETTLED_AT" "select(.dvr_hash == \"$LOST_HASH\" and .msg == \"Stopping DVR recording\")" "$LOST_EDGE"; }
no_stops_after_settle() { [ -z "$(stops_after_settle)" ]; }
check "no stop of the settled recording reached $LOST_EDGE ($(stops_after_settle | wc -l | tr -d ' ') stops)" no_stops_after_settle
finish
