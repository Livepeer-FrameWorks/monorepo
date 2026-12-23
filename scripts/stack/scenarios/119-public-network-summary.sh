#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, asserts exact platform-wide live totals, which any other traffic on staging changes
# The anonymous networkSummary GraphQL query reports the real platform: one
# published stream with one HLS viewer moves its live streams and viewers by
# exactly one and its broadcasting accounts by exactly one (the QA customer
# counts; only reserved identities and NETWORK_PUBLIC_TENANT_IDS, the demo
# tenant on this stack, are left out), its clusters and nodes equal
# Quartermaster's active public topology with the heartbeat freshness Bridge
# applies, no tenant id or stream identity appears in any window's result, and
# an unknown window is refused.
# tenant: qa
# concurrency: exclusive
# services: bridge commodore edge quartermaster
. "$(dirname "$0")/../lib.sh"
need ffmpeg jq curl python3 psql || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'requires an isolated stack'; finish; }
WORK="$STACK_STATE_DIR/public-summary-$(date +%s)"
mkdir -p "$WORK"
SID='' PUB='' VIEWER=''
cleanup() {
  [ -z "$VIEWER" ] || kill "$VIEWER" 2>/dev/null
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

# The query selects every field that can carry an identifier, so the privacy
# check below reads all of them.
SUMMARY_QUERY='query($window: NetworkSummaryWindow) { networkSummary(window: $window) {
  window { name } live { streams viewers nodesHealthy nodesTotal clusters activeBroadcasters }
  totals { uniqueViewers activeBroadcasters activeAccounts } series { activeBroadcasters }
  regions { region clusterIds } clusters { clusterId region live { streams viewers } }
  countries { countryCode viewerHours } } }'
# summary <window> sends networkSummary without credentials, writes the body
# to $WORK/<window>.json and the result to $WORK/<window>.result.json, and
# prints the HTTP status. The result file is empty when the query failed.
summary() {
  local code
  code=$(curl -s -m 30 -o "$WORK/$1.json" -w '%{http_code}' "$BRIDGE_URL/graphql" -H 'Content-Type: application/json' \
    --data "$(jq -cn --arg q "$SUMMARY_QUERY" --arg w "$1" '{query:$q, variables:{window:$w}}')")
  jq -c 'select(.errors == null) | .data.networkSummary // empty' "$WORK/$1.json" >"$WORK/$1.result.json" 2>/dev/null
  echo "$code"
}
live() {
  [ "$(summary LAST_24H)" = 200 ] && [ -s "$WORK/LAST_24H.result.json" ] || return 1
  jq -c '.live' "$WORK/LAST_24H.result.json"
}

BASE=$(live) || { fail 'read the summary before publishing'; finish; }
BASE_STREAMS=$(jq -r '.streams' <<<"$BASE")
BASE_VIEWERS=$(jq -r '.viewers' <<<"$BASE")
BASE_BROADCASTERS=$(jq -r '.activeBroadcasters' <<<"$BASE")
[[ "$BASE_STREAMS" =~ ^[0-9]+$ && "$BASE_VIEWERS" =~ ^[0-9]+$ && "$BASE_BROADCASTERS" =~ ^[0-9]+$ ]] || { fail "baseline live figures are not counts: $BASE"; finish; }
# The scenario runs as the stack-qa customer (scripts/stack/bootstrap.yaml).
# docker-compose.stack.yml sets Bridge's NETWORK_PUBLIC_TENANT_IDS to the demo
# tenant, and Bridge always leaves out the reserved system, anonymous and
# service identities, so this tenant is counted and its stream adds one.
case "$STACK_TENANT_ID" in
  "${DEMO_TENANT_ID:-5eed517e-ba5e-da7a-517e-ba5eda7a0001}" | 00000000-0000-0000-0000-00000000000[012])
    fail "scenario tenant $STACK_TENANT_ID is one the summary leaves out; it must run as the QA customer"
    finish
    ;;
esac

S=$(create_stream "stack-public-summary-$(date +%s)" false OFF)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail 'create the summary stream'; finish; }
IN=$(internal_name_of "$UUID")
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 30 900) || { fail 'admit the publisher'; finish; }
open_viewer() {
  MEDIA=$(hls_session_url "$EDGE_A_URL/hls/live+$IN/index.m3u8")
  [ -n "$MEDIA" ]
}
eventually 90 'one HLS viewer opens on the origin edge' open_viewer || finish
hls_poll "$MEDIA" >"$WORK/viewer.log" &
VIEWER=$!
viewer_healthy() { [ "$(hls_poll_state "$WORK/viewer.log" 0)" = ok ]; }
eventually 30 'the viewer receives TS segments' viewer_healthy || finish

