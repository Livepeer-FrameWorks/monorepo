#!/usr/bin/env bash
# stack-scenario: manual
# staging: disruptive, restarts edge A's Helmsman mid-job and rolls cell A's edge to the previous stable release and back through its release target, which ends as it was found
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn livepeer periscope privateer quartermaster
# Node lifecycle faults (slow and disruptive, so manual only):
#   1. Helmsman restarts with a processing job in flight: the job finishes or is
#      re-dispatched within minutes, never after the 30-min lease.
#   2. Edge auto-update to a newly staged release while a stream is live, from
#      the previous Mist release: the edge first runs the newest released Mist
#      older than its own build, restarted so that release creates the shared
#      memory pages, then rolls to its own build. Foghorn's node_components reaches
#      the target Helmsman and Mist versions, the update ends idle, the node
#      returns to normal mode (no leftover update fence), the stream keeps its
#      publisher, its ingest generation and its media through the Helmsman
#      restart and Mist reload, a viewer that joined before the update keeps
#      reading every segment and ends as one session with its time and bytes,
#      and a new publisher and a new viewer work on the rolled edge. A
#      recording started on the live stream before the update stays the
#      stream's one recording, under the same id, written by the same Mist
#      push on the stack, still recording and never failed; once the
#      publisher stops it completes, stores the publisher's live time less at
#      most one bounded gap, and its chapters replay that media through every
#      Foghorn replica. On the stack, a previous release that cannot be staged
#      is a failure.
# Measures: the largest gap in the recording's segment ledger across the
# rolling Mist update, and the live time the completed recording lacks.
# Catches: R3 (in-flight jobs orphaned until lease expiry), N3 (update fence
# never lifted, node excluded from later updates), WS3b (Mist API wedged after
# a rolling reload), a Mist build that cannot use the shared pages the
# previous release created (every new MistSession crashed on a statistics
# field the older page lacks, so publishes and viewers were refused until a
# full restart), a rolling update that ends or replaces a running recording's
# writer (a hole in the recording, a second recording, or a failed or
# completed_partial one), a writer on the new Mist build that misreads the
# track part records the previous release's buffer wrote (a recording that
# stores less media than was live or replays short). F12 (.internal leaked to
# the LAN resolver while Privateer restarts) needs systemd and resolved, so the
# privateer role's Molecule verify covers it (molecule/default/dns_restart.yml).
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

EDGE_SERVICE=${STACK_EDGE_A_SERVICE:-edge}
need ffmpeg jq curl || finish

