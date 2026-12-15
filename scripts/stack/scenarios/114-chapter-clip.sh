#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge commodore edge foghorn livepeer
# A clip of a stopped recording, cut from its finalized chapter: the stream
# records fixed chapters, stops inside one, and once that chapter is frozen
# with its .dtsh a clip of a range inside it is requested by wall-clock time.
# Foghorn must source it from the chapter, and the clip must finish and
# replay at the requested length through every replica of both cells.
# Catches: prod, every clip of a finalized chapter failed. The chapter MKV
# carried the time of its finalize as its wall clock instead of the
# recording's, so Mist placed every unix-time cut of it outside the chapter
# and answered the clip's source probe 404 ("Playback start past end of
# non-live source"). A cut of a VoD also claimed the whole file's length, so
# its download ended short. Chapters finalized that way are still served, so
# the clip must be cut by media position from the chapter's recorded media
# start, never by the MKV's own wall clock.
. "$(dirname "$0")/../lib.sh"

CHAPTER=120
# The stop closes the chapter this long after its start.
RECORDED=70
# The clip starts this far into the chapter's first media and lasts CLIP seconds.
CLIP_OFFSET=20
CLIP=10
need ffmpeg jq curl python3 || finish
SINCE_LOG=$(utc_now)
PUB='' SID='' CID=''
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null || true
  [ -z "$CID" ] || gql 'mutation($id:ID!){deleteClip(id:$id){__typename}}' "$(jq -cn --arg id "$CID" '{id:$id}')" >/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

