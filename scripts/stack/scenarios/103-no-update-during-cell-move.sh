#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, creates a tenant with a private cluster, enrolls a disposable private edge, stages edge releases and holds its updates
# No edge update starts while a tenant-private cluster's control moves to
# another cell or a move holds its updates, and a move is refused while an
# edge update is open. A fresh tenant signs up, creates a private cluster
# controlled by cell A through the tenant API, and enrolls a disposable edge
# from the stack's edge image into it, as scenario 51 does. Then:
#   1. the cluster's edge updates are held (edge_update_hold_until, what
#      HoldClusterEdgeUpdates sets before a move checks for open updates) and
#      its target becomes a release of the image's own Helmsman under a new
#      label: over three reconcile passes no update is sent; once the hold is
#      lifted, the update runs: the edge reports the new Helmsman, and the
#      warm-up fails at its deadline naming the refused probe, as Foghorn
#      never connects to the private stack address of a customer's edge
#      (RELEASE_PRIVATE_WARMUP_REFUSED in edge_release.sh).
#   2. a Mist release whose artifact server never answers keeps an update
#      open; `admin clusters reassign-control-cell` for the cluster holds its
#      edge updates, is refused naming the open update before Quartermaster is
#      asked to move it, and lifts the hold again, so the cluster is neither
#      moved, held nor switching.
# Catches: a cell that starts an edge update while its cluster moves, which
# the new cell would not know about and would start again; and a move that
# leaves a running update behind or a hold in place.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"
. "$STACK_LIB_DIR/extra_edge.sh"

need jq curl python3 sha256sum docker openssl || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
[ -S /var/run/docker.sock ] || { blocked 'a private edge needs the stack Docker socket'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }

run="move103-$(date +%s)-$RANDOM"
WORK="$STACK_STATE_DIR/$run"
mkdir -p "$WORK"
edge="$COMPOSE_PROJECT_NAME-$run" node="$run-edge" cluster="" staged=""
STALL="" STALL_PORT=18999
cleanup() {
  [ "${cleaned:-0}" = 0 ] || return 0
  cleaned=1
  [ -z "$STALL" ] || kill "$STALL" 2>/dev/null
  if [ -n "$cluster" ]; then
    pg_fixture quartermaster "UPDATE quartermaster.infrastructure_clusters SET edge_update_hold_until = NULL WHERE cluster_id = '$cluster'" >/dev/null
    pg_fixture quartermaster "DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id = '$cluster'" >/dev/null
  fi
  for v in $staged; do
    pg_fixture quartermaster "DELETE FROM quartermaster.edge_releases WHERE channel = 'stable' AND version = '$v'" >/dev/null
  done
  [ -z "$RELEASE_SRV" ] || kill "$RELEASE_SRV" 2>/dev/null
  [ -z "$cluster" ] || retire_extra_edge "$edge" "$node" "$cluster" || fail "retire the private edge $node"
}
on_exit() {
  local rc=$?
  cleanup
  [ "$FAIL" = 0 ] || rc=1
  exit "$rc"
}
trap on_exit EXIT

