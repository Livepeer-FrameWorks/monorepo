#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, restarts and updates an edge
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
    # s6 owns Helmsman in the edge bundle; a pkill fallback would also match
    # its own `sh -c` command line and kill the shell running it.
    if stack_exec "$EDGE_SERVICE" /command/s6-svc -r /run/service/helmsman; then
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
# labels. A staging run stages its target with STACK_EDGE_UPDATE_CMD and names
# the versions it rolls out in STACK_EDGE_UPDATE_HELMSMAN_VERSION and
# STACK_EDGE_UPDATE_MIST_VERSION.
UPDATE_CLUSTER=${FOGHORN_A_CLUSTER:-demo-media}
UPDATE_DIR="$STACK_STATE_DIR/edge-release"
: "${STACK_GITOPS_URL:=https://raw.githubusercontent.com/Livepeer-FrameWorks/gitops/main}"
UPDATE_SRV="" UPDATE_BASE="" UPDATE_STAGED="" SID="" PUB="" NEW_SID="" NEW_PUB="" VIEWER=""
drop_release_target() {
  pg_fixture quartermaster "DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id='$UPDATE_CLUSTER'" >/dev/null
}
update_cleanup() {
  local v
  [ -n "$VIEWER" ] && kill "$VIEWER" 2>/dev/null
  [ -n "$PUB" ] && kill "$PUB" 2>/dev/null
  [ -n "$NEW_PUB" ] && kill "$NEW_PUB" 2>/dev/null
  [ -n "$SID" ] && delete_stream "$SID"
  [ -n "$NEW_SID" ] && delete_stream "$NEW_SID"
  [ -n "$UPDATE_SRV" ] && kill "$UPDATE_SRV" 2>/dev/null
  if [ -n "$UPDATE_STAGED" ]; then
    # The target goes first so the reconciler cannot push a release again.
    # The edge then reports its image-seeded version labels again: the edge
    # seed replaces an installed component on a later image only while its
    # label is the image-seeded one.
    drop_release_target
    for v in $UPDATE_STAGED; do
      pg_fixture quartermaster "DELETE FROM quartermaster.edge_releases WHERE channel='stable' AND version='$v'" >/dev/null
    done
    # shellcheck disable=SC2016 # expanded by the edge's shell
    stack_exec "$EDGE_SERVICE" sh -c 'f=/etc/frameworks/component-versions.env
      [ -e "$f.stack-update" ] || exit 0
      mv "$f.stack-update" "$f" && chown frameworks:frameworks "$f"' &&
      stack_exec "$EDGE_SERVICE" /command/s6-svc -r /run/service/helmsman
  fi
}
trap update_cleanup EXIT
edge_arch() {
  case "$(stack_exec "$EDGE_SERVICE" uname -m | tr -d '\r')" in
    x86_64) echo amd64 ;;
    aarch64) echo arm64 ;;
    *) echo "    unknown edge architecture" >&2; return 1 ;;
  esac
}
# serve_release_dir: serves UPDATE_DIR to the edge at UPDATE_BASE, once per run.
serve_release_dir() {
  [ -z "$UPDATE_SRV" ] || return 0
  rm -rf "$UPDATE_DIR" && mkdir -p "$UPDATE_DIR" && touch "$UPDATE_DIR/ready" || return 1
  python3 -m http.server 18990 --bind 0.0.0.0 --directory "$UPDATE_DIR" >"$UPDATE_DIR.log" 2>&1 &
  UPDATE_SRV=$!
  UPDATE_BASE="http://$(hostname -i | awk '{print $1}'):18990"
  served() { stack_exec "$EDGE_SERVICE" curl -sf -o /dev/null -m 5 "$UPDATE_BASE/ready"; }
  eventually 30 "the edge reaches the staged artifacts at $UPDATE_BASE" served
}
release_component() { # release_component <version> <arch> <artifact url> <checksum>: one components entry
  printf '{"version":"%s","artifacts":{"linux/%s":{"artifact_url":"%s","checksum":"%s"}}}' "$1" "$2" "$3" "$4"
}
# stage_release <version> <components json>: publishes the release and makes
# it cell A's release target.
stage_release() {
  [ -z "$(pg quartermaster "SELECT 1 FROM quartermaster.cluster_release_targets WHERE cluster_id='$UPDATE_CLUSTER'")" ] ||
    { echo "    $UPDATE_CLUSTER already has a release target"; return 1; }
  # The first copy holds the image-seeded labels cleanup restores; Helmsman
  # rewrites the file as it records each update.
  # shellcheck disable=SC2016 # expanded by the edge's shell
  stack_exec "$EDGE_SERVICE" sh -c 'f=/etc/frameworks/component-versions.env
    [ -e "$f.stack-update" ] || cp -p "$f" "$f.stack-update"' || return 1
  UPDATE_STAGED="$UPDATE_STAGED $1"
  pg_fixture quartermaster "INSERT INTO quartermaster.edge_releases (channel, version, components) VALUES ('stable', '$1', '$2'::jsonb);
    INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
      VALUES ('$UPDATE_CLUSTER', 'stable', '$1', '{}', false) RETURNING 1" | grep -q 1
}
# image_mist_version: the version of the Mist build the edge rolls to.
image_mist_version() {
  stack_exec "$EDGE_SERVICE" /command/s6-setuidgid frameworks /usr/share/frameworks/dist/mistserver/bin/MistController -v 2>&1 |
    tr -d '\r' | sed -n 's/^Version: \([^,]*\),.*/\1/p' | head -1
}
# stage_previous_mist <version>: stages the previous Mist release's artifact as
# the only component; sets PREV_MIST (its tag) and WANT_MIST. Fails before
# staging when no release older than the edge's own build can be fetched.
stage_previous_mist() {
  local v=$1 arch build release url sum got
  arch=$(edge_arch) || return 1
  build=$(image_mist_version)
  release=$(python3 "$STACK_LIB_DIR/mist_release.py" previous --gitops "$STACK_GITOPS_URL" \
    --catalog "$STACK_REPO/cli/internal/releases/catalog.yaml" --arch "$arch" --build "$build") || return 1
  read -r PREV_MIST url sum <<<"$release"
  echo "    rolling from Mist $PREV_MIST to the edge's build $build"
  serve_release_dir || return 1
  # The release tarball carries bin/MistController at its root, the layout
  # Helmsman's Mist updater installs.
  curl -fsSL -m 900 -o "$UPDATE_DIR/previous-mist.tar.gz" "$url" || { echo "    download $url failed"; return 1; }
  got=sha256:$(sha256sum "$UPDATE_DIR/previous-mist.tar.gz" | cut -d' ' -f1)
  [ "$got" = "$sum" ] || { echo "    $url is $got, its release manifest names $sum"; return 1; }
  WANT_HELMSMAN="" WANT_MIST="$v-$PREV_MIST"
  stage_release "$v" "{\"mist\":$(release_component "$WANT_MIST" "$arch" "$UPDATE_BASE/previous-mist.tar.gz" "$sum")}"
}
# stage_stack_release <version>: sets WANT_HELMSMAN and WANT_MIST.
stage_stack_release() {
  local v=$1 arch hs ms
  arch=$(edge_arch) && serve_release_dir || return 1
  stack_exec "$EDGE_SERVICE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$UPDATE_DIR/helmsman.tar.gz" || return 1
  # Mist's updater wants bin/MistController at the archive root and keeps no
  # hard links.
  stack_exec "$EDGE_SERVICE" tar --hard-dereference -C /usr/share/frameworks/dist/mistserver -czf - . >"$UPDATE_DIR/mist.tar.gz" || return 1
  hs=sha256:$(sha256sum "$UPDATE_DIR/helmsman.tar.gz" | cut -d' ' -f1)
  ms=sha256:$(sha256sum "$UPDATE_DIR/mist.tar.gz" | cut -d' ' -f1)
  WANT_HELMSMAN="$v-helmsman" WANT_MIST="$v-mist"
  stage_release "$v" "{\"helmsman\":$(release_component "$WANT_HELMSMAN" "$arch" "$UPDATE_BASE/helmsman.tar.gz" "$hs"),
    \"mist\":$(release_component "$WANT_MIST" "$arch" "$UPDATE_BASE/mist.tar.gz" "$ms")}"
}
WANT_HELMSMAN="" WANT_MIST="" STAGED=0 PREV_MIST="" FROM_STATE=skipped
if [ "${STACK_TARGET:-stack}" = stack ]; then
  if need python3 sha256sum; then
    stage_ready=1
  else
    fail "the rolling update from the previous release did not run"
    stage_ready=0
  fi
