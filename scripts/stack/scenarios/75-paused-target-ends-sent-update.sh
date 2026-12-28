#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, needs a release whose artifact server never answers; pausing with an open update can leave a real edge stuck
# concurrency: exclusive
# services: edge foghorn quartermaster
# An update that was sent ends at its deadline while its cluster's release
# target is paused: the edge gets a Mist update whose artifact server answers
# nothing, the target is paused while Helmsman still waits for the artifact,
# and Foghorn records the update failed with "update apply result deadline
# reached" within a few passes after the 15-minute result deadline, without
# sending it again. Nothing on the edge changes: its Mist version stays.
# Catches: a sent update that stays "updating" forever because the reconciler
# skipped paused targets, so on unpause one failed check could fence the node
# at once, and the rollout budget stayed taken.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

STALL="" STALL_PORT=18993
cleanup() {
  # Helmsman's download then fails at once, so its update ends and leaves the
  # install directory to the next update.
  [ -z "$STALL" ] || kill "$STALL" 2>/dev/null
  release_cleanup
}
trap 'rc=$?; cleanup || rc=1; exit "$rc"' EXIT

log '1. a Mist update whose artifact never arrives'
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18992 || { fail 'serve the staged artifacts'; finish; }
# Accepts every request and answers nothing until it is stopped; Helmsman's
# download waits far longer than Foghorn's result deadline.
python3 - "$STALL_PORT" >"$RELEASE_DIR/stall.log" 2>&1 <<'PY' &
import http.server, sys, time
class Stall(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        time.sleep(3600)
http.server.ThreadingHTTPServer(("0.0.0.0", int(sys.argv[1])), Stall).serve_forever()
PY
STALL=$!
stall_url="http://$(hostname -i | awk '{print $1}'):$STALL_PORT/mist.tar.gz"
MIST_BEFORE=$(release_mist_version "$RELEASE_NODE")
version="stack-$(date +%s)-stalled"
target="stable:$version"
since=$(utc_now)
release_target "$version" "{\"mist\":$(release_component "$version" "$arch" "$stall_url" "sha256:$(printf '0%.0s' $(seq 64))")}" ||
  { fail 'stage the release'; finish; }
sent() {
  local row
  row=$(release_row "$RELEASE_NODE")
  echo "    $row"
  case "$row" in "updating|$target|"*) ;; *) return 1 ;; esac
}
eventually 300 'Foghorn sent the update and saved it as updating' sent || finish
SENT_AT=$(date +%s)

log '2. the target is paused while the update waits for its artifact'
release_pause true || { fail 'pause the release target'; finish; }
pass 'release target paused'

log '3. the paused update still ends at its deadline'
ended() {
  local row
  row=$(release_row "$RELEASE_NODE")
  echo "    $row"
  case "$row" in "failed|$target|update apply result deadline reached"*) ;; *) return 1 ;; esac
}
# 15 minutes from the start, plus a few reconcile passes.
if eventually $((15 * 60 + 300 - ($(date +%s) - SENT_AT))) 'the sent update failed at its deadline while its target was paused' ended; then
  check 'the paused target is still paused' test "$(pg quartermaster "SELECT paused FROM quartermaster.cluster_release_targets WHERE cluster_id='$RELEASE_CLUSTER'")" = t
fi
sends=$(release_sends "$since" "$RELEASE_NODE" "$target" mist)
check "Foghorn sent the update once (sent $sends)" test "$sends" = 1
check 'the edge still reports its Mist version' test "$(release_mist_version "$RELEASE_NODE")" = "$MIST_BEFORE"
finish
