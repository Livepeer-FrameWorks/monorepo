#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, stages edge releases and updates an edge's Helmsman
# concurrency: exclusive
# services: edge foghorn quartermaster
# Only the Foghorn replica that holds an edge's control connection sends its
# updates: cell A runs two Foghorn replicas, the cluster's target becomes a
# release of the edge image's own Helmsman under a new version label, and the
# update ends idle at that label. Every "Sending node update" line for the
# edge carries an attempt ID, no replica relayed or was asked to deliver an
# update, and the edge's Helmsman refused none, so each update carried the
# update connection ID its stream announced.
# Catches: an update relayed through the peer replica, which reached
# Helmsman without its attempt ID and could arrive after a newer update and
# install an older Helmsman; and an update sent without the connection ID
# that Helmsman then refuses.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }
[ "${#FOGHORN_A_SERVICES[@]}" -ge 2 ] || { blocked 'cell A runs one Foghorn replica, so nothing could be relayed'; finish; }

trap release_cleanup EXIT

# helmsman_at <version>: the edge reports Helmsman at version and its update
# ended idle.
helmsman_at() {
  local row version
  row=$(release_row "$RELEASE_NODE")
  version=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(current_version, '') FROM foghorn.node_components
    WHERE node_id = '$RELEASE_NODE' AND component = 'helmsman'")
  echo "    helmsman $version | $row"
  case "$row" in "failed|stable:$1|"*) return 2 ;; esac
  [ "$version" = "$1" ] && [ "${row%%|*}" = idle ]
}

log "1. the edge updates its Helmsman to the image's own build under a new label"
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18995 || { fail 'serve the staged artifacts'; finish; }
stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" ||
  { fail "pack the edge image's Helmsman"; finish; }
sum="sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-helmsman"
since=$(utc_now)
release_target "$version" "{\"helmsman\":$(release_component "$version-h" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
eventually 900 "the edge reports Helmsman $version-h and the update ended idle" helmsman_at "$version-h" || finish

log '2. each update was sent once, by the replica with the connection, with its IDs'
sends=$(log_json "$since" "select(.msg == \"Sending node update\" and .node_id == \"$RELEASE_NODE\" and .target_release == \"stable:$version\")
  | [.replica, .attempt_id] | @tsv" "${FOGHORN_A_SERVICES[@]}")
echo "$sends" | sed 's/^/    sent by /'
check 'the update was sent' test -n "$sends"
check 'every send carried an attempt ID' test -z "$(printf '%s\n' "$sends" | awk -F'\t' 'NF && $2 == ""')"
check 'no replica relayed an update or was asked to deliver one' \
  log_absent "$since" '"command_type":"desired_state_update"' "${FOGHORN_A_SERVICES[@]}"
check "the edge's Helmsman refused no update" log_absent "$since" 'Refused desired state update' "$RELEASE_EDGE"
finish