live_moved() {
  local now
  now=$(live) || return 1
  if ! jq -e --argjson s "$((BASE_STREAMS + 1))" --argjson v "$((BASE_VIEWERS + 1))" --argjson b "$((BASE_BROADCASTERS + 1))" \
    '.streams==$s and .viewers==$v and .activeBroadcasters==$b' <<<"$now" >/dev/null; then
    echo "    live $now, want streams $((BASE_STREAMS + 1)) viewers $((BASE_VIEWERS + 1)) activeBroadcasters $((BASE_BROADCASTERS + 1))"
    return 1
  fi
}
eventually 120 'live streams, viewers and broadcasting accounts count the published stream, its viewer and its account once' live_moved || finish

# Bridge lists the active public-topology clusters and every node in them; a
# node is healthy while its last heartbeat is at most five minutes old.
topology_matches() {
  local want got
  want=$(pg quartermaster "SELECT json_build_object(
      'clusters', (SELECT COALESCE(json_agg(cluster_id ORDER BY cluster_id), '[]') FROM quartermaster.infrastructure_clusters WHERE public_topology AND is_active),
      'nodes', (SELECT count(*) FROM quartermaster.infrastructure_nodes n JOIN quartermaster.infrastructure_clusters c USING (cluster_id) WHERE c.public_topology AND c.is_active),
      'healthy', (SELECT count(*) FROM quartermaster.infrastructure_nodes n JOIN quartermaster.infrastructure_clusters c USING (cluster_id)
        WHERE c.public_topology AND c.is_active AND n.last_heartbeat >= (now() AT TIME ZONE 'UTC') - interval '5 minutes'))") || return 1
  [ "$(summary LAST_24H)" = 200 ] && [ -s "$WORK/LAST_24H.result.json" ] || return 1
  got=$(jq -c '{clusters: ([.clusters[].clusterId] | sort), nodes: .live.nodesTotal, healthy: .live.nodesHealthy, count: .live.clusters}' "$WORK/LAST_24H.result.json") || return 1
  if ! jq -e --argjson w "$want" '.clusters==$w.clusters and .count==($w.clusters|length) and .nodes==$w.nodes and .healthy==$w.healthy and ($w.clusters|length)>0' <<<"$got" >/dev/null; then
    echo "    summary $got, Quartermaster $want"
    return 1
  fi
}
eventually 60 'clusters and nodes equal the active public topology' topology_matches || finish

TENANTS=$(pg quartermaster "SELECT id::text FROM quartermaster.tenants") || { fail 'list tenant ids'; finish; }
[ -n "$TENANTS" ] || { fail 'Quartermaster lists no tenants'; finish; }
for window in LAST_24H LAST_7D LAST_30D LAST_90D; do
  public_body() {
    local id
    [ "$(summary "$window")" = 200 ] && [ -s "$WORK/$window.result.json" ] || { echo "    $window: $(cat "$WORK/$window.json")"; return 1; }
    while IFS= read -r id; do
      [ -z "$id" ] || ! grep -qiF "$id" "$WORK/$window.json" || { echo "    $window body carries tenant $id"; return 1; }
    done <<<"$TENANTS"
    ! grep -qF -e "$UUID" -e "$IN" -e "$SID" "$WORK/$window.json" || { echo "    $window body carries the stream identity"; return 1; }
  }
  check "$window summary answers without credentials and is free of tenant and stream ids" public_body
  # Account counters are counts, every broadcaster is an active account, and
  # no bucket has more broadcasters than its window. The live count reads
  # current state while the totals read rollups, so the two are not compared.
  account_counts() {
    jq -e '.totals as $t | ($t.activeBroadcasters | type == "number" and . >= 0)
      and $t.activeAccounts >= $t.activeBroadcasters
      and all(.series[]; .activeBroadcasters <= $t.activeBroadcasters)
      and (.live.activeBroadcasters | type == "number" and . >= 0)' "$WORK/$window.result.json" >/dev/null ||
      { echo "    $window: $(jq -c '{live: .live.activeBroadcasters, totals}' "$WORK/$window.result.json")"; return 1; }
  }
  check "$window account counters are consistent counts" account_counts
done

bogus_refused() {
  summary bogus >/dev/null
  jq -e '.data.networkSummary == null and (.errors | length) > 0' "$WORK/bogus.json" >/dev/null
}
check 'an unknown window is refused with a GraphQL error' bogus_refused
finish
