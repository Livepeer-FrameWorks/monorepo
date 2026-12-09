#!/usr/bin/env bash
# Static check: a scenario that rolls an edge release onto an edge it enrolls
# into a tenant-private cluster it creates (createEdgeCluster, then
# start_private_edge) waits for the end such an update has on the stack,
# RELEASE_PRIVATE_WARMUP_REFUSED (scripts/stack/edge_release.sh): the edge's
# address is on the stack's private network, Foghorn never connects to a
# private address of a customer's edge, so the warm-up fails at its deadline
# naming the refused probe and never ends idle.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-private-warmup-test.XXXXXX")" && pwd)
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

# updates_private_edge <file>: the scenario creates a tenant-private cluster,
# enrolls an edge with start_private_edge and stages an edge release.
updates_private_edge() {
  grep -q 'createEdgeCluster' "$1" && grep -q 'start_private_edge ' "$1" && grep -q 'release_component ' "$1"
}
# waits_for_refused_warmup <file>: the scenario compares an update's end with
# RELEASE_PRIVATE_WARMUP_REFUSED.
waits_for_refused_warmup() {
  grep -qF -- "\$RELEASE_PRIVATE_WARMUP_REFUSED" "$1"
}
private_update_ok() { ! updates_private_edge "$1" || waits_for_refused_warmup "$1"; }

# Fixtures: the check fails a private edge's update that waits for idle and
# passes one that waits for the refused warm-up, or an edge of the platform
# cluster.
cat >"$work/idle.sh" <<'EOF'
created=$(gql 'mutation($i:CreateEdgeClusterInput!){createEdgeCluster(input:$i){__typename}}' "$input")
start_private_edge "$edge" "$node" "$cluster" "$enrollment" password
stage_target "$v" "{\"helmsman\":$(release_component "$v-h" "$arch" "$url" "$sum")}"
ended() { [ "${row%%|*}" = idle ]; }
EOF
cat >"$work/refused.sh" <<'EOF'
created=$(gql 'mutation($i:CreateEdgeClusterInput!){createEdgeCluster(input:$i){__typename}}' "$input")
start_private_edge "$edge" "$node" "$cluster" "$enrollment" password
stage_target "$v" "{\"helmsman\":$(release_component "$v-h" "$arch" "$url" "$sum")}"
ended() { [ "$row" = "failed|stable:$v|$RELEASE_PRIVATE_WARMUP_REFUSED" ]; }
EOF
cat >"$work/platform.sh" <<'EOF'
start_private_edge "$edge" "$second" "$RELEASE_CLUSTER" token password
release_target "$v" "{\"mist\":$(release_component "$v-m" "$arch" "$url" "$sum")}"
ended() { [ "${row%%|*}" = idle ]; }
EOF
not_ok() { ! private_update_ok "$1"; }
expect "a private edge's update that waits for idle fails" not_ok "$work/idle.sh"
expect "a private edge's update that waits for the refused warm-up passes" private_update_ok "$work/refused.sh"
expect "an extra edge of the platform cluster may end idle" private_update_ok "$work/platform.sh"

every_private_update_waits_for_refusal() {
  local f ok=0
  for f in "$here"/scenarios/[0-9][0-9]-*.sh "$here"/scenarios/[0-9][0-9][0-9]-*.sh; do
    [ -e "$f" ] || continue
    if ! private_update_ok "$f"; then
      echo "      $(basename "$f") updates a tenant-private edge without waiting for RELEASE_PRIVATE_WARMUP_REFUSED"
      ok=1
    fi
  done
  return "$ok"
}
expect "every scenario that updates a tenant-private edge waits for its refused warm-up" every_private_update_waits_for_refusal

if [ "$failures" -gt 0 ]; then
  echo "private edge warm-up checks: $failures failed"
  exit 1
fi
echo "private edge warm-up checks: ok"
