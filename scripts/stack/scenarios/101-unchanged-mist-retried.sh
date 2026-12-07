#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, stages edge releases and updates an edge's Mist
# A Mist update that failed before Helmsman changed anything is sent again by
# Foghorn itself after a bounded wait: the cluster's target becomes a release
# of the edge image's Mist package under a new version label, but its artifact
# is missing from the artifact server, so Helmsman's download fails and its
# result proves nothing changed. The attempt is saved failed, its result is
# saved with proven_unchanged, and node_mist_sends counts one such failure.
# Once the artifact is served, Foghorn sends the Mist update again within its
# one-minute wait plus a few reconcile passes, and the edge ends idle at the
# new label after exactly two sends.
# Catches: a failure that changed nothing on the edge that stays failed until
# an operator retries it, and an automatic resend that does not wait or is
# not counted.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

trap release_cleanup EXIT

mist_at() {
  local row
  row=$(release_row "$RELEASE_NODE")
  echo "    mist $(release_mist_version "$RELEASE_NODE") | $row"
  [ "$(release_mist_version "$RELEASE_NODE")" = "$1" ] && [ "${row%%|*}" = idle ]
}
failed_unchanged() {
  local row proven count
  row=$(release_row "$RELEASE_NODE")
  proven=$(pg "$FOGHORN_A_DB" "SELECT COUNT(*) FROM foghorn.node_update_results
    WHERE node_id = '$RELEASE_NODE' AND target_release = '$target'
      AND components @> '[{\"component\":\"mist\",\"success\":false,\"proven_unchanged\":true}]'::jsonb")
  count=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(MAX(unchanged_count), 0) FROM foghorn.node_mist_sends
    WHERE node_id = '$RELEASE_NODE' AND target_release = '$target'")
  echo "    $row | proven results $proven | unchanged_count $count"
  case "$row" in "failed|$target|"*) ;; *) return 1 ;; esac
  [ "${proven:-0}" -ge 1 ] && [ "${count:-0}" = 1 ]
}

log "1. a Mist release whose artifact is not served yet"
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18997 || { fail 'serve the staged artifacts'; finish; }
sum=$(release_pack_image_mist staged-mist.tar.gz) || { fail "pack the edge image's Mist"; finish; }
version="stack-$(date +%s)-retry"
target="stable:$version"
since=$(utc_now)
release_target "$version" "{\"mist\":$(release_component "$version-m" "$arch" "$RELEASE_BASE/mist.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
eventually 600 'the failed attempt is saved with a result that proves nothing changed' failed_unchanged || finish

log '2. the artifact is served, and Foghorn sends the Mist update again by itself'
mv "$RELEASE_DIR/staged-mist.tar.gz" "$RELEASE_DIR/mist.tar.gz" || { fail 'serve the artifact'; finish; }
eventually 600 "the edge reports Mist $version-m and the update ended idle" mist_at "$version-m" || finish
sends=$(release_sends "$since" "$RELEASE_NODE" "$target" mist)
check "the Mist update was sent twice (sent $sends)" test "$sends" = 2
finish