elif [ -n "${STACK_EDGE_UPDATE_CMD:-}" ] && [ -n "${STACK_EDGE_UPDATE_HELMSMAN_VERSION:-}" ] && [ -n "${STACK_EDGE_UPDATE_MIST_VERSION:-}" ]; then
  stage_ready=1
else
  blocked "auto-update on $STACK_TARGET needs STACK_EDGE_UPDATE_CMD with STACK_EDGE_UPDATE_HELMSMAN_VERSION and STACK_EDGE_UPDATE_MIST_VERSION"
  stage_ready=0
fi
EDGE_NODE=${STACK_EDGE_A_NODE:-edge-node-1}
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
  if ! stage_previous_mist "stack-$(date +%s)-previous"; then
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
          case "$v" in "Version: $PREV_MIST,"*) ;; *) return 1 ;; esac
          stack_exec "$EDGE_SERVICE" ls /dev/shm | tr -d '\r' | python3 "$STACK_LIB_DIR/mist_release.py" pages "$PREV_MIST"
        }
        eventually 120 "the edge's Mist restarted on $PREV_MIST with its own shared pages" previous_mist_serving && FROM_STATE=ready
      else
        fail "Mist restart command failed"
      fi
    fi
  fi
  drop_release_target
  [ "$FROM_STATE" = ready ] || fail "the live rolling update did not run: the edge is not serving on an older Mist release"