log "1. Helmsman restart with a processing job in flight"
render_mp4 "$STACK_STATE_DIR/vod-restart.mp4" 854x480 15 60 || { fail "render VOD source"; finish; }
V=$(upload_vod "$STACK_STATE_DIR/vod-restart.mp4" "stack restart vod")
VID=$(echo "$V" | jq -r '.id // empty')
VHASH=$(echo "$V" | jq -r '.artifactHash // empty')
if [ -n "$VID" ]; then
  processing() {
    [ "$(pg "$FOGHORN_A_DB" "SELECT status FROM foghorn.processing_jobs WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$VHASH' ORDER BY created_at DESC LIMIT 1")" = processing ]
  }
  if eventually 120 "processing job running on the edge" processing; then
    if helmsman_ctl restart "$EDGE_SERVICE"; then
      pass "Helmsman restarted mid-job"
      # Later checks and scenarios publish through this edge, whose ingest
      # triggers Helmsman answers.
      helmsman_up() { stack_exec "$EDGE_SERVICE" curl -sf -m 3 -o /dev/null http://localhost:18007/health; }
      eventually 60 "Helmsman serves again after the restart" helmsman_up
      terminal() {
        local s
        s=$(vod_status "$VID")
        echo "    status: $s"
        [ "$s" = READY ] && return 0
        [ "$s" = FAILED ] && return 2
        return 1
      }
      eventually 300 "the job completes after the restart (not after the 30-min lease)" terminal
    else
      fail "Helmsman restart command failed"
    fi
  fi
else
  fail "upload: $V"
fi

log "2. edge auto-update while live, rolling Mist from the previous release"
# The stack stages each release itself, served from this runner over HTTP and
# published as cell A's release target in Quartermaster's catalog tables, which
# Foghorn's release reconciler reads. The previous release is the newest
# Mist older than the edge's own build among the platform releases up to the
# stable channel's (mist_release.py), read from the gitops repository the CLI
# reads by default (STACK_GITOPS_URL); the target is the edge's own image-baked
# Helmsman binary and Mist tree, packed as release artifacts under new version
# labels. On staging the edge rolls through its release target to the previous
# stable release and back to the release it was on (edge_release_staging.sh).
# No one restarts its Mist there, so the shared pages stay those of the newer
# release: only the stack proves the roll from an older release's pages.
# The release fixtures are scripts/stack/edge_release.sh; this scenario
# refuses to replace a release target the cluster already has.
: "${STACK_GITOPS_URL:=https://raw.githubusercontent.com/Livepeer-FrameWorks/gitops/main}"
SID="" PUB="" NEW_SID="" NEW_PUB="" VIEWER=""
# The recording the update runs under: its hash, its catalog id and, on the
# stack, the id of the Mist push that writes it (the writer process's PID).
DVR_HASH="" DVR_ID="" WRITER=""
# The ledger times each segment from the program date-time Mist writes into the
# recording's playlist, so a writer that keeps running leaves its segments back
# to back. Mist recovers its push list across a rolling reload and Helmsman
# adopts the live push after its own restart, so the update keeps the writer.
# A space between segments is then media the writer never received: 3 s allows
# a stall of one 2 s keyframe interval of the publisher plus 1 s of timestamp
# rounding. A writer the update ends loses the part of the segment it was
# writing, the wait for Helmsman's next 5 s push check (PushMonitorInterval)
# and the wait for a keyframe of the recreated push, usually well past 3 s; on
# the stack the writer's push id proves the same writer kept recording.
REC_GAP_BOUND_MS=3000
# Between the runner's clock at the publisher's stop and the end of the last
# media Mist stamped: the publisher's last 2 s keyframe interval and up to 3 s
# of ingest buffering.
REC_END_SLACK_MS=5000
# REC_STORED: the ledger statuses whose media storage holds.
REC_STORED="('uploaded', 'deleted_local', 'reclaimed')"
# rec_rows: "hash|status|error|recording node" of every recording of the
# update's stream, oldest first.
rec_rows() {
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash || '|' || COALESCE(a.status, '') || '|' || COALESCE(a.error_message, '') || '|' ||
      COALESCE(a.dvr_start_dispatch->>'node_id', '')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$STREAM_UUID'
    ORDER BY a.created_at"
}
# rec_segments: the FROM and WHERE of the recording's segment ledger rows (s).
rec_segments() {
  echo "foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
    WHERE a.tenant_id='$STACK_TENANT_ID' AND s.artifact_hash='$DVR_HASH'"
}
# rec_writer_push: the id of the one Mist push on the updating edge whose
# target is the recording's directory; empty unless exactly one is.
rec_writer_push() {
  mist_api "$EDGE_SERVICE" '{"push_list":true}' | jq -r --arg h "$DVR_HASH" \
    '[.push_list[]? | select(.[2:4] | map(tostring) | any(contains($h))) | .[0]] | if length == 1 then .[0] else empty end'
}
# rec_chapters: the recording's chapters as a JSON array.
rec_chapters() {
  gql 'query($d:ID!){dvrRecording(id:$d){chapters(page:{first:50}){nodes{chapterId state playbackId startMs endMs lastFailureReason}}}}' \
    "$(jq -cn --arg d "$DVR_ID" '{d:$d}')" | jq -c '.data.dvrRecording.chapters.nodes // empty'
}
# rec_status: the status of the stream's only recording when that is the one
# the update runs under, "none" without a recording, else "other".
rec_status() {
  local rows
  rows=$(rec_rows)
  echo "    recording|status|error|node: $(echo "$rows" | tr '\n' ' ')" >&2
  if [ -z "$rows" ]; then
    echo none
  elif [ "$(printf '%s\n' "$rows" | grep -c .)" = 1 ] && [[ "$rows" == "$DVR_HASH|"* ]]; then
    rows=${rows#"$DVR_HASH|"}
    echo "${rows%%|*}"
  else
    echo other
  fi
}
# rec_only <status>: the stream's only recording is the one the update runs
# under, in that status.
rec_only() { [ "$(rec_status)" = "$1" ]; }
update_cleanup() {
  [ -n "$VIEWER" ] && kill "$VIEWER" 2>/dev/null
  [ -n "$PUB" ] && kill "$PUB" 2>/dev/null
  [ -n "$NEW_PUB" ] && kill "$NEW_PUB" 2>/dev/null
  [ -n "$SID" ] && delete_stream "$SID"
  [ -n "$NEW_SID" ] && delete_stream "$NEW_SID"
  release_cleanup
}
trap 'rc=$?; update_cleanup || rc=1; exit "$rc"' EXIT
WANT_HELMSMAN="" WANT_MIST="" STAGED=0 PREV_MIST="" PREV_MIST_REVISION="" FROM_STATE=skipped
if [ "${STACK_TARGET:-stack}" = stack ]; then
  if need python3 sha256sum; then
    stage_ready=1
  else
    fail "the rolling update from the previous release did not run"
    stage_ready=0
  fi
elif release_begin; then
  stage_ready=1
else
  stage_ready=0
fi
EDGE_NODE=$RELEASE_NODE
components_at_target() {
  local got h m phase
  got=$(pg "$FOGHORN_A_DB" "SELECT component || '=' || COALESCE(current_version, '') FROM foghorn.node_components
      WHERE node_id='$EDGE_NODE' AND component IN ('helmsman', 'mist') ORDER BY component")
  phase=$(pg "$FOGHORN_A_DB" "SELECT phase || ' ' || COALESCE(target_release, '') || ' ' || COALESCE(last_error, '')
      FROM foghorn.node_update_state WHERE node_id='$EDGE_NODE'")
  echo "    $(echo "$got" | tr '\n' ' ')| phase: $phase"
  case "$phase" in failed*) return 2 ;; esac
  h=$(echo "$got" | sed -n 's/^helmsman=//p')
  m=$(echo "$got" | sed -n 's/^mist=//p')
  { [ -z "$WANT_HELMSMAN" ] || [ "$h" = "$WANT_HELMSMAN" ]; } && [ "$m" = "$WANT_MIST" ] && [ "${phase%% *}" = idle ]
}
if [ "$stage_ready" = 1 ] && [ "${STACK_TARGET:-stack}" = stack ]; then
  FROM_STATE=failed
  if release_has_target; then
    fail "$RELEASE_CLUSTER already has a release target; the rolling update did not run"
  elif ! release_stage_previous_mist "stack-$(date +%s)-previous"; then
    fail "stage an older Mist release than the edge's own build as the edge release target"
  else
    pass "edge release target staged (mist $WANT_MIST, released Mist $PREV_MIST)"
    if eventually 900 "node_components reports mist at $PREV_MIST and the update ends idle" components_at_target; then
      mist_pid() { stack_exec "$EDGE_SERVICE" pgrep -o -x MistController | tr -d '\r'; }
      P0=$(mist_pid)
      # s6 runs Mist's finish and run scripts, which remove /dev/shm/Mst*, so
      # the restarted controller creates every shared page in the previous
      # release's layout, as on an edge that has run that release since boot.
      if stack_exec "$EDGE_SERVICE" /command/s6-svc -r /run/service/mistserver; then
        previous_mist_serving() {
          local p v
          p=$(mist_pid)
          [ -n "$p" ] && [ "$p" != "$P0" ] || return 1
          # Root in the container lacks CAP_SYS_PTRACE, so only the
          # controller's own user may open its /proc/<pid>/exe.
          v=$(stack_exec "$EDGE_SERVICE" /command/s6-setuidgid frameworks "/proc/$p/exe" -v 2>&1 | head -1 | tr -d '\r')
          echo "    MistController $p: $v"
          v=${v#Version: }
          python3 "$STACK_LIB_DIR/mist_release.py" is-release "${v%%,*}" "$PREV_MIST" "$PREV_MIST_REVISION" || return 1
          stack_exec "$EDGE_SERVICE" ls /dev/shm | tr -d '\r' | python3 "$STACK_LIB_DIR/mist_release.py" pages "$PREV_MIST"
        }
        eventually 120 "the edge's Mist restarted on $PREV_MIST with its own shared pages" previous_mist_serving && FROM_STATE=ready
      else
        fail "Mist restart command failed"
      fi
    fi
  fi
  release_drop_target
  [ "$FROM_STATE" = ready ] || fail "the live rolling update did not run: the edge is not serving on an older Mist release"
elif [ "$stage_ready" = 1 ]; then
  FROM_STATE=failed
  if ! PREV_MIST=$(release_previous); then
    fail "no stable release older than $RELEASE_FROM"
  elif ! release_point stable "$PREV_MIST"; then
    fail "point the edge release target at $PREV_MIST"
  elif eventually 1200 "node_components reports $PREV_MIST (helmsman $WANT_HELMSMAN, mist $WANT_MIST) and the update ends idle" components_at_target; then
    FROM_STATE=ready
  fi
  [ "$FROM_STATE" = ready ] || fail "the live rolling update did not run: the edge is not on the previous release"
fi
FROM="its own build"
[ "$FROM_STATE" = ready ] && FROM=$PREV_MIST
# A failed roll onto the previous release leaves the edge in an unknown state,
# so the roll to the current build would prove nothing.
if [ "$stage_ready" = 1 ] && [ "$FROM_STATE" != failed ]; then
  S=$(create_stream "stack-update-$(date +%s)" false)
  SID=$(echo "$S" | jq -r '.id // empty')
  PB=$(echo "$S" | jq -r '.playbackId // empty')
  STREAM_UUID=$(echo "$S" | jq -r '.streamId // empty')
  IN=$(internal_name_of "$STREAM_UUID")
  if [ -z "$SID" ]; then
    fail "createStream: $S"
  # Daily chapters hold the whole recording in one chapter unless it crosses
  # midnight UTC, whatever the tenant's plan window.
  elif ! set_fixed_chapters "$SID" 86400; then
    fail "the update's stream saves daily fixed chapters"
  # The publisher outlasts the update's 900 s wait and the checks after it;
  # the scenario stops it to end the recording.
  elif ! PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$S" | jq -r '.streamKey')" 640x360 15 1800); then
    PUB=""
    fail "publisher admitted before the update"
  else
    eventually 90 "stream live before the update" media_at "${FOGHORN_A_URLS%% *}" "$PB"
    G1=$(open_generation "$FOGHORN_A_DB" "$IN" | head -1)
    echo "    generation $G1"
    VIEWER_LOG="$STACK_STATE_DIR/update-viewer-$(date +%s).jsonl"
    viewer_resolved() {
      MASTER=$(location_at "${FOGHORN_A_URLS%% *}" "$PB")
      edge_a_location "$MASTER" || { echo "    resolved ${MASTER:-nowhere}, not the updating edge"; return 1; }
    }
    if eventually 60 "a viewer resolves to the updating edge" viewer_resolved; then
      # It opens the one playback session it keeps across the update.
      python3 "$STACK_LIB_DIR/update_viewer.py" watch "$MASTER" >"$VIEWER_LOG" &
      VIEWER=$!
      viewer_playing() { [ "$(grep -c '"seq"' "$VIEWER_LOG")" -ge 3 ]; }
      eventually 60 "that viewer plays before the update" viewer_playing
    fi
    R=$(gql 'mutation($id:ID!){startDVR(streamId:$id){__typename ... on DVRRequest{dvrHash} ... on ValidationError{message}}}' \
      "$(jq -cn --arg id "$SID" '{id:$id}')")
    DVR_HASH=$(echo "$R" | jq -r '.data.startDVR.dvrHash // empty')
    ledger_own dvrHash "$DVR_HASH"
    if [ -z "$DVR_HASH" ]; then
      fail "start a recording of the live stream before the update: $(echo "$R" | jq -c '.data.startDVR // .errors')"
    else
      rec_writing() {
        case "$(rec_status)" in
          recording) [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM $(rec_segments)")" -gt 0 ] ;;
          failed | completed | completed_partial | other) return 2 ;;
          *) return 1 ;;
        esac
      }
      if eventually 120 "the recording $DVR_HASH holds a segment before the update" rec_writing; then
        REC_NODE=$(rec_rows | cut -d'|' -f4)
        check "the recording's writer runs on the updating edge $EDGE_NODE (on ${REC_NODE:-no node})" [ "$REC_NODE" = "$EDGE_NODE" ]
        DVR_ID=$(pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND dvr_hash='$DVR_HASH'")
        check "the recording has a catalog id before the update (${DVR_ID:-none})" [ -n "$DVR_ID" ]
        if [ "${STACK_TARGET:-stack}" = stack ]; then
          WRITER=$(rec_writer_push)
          check "one Mist push on the updating edge writes the recording before the update (push ${WRITER:-none})" [ -n "$WRITER" ]
        fi
      fi
    fi
    UPDATE_FROM=$(date +%s)
    if [ "${STACK_TARGET:-stack}" = stack ]; then
      release_stage_image "stack-$(date +%s)" && STAGED=1
    else
      release_point "$RELEASE_FROM_CHANNEL" "$RELEASE_FROM" && STAGED=1
    fi
  fi
  if [ "$STAGED" = 1 ]; then
    pass "edge release target staged (helmsman $WANT_HELMSMAN, mist $WANT_MIST)"
    eventually 900 "node_components reports helmsman and mist at the target and the update ends idle" components_at_target
    # The node's durable operational mode; the tenant API token cannot read
    # infrastructure nodes. No row is normal.
    mode_normal() {
      local m
      m=$(pg "$FOGHORN_A_DB" "SELECT COALESCE((SELECT mode FROM foghorn.node_maintenance WHERE node_id='$EDGE_NODE'), 'normal')")
      echo "    $EDGE_NODE mode: $m"
      [ "$m" = normal ]
    }
    eventually 120 "the updated edge is back in normal mode (no leftover update fence)" mode_normal
    UPDATE_TO=$(date +%s)
    check "the publisher survived the update" kill -0 "$PUB"
    # media_at resolves a new viewer, so this is also a new viewer session on
    # the rolled edge.
    eventually 60 "the live stream still serves media to a new viewer after a rolling Mist update from $FROM" media_at "${FOGHORN_A_URLS%% *}" "$PB"
    G2=$(open_generation "$FOGHORN_A_DB" "$IN" | head -1)
    check "the stream kept ingest generation $G1 through the update (now $G2)" test -n "$G1" -a "$G2" = "$G1"
    if [ -n "$DVR_ID" ]; then
      check "the recording $DVR_HASH is the stream's only recording after the update and is still recording" rec_only recording
      REC_IDS=$(pg commodore "SELECT string_agg(id::text, ' ') FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$STREAM_UUID'")
      check "the catalog holds the one recording $DVR_ID of the stream after the update (holds ${REC_IDS:-none})" [ "$REC_IDS" = "$DVR_ID" ]
      if [ "${STACK_TARGET:-stack}" = stack ]; then
        WRITER_AFTER=$(rec_writer_push)
        check "the Mist push that wrote the recording before the update still writes it (push $WRITER, now ${WRITER_AFTER:-none})" \
          test -n "$WRITER" -a "$WRITER_AFTER" = "$WRITER"
      fi
      rec_grows() { [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM $(rec_segments) AND s.media_start_ms >= $((UPDATE_TO * 1000))")" -gt 0 ]; }
      eventually 90 "the recording ledgers a segment that starts after the update" rec_grows
      rec_unfailed() {
        local c
        c=$(rec_chapters)
        echo "    chapters: $(echo "$c" | jq -c 'map({id: .chapterId[0:8], state, lastFailureReason})')"
        json_has "$c" 'length > 0 and all(.state | startswith("FAILED") | not)'
      }
      check "no chapter of the recording failed through the update" rec_unfailed
    fi
    NS=$(create_stream "stack-update-new-$(date +%s)" false)
    NEW_SID=$(echo "$NS" | jq -r '.id // empty')
    NEW_PB=$(echo "$NS" | jq -r '.playbackId // empty')
    NEW_IN=$(internal_name_of "$(echo "$NS" | jq -r '.streamId // empty')")
    # Foghorn admits the push before Mist opens the input's session, so an
    # admission alone does not prove Mist took the publish: a push Mist cannot
    # open a session for is dropped right after, which ends the publisher.
    new_publisher_holds() {
      local i
      for i in $(seq 20); do
        sleep 1
        kill -0 "$NEW_PUB" 2>/dev/null || { echo "    the new publisher was disconnected after ${i}s"; return 1; }
      done
      [ -n "$(open_generation "$FOGHORN_A_DB" "$NEW_IN" | head -1)" ] || { echo "    the new stream has no open ingest generation"; return 1; }
    }
    if [ -z "$NEW_SID" ]; then
      fail "createStream: $NS"
    elif NEW_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$NS" | jq -r '.streamKey')" 640x360 15 300 180) && new_publisher_holds; then
      pass "a new publisher is admitted and keeps publishing after a rolling Mist update from $FROM"
      eventually 90 "a new viewer of the new stream gets media after a rolling Mist update from $FROM" media_at "${FOGHORN_A_URLS%% *}" "$NEW_PB"
    else
      fail "a new publisher is admitted and keeps publishing after a rolling Mist update from $FROM"
    fi
    if [ -n "$VIEWER" ]; then
      check "the viewer from before the update is still running" kill -0 "$VIEWER"
      check "the viewer from before the update read every segment through it" \
        python3 "$STACK_LIB_DIR/update_viewer.py" continuity "$VIEWER_LOG" --from "$UPDATE_FROM" --to "$UPDATE_TO"
      kill "$VIEWER" 2>/dev/null
      wait "$VIEWER" 2>/dev/null
      VIEWER=""
      viewer_accounted() {
        local rows
        rows=$(ch "SELECT session_id, node_id, duration_seconds, downloaded_bytes, intDiv(source_ended_at_ms, 1000) AS ended
          FROM periscope.viewer_sessions_final_v
          WHERE tenant_id = toUUID('$STACK_TENANT_ID') AND stream_id = toUUID('$STREAM_UUID') FORMAT JSONEachRow") || return 1
        python3 "$STACK_LIB_DIR/update_viewer.py" accounting "$VIEWER_LOG" --node "$EDGE_NODE" \
          --from "$UPDATE_FROM" --to "$UPDATE_TO" <<<"$rows"
      }
      # The session closes once its last report is 15 s old, then crosses the
      # analytics pipeline.
      eventually 180 "that viewer ends as one session with its watch time and bytes" viewer_accounted
    else
      fail "no viewer from before the update to check"
    fi
    if [ -n "$DVR_ID" ]; then
      log "the recording through the update completes once the publisher stops"
      stop_publisher "$PUB" || fail "the publisher of the update's stream did not stop"
      PUB_STOPPED=$(date +%s)
      PUB=""
      rec_completed() {
        case "$(rec_status)" in
          completed) return 0 ;;
          failed | completed_partial | other) return 2 ;;
          *) return 1 ;;
        esac
      }
      # The writer outlives its publisher by Mist's resume window (about 15 s),
      # then Helmsman reports the stop and FinalizeDVR waits up to 60 s for
      # uploads; Foghorn re-sends an unacknowledged stop every minute.
      eventually 300 "the recording $DVR_HASH completes after the publisher stops" rec_completed
      read -r GAP_MS GAP_AT <<<"$(pg "$FOGHORN_A_DB" "SELECT COALESCE((SELECT GREATEST(g.gap, 0) || ' ' || g.media_start_ms FROM (
          SELECT s.media_start_ms, s.media_start_ms - lag(s.media_end_ms) OVER (ORDER BY s.media_start_ms) AS gap FROM $(rec_segments)) g
        WHERE g.gap IS NOT NULL ORDER BY g.gap DESC LIMIT 1), '0 0')")"
      read -r STORED_MS FIRST_MS LAST_MS SEGMENTS <<<"$(pg "$FOGHORN_A_DB" "SELECT COALESCE(sum(s.duration_ms) FILTER (WHERE s.status IN $REC_STORED), 0)
          || ' ' || COALESCE(min(s.media_start_ms), 0) || ' ' || COALESCE(max(s.media_end_ms), 0) || ' ' || count(*) FROM $(rec_segments)")"
      GAP_MS=${GAP_MS:-0} GAP_AT=${GAP_AT:-0} STORED_MS=${STORED_MS:-0} FIRST_MS=${FIRST_MS:-0} LAST_MS=${LAST_MS:-0}
      # The recording covers the publisher from its own first media to the stop.
      LIVE_MS=$((PUB_STOPPED * 1000 - FIRST_MS))
      MISSING_MS=$((LIVE_MS - STORED_MS))
      echo "    recording: ${SEGMENTS:-0} segments, ${STORED_MS} ms stored of ${LIVE_MS} ms live (missing ${MISSING_MS} ms);" \
        "last media ends $((PUB_STOPPED * 1000 - LAST_MS)) ms before the stop"
      echo "    largest gap: ${GAP_MS} ms, before the segment at $((GAP_AT / 1000 - UPDATE_FROM)) s from the update's start" \
        "(the update ran $((UPDATE_TO - UPDATE_FROM)) s)"
      check "the largest gap in the recording, ${GAP_MS} ms, is within ${REC_GAP_BOUND_MS} ms through the rolling Mist update from $FROM" \
        test "$FIRST_MS" -gt 0 -a "$GAP_MS" -le "$REC_GAP_BOUND_MS"
      check "the recording stores the ${LIVE_MS} ms the publisher was live less at most its ${GAP_MS} ms gap and ${REC_END_SLACK_MS} ms at the stop (missing ${MISSING_MS} ms)" \
        test "$FIRST_MS" -gt 0 -a "$MISSING_MS" -le $((GAP_MS + REC_END_SLACK_MS))
      check "the recording $DVR_HASH is still the stream's only recording after it completed" rec_only completed
      rec_playable() {
        local c
        c=$(rec_chapters)
        echo "    chapters: $(echo "$c" | jq -c 'map({id: .chapterId[0:8], state, lastFailureReason})')"
        json_has "$c" 'any(.state | startswith("FAILED"))' && return 2
        json_has "$c" "${PLAYABLE_CHAPTER}length > 0 and all(playable)"
      }
      # Chapters finalize faster than real time (scenario 04's bound), after
      # the recording's own settlement.
      if eventually $((LIVE_MS / 2000 + 180)) "every chapter of the recording is playable" rec_playable; then
        CHAPTERS_STORED_MS=0
        while IFS=' ' read -r cid cpb cstart cend; do
          # A chapter holds the segments that start inside it.
          cstored=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(sum(s.duration_ms), 0) FROM $(rec_segments)
            AND s.status IN $REC_STORED AND s.media_start_ms >= $cstart AND s.media_start_ms < $cend")
          CHAPTERS_STORED_MS=$((CHAPTERS_STORED_MS + ${cstored:-0}))
          [ -n "$cpb" ] || { fail "chapter $cid of the recording has a playback id"; continue; }
          every_replica "chapter ${cid:0:8} of the recording serves media" "$cpb" media_at
          # Its replay holds its stored media, and at most its whole span when
          # the player keeps a gap as a timestamp jump.
          rec_want=$(awk -v m="${cstored:-0}" 'BEGIN { printf "%.1f", m / 1000 }')
          rec_tol=$(awk -v s=$((cend - cstart)) -v m="${cstored:-0}" 'BEGIN { d = (s - m) / 1000; if (d < 0) d = 0; printf "%.1f", 4 + d }')
          rec_chapter_length() { full_length "$1" "$2" "$rec_want" "$rec_tol"; }
          every_replica "chapter ${cid:0:8} of the recording replays its ${rec_want}s of stored media (within ${rec_tol}s)" "$cpb" rec_chapter_length
        done < <(rec_chapters | jq -r '.[] | "\(.chapterId) \(.playbackId // "") \(.startMs | floor) \(.endMs | floor)"')
        check "the recording's chapters hold all ${STORED_MS} ms it stored (they hold ${CHAPTERS_STORED_MS} ms)" [ "$CHAPTERS_STORED_MS" = "$STORED_MS" ]
      fi
    fi
  elif [ -n "$SID" ] && [ -n "$PUB" ]; then
    fail "stage the edge release target"
  fi
fi
update_cleanup || fail "the edge release is as it was found"
SID="" PUB="" NEW_SID="" NEW_PUB="" VIEWER=""
finish
