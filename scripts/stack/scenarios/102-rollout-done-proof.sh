#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, stages edge releases, updates an edge's Helmsman and rewrites its saved update state
# `cluster edges rollout status` reports a cluster converged only when
# Foghorn's done proof, read from its saved rows, agrees: the cluster's target
# becomes a release of the edge image's own Helmsman under a new label, the
# update ends idle and the status command reports every edge at the target.
# Then the target is paused and the edge's saved update is set back to the
# cordon phase at that target, an update that is still open, while the edge
# keeps reporting
# the target versions: the status command no longer reports converged. With
# the row back to idle it does again.
# Catches: a rollout reported done from reported versions alone while Foghorn
# still has an update of that edge open, which for an edge Foghorn no longer
# tracks nothing else shows.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"
# rollout status reads the cluster's target and edges from the manifest the
# context names, as an operator's run does: a cluster manifest with a host,
# the release cluster, and the service token in its env files, which
# cli-context.sh wrote beside the stack manifest. The context names that
# cluster and reaches Quartermaster and cell A's first Foghorn replica
# directly, on its plaintext internal gRPC port.
WORK="$STACK_STATE_DIR/rollout-done-proof-$(date +%s)"
mkdir -p "$WORK"
cp "$STACK_STATE_DIR/cli-auth.env" "$WORK/cli-auth.env" || { fail 'copy the stack CLI service token'; finish; }
cat >"$WORK/cli-manifest.yaml" <<YAML
version: v1
type: cluster
profile: dev
root_domain: frameworks.test
env_files:
  - cli-auth.env
hosts:
  stack-a:
    external_ip: 127.0.0.1
    cluster: $RELEASE_CLUSTER
clusters:
  $RELEASE_CLUSTER:
    name: Stack Media A
    type: edge
    cell: cell-a
    control_cell: cell-a
services:
  foghorn-a:
    enabled: true
    mode: native
    deploy: foghorn
    host: stack-a
    cluster: $RELEASE_CLUSTER
YAML
cat >"$XDG_CONFIG_HOME/frameworks/config.yaml" <<EOF
current: stack
contexts:
  stack:
    name: stack
    persona: platform
    access_mode: local
    cluster_id: $RELEASE_CLUSTER
    endpoints:
      bridge_url: http://bridge:18000
      quartermaster_grpc_addr: quartermaster:19002
      purser_grpc_addr: purser:19003
      commodore_grpc_addr: commodore:19001
      foghorn_grpc_addr: foghorn:${FOGHORN_INTERNAL_GRPC_PORT:-18019}
      allow_insecure: true
    gitops:
      source: manifest
      manifest_path: "$WORK/cli-manifest.yaml"
EOF

restore_row() {
  pg_fixture "$FOGHORN_A_DB" "UPDATE foghorn.node_update_state SET phase = 'idle' WHERE node_id = '$RELEASE_NODE' AND phase = 'cordoning'" >/dev/null
}
cleanup() {
  restore_row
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
STATUS_OUT="$STACK_STATE_DIR/rollout-status-$(date +%s).txt"
rollout_status() {
  "$STACK_REPO/bin/cli" cluster edges rollout status --cluster-id "$RELEASE_CLUSTER" >"$STATUS_OUT" 2>&1
  local rc=$?
  sed 's/^/    /' "$STATUS_OUT"
  return "$rc"
}

log "1. the edge updates its Helmsman, and rollout status reports converged"
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18998 || { fail 'serve the staged artifacts'; finish; }
stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" ||
  { fail "pack the edge image's Helmsman"; finish; }
sum="sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-done"
release_target "$version" "{\"helmsman\":$(release_component "$version-h" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
eventually 900 "the edge reports Helmsman $version-h and the update ended idle" helmsman_at "$version-h" || finish
rollout_status || { fail "the stack CLI could not read the rollout of $RELEASE_CLUSTER"; finish; }
check 'rollout status reports every edge at the target' grep -q 'All edges run the target release' "$STATUS_OUT"

log '2. a saved update of the edge is open again; the reported versions stay'
# A warm-up would be finished at once by the follow-up of sent updates, which
# runs also for a paused target, so the row is put in the cordon phase, which
# only the paused target's pass would move on.
release_pause true || { fail 'pause the target'; finish; }
opened=$(pg_fixture "$FOGHORN_A_DB" "UPDATE foghorn.node_update_state SET phase = 'cordoning', deadline = NOW() + INTERVAL '10 minutes'
  WHERE node_id = '$RELEASE_NODE' AND phase = 'idle' RETURNING 1")
grep -q 1 <<<"$opened" || { fail 'open the saved update'; finish; }
rollout_status
check 'rollout status does not report converged while the saved update is open' \
  bash -c "! grep -q 'All edges run the target release' '$STATUS_OUT'"
restore_row
rollout_status
check 'rollout status reports converged again once the update is idle' grep -q 'All edges run the target release' "$STATUS_OUT"
finish
