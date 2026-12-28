#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, needs a release whose artifact is missing from its server
# concurrency: exclusive
# services: edge foghorn quartermaster
# A Mist update that failed before Helmsman changed anything is sent again by
# Foghorn itself, a bounded number of times: the cluster's target becomes a
# release of a Mist package no edge has installed, but its artifact is
# missing from the artifact server, so every download fails and
# every result proves nothing changed (proven_unchanged). Foghorn sends the
# update five times in all: the retries come 1, 2, 4 and 8 minutes after the
# failure before them (each within a few reconcile passes of its wait), and
# after the fifth failure nothing more is sent. node_mist_sends counts five
# such failures and the attempt stays failed. Once the artifact is served, the
# edge still gets nothing until an operator retries or the target changes.
# Catches: a failure that changed nothing on the edge that stays failed until
# an operator retries it; a resend that does not wait its turn; and resends
# without an end.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum openssl || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }

trap 'rc=$?; release_cleanup || rc=1; exit "$rc"' EXIT

# unchanged_failures: the saved count of failures that changed nothing.
unchanged_failures() {
  pg "$FOGHORN_A_DB" "SELECT COALESCE(MAX(unchanged_count), 0) FROM foghorn.node_mist_sends
    WHERE node_id = '$RELEASE_NODE' AND target_release = '$target'"
}
# failed_unchanged <n>: the attempt is saved failed at the target and n
# failures that changed nothing are counted.
failed_unchanged() {
  local row count
  row=$(release_row "$RELEASE_NODE")
  count=$(unchanged_failures)
  echo "    $row | unchanged_count $count"
  case "$row" in "failed|$target|"*) ;; *) return 1 ;; esac
  [ "${count:-0}" = "$1" ]
}
# send_times: when each Mist update of the target was logged as sent to the
# edge, in Unix seconds, one per line in order.
send_times() {
  log_json_at "$since" "select(.msg == \"Sending node update\" and .node_id == \"$RELEASE_NODE\" and .target_release == \"$target\")
    | select(any(.components[]?; startswith(\"mist \"))) | .at" "${FOGHORN_A_SERVICES[@]}" |
    sort | python3 -c 'import sys, datetime
for line in sys.stdin:
    stamp = line.strip()[:26].rstrip("Z")
    print(int(datetime.datetime.fromisoformat(stamp).replace(tzinfo=datetime.timezone.utc).timestamp()))'
}

log "1. a Mist release whose artifact is never served"
arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18997 || { fail 'serve the staged artifacts'; finish; }
# A package no edge has installed. The image's own Mist package packs to the
# same bytes on every run, and an edge that installed it in an earlier
# scenario reports it installed and running without a download, so its update
# would succeed instead of failing.
openssl rand 4096 >"$RELEASE_DIR/staged-mist.tar.gz" || { fail 'write the staged artifact'; finish; }
sum="sha256:$(sha256sum "$RELEASE_DIR/staged-mist.tar.gz" | cut -d' ' -f1)"
version="stack-$(date +%s)-retry"
target="stable:$version"
since=$(utc_now)
release_target "$version" "{\"mist\":$(release_component "$version-m" "$arch" "$RELEASE_BASE/mist.tar.gz" "$sum")}" ||
  { fail 'stage the release'; finish; }
eventually 600 'the first failure is saved and counted as one that changed nothing' failed_unchanged 1 || finish
proven=$(pg "$FOGHORN_A_DB" "SELECT COUNT(*) FROM foghorn.node_update_results
  WHERE node_id = '$RELEASE_NODE' AND target_release = '$target'
    AND components @> '[{\"component\":\"mist\",\"success\":false,\"proven_unchanged\":true}]'::jsonb")
check "the saved result proves nothing changed (results with the proof: $proven)" test "${proven:-0}" -ge 1

log '2. Foghorn retries after 1, 2, 4 and 8 minutes and stops after the fifth failure'
# 15 minutes of waits plus a reconcile pass (one minute) per retry.
eventually 1500 'five failures that changed nothing are counted' failed_unchanged 5 || finish
# Any sixth send would come within a few passes.
sleep 240
mapfile -t sent < <(send_times)
echo "    sends at: ${sent[*]}"
check "the Mist update was sent five times (sent ${#sent[@]})" test "${#sent[@]}" = 5
check 'the count stayed at five' test "$(unchanged_failures)" = 5
waits=(60 120 240 480)
for i in 0 1 2 3; do
  [ -n "${sent[i + 1]:-}" ] || break
  gap=$((sent[i + 1] - sent[i]))
  # The retry is due its wait after the failure, which follows its send by a
  # download refusal; it goes out on the first pass after that.
  check "retry $((i + 1)) came ${gap}s after the send before it, at least ${waits[i]}s and within three passes of it" \
    test "$gap" -ge "${waits[i]}" -a "$gap" -le "$((waits[i] + 180))"
done

log '3. serving the artifact now changes nothing: the retries are used up'
mv "$RELEASE_DIR/staged-mist.tar.gz" "$RELEASE_DIR/mist.tar.gz" || { fail 'serve the artifact'; finish; }
sleep 180
mapfile -t sent < <(send_times)
check "still five sends after the artifact is served (sent ${#sent[@]})" test "${#sent[@]}" = 5
check 'the attempt is still failed' failed_unchanged 5
finish
