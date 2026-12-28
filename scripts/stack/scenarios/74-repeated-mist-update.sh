#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, needs a synthetic release that carries the installed Mist package under a second label
# concurrency: exclusive
# services: commodore edge foghorn quartermaster
# A Mist update whose package is already installed and running is not applied
# again: the edge rolls to a release with the image's Mist package, then to a
# second release with the same package under another version label. The
# second update ends idle at the new label, while the installed MistController
# file and the program of every running MistController stay the same (no
# reinstall, no reload), and a live stream keeps its publisher, its ingest
# generation and a viewer that reads every segment through it.
# Catches: a repeated Mist update that replaces the files and reloads Mist
# (each reload restarts the controller, so a Foghorn that sends an update
# again after a lost result would disturb every stream on the edge).
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need ffmpeg jq curl python3 sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

SID="" PUB="" VIEWER=""
cleanup() {
  [ -z "$VIEWER" ] || kill "$VIEWER" 2>/dev/null
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
  release_cleanup
}
trap 'rc=$?; cleanup || rc=1; exit "$rc"' EXIT

# mist_at <version>: the edge reports Mist at version and its update ended idle.
mist_at() {
  local row
  row=$(release_row "$RELEASE_NODE")
  echo "    mist $(release_mist_version "$RELEASE_NODE") | $row"
  case "$row" in "failed|stable:$1|"*) return 2 ;; esac
  [ "$(release_mist_version "$RELEASE_NODE")" = "$1" ] && [ "${row%%|*}" = idle ]
}
# mist_programs: "<pid>:<inode of its program>" for every running
# MistController, then the inode of the installed controller file. Only the
# controller's own user may open its /proc/<pid>/exe in the container.
mist_programs() {
  local pid
  for pid in $(stack_exec "$RELEASE_EDGE" pgrep -x MistController | tr -d '\r'); do
    printf '%s:%s ' "$pid" "$(stack_exec "$RELEASE_EDGE" /command/s6-setuidgid frameworks stat -Lc %i "/proc/$pid/exe" | tr -d '\r')"
  done
  stack_exec "$RELEASE_EDGE" stat -Lc %i /opt/frameworks/mistserver/bin/MistController | tr -d '\r'
}

log "1. the edge rolls to a release with the image's Mist package"
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18991 || { fail 'serve the staged artifacts'; finish; }
sum=$(release_pack_image_mist mist.tar.gz) || { fail "pack the edge image's Mist"; finish; }
first="stack-$(date +%s)-mist-a"
release_target "$first" "{\"mist\":$(release_component "$first" "$arch" "$RELEASE_BASE/mist.tar.gz" "$sum")}" ||
  { fail 'stage the first release'; finish; }
eventually 900 "the edge reports Mist $first and the update ended idle" mist_at "$first" || finish

log "2. a live stream and a viewer on the edge"
S=$(create_stream "stack-repeat-mist-$(date +%s)" false)
SID=$(jq -r '.id // empty' <<<"$S")
PB=$(jq -r '.playbackId // empty' <<<"$S")
IN=$(internal_name_of "$(jq -r '.streamId // empty' <<<"$S")")
[ -n "$SID" ] && [ -n "$PB" ] || { fail "createStream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$(jq -r '.streamKey' <<<"$S")" 640x360 15 1800) || { PUB=""; fail 'publisher admitted'; finish; }
eventually 90 'the stream is live' media_at "${FOGHORN_A_URLS%% *}" "$PB" || finish
G1=$(open_generation "$FOGHORN_A_DB" "$IN" | head -1)
VIEWER_LOG="$STACK_STATE_DIR/repeat-mist-viewer-$(date +%s).jsonl"
viewer_resolved() {
  MASTER=$(location_at "${FOGHORN_A_URLS%% *}" "$PB")
  edge_a_location "$MASTER" || { echo "    resolved ${MASTER:-nowhere}, not the updating edge"; return 1; }
}
eventually 60 'a viewer resolves to the updating edge' viewer_resolved || finish
python3 "$STACK_LIB_DIR/update_viewer.py" watch "$MASTER" >"$VIEWER_LOG" &
VIEWER=$!
viewer_playing() { [ "$(grep -c '"seq"' "$VIEWER_LOG")" -ge 3 ]; }
eventually 60 'the viewer plays before the second update' viewer_playing || finish
BEFORE=$(mist_programs)
echo "    before: $BEFORE"

log "3. the same Mist package again under another version label"
UPDATE_FROM=$(date +%s)
second="stack-$(date +%s)-mist-b"
release_target "$second" "{\"mist\":$(release_component "$second" "$arch" "$RELEASE_BASE/mist.tar.gz" "$sum")}" ||
  { fail 'stage the second release'; finish; }
eventually 900 "the edge reports Mist $second and the update ended idle" mist_at "$second"
UPDATE_TO=$(date +%s)
AFTER=$(mist_programs)
echo "    after: $AFTER"
check 'no MistController was reloaded and the installed files were not replaced' test -n "$BEFORE" -a "$AFTER" = "$BEFORE"
check 'the publisher stayed connected' kill -0 "$PUB"
G2=$(open_generation "$FOGHORN_A_DB" "$IN" | head -1)
check "the stream kept ingest generation $G1 (now $G2)" test -n "$G1" -a "$G2" = "$G1"
check 'the viewer from before the update is still running' kill -0 "$VIEWER"
# The update ends as soon as Helmsman finds the package installed, so the
# viewer needs a few more segment durations before the check counts them.
viewer_after_update() {
  python3 - "$VIEWER_LOG" "$UPDATE_TO" <<'PY'
import json, sys
after = 0
for line in open(sys.argv[1], encoding="utf-8"):
    try:
        sample = json.loads(line)
    except ValueError:
        continue  # the line the viewer is writing now
    if "seq" in sample and sample["t"] > float(sys.argv[2]):
        after += 1
sys.exit(0 if after >= 3 else 1)
PY
}
eventually 60 'the viewer receives segments after the second update' viewer_after_update
check 'the viewer read every segment through the second update' \
  python3 "$STACK_LIB_DIR/update_viewer.py" continuity "$VIEWER_LOG" --from "$UPDATE_FROM" --to "$UPDATE_TO"
finish
