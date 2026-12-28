#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, needs a second edge in the platform cluster and a release with a broken Mist archive
# concurrency: exclusive
# services: edge foghorn quartermaster
# Foghorn never sends Mist again by itself after a failed Mist attempt at the
# same target that may have changed something on the edge, also on a cluster
# with more than one routable edge: a second edge joins cell A's cluster, and
# the cluster's target becomes a release whose Mist artifact downloads and
# matches its checksum but is not a Mist archive. Helmsman's install step
# fails on it (extracting it in the install directory), after the point where
# Helmsman can still prove nothing changed, so the result does not carry
# proven_unchanged and the bounded retry of scenario 101 does not apply. Both
# edges record the failed attempt and a saved result without that proof, and
# over the next reconcile passes each edge got that Mist update exactly once.
# Both edges keep their Mist version and stay routable.
# Catches: a failed Mist attempt that may have changed the edge sent again
# every minute while another edge of the cluster was routable, so a Mist
# update that may still run on the edge was started a second time.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"
. "$STACK_LIB_DIR/extra_edge.sh"

need jq curl python3 docker openssl sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
[ -S /var/run/docker.sock ] || { blocked 'a second edge needs the stack Docker socket'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

run="update76-$(date +%s)"
# Each run enrolls its own second edge and retires it on exit, also after a
# failure: the node is evicted, its container removed, and the cleanup waits
# until Foghorn no longer tracks it, so no later rollout check of the
# cluster counts it. The name sorts after the stack's own edge, so scenarios
# that pick the cluster's first active edge keep picking edge-node-1.
second="edge-node-update-76-${run#update76-}"
edge="$COMPOSE_PROJECT_NAME-$run"
cleanup() {
  release_cleanup || fail "the edge runs its own Mist build again"
  retire_extra_edge "$edge" "$second" "$RELEASE_CLUSTER" || fail "retire the second edge $second"
}
on_exit() {
  local rc=$?
  cleanup
  [ "$FAIL" = 0 ] || rc=1
  exit "$rc"
}
trap on_exit EXIT

log '1. a second edge joins the cluster'
# The demo bootstrap token of the stack's own edge allows further enrollments
# into the same cluster.
start_private_edge "$edge" "$second" "$RELEASE_CLUSTER" demo_bootstrap_token_for_local_development_testing_only "$(openssl rand -hex 16)" ||
  { fail 'start the second edge'; finish; }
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

log '2. a Mist release whose artifact verifies but fails to install'
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18994 || { fail 'serve the staged artifacts'; finish; }
# The bytes match the release's checksum, so the download and its check pass;
# the install step cannot extract them.
printf 'not a Mist package\n' >"$RELEASE_DIR/mist.tar.gz"
sum="sha256:$(sha256sum "$RELEASE_DIR/mist.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-bad-mist"
target="stable:$version"
since=$(utc_now)
release_target "$version" "{\"mist\":$(release_component "$version" "$arch" "$RELEASE_BASE/mist.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
# failed_on <node>: the attempt is saved failed at the target, with a saved
# result whose Mist component failed without proven_unchanged and no count
# of failures that changed nothing.
failed_on() {
  local row unproven count
  row=$(release_row "$1")
  unproven=$(pg "$FOGHORN_A_DB" "SELECT COUNT(*) FROM foghorn.node_update_results r,
      jsonb_array_elements(r.components) c
    WHERE r.node_id = '$1' AND r.target_release = '$target' AND r.outcome = 'matched'
      AND c->>'component' = 'mist' AND (c->>'success')::boolean = false
      AND COALESCE((c->>'proven_unchanged')::boolean, false) = false")
  count=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(MAX(unchanged_count), 0) FROM foghorn.node_mist_sends
    WHERE node_id = '$1' AND target_release = '$target'")
  echo "    $1: $row | results without proof $unproven | unchanged_count $count"
  case "$row" in "failed|$target|"*) ;; *) return 1 ;; esac
  [ "${unproven:-0}" -ge 1 ] && [ "${count:-0}" = 0 ]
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
