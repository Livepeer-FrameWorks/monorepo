#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, enrolls a second edge into the platform cluster and stages edge releases
# Foghorn never sends Mist again by itself after a failed Mist attempt at the
# same target, also on a cluster with more than one routable edge: a second
# edge joins cell A's cluster, the cluster's target becomes a release whose
# Mist artifact does not match its checksum, both edges record the failed
# attempt, and over the next reconcile passes each edge got that Mist update
# exactly once. Both edges keep their Mist version and stay routable.
# Catches: a failed or unanswered Mist attempt sent again every minute while
# another edge of the cluster was routable, so a Mist update that may still
# run on the edge was started a second time.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 docker openssl || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
[ -S /var/run/docker.sock ] || { blocked 'a second edge needs the stack Docker socket'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

run="update76-$(date +%s)"
# Quartermaster has no call that deletes a node; `cluster nodes evict` only
# marks it evicted. So every run uses the same node and container: the first
# run enrolls it, later runs start the stopped container again under the
# identity it enrolled with, and the cluster keeps at most this one extra node.
# The name sorts after the stack's own edge, so scenarios that pick the
# cluster's first active edge keep picking edge-node-1.
second="edge-node-update-76"
edge="$COMPOSE_PROJECT_NAME-update76"
cleanup() {
  release_cleanup
  docker logs "$edge" >"$STACK_STATE_DIR/$run-edge.log" 2>&1 || true
  docker stop "$edge" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log '1. a second edge joins the cluster'
if [ -n "$(docker ps -aq --filter "name=^${edge}\$")" ]; then
  docker start "$edge" >/dev/null || { fail 'start the second edge again'; finish; }
else
  # The demo bootstrap token of the stack's own edge allows further
  # enrollments into the same cluster.
  start_private_edge "$edge" "$second" "$RELEASE_CLUSTER" demo_bootstrap_token_for_local_development_testing_only "$(openssl rand -hex 16)" ||
    { fail 'start the second edge'; finish; }
fi
seeded() { docker exec "$edge" test -s /data/state/config-seed.pb; }
eventually 420 'the second edge enrolls and persists ConfigSeed' seeded || finish
docker exec "$edge" /command/s6-svc -r /run/service/helmsman || { fail 'reconnect the second edge'; finish; }
reporting() {
  [ "$(pg quartermaster "SELECT status FROM quartermaster.infrastructure_nodes WHERE node_id='$second' AND cluster_id='$RELEASE_CLUSTER'")" = active ] &&
    [ -n "$(release_mist_version "$second")" ]
}
eventually 180 'the second edge is active and reports its Mist version' reporting || finish
MIST_FIRST=$(release_mist_version "$RELEASE_NODE")
MIST_SECOND=$(release_mist_version "$second")

log '2. a Mist release whose artifact does not match its checksum'
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18994 || { fail 'serve the staged artifacts'; finish; }
printf 'not a Mist package\n' >"$RELEASE_DIR/mist.tar.gz"
version="stack-$(date +%s)-bad-mist"
target="stable:$version"
since=$(utc_now)
release_target "$version" "{\"mist\":$(release_component "$version" "$arch" "$RELEASE_BASE/mist.tar.gz" "sha256:$(printf '0%.0s' $(seq 64))")}" ||
  { fail 'stage the release'; finish; }
failed_on() {
  local row
  row=$(release_row "$1")
  echo "    $1: $row"
  case "$row" in "failed|$target|"*) ;; *) return 1 ;; esac
}
eventually 600 "$RELEASE_NODE recorded the failed Mist attempt" failed_on "$RELEASE_NODE" || finish
eventually 600 "$second recorded the failed Mist attempt" failed_on "$second" || finish

log '3. no edge gets that Mist update again'
# The reconciler passes every minute; five passes would each have sent it again.
sleep 300
for node in "$RELEASE_NODE" "$second"; do
  sends=$(release_sends "$since" "$node" "$target" mist)
  check "$node got the Mist update once (sent $sends)" test "$sends" = 1
  check "$node still records the failed attempt" failed_on "$node"
done
check "$RELEASE_NODE kept its Mist version" test "$(release_mist_version "$RELEASE_NODE")" = "$MIST_FIRST"
check "$second kept its Mist version" test "$(release_mist_version "$second")" = "$MIST_SECOND"
finish