log '0. a fresh tenant creates a private cluster and enrolls an edge into it'
email=$(test_email "$run")
password="Stack-$(openssl rand -hex 8)"
cookies="$WORK/tenant.cookies"
code=$(jq -cn --arg e "$email" --arg p "$password" --argjson b "$(bot_fields)" \
  '{email:$e,password:$p,first_name:"Stack",last_name:"Move"} + $b' |
  curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/register")
[ "$code" = 201 ] || { fail "tenant registration returned $code"; finish; }
eventually 60 'verification email delivered' mail_seen "$email" || finish
code=$(jq -cn --arg t "$(mail_token "$email")" '{token:$t}' |
  curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
[ "$code" = 200 ] || { fail "verification returned $code"; finish; }
code=$(jq -cn --arg e "$email" --arg p "$password" --argjson b "$(bot_fields)" '{email:$e,password:$p} + $b' |
  curl -s -m 20 -c "$cookies" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login")
[ "$code" = 200 ] || { fail "tenant login returned $code"; finish; }
STACK_API_TOKEN=$(awk '$6=="access_token"{print $7}' "$cookies" | tail -1)
[ -n "$STACK_API_TOKEN" ] || { fail 'tenant login returned no session'; finish; }
export STACK_API_TOKEN
control_cluster=$(pg quartermaster "SELECT COALESCE(NULLIF(control_cell_id,''),NULLIF(cell_id,''),cluster_id) FROM quartermaster.infrastructure_clusters WHERE cluster_id='$CELL_A_CLUSTER'")
created=$(gql 'mutation($i:CreateEdgeClusterInput!){createEdgeCluster(input:$i){__typename ... on CreateEdgeClusterResponse{cluster{clusterId} bootstrapToken{token}} ... on ValidationError{message}}}' \
  "$(jq -cn --arg n "$run" --arg c "$control_cluster" '{i:{clusterName:$n,controlClusterId:$c}}')")
cluster=$(jq -r '.data.createEdgeCluster.cluster.clusterId // empty' <<<"$created")
enrollment=$(jq -r '.data.createEdgeCluster.bootstrapToken.token // empty' <<<"$created")
[ -n "$cluster" ] && [ -n "$enrollment" ] || { fail "create private cluster: $(jq -c 'del(.data.createEdgeCluster.bootstrapToken)' <<<"$created")"; finish; }
private_class() { [ "$(pg quartermaster "SELECT cluster_class FROM quartermaster.infrastructure_clusters WHERE cluster_id='$cluster'")" = tenant_private ]; }
check "$cluster is a tenant-private cluster" private_class
start_private_edge "$edge" "$node" "$cluster" "$enrollment" "$(openssl rand -hex 16)" || { fail 'start the private edge'; finish; }
private_seeded() { docker exec "$edge" test -s /data/state/config-seed.pb; }
eventually 420 'the private edge enrolls and persists ConfigSeed' private_seeded || finish
docker exec "$edge" /command/s6-svc -r /run/service/helmsman || { fail 'reconnect the private edge'; finish; }
private_ready() {
  [ "$(pg quartermaster "SELECT count(*) FROM quartermaster.infrastructure_nodes WHERE cluster_id='$cluster' AND node_id='$node' AND status='active'")" = 1 ] &&
    [ -n "$(pg "$FOGHORN_A_DB" "SELECT current_version FROM foghorn.node_components WHERE node_id='$node' AND component='helmsman'")" ]
}
eventually 300 'the private edge is active and reports its versions to cell A' private_ready || finish

# The release fixtures write targets for this cluster; the private edge is a
# plain container, so its staged artifacts come from the image the stack's
# own edge runs.
RELEASE_CLUSTER=$cluster
stage_target() { # stage_target <version> <components json>
  staged="$staged $1"
  local written
  written=$(pg_fixture quartermaster "INSERT INTO quartermaster.edge_releases (channel, version, components) VALUES ('stable', '$1', '$2'::jsonb);
    INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
      VALUES ('$cluster', 'stable', '$1', '{}', false)
      ON CONFLICT (cluster_id) DO UPDATE SET channel = EXCLUDED.channel, target_version = EXCLUDED.target_version,
        rollout_plan = EXCLUDED.rollout_plan, paused = false, updated_at = NOW()
      RETURNING 1")
  grep -q 1 <<<"$written"
}
hold_updates() { # hold_updates <on|off>
  local value=NULL written
  [ "$1" = on ] && value="NOW() + INTERVAL '10 minutes'"
  written=$(pg_fixture quartermaster "UPDATE quartermaster.infrastructure_clusters SET edge_update_hold_until = $value
    WHERE cluster_id = '$cluster' RETURNING 1")
  grep -q 1 <<<"$written"
}
row_of() {
  pg "$FOGHORN_A_DB" "SELECT phase || '|' || COALESCE(target_release, '') || '|' || COALESCE(last_error, '')
    FROM foghorn.node_update_state WHERE node_id = '$node'"
}
# helmsman_at <version> <release>: the private edge runs the Helmsman version,
# and the update ended as one of a customer's edge at a private address does.
helmsman_at() {
  local row version
  row=$(row_of)
  version=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(current_version, '') FROM foghorn.node_components
    WHERE node_id = '$node' AND component = 'helmsman'")
  echo "    helmsman $version | $row"
  [ "$row" = "failed|$2|$RELEASE_PRIVATE_WARMUP_REFUSED" ] && [ "$version" = "$1" ] && return 0
  case "$row" in "failed|$2|"*) return 2 ;; esac
  return 1
}

log '1. nothing starts while the cluster holds its edge updates'
hold_updates on || { fail 'hold the cluster edge updates'; finish; }
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18989 || { fail 'serve the staged artifacts'; finish; }
stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" ||
  { fail "pack the edge image's Helmsman"; finish; }
sum="sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-move"
since=$(utc_now)
stage_target "$version" "{\"helmsman\":$(release_component "$version-h" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
# The reconciler passes every minute.
sleep 180
check 'no update was sent while the cluster held its updates' test "$(release_sends "$since" "$node" "stable:$version" helmsman)" = 0
hold_updates off || { fail 'lift the hold'; finish; }
eventually 900 "the private edge reports Helmsman $version-h once the hold is lifted" helmsman_at "$version-h" "stable:$version" || finish

log '2. a move is refused while an edge update is open'
python3 - "$STALL_PORT" >"$WORK/stall.log" 2>&1 <<'PY' &
import http.server, sys, time
class Stall(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        time.sleep(3600)
http.server.ThreadingHTTPServer(("0.0.0.0", int(sys.argv[1])), Stall).serve_forever()
PY
STALL=$!
stall_base="${RELEASE_BASE%:*}:$STALL_PORT"
stalled="stack-$(date +%s)-move-mist"
stage_target "$stalled" "{\"mist\":$(release_component "$stalled-m" "$arch" "$stall_base/mist.tar.gz" "sha256:$(printf '0%.0s' $(seq 64))")}" ||
  { fail 'stage the stalled release'; finish; }
updating() { case "$(row_of)" in "updating|stable:$stalled|"* | "updating_restore|stable:$stalled|"*) ;; *) return 1 ;; esac; }
eventually 300 'the Mist update is open' updating || finish

# The move is an operator command: the fixture operator's session for
# Quartermaster, and the platform context's service token for the current
# cell's done proof, read from a cluster manifest as an operator's is.
jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$WORK/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the fixture operator'; finish; }
OPERATOR_TOKEN=$(awk '$6=="access_token"{print $7}' "$WORK/operator.cookies" | tail -1)
[ -n "$OPERATOR_TOKEN" ] || { fail 'operator login returned no access token'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"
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
    cluster: $control_cluster
clusters:
  $control_cluster:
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
    cluster: $control_cluster
YAML
cat >"$XDG_CONFIG_HOME/frameworks/config.yaml" <<EOF
current: stack
contexts:
  stack:
    name: stack
    persona: platform
    access_mode: local
    cluster_id: $control_cluster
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
move_out="$WORK/move.txt"
FW_USER_TOKEN="$OPERATOR_TOKEN" "$STACK_REPO/bin/cli" admin clusters reassign-control-cell "$cluster" --to "${CELL_B_CLUSTER:-other-cell}" >"$move_out" 2>&1
sed 's/^/    /' "$move_out"
check 'the move was refused and names the open update' grep -q "open edge updates ($node " "$move_out"
still=$(pg quartermaster "SELECT COALESCE(control_cell_id, '') || '|' || COALESCE(reassignment_state, '') || '|' ||
    (edge_update_hold_until IS NULL)::text FROM quartermaster.infrastructure_clusters WHERE cluster_id = '$cluster'")
echo "    control cell | reassignment | hold lifted: $still"
check 'the refused move left the cluster where it was, not switching and not held' test "$still" = "$control_cluster||true"
finish
