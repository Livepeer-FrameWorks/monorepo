#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, stages an edge release target and runs the host profile helper inside a stack edge
# Foghorn delivers the edge host profile with the cluster's release target,
# Helmsman spools it for the root helper and reports the helper's status, and
# `cluster edges rollout status` shows it apart from the release:
#   1. with an unpaused target, the edge spools Foghorn's revision; a stack
#      edge has no helper on its host, so rollout status shows
#      host_profile=unsupported (helper_missing) and the host profile verdict
#      says the revision is applied on none of the edges;
#   2. the helper run as root inside the edge applies the spool or fails, and
#      Foghorn reports exactly what the helper wrote: applied rD/D on success,
#      failed with the helper's reason otherwise.
# Every rollout status read checks the invariant that no edge shows
# host_profile=applied with an applied revision below the desired one.
# Catches: a profile Foghorn never delivers, a Helmsman that does not spool or
# report it, a missing helper reported as converged, and a release verdict
# that claims host convergence.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum tar awk || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"
stack_cli_cluster_context "$STACK_STATE_DIR/host-profile-$(date +%s)" "$RELEASE_CLUSTER" ||
  { fail 'write the stack CLI cluster context'; finish; }

SPOOL=/data/state/host-profile/desired.json
STATUS_DIR=/var/lib/frameworks/host-profile
cleanup() {
  release_cleanup
  # The helper's status and drop-ins live inside the edge container; without
  # the status the edge reports helper_missing again, as a stack edge does.
  stack_exec "$RELEASE_EDGE" rm -rf "$STATUS_DIR" /etc/sysctl.d/92-frameworks-edge-host-profile.conf
}
trap cleanup EXIT

STATUS_OUT="$STACK_STATE_DIR/host-profile-status-$(date +%s).txt"
rollout_status() {
  "$STACK_REPO/bin/cli" cluster edges rollout status --cluster-id "$RELEASE_CLUSTER" >"$STATUS_OUT" 2>&1
  sed 's/^/    /' "$STATUS_OUT"
}
# status_shows <pattern>: rollout status shows pattern on the edge's line.
status_shows() { grep -Eq "^ +$RELEASE_NODE +.*$1" "$STATUS_OUT"; }
# never_applied_below_desired: no edge line claims an applied host profile
# whose applied revision is below the desired one.
never_applied_below_desired() {
  ! grep -Eo 'host_profile=applied r[0-9]+/[0-9]+' "$STATUS_OUT" |
    awk -F'[r/]' '{ if ($(NF-1) + 0 < $NF + 0) { print; found = 1 } } END { exit !found }'
}
spooled_revision() {
  stack_exec "$RELEASE_EDGE" cat "$SPOOL" 2>/dev/null | jq -r '.profile.revision // empty'
}
has_spool() { [ -n "$(spooled_revision)" ]; }
# shows_status <pattern>: a fresh rollout status shows pattern on the edge.
shows_status() { rollout_status && status_shows "$1"; }

arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18908 || { fail 'serve the staged artifacts'; finish; }
# The edge spools only what Foghorn delivers in this run.
stack_exec "$RELEASE_EDGE" rm -f "$SPOOL"

log "1. an unpaused release target delivers the host profile; the stack edge has no helper"
# The target keeps the Mist the edge reports, so only the host profile moves.
current=$(release_mist_version "$RELEASE_NODE")
[ -n "$current" ] || { fail 'read the Mist version the edge reports'; finish; }
sum=$(release_pack_image_mist mist.tar.gz) || { fail "pack the image's Mist"; finish; }
release_target "stack-$(date +%s)-host-profile" "{\"mist\":$(release_component "$current" "$arch" "$RELEASE_BASE/mist.tar.gz" "$sum")}" ||
  { fail 'stage the release target'; finish; }
eventually 300 'the edge spools a host profile from Foghorn' has_spool || finish
revision=$(spooled_revision)
echo "    spooled host profile revision $revision"
eventually 120 'rollout status shows the missing helper' shows_status "host_profile=unsupported r0/$revision \\(helper_missing" || finish
check 'the host profile verdict is apart from the release verdict' grep -Eq "Host profile revision $revision applied on 0/[0-9]+ edge" "$STATUS_OUT"
check 'no edge shows an applied host profile below its desired revision' never_applied_below_desired

log '2. the helper applies the spool inside the edge; Foghorn reports what it wrote'
stack_exec "$RELEASE_EDGE" mkdir -p "$STATUS_DIR" || { fail 'create the helper status directory'; finish; }
stack_exec "$RELEASE_EDGE" /opt/frameworks/helmsman/helmsman host-profile apply --spool "$SPOOL" --status "$STATUS_DIR/status.json" ||
  { fail 'run the host profile helper'; finish; }
helper=$(stack_exec "$RELEASE_EDGE" cat "$STATUS_DIR/status.json") || { fail 'read the helper status'; finish; }
result=$(jq -r .result <<<"$helper") reason=$(jq -r '.reason // ""' <<<"$helper")
echo "    helper result=$result reason=$reason"
case "$result" in
  applied) want="host_profile=applied r$revision/$revision" ;;
  failed) want="host_profile=failed r0/$revision \\($reason" ;;
  *) fail "the helper wrote result $result for a spooled revision"; finish ;;
esac
eventually 120 "rollout status shows the helper's $result" shows_status "$want"
check 'no edge shows an applied host profile below its desired revision' never_applied_below_desired
finish
