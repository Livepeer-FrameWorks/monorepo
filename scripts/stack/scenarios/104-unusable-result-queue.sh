#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, replaces an edge's result queue with a file, and a lost result leaves a real edge's update unknown
# concurrency: exclusive
# services: edge foghorn
# A Helmsman whose update result queue cannot be prepared still registers,
# and Foghorn starts no edge update on it: the edge's control outbox folder is
# replaced by a file and Helmsman restarts; it reconnects (the node turns
# healthy again in Foghorn) and logs that the outbox is unusable. The
# cluster's target becomes a release of the edge image's own Helmsman under a
# new label, and over three reconcile passes no update is sent. With the
# folder back and Helmsman restarted, the update runs and ends idle.
# Catches: a Helmsman that never registered with a full or read-only state
# disk, so Foghorn could reach the node for nothing; and an update sent to a
# node that would lose its result at the next restart.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'changes an edge state folder, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

OUTBOX=/data/state/control-outbox
broken=0
restore_outbox() {
  [ "$broken" = 1 ] || return 0
  stack_exec "$RELEASE_EDGE" sh -c "rm -f '$OUTBOX' && mv '$OUTBOX.stack-keep' '$OUTBOX'" &&
    stack_exec "$RELEASE_EDGE" /command/s6-svc -r /run/service/helmsman && broken=0
}
cleanup() {
  restore_outbox
  release_cleanup
}
trap 'rc=$?; cleanup || rc=1; exit "$rc"' EXIT

healthy() {
  [ "$(pg "$FOGHORN_A_DB" "SELECT 1 FROM foghorn.node_components WHERE node_id = '$RELEASE_NODE' LIMIT 1")" = 1 ] &&
    log_has "$1" 'registering so Foghorn starts no edge update' "$RELEASE_EDGE"
}
helmsman_at() {
  local row version
  row=$(release_row "$RELEASE_NODE")
  version=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(current_version, '') FROM foghorn.node_components
    WHERE node_id = '$RELEASE_NODE' AND component = 'helmsman'")
  echo "    helmsman $version | $row"
  [ "$version" = "$1" ] && [ "${row%%|*}" = idle ]
}

log '1. the outbox folder becomes unusable and Helmsman registers anyway'
since=$(utc_now)
stack_exec "$RELEASE_EDGE" sh -c "mv '$OUTBOX' '$OUTBOX.stack-keep' && touch '$OUTBOX'" || { fail 'replace the outbox folder'; finish; }
broken=1
stack_exec "$RELEASE_EDGE" /command/s6-svc -r /run/service/helmsman || { fail 'restart Helmsman'; finish; }
eventually 180 'Helmsman registers and says its outbox is unusable' healthy "$since" || finish

log '2. no update starts on the edge'
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18988 || { fail 'serve the staged artifacts'; finish; }
stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" ||
  { fail "pack the edge image's Helmsman"; finish; }
sum="sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-queue"
sent_since=$(utc_now)
release_target "$version" "{\"helmsman\":$(release_component "$version-h" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
sleep 180
check 'no update was sent to a Helmsman without a result queue' \
  test "$(release_sends "$sent_since" "$RELEASE_NODE" "stable:$version" helmsman)" = 0

log '3. with the folder back the update runs'
restore_outbox || { fail 'restore the outbox folder'; finish; }
eventually 900 "the edge reports Helmsman $version-h and the update ended idle" helmsman_at "$version-h"
finish
