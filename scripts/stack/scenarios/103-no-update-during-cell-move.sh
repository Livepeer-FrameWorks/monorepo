#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, stages edge releases and marks a cluster's control cell as moving
# No edge update starts while a cluster's control moves to another cell, and
# a move is refused while an edge update is open:
#   1. the cluster is marked as switching control cells and its target
#      becomes a release of the edge image's own Helmsman under a new label:
#      over three reconcile passes no update is sent; once the mark is gone,
#      the update runs and ends idle.
#   2. a Mist release whose artifact server never answers keeps an update
#      open; `admin clusters reassign-control-cell` for the cluster holds its
#      edge updates, is refused naming the open update, and lifts the hold
#      again, so the cluster is neither moved nor held. The move applies only
#      to a tenant-private cluster; for another one this step is BLOCKED.
# Catches: a cell that starts an edge update while its cluster moves, which
# the new cell would not know about and would start again; and a move that
# leaves a running update behind.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }
. "$STACK_LIB_DIR/cli-context.sh"

STALL="" STALL_PORT=18999
set_switching() { # set_switching <'switching'|NULL>
  pg_fixture quartermaster "UPDATE quartermaster.infrastructure_clusters SET reassignment_state = $1
    WHERE cluster_id = '$RELEASE_CLUSTER' RETURNING 1" | grep -q 1
}
cleanup() {
  set_switching NULL
  [ -z "$STALL" ] || kill "$STALL" 2>/dev/null
  release_cleanup
}
trap cleanup EXIT

helmsman_at() {
  local row version
  row=$(release_row "$RELEASE_NODE")
  version=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(current_version, '') FROM foghorn.node_components
    WHERE node_id = '$RELEASE_NODE' AND component = 'helmsman'")
  echo "    helmsman $version | $row"
  case "$row" in "failed|stable:$1|"*) return 2 ;; esac
  [ "$version" = "$1" ] && [ "${row%%|*}" = idle ]
}

log '1. nothing starts while the cluster is switching cells'
set_switching "'switching'" || { fail 'mark the cluster as switching'; finish; }
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18989 || { fail 'serve the staged artifacts'; finish; }
stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" ||
  { fail "pack the edge image's Helmsman"; finish; }
sum="sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-move"
since=$(utc_now)
release_target "$version" "{\"helmsman\":$(release_component "$version-h" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
# The reconciler passes every minute.
sleep 180
check 'no update was sent while the cluster was switching' test "$(release_sends "$since" "$RELEASE_NODE" "stable:$version" helmsman)" = 0
set_switching NULL || { fail 'end the switch'; finish; }
eventually 900 "the edge reports Helmsman $version-h once the switch is over" helmsman_at "$version-h" || finish

log '2. a move is refused while an edge update is open'
python3 - "$STALL_PORT" >"$RELEASE_DIR/stall.log" 2>&1 <<'PY' &
import http.server, sys, time
class Stall(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        time.sleep(3600)
http.server.ThreadingHTTPServer(("0.0.0.0", int(sys.argv[1])), Stall).serve_forever()
PY
STALL=$!
stall_base="${RELEASE_BASE%:*}:$STALL_PORT"
stalled="stack-$(date +%s)-move-mist"
release_target "$stalled" "{\"mist\":$(release_component "$stalled-m" "$arch" "$stall_base/mist.tar.gz" "sha256:$(printf '0%.0s' $(seq 64))")}" ||
  { fail 'stage the stalled release'; finish; }
updating() { case "$(release_row "$RELEASE_NODE")" in "updating|stable:$stalled|"* | "updating_restore|stable:$stalled|"*) ;; *) return 1 ;; esac; }
eventually 300 'the Mist update is open' updating || finish
move_out="$STACK_STATE_DIR/move-$(date +%s).txt"
"$STACK_REPO/bin/cli" admin clusters reassign-control-cell "$RELEASE_CLUSTER" --to "${FOGHORN_B_CLUSTER:-other-cell}" >"$move_out" 2>&1
sed 's/^/    /' "$move_out"
if grep -q 'tenant-private cluster not found' "$move_out"; then
  blocked "$RELEASE_CLUSTER is not a tenant-private cluster, so it cannot be moved"
elif grep -q 'reach the cluster.s control cell\|list the cluster.s edges' "$move_out"; then
  blocked 'the stack CLI could not reach the cluster'"'"'s Foghorn'
else
  check 'the move was refused and names the open update' grep -q "open edge updates ($RELEASE_NODE " "$move_out"
  check 'the refused move lifted its hold and left the cluster where it was' test -z "$(pg quartermaster "SELECT 1 FROM quartermaster.infrastructure_clusters
    WHERE cluster_id = '$RELEASE_CLUSTER' AND (edge_update_hold_until IS NOT NULL OR reassignment_state = 'switching')")"
fi
finish
