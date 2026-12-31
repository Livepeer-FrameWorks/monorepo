#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, suspends a publisher and reads its process state in the stack runner
# tenant: qa
# concurrency: exclusive
# services: bridge commodore edge foghorn
# Suspend the entire encoder. No audio, video or metadata reaches the recorder
# for 40 seconds. A retained input must resume the original recording. An
# input that timed out must finish it once with the segments already recorded.
# Catches a second, empty recording started while the source is standing still.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked "publisher suspension requires the isolated stack"; finish; }

PUB=''
SID=''
cleanup() {
  if [ -n "$PUB" ]; then
    kill -CONT "$PUB" 2>/dev/null || true
    stop_publisher "$PUB" || true
  fi
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

# A left join keeps even a second recording that never got a single segment.
recording() {
  local rows
  rows=$(pg "$FOGHORN_A_DB" "SELECT a.artifact_hash, a.status, count(s.segment_name),
      count(s.segment_name) FILTER (WHERE s.status IN ('uploaded','deleted_local','reclaimed'))
    FROM foghorn.artifacts a LEFT JOIN foghorn.dvr_segments s ON s.artifact_hash = a.artifact_hash
    WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$UUID'
    GROUP BY a.artifact_hash, a.status") || return 1
  [ -n "$rows" ] || return 1
  echo "    recording|status|segments|stored: ${rows//$'\n'/ }" >&2
  [[ "$rows" != *$'\n'* ]] || return 2
  IFS='|' read -r HASH STATUS SEGMENTS STORED <<<"$rows"
  [ -n "$HASH" ] && [ "$HASH" = "${ORIGINAL:-$HASH}" ] || return 2
  case "$STATUS" in failed | completed_partial) return 2 ;; esac
  [[ "$SEGMENTS" =~ ^[0-9]+$ && "$STORED" =~ ^[0-9]+$ ]]
}

started() {
  recording || return $?
  [ "$STATUS" = recording ] && [ "$SEGMENTS" -ge 3 ]
}
paused() { grep -q '^State:[[:space:]]*T' "/proc/$PUB/status"; }

# A dead socket can surface only when the encoder attempts its next write.
resumed_or_ended() {
  recording || return $?
  if [ "$SEGMENTS" -ge "$((AT_RESUME + 3))" ]; then
    [ "$STATUS" = recording ] && kill -0 "$PUB" 2>/dev/null &&
      [ "$(open_generation "$FOGHORN_A_DB" "$INTERNAL")" = "$GENERATION" ]
    return
  fi
  ! kill -0 "$PUB" 2>/dev/null && [ "$STATUS" = completed ] &&
    ingest_sessions "$FOGHORN_A_DB" "$INTERNAL" |
      awk -F'|' -v id="$GENERATION" '$1 == id && $5 > 0 { ended=1 } END { exit !ended }'
}

complete() {
  recording || return $?
  [ "$STATUS" = completed ] && [ "$STORED" -ge "$BEFORE" ] && [ "$STORED" = "$SEGMENTS" ]
}

held_during_silence() {
  local lines
  lines=$(logs_since "$SINCE" "$STACK_EDGE_A_SERVICE") || return 2
  grep -F "$ORIGINAL" <<<"$lines" | grep -F 'DVR writer ended while the publisher sends no media' >/dev/null
}

exercise() {
  local S UUID KEY INTERNAL HASH STATUS SEGMENTS STORED ORIGINAL='' GENERATION BEFORE AT_RESUME SINCE WRITER
  log "40 seconds of encoder silence ($1)"
  S=$(create_stream "stack-dvr-silence-$(date +%s)" true)
  SID=$(jq -r '.id // empty' <<<"$S")
  UUID=$(jq -r '.streamId // empty' <<<"$S")
  KEY=$(jq -r '.streamKey // empty' <<<"$S")
  [ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "could not create the recording stream"; finish; }
  INTERNAL=$(internal_name_of "$UUID") || { fail "cannot resolve the stream name"; finish; }

  PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900) || { fail "publisher admission"; finish; }
  eventually 90 "one recording holds at least three segments" started || finish
  ORIGINAL=$HASH
  # Let Helmsman's 30 s writer progress tick observe the nonempty playlist.
  sleep 35
  started || { fail "the first recording must still be running before the pause"; finish; }
  GENERATION=$(open_generation "$FOGHORN_A_DB" "$INTERNAL")
  [ -n "$GENERATION" ] || { fail "no active ingest session before the pause"; finish; }
  BEFORE=$SEGMENTS

  kill -STOP "$PUB" || { fail "cannot suspend the publisher"; finish; }
  eventually 5 "the encoder is suspended" paused || finish
  if [ "$1" = writer-loss ]; then
    # Lose just this recording's writer while its connected source has stopped
    # advancing but Mist still lists its tracks. The stack input timeout is 12 s.
    SINCE=$(utc_now)
    sleep 2
    WRITER=$(mist_api "$STACK_EDGE_A_SERVICE" '{"push_list":true}' | jq -r --arg h "$ORIGINAL" \
      '[.push_list[]? | select(.[2:4] | map(tostring) | any(contains($h))) | .[0]] | if length == 1 then .[0] else empty end')
    [[ "$WRITER" =~ ^[1-9][0-9]*$ ]] || { fail "need exactly one writer of this recording"; finish; }
    mist_api "$STACK_EDGE_A_SERVICE" "$(jq -cn --argjson id "$WRITER" '{push_stop:$id}')" >/dev/null ||
      { fail "stop the recording writer during silence"; finish; }
    sleep 38
  else
    sleep 40
  fi
  paused || { fail "the encoder did not stay suspended for 40 seconds"; finish; }
  recording || { fail "the silence lost, failed or replaced the recording"; finish; }
  AT_RESUME=$SEGMENTS
  kill -CONT "$PUB" || { fail "cannot resume the publisher"; finish; }

  eventually 180 "the same recording gains three segments or finishes after input timeout" resumed_or_ended || finish
  if [ "$STATUS" = recording ]; then
    sweep_allow dvr "dvr $ORIGINAL" "has gaps" "the encoder was suspended for 40 seconds"
    stop_publisher "$PUB" || { fail "the resumed publisher did not stop"; finish; }
  fi
  PUB=''

  eventually 300 "the original recording completes with all its segments stored" complete || finish
  # A late writer reconciliation must not create another recording after completion.
  sleep 35
  check "the stream still has exactly one completed recording" complete
  if [ "$1" = writer-loss ]; then
    check "Helmsman holds the recording after losing its writer on a motionless source" held_during_silence
  fi
  cleanup
  SID=''
}

exercise timeout
exercise writer-loss
finish