S=$(create_stream "stack-chapter-clip-$(date +%s)" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
set_fixed_chapters "$SID" "$CHAPTER" || { fail "the stream saves ${CHAPTER}s fixed chapters"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 600) || { fail "publisher was not admitted"; finish; }
PUB_START=$(date +%s)
CHAPTER_START=$(next_chapter_boundary "$CHAPTER" $((PUB_START + 30)))
STOP_AT=$((CHAPTER_START + RECORDED))
echo "    chapter from $CHAPTER_START; stop at $STOP_AT"

dvr_hash() {
  pg "$FOGHORN_A_DB" "SELECT artifact_hash FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID'
    AND artifact_type='dvr' AND stream_id='$UUID' ORDER BY created_at DESC LIMIT 1"
}
has_dvr() { DVR=$(dvr_hash); [ -n "$DVR" ]; }
eventually 60 "the stream records" has_dvr || finish

sleep_until "$STOP_AT"
stop_publisher "$PUB" || fail "publisher did not stop"
PUB=''

DVR_ID=$(pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND dvr_hash='$DVR'")
[ -n "$DVR_ID" ] || { fail "resolve the recording's id"; finish; }
# stopped_chapter: the chapter that starts at CHAPTER_START, which the stop closed.
stopped_chapter() {
  gql 'query($d:ID!){dvrRecording(id:$d){chapters(page:{first:50}){nodes{chapterId state playbackId startMs endMs lastFailureReason}}}}' \
    "$(jq -cn --arg d "$DVR_ID" '{d:$d}')" |
    jq -c --argjson lo $(((CHAPTER_START - 1) * 1000)) --argjson hi $(((CHAPTER_START + CHAPTER) * 1000)) \
      '[.data.dvrRecording.chapters.nodes[]? | select(.endMs > $lo and .startMs < $hi)] | max_by(.endMs - .startMs) // empty'
}
chapter_finalized() {
  C=$(stopped_chapter)
  echo "    chapter: $(jq -c '{id:.chapterId[0:8],state,startMs,endMs,lastFailureReason}' <<<"${C:-null}")"
  json_has "$C" '.state | startswith("FAILED")' && return 2
  json_has "$C" '.state == "FINALIZED" or .state == "FROZEN" or .state == "RECLAIMED"'
}
eventually 600 "the stopped chapter finalizes" chapter_finalized || finish
CHAPTER_ID=$(jq -r '.chapterId' <<<"$C")
START_MS=$(jq -r '.startMs | floor' <<<"$C")
END_MS=$(jq -r '.endMs | floor' <<<"$C")
CLIP_START=$(((START_MS + 999) / 1000 + CLIP_OFFSET))
[ $(((CLIP_START + CLIP) * 1000)) -le "$END_MS" ] ||
  { fail "chapter media [$START_MS,$END_MS) is too short for a ${CLIP}s clip ${CLIP_OFFSET}s into it"; finish; }

# The chapter is cut after its .dtsh is stored, as a chapter read later is.
frozen() {
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT c.frozen_at IS NOT NULL, COALESCE(a.dtsh_synced,false)
    FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
    WHERE c.chapter_id='$CHAPTER_ID' AND a.tenant_id='$STACK_TENANT_ID'")
  echo "    frozen|dtsh_synced: $row"
  [ "$row" = "t|t" ]
}
eventually 300 "the chapter is frozen with its .dtsh" frozen || finish

log "clip [$CLIP_START, $((CLIP_START + CLIP))) from chapter $CHAPTER_ID"
R=$(gql 'mutation($i:CreateClipInput!){createClip(input:$i){__typename ... on Clip{id clipHash playbackId status} ... on ValidationError{message}}}' \
  "$(jq -cn --arg s "$SID" --argjson start "$CLIP_START" --argjson stop $((CLIP_START + CLIP)) '{i:{streamId:$s,title:"stack chapter clip",mode:"ABSOLUTE",startUnix:$start,stopUnix:$stop}}')")
check "the clip request is accepted" json_has "$R" '.data.createClip.__typename == "Clip"' ||
  { echo "    createClip: $(jq -c '.data.createClip // .errors' <<<"$R")"; finish; }
CID=$(jq -r '.data.createClip.id' <<<"$R")
CHASH=$(jq -r '.data.createClip.clipHash' <<<"$R")
CPB=$(jq -r '.data.createClip.playbackId' <<<"$R")

chapter_source() {
  log_json "$SINCE_LOG" "select(.msg == \"Selected clip source dispatch\" and .clip_hash == \"$CHASH\") |
    select((.reason | startswith(\"SOURCE_KIND_CHAPTER\")) and .partial == false)" "${FOGHORN_SERVICES[@]}" | grep -q .
}
eventually 60 "Foghorn sources the whole clip from the chapter" chapter_source
# The job carries the chapter's recorded media start, from which Helmsman
# places the cut in the chapter's own timeline.
media_start_dispatched() {
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(j.source_params->>'source_chapter_media_start_ms','') = c.actual_media_start_ms::text
    FROM foghorn.processing_jobs j JOIN foghorn.dvr_chapters c ON c.chapter_id='$CHAPTER_ID'
    WHERE j.artifact_hash='$CHASH' AND j.tenant_id='$STACK_TENANT_ID' AND c.actual_media_start_ms IS NOT NULL
    ORDER BY j.created_at DESC LIMIT 1")
  echo "    job carries the chapter media start: ${row:-no job}"
  [ "$row" = "t" ]
}
eventually 60 "the clip job carries the chapter's recorded media start" media_start_dispatched

clip_done() {
  local node
  node=$(gql 'query($id:ID!){node(id:$id){... on Clip{status errorMessage}}}' "$(jq -cn --arg id "$CID" '{id:$id}')" | jq -c '.data.node // {}')
  echo "    clip: $node"
  case "$(jq -r '.status // "?"' <<<"$node")" in done | ready | READY | DONE) return 0 ;; failed | FAILED) return 2 ;; esac
  return 1
}
eventually 300 "the chapter clip reaches ready" clip_done
# Only lines that name this clip, its chapter or its recording count: other
# scenarios cut clips on the same edge meanwhile.
CHAPTER_HASH=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(playback_artifact_hash,'') FROM foghorn.dvr_chapters WHERE chapter_id='$CHAPTER_ID'")
CHAPTER_PB=$(jq -r '.playbackId // empty' <<<"$C")
OWN_IDS=$(printf '%s\n' "$CHASH" "$CPB" "$DVR" "$CHAPTER_HASH" "$CHAPTER_PB" | sed '/^$/d' | paste -sd'|' -)
no_past_end() {
  local out
  [ -n "$OWN_IDS" ] || return 1
  out=$(logs_since "$SINCE_LOG" edge) || return 1
  ! printf '%s\n' "$out" | grep -E 'Playback start past end of non-live source|Entire range is in the past' | grep -E "$OWN_IDS" >/dev/null
}
check "Mist placed the clip's cut inside the chapter" no_past_end

log "replay"
clip_length() { full_length "$1" "$2" "$CLIP" 2; }
every_replica "the chapter clip replays its ${CLIP}s" "$CPB" clip_length
finish
