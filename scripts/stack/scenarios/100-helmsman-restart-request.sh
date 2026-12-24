#!/usr/bin/env bash
# stack-scenario: manual
# staging: disruptive, rolls cell A's edge to the previous stable release and back through its release target, which ends as it was found
# tenant: run
# concurrency: exclusive
# services: edge foghorn quartermaster
# Foghorn asks a Helmsman to restart only when the process that installed a
# Helmsman update is still connected on its old stream well after the update's
# result was saved. The cluster's target becomes a release of the edge image's
# own Helmsman under a new version label: the edge's Helmsman restarts by
# itself, the update ends idle at that label, no Foghorn replica asked it to
# restart, and the edge logged no restart request.
# Catches: a restart request sent to a Helmsman that restarts by itself (each
# extra restart drops the control stream), and a warm-up that waits for the
# request instead of for the new Helmsman. The path where the old process does
# not restart is covered by TestRestartRequestOnlyOnTheStreamThatDeliveredTheResult
# and TestRestartRequestOnlyRestartsAPendingHelmsman; the stack has no way to
# keep an installed Helmsman from restarting.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum || finish
trap 'rc=$?; release_cleanup || rc=1; exit "$rc"' EXIT
if [ "${STACK_TARGET:-stack}" = staging ]; then
  release_begin || finish
else
  release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }
fi

helmsman_version() {
  pg "$FOGHORN_A_DB" "SELECT COALESCE(current_version, '') FROM foghorn.node_components
    WHERE node_id = '$RELEASE_NODE' AND component = 'helmsman'"
}
helmsman_at() {
  local row version
  row=$(release_row "$RELEASE_NODE")
  version=$(helmsman_version)
  echo "    helmsman $version | $row"
  case "$row" in "failed|stable:$1|"*) return 2 ;; esac
  [ "$version" = "$1" ] && [ "${row%%|*}" = idle ]
}

log "1. the edge updates its Helmsman"
if [ "${STACK_TARGET:-stack}" = staging ]; then
  version=$(release_previous) || { blocked "no stable release older than $RELEASE_FROM"; finish; }
  since=$(utc_now) before=$(helmsman_version) limit=1200
  release_point stable "$version" || { fail "point the edge release target at $version"; finish; }
  want=$WANT_HELMSMAN
  [ "$before" != "$want" ] || { blocked "$version has the Helmsman of $RELEASE_FROM, so nothing would update"; finish; }
else
  arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
  release_serve 18996 || { fail 'serve the staged artifacts'; finish; }
  stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" ||
    { fail "pack the edge image's Helmsman"; finish; }
  sum="sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)"
  version="stack-$(date +%s)-restart"
  since=$(utc_now)
  release_target "$version" "{\"helmsman\":$(release_component "$version-h" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$sum")}" ||
    { fail 'stage the release'; finish; }
  want="$version-h" limit=900
fi
eventually "$limit" "the edge reports Helmsman $want and the update ended idle" helmsman_at "$want" || finish

log '2. nobody asked the self-restarting Helmsman to restart'
check 'no Foghorn replica sent a restart request' \
  log_absent "$since" 'Asked Helmsman to restart into its installed update' "${FOGHORN_A_SERVICES[@]}"
check 'the edge received no restart request' \
  log_absent "$since" 'restart request|at Foghorn.s request' "$(helmsman_logs_of "$RELEASE_EDGE")"
finish
