#!/usr/bin/env bash
# stack-scenario: manual
# staging: disruptive, restarts edge A's Helmsman mid-job and rolls cell A's edge to the previous stable release and back through its release target, which ends as it was found
# tenant: qa
# concurrency: exclusive
# services: cli commodore edge foghorn livepeer periscope privateer quartermaster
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
#      and a new publisher and a new viewer work on the rolled edge. On the
#      stack, a previous release that cannot be staged is a failure.
# Catches: R3 (in-flight jobs orphaned until lease expiry), N3 (update fence
# never lifted, node excluded from later updates), WS3b (Mist API wedged after
# a rolling reload), a Mist build that cannot use the shared pages the
# previous release created (every new MistSession crashed on a statistics
# field the older page lacks, so publishes and viewers were refused until a
# full restart). F12 (.internal leaked to the LAN resolver while Privateer
# restarts) needs systemd and resolved, so the privateer role's Molecule verify
# covers it (molecule/default/dns_restart.yml).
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
  elif ! PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$S" | jq -r '.streamKey')" 640x360 15 900); then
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
  elif [ -n "$SID" ] && [ -n "$PUB" ]; then
    fail "stage the edge release target"
  fi
fi
update_cleanup || fail "the edge release is as it was found"
SID="" PUB="" NEW_SID="" NEW_PUB="" VIEWER=""
finish
