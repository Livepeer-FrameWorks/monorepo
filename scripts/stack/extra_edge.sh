#!/usr/bin/env bash
# Retiring the extra edges a scenario enrolls beside the stack's own
# (start_private_edge). Sourced after lib.sh; scenarios call retire_extra_edge
# from their EXIT trap (test_extra_edge_cleanup.sh checks that).

# retire_extra_edge <container> <node id> <cluster id>: evicts the node the
# way an operator does (`cluster nodes evict`), removes its container, and
# waits until no Foghorn replica of cell A tracks it any more. An evicted node
# is not an enrolled edge in Quartermaster's lists, and once Foghorn forgets
# it (five minutes after it disconnects) no rollout check of its cluster
# counts it; its saved update rows stay, as an evicted edge's do. Returns
# non-zero when any step failed; every step runs anyway.
retire_extra_edge() {
  local container=$1 node=$2 cluster=$3 work out rc=0
  work="$STACK_STATE_DIR/retire-$node"
  mkdir -p "$work"
  if [ -n "$(pg quartermaster "SELECT 1 FROM quartermaster.infrastructure_nodes
      WHERE node_id = '$node' AND COALESCE(status, '') NOT IN ('retired', 'evicted')")" ]; then
    # In a subshell: cli-context.sh exits when the stack CLI is missing.
    if ! out=$( (stack_cli_cell_a_context "$work" && "$STACK_REPO/bin/cli" cluster nodes evict --node "$node" --cluster-id "$cluster" --yes) 2>&1); then
      printf '    evict %s:\n%s\n' "$node" "$out"
      rc=1
    fi
  fi
  docker logs "$container" >"$work/edge.log" 2>&1 || true
  docker rm -fv "$container" >/dev/null 2>&1 || true
  forgotten() {
    local url body
    for url in $FOGHORN_A_INTERNAL_URLS; do
      body=$(curl -sf -m 10 -H "Authorization: Bearer $SERVICE_TOKEN" "$url/nodes/overview") || return 1
      ! grep -qF "\"$node\"" <<<"$body" || return 1
    done
  }
  eventually 420 "no Foghorn replica tracks the retired edge $node" forgotten || rc=1
  return "$rc"
}

# stack_cli_cell_a_context <work dir>: points the stack CLI's platform context
# at a cluster manifest for cell A with the service token in its env files,
# as an operator's is, reaching Quartermaster and cell A's first Foghorn
# replica directly. A tenant-private cluster that cell A controls resolves to
# that Foghorn through Quartermaster.
stack_cli_cell_a_context() {
  local work=$1 control
  # shellcheck source=scripts/stack/cli-context.sh
  . "$STACK_LIB_DIR/cli-context.sh" || return 1
  control=$(pg quartermaster "SELECT COALESCE(NULLIF(control_cell_id,''),NULLIF(cell_id,''),cluster_id) FROM quartermaster.infrastructure_clusters WHERE cluster_id='$CELL_A_CLUSTER'")
  [ -n "$control" ] || return 1
  cp "$STACK_STATE_DIR/cli-auth.env" "$work/cli-auth.env" || return 1
  cat >"$work/cli-manifest.yaml" <<YAML
version: v1
type: cluster
profile: dev
root_domain: frameworks.test
env_files:
  - cli-auth.env
hosts:
  stack-a:
    external_ip: 127.0.0.1
    cluster: $control
clusters:
  $control:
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
    cluster: $control
YAML
  cat >"$XDG_CONFIG_HOME/frameworks/config.yaml" <<EOF
current: stack
contexts:
  stack:
    name: stack
    persona: platform
    access_mode: local
    cluster_id: $control
    endpoints:
      bridge_url: http://bridge:18000
      quartermaster_grpc_addr: quartermaster:19002
      purser_grpc_addr: purser:19003
      commodore_grpc_addr: commodore:19001
      foghorn_grpc_addr: foghorn:${FOGHORN_INTERNAL_GRPC_PORT:-18019}
      allow_insecure: true
    gitops:
      source: manifest
      manifest_path: "$work/cli-manifest.yaml"
EOF
}