elif [ "$stage_ready" = 1 ]; then
  FROM_STATE=skipped
  blocked "the previous-release roll stages Quartermaster fixtures, so it runs on the stack only"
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
    # One playback session on the edge that updates.
    viewer_session() {
      local master
      master=$(location_at "${FOGHORN_A_URLS%% *}" "$PB")
      edge_a_location "$master" || { echo "    resolved ${master:-nowhere}, not the updating edge"; return 1; }
      MEDIA=$(hls_session_url "$master") && [ -n "$MEDIA" ]
    }
    if eventually 60 "a viewer opens a playback session on the edge before the update" viewer_session; then
      python3 "$STACK_LIB_DIR/update_viewer.py" watch "$MEDIA" >"$VIEWER_LOG" &
      VIEWER=$!
      viewer_playing() { [ "$(grep -c '"seq"' "$VIEWER_LOG")" -ge 3 ]; }
      eventually 60 "that viewer plays before the update" viewer_playing
    fi
    UPDATE_FROM=$(date +%s)
    if [ "${STACK_TARGET:-stack}" = stack ]; then
      stage_stack_release "stack-$(date +%s)" && STAGED=1
    else
      WANT_HELMSMAN=$STACK_EDGE_UPDATE_HELMSMAN_VERSION WANT_MIST=$STACK_EDGE_UPDATE_MIST_VERSION
      bash -c "$STACK_EDGE_UPDATE_CMD" && STAGED=1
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
update_cleanup
UPDATE_STAGED="" UPDATE_SRV="" SID="" PUB="" NEW_SID="" NEW_PUB="" VIEWER=""
finish
