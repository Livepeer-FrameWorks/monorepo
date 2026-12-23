#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, needs the stack's own Livepeer chain fixture
# concurrency: exclusive
# services: bridge cli commodore decklog edge foghorn livepeer network-observer periscope purser
# The Livepeer network-observation pipeline end to end. The coordinator reads
# its catalog from the stack chain (scripts/stack/livepeer-chain.py: an
# orchestrator with a documentation-range IP-literal URI, an unresolvable
# hostname, and cell B's stack orchestrator by hostname).
#
# The released network-prober (compose service network-prober, configured as
# its deploy/network-prober.env.example describes, allowed the slot's subnet)
# runs beside the stack. It registers by polling GET /v1/work, resolves the
# catalog, and dials its assignments directly: cell B's orchestrator answers
# discovery from the socket the prober pinned with the offchain identity the
# chain lists for it (-ethOrchAddr), so the check is a qualifying success that
# leaves the endpoint up; the documentation-range endpoint is refused before
# dialing; the unresolvable hostname fails its DNS cycle. Its results, DNS
# cycle and heartbeat travel its spool, the coordinator, Decklog and Kafka to
# Periscope and the public route.
#
# A scripted prober speaking the same protocol covers what the real one cannot
# produce here: credentials it would never send (a wrong secret), an exact
# replay and a conflicting reuse of a batch ID, and a success with a price
# quote, which an orchestrator quotes only with a configured price. Its ID
# sorts before the real prober's, so while it polls the coordinator assigns it
# every endpoint; the real prober's checks are asserted before it starts.
#
# Cell A's go-livepeer gateway reports to Decklog with the identity and Decklog
# settings the CLI renders for a production gateway (docker-compose.stack.yml);
# a stream published to cell A's edge is transcoded through it, so the gateway
# rows are its own discovery, state, admission decision, dispatched attempts,
# accepted segments and heartbeat. Then:
#   - every observation lands once in periscope.network_observations with the
#     reported facts;
#   - every gateway row is attributed to the socket the gateway dialed
#     (livepeer-orch-a), the stream's attempts and accepted segments carry the
#     stream tenant and work accounting, each accepted segment's pixels equal
#     its dispatched attempt's returned pixels, and the gateway's heartbeat
#     lands as a coverage row;
#   - the rollup loop's 5-minute and hourly snapshots and the work snapshots
#     equal the deduplicated raw rows;
#   - Bridge's anonymous livepeerNetwork query returns the chain orchestrators
#     from the inventory, both probers' results, and the gateway's discovery,
#     segments and accepted work, for the raw window and for a window old
#     enough to be served from the snapshots, without raw observer identities
#     or the stream's name; livepeerNetworkDiagnostics refuses an anonymous
#     caller;
#   - the public GraphQL orchestrator fields answer with the gateway's vantage
#     and instance, and its performance series counts the gateway's discovery
#     and attempts exactly as the raw rows and the public route do.
# Catches: any break between the gateway's Decklog client, the prober binary,
# coordinator, Decklog, Kafka, periscope-ingest, the rollup loop,
# periscope-query and Bridge, a replay counted twice, GraphQL history diverging
# from the public route, and observer identities leaking onto the public route.
# Priced work (its own section below): the offchain stack orchestrators quote
# -pricePerUnit=1500 -pixelsPerUnit=1000 without tickets, so every attempt that
# returned pixels carries a service charge of returned pixels x 3/2 wei and a
# known zero ticket credit; the rollups, the public work summaries (raw
# and from snapshots) and the public GraphQL instance price carry the same.
# Cell A's orchestrator keeps the zero address an offchain orchestrator reports
# without -ethOrchAddr.
# Manual: it waits for the rollup loop's five-minute pass.
. "$(dirname "$0")/../lib.sh"

need curl jq python3 psql ffmpeg || finish

: "${NETWORK_OBSERVER_URL:=http://network-observer:18024}"
: "${LIVEPEER_CHAIN_URL:=http://livepeer-chain:8545}"
: "${NETWORK_OBSERVATION_NETWORK:=42161}"
: "${NETWORK_OBSERVATION_ENVIRONMENT:=stack}"
SECRET=${NETWORK_OBSERVER_SECRET:-}
[ -n "$SECRET" ] || { blocked "stack-runner has no NETWORK_OBSERVER_SECRET"; finish; }
stack_service_exists network-observer || { blocked "the slot runs no network-observer"; finish; }
stack_service_exists network-prober || { blocked "the slot runs no network-prober"; finish; }
TENANT=$STACK_TENANT_ID
NET=$NETWORK_OBSERVATION_NETWORK
ENVN=$NETWORK_OBSERVATION_ENVIRONMENT
PROBER=stack-prober-eu
REGION=stack-eu
# The real prober's identity, as docker-compose.stack.yml configures it.
REAL_PROBER=stack-prober-real
REAL_REGION=stack-us
# Cell A's gateway identity and orchestrator, as docker-compose.stack.yml
# configures them.
GATEWAY=stack-lp-a
GATEWAY_REGION=eu-west
ORCH_URI=https://livepeer-orch-a:8935
ORCH_IP=$(python3 -c 'import socket; print(socket.gethostbyname("livepeer-orch-a"))')
SINCE=$(utc_now)
RUN_START=$(date -u +%s)
work_dir=$(mktemp -d)
SID="" PUB="" STOPPED_PROBER=""
start_real_prober() {
  [ -n "$STOPPED_PROBER" ] || return 0
  docker start "$STOPPED_PROBER" >/dev/null && STOPPED_PROBER=""
}
cleanup() {
  start_real_prober
  [ -n "$PUB" ] && kill "$PUB" 2>/dev/null
  [ -n "$SID" ] && delete_stream "$SID"
  rm -rf "$work_dir"
}
trap cleanup EXIT

now_rfc3339() { date -u +%Y-%m-%dT%H:%M:%S.%NZ; }
new_id() { cat /proc/sys/kernel/random/uuid; }
# The coordinator derives the IDs of the events it emits for a batch from the
# batch's IDs (uuid.NewSHA1 over the OID namespace, i.e. a version-5 UUID).
derived_id() { python3 -c 'import sys, uuid; print(uuid.uuid5(uuid.NAMESPACE_OID, sys.argv[1]))' "$1"; }
# observer <method> <path> <secret> [body file]: prints the HTTP status; the
# response body is in $work_dir/body.
observer() {
  local args=(-s -m 20 -o "$work_dir/body" -w '%{http_code}' -X "$1" -H "Authorization: Bearer $3")
  [ -n "${4:-}" ] && args+=(-H 'Content-Type: application/json' --data-binary "@$4")
  curl "${args[@]}" "$NETWORK_OBSERVER_URL$2"
}
body() { cat "$work_dir/body"; }
# livepeer_public <out file> [variables json]: sends GetLivepeerNetwork with its
# fragments, as the network explorer does, without credentials; writes the
# livepeerNetwork result to <out file> and prints the HTTP status, with
# "-error" appended when the result carries GraphQL errors.
OPERATIONS="$STACK_LIB_DIR/../../pkg/graphql/operations"
# The explorer's Houdini build removes masking directives from fragment spreads.
LIVEPEER_QUERY=$(sed -E '/^[[:space:]]*\.\.\./s/[[:space:]]+@mask_disable([[:space:]]|$)/\1/g' \
  "$OPERATIONS/queries/GetLivepeerNetwork.gql" "$OPERATIONS"/fragments/Livepeer*Fields.gql) || exit 1
livepeer_public() {
  local code
  code=$(curl -s -m 30 -o "$work_dir/livepeer.response" -w '%{http_code}' "$BRIDGE_URL/graphql" -H 'Content-Type: application/json' \
    --data "$(jq -cn --arg q "$LIVEPEER_QUERY" --argjson v "${2:-{\}}" '{query:$q, operationName:"GetLivepeerNetwork", variables:$v}')")
  if jq -e '.errors == null and .data.livepeerNetwork != null' "$work_dir/livepeer.response" >/dev/null 2>&1; then
    jq -c '.data.livepeerNetwork' "$work_dir/livepeer.response" >"$1"
    echo "$code"
  else
    local detail
    detail=$(jq -c '.errors // {livepeerNetwork: .data.livepeerNetwork}' "$work_dir/livepeer.response" 2>/dev/null) ||
      detail=$(head -c 500 "$work_dir/livepeer.response" 2>/dev/null)
    echo "    livepeerNetwork HTTP $code: ${detail:0:2000}" >&2
    echo "$code-error"
  fi
}
# livepeer_window <start epoch> <end epoch> [resource ip region]: the
# livepeerNetwork variables of a window and optional filters.
livepeer_window() {
  jq -cn --arg s "$(date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ)" --arg e "$(date -u -d "@$2" +%Y-%m-%dT%H:%M:%SZ)" \
    --arg o "${3:-}" --arg ip "${4:-}" --arg r "${5:-}" \
    '{start:$s, end:$e} + (if $o != "" then {resource:$o} else {} end) + (if $ip != "" then {ip:$ip} else {} end) + (if $r != "" then {region:$r} else {} end)'
}

CHAIN=$(curl -s -m 10 "$LIVEPEER_CHAIN_URL/orchestrators")
ORCH_A=$(echo "$CHAIN" | jq -r '.orchestrators[0].address | ascii_downcase')
URI_A=$(echo "$CHAIN" | jq -r '.orchestrators[0].uri')
IP_A=$(echo "$CHAIN" | jq -r '.orchestrators[0].ip')
ORCH_B=$(echo "$CHAIN" | jq -r '.orchestrators[1].address | ascii_downcase')
URI_B=$(echo "$CHAIN" | jq -r '.orchestrators[1].uri')
ORCH_C=$(echo "$CHAIN" | jq -r '.orchestrators[2].address | ascii_downcase')
URI_C=$(echo "$CHAIN" | jq -r '.orchestrators[2].uri')
[ -n "$ORCH_A" ] && [ "$ORCH_A" != null ] && [ -n "$ORCH_B" ] && [ "$ORCH_B" != null ] && [ -n "$ORCH_C" ] && [ "$ORCH_C" != null ] ||
  { fail "stack chain lists no orchestrators: $CHAIN"; finish; }
# Cell B's orchestrator, as the real prober resolves its catalog URI.
IP_C=$(python3 -c 'import socket, sys, urllib.parse; print(socket.gethostbyname(urllib.parse.urlsplit(sys.argv[1]).hostname))' "$URI_C")

log "credentials"
check "work polling with a wrong secret is refused" [ "$(observer GET "/v1/work?observer_id=$PROBER&region=$REGION" wrong-secret)" = 401 ]
BAD_ID=$(new_id)
jq -cn --arg id "$BAD_ID" --arg o "$PROBER" --arg at "$(now_rfc3339)" \
  '{id:$id, observer_id:$o, report:{kind:"heartbeat", observed_at:$at, cadence_seconds:60, healthy:true}}' >"$work_dir/bad.json"
check "ingest with a wrong secret is refused" [ "$(observer POST /v1/observations wrong-secret "$work_dir/bad.json")" = 401 ]
check "inventory with a wrong secret is refused" [ "$(observer GET /v1/inventory wrong-secret)" = 401 ]
check "the refused batch left no ingest receipt" \
  [ "$(pg network_observer "SELECT count(*) FROM network_observer.ingest_receipts WHERE tenant_id='$TENANT' AND id='$BAD_ID'")" = 0 ]
# A query outside the anonymous allowlist without credentials is answered with
# the x402 payment challenge, never with data.
diag=$(curl -s -m 20 -o "$work_dir/diagnostics.json" -w '%{http_code}' "$BRIDGE_URL/graphql" -H 'Content-Type: application/json' \
  --data '{"query":"{ livepeerNetworkDiagnostics { observations { observerId } } }"}')
diagnostics_refused() { [ "$diag" = 402 ] && ! jq -e '.data' "$work_dir/diagnostics.json" >/dev/null 2>&1; }
check "livepeerNetworkDiagnostics refuses an anonymous caller (HTTP $diag)" diagnostics_refused

log "catalog"
catalog_read() {
  [ "$(observer GET /v1/inventory "$SECRET")" = 200 ] || return 1
  body | jq -e --arg a "$ORCH_A" --arg ua "$URI_A" --arg ia "$IP_A" --arg b "$ORCH_B" --arg ub "$URI_B" \
    --arg c "$ORCH_C" --arg uc "$URI_C" --arg n "$NET" --arg e "$ENVN" '
    .network == $n and .environment == $e
    and any(.resources[]; .id == $a and .uri == $ua and .active and .catalog_source == "contract")
    and any(.resources[]; .id == $b and .uri == $ub and .active and .catalog_source == "contract")
    and any(.resources[]; .id == $c and .uri == $uc and .active and .catalog_source == "contract")
    and any(.endpoints[]; .resource.id == $a and .ip == $ia)' >/dev/null
}
eventually 120 "the coordinator's catalog lists the chain orchestrators and the IP-literal endpoint" catalog_read || finish

log "the real network-prober"
NS="tenant_id='$TENANT' AND provider='livepeer' AND network_id='$NET' AND environment='$ENVN'"
REAL_NS="$NS AND producer_kind='prober' AND gateway_id='$REAL_PROBER' AND gateway_region='$REAL_REGION'"
# The real prober has polled since the stack started; these checks finish
# before this scenario's scripted prober polls and takes over the assignments.
real_registered() {
  [ "$(observer GET /v1/inventory "$SECRET")" = 200 ] || return 1
  body | jq -e --arg o "$REAL_PROBER" --arg r "$REAL_REGION" \
    'any(.observers[]; .id == $o and .kind == "prober" and .region == $r and (now - (.last_seen | sub("\\.[0-9]+"; "") | fromdateiso8601)) < 60)' >/dev/null
}
eventually 120 "$REAL_PROBER registered through GET /v1/work and keeps polling" real_registered
real_endpoint() {
  [ "$(observer GET /v1/inventory "$SECRET")" = 200 ] || return 1
  body | jq -e --arg c "$ORCH_C" --arg ip "$IP_C" \
    'any(.endpoints[]; .resource.id == $c and .ip == $ip and .status == "up" and .failure_streak == 0 and (.last_success | startswith("0001") | not))' >/dev/null
}
eventually 240 "its DNS answer for $URI_C created endpoint $IP_C, up after its successful discovery" real_endpoint ||
  echo "    endpoints: $(body | jq -c --arg c "$ORCH_C" '[.endpoints[] | select(.resource.id == $c) | {ip, status, failure_streak, checks}]')"
real_discovery() {
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $REAL_NS AND kind='discovery'
    AND resource_id='$ORCH_C' AND endpoint_uri='$URI_C' AND resolved_ip='$IP_C'
    AND success=1 AND qualifying=1 AND failure_kind='' AND latency_ms > 0")" -ge 1 ]
}
eventually 120 "its discovery RPC to $IP_C, pinned to that socket and identified as $ORCH_C, reached Periscope as a qualifying success" real_discovery
real_policy() {
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $REAL_NS AND kind='discovery'
    AND resource_id='$ORCH_A' AND resolved_ip='$IP_A' AND success=0 AND qualifying=0 AND failure_kind='endpoint_policy'")" -ge 1 ]
}
eventually 120 "it refused the documentation-range $IP_A before dialing, as a non-qualifying observation" real_policy
real_reports() {
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $REAL_NS AND kind='coverage' AND success=1
    AND JSONExtractString(private_data, 'report_kind') = 'heartbeat' AND timestamp >= toDateTime($RUN_START - 120)")" -ge 1 ] &&
    [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $REAL_NS AND kind='coverage'
      AND JSONExtractString(private_data, 'report_kind') = 'dns_cycle'
      AND JSONExtractUInt(private_data, 'expected') >= 3 AND JSONExtractUInt(private_data, 'failed') >= 1")" -ge 1 ]
}
eventually 120 "its heartbeat and DNS cycle (the unresolvable $URI_B counted failed) are coverage rows" real_reports
real_public() {
  local raw qualifying_successes qualifying_failures
  [ "$(livepeer_public "$work_dir/real.json")" = 200 ] || return 1
  raw=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $NS AND kind='discovery' AND resource_id='$ORCH_C'
    AND resolved_ip='$IP_C' AND gateway_region='$REAL_REGION' AND timestamp >= now() - INTERVAL 1 DAY")
  read -r qualifying_successes qualifying_failures <<<"$(ch "SELECT countIf(success=1 AND qualifying=1), countIf(success=0 AND qualifying=1) FROM periscope.network_observations FINAL WHERE $NS AND kind='discovery'
    AND resource_id='$ORCH_C' AND resolved_ip='$IP_C' AND gateway_region='$REAL_REGION' AND timestamp >= now() - INTERVAL 1 DAY FORMAT TSV")"
  jq -e --arg c "$ORCH_C" --arg ip "$IP_C" --arg r "$REAL_REGION" --argjson n "${raw:-0}" --argjson s "${qualifying_successes:-0}" --argjson f "${qualifying_failures:-0}" '
    $n >= 1 and $s >= 1
    and ([.history.summaries[] | select(.kind == "discovery" and .resourceId == $c and .ip == $ip and .region == $r)]
      | (map(.samples) | add) == $n and (map(.failures) | add) == $f and (map(.successes) | add) == $s)
    and any(.inventory.resources[]; .id == $c)
    and any(.inventory.endpoints[]; .resource.id == $c and .ip == $ip and .status == "up" and .checks == null)
    and any(.inventory.observers[]; .kind == "prober" and .region == $r)' "$work_dir/real.json" >/dev/null
}
eventually 90 "Bridge's public livepeerNetwork carries its $REAL_REGION cohort for $IP_C (the raw counts), the endpoint and its measurement site" real_public
real_private() { ! grep -qE "$PROBER|$REAL_PROBER" "$work_dir/real.json"; }
check "the public result names neither prober" real_private

log "scripted prober: credentials, replay and a quoted success"
check "the scripted prober registers by polling for work" [ "$(observer GET "/v1/work?observer_id=$PROBER&region=$REGION" "$SECRET")" = 200 ]
assigned() {
  [ "$(observer GET "/v1/work?observer_id=$PROBER&region=$REGION" "$SECRET")" = 200 ] || return 1
  body >"$work_dir/work.json"
  jq -e --arg ia "$IP_A" --arg o "$PROBER" '
    any(.assignments[]; .endpoint.ip == $ia and .observer_id == $o and (.signature | length) == 64)' "$work_dir/work.json" >/dev/null
}
# The lowest-ID healthy prober takes each new cycle; the real prober's last
# cycle of $IP_A was non-qualifying, so the next one is due within a minute.
eventually 300 "the scripted prober is assigned a discovery check of $IP_A" assigned || finish

# result_batch <batch id> <result id> <ip> <success> <latency> <failure kind>:
# one assignment's result, shaped as internal/prober posts it (the signed
# assignment snapshot included).
result_batch() {
  jq -c --arg id "$1" --arg rid "$2" --arg ip "$3" --argjson ok "$4" --argjson ms "$5" --arg fk "$6" \
    --arg o "$PROBER" --arg at "$(now_rfc3339)" '
    (.assignments | map(select(.endpoint.ip == $ip)) | first) as $a
    | {id:$id, observer_id:$o, results:[{
        assignment:$a, id:$rid, assignment_id:$a.id, endpoint_id:$a.endpoint.id,
        check:({observer_id:$o, observed_at:$at, success:$ok, qualifying:true, latency_ms:$ms}
          + (if $ok then {actual_ip:$ip} else {failure_kind:$fk} end))}
        + (if $ok then {quote:{numerator:"1200", denominator:"1", currency:"ETH", unit:"pixel", observed_at:$at},
            capabilities:["h264"], hardware:"stack-gpu"} else {} end)]}' "$work_dir/work.json"
}

log "durable receipt isolates poisoned records and carries control health"
# The batch envelope preserves original bytes; bad timestamps are terminal in
# the inbox rather than a retryable error that obstructs the prober's queue.
python3 - "$PROBER" "$work_dir" <<'POISON'
import base64,datetime,json,pathlib,sys,uuid
observer,directory=sys.argv[1:]
now=datetime.datetime.now(datetime.timezone.utc)
records=[]
for i in range(102):
    at=now+datetime.timedelta(hours=1) if i<101 else now
    record={"id":str(uuid.uuid4()),"observer_id":observer,"report":{"kind":"heartbeat","observed_at":at.isoformat(),"healthy":True}}
    records.append(json.dumps(record,separators=(",",":")).encode())
root=pathlib.Path(directory)
root.joinpath("poison-ids").write_text(",".join("'"+json.loads(raw)["id"]+"'" for raw in records[:101]))
root.joinpath("healthy-id").write_text(json.loads(records[-1])["id"])
for offset in (0,64):
    root.joinpath(f"bulk-{offset}.json").write_text(json.dumps({"records":[base64.b64encode(raw).decode() for raw in records[offset:offset+64]]}))
POISON
for offset in 0 64; do
  check "bulk records have separate durable receipts ($offset)" [ "$(observer POST /v1/observation-batches "$SECRET" "$work_dir/bulk-$offset.json")" = 200 ]
  check "every bulk record received a committed acknowledgement" json_has "$(body)" '.results | length > 0 and all(.accepted == true)'
done
POISON_IDS=$(cat "$work_dir/poison-ids")
HEALTHY_ID=$(cat "$work_dir/healthy-id")
poison_isolated() {
  [ "$(pg network_observer "SELECT count(*) FROM network_observer.observation_inbox WHERE tenant_id='$TENANT' AND id IN ($POISON_IDS) AND status='rejected' AND error_code='CLOCK_INVALID' AND payload IS NULL")" = 101 ] &&
  [ "$(pg network_observer "SELECT status FROM network_observer.observation_inbox WHERE tenant_id='$TENANT' AND id='$HEALTHY_ID'")" = applied ]
}
eventually 60 "101 invalid clocks become terminal and the following healthy record applies" poison_isolated
# Work health bypasses measurement delivery. Restore healthy state immediately
# after observing degradation so subsequent discovery checks remain eligible.
# The coordinator ignores a sequence it has already passed, also one of an
# earlier run on this stack.
DELIVERY_SEQUENCE=$(date -u +%s)
jq -cn --arg id "$PROBER" --arg region "$REGION" --argjson n "$DELIVERY_SEQUENCE" '{observer_id:$id,region:$region,delivery:{sequence:$n,capacity_available:false,pending_records:9999}}' >"$work_dir/control.json"
check "control health uses the independent POST work path" [ "$(observer POST /v1/work "$SECRET" "$work_dir/control.json")" = 200 ]
check "the receiver advertises bounded bulk capability" json_has "$(body)" '.control_version == 2 and .ingest_batch_records == 64 and .ingest_batch_bytes > 0'
check "current delivery degradation is visible immediately" [ "$(observer GET /v1/inventory "$SECRET")" = 200 ]
check "recent work polling cannot hide delayed delivery" json_has "$(body)" "any(.observers[]; .id == \"$PROBER\" and .collection_status == \"delayed\")"
jq -cn --arg id "$PROBER" --arg region "$REGION" --arg at "$(now_rfc3339)" --argjson n "$((DELIVERY_SEQUENCE + 1))" '{observer_id:$id,region:$region,delivery:{sequence:$n,capacity_available:true,last_upload:$at,pending_records:0}}' >"$work_dir/control.json"
check "restored delivery health is accepted" [ "$(observer POST /v1/work "$SECRET" "$work_dir/control.json")" = 200 ]

log "scripted prober results"
BATCH_A=$(new_id) RESULT_A=$(new_id)
result_batch "$BATCH_A" "$RESULT_A" "$IP_A" true 42 "" >"$work_dir/a.json"
check "the success of $IP_A is accepted" [ "$(observer POST /v1/observations "$SECRET" "$work_dir/a.json")" = 200 ]
check "the acknowledgement names the batch" json_has "$(body)" ".accepted == true and .event_id == \"$BATCH_A\""
check "an exact replay is acknowledged" [ "$(observer POST /v1/observations "$SECRET" "$work_dir/a.json")" = 200 ]
check "the replay acknowledgement names the same batch" json_has "$(body)" ".accepted == true and .event_id == \"$BATCH_A\""
jq -c '.results[0].check.latency_ms = 7' "$work_dir/a.json" >"$work_dir/a-conflict.json"
check "a different body under the same batch ID is refused" [ "$(observer POST /v1/observations "$SECRET" "$work_dir/a-conflict.json")" = 409 ]
check "the replayed batch has one ingest receipt" \
  [ "$(pg network_observer "SELECT count(*) FROM network_observer.ingest_receipts WHERE tenant_id='$TENANT' AND id='$BATCH_A'")" = 1 ]

endpoint_state() {
  [ "$(observer GET /v1/inventory "$SECRET")" = 200 ] || return 1
  body | jq -e --arg ia "$IP_A" '
    any(.endpoints[]; .ip == $ia and .status == "up" and .price.numerator == "1200" and (.last_success | startswith("0001") | not))' >/dev/null
}
eventually 60 "the inventory shows $IP_A up with its quote" endpoint_state
outbox_drained() { [ "$(pg network_observer "SELECT count(*) FROM network_observer.telemetry_outbox WHERE tenant_id='$TENANT'")" = 0 ]; }
eventually 60 "the coordinator's telemetry outbox drains to Decklog" outbox_drained

log "Bridge public inventory"
# The inventory comes from the coordinator, not from analytics. Availability
# counts only checks from observers seen in the last two minutes, so the
# prober polls once more, as it does every five seconds.
check "the prober keeps polling for work" [ "$(observer GET "/v1/work?observer_id=$PROBER&region=$REGION" "$SECRET")" = 200 ]
code=$(livepeer_public "$work_dir/inventory.json")
check "anonymous livepeerNetwork answers (HTTP $code)" [ "$code" = 200 ]
I=$(cat "$work_dir/inventory.json")
check "the projection is the stack namespace" json_has "$I" \
  ".inventory.network == \"$NET\" and .inventory.environment == \"$ENVN\""
check "the inventory lists the chain orchestrators" json_has "$I" \
  "any(.inventory.resources[]; .id == \"$ORCH_A\") and any(.inventory.resources[]; .id == \"$ORCH_B\") and any(.inventory.resources[]; .id == \"$ORCH_C\")"
check "$IP_A is up with its quote; checks and assignments are withheld" json_has "$I" \
  "any(.inventory.endpoints[]; .ip == \"$IP_A\" and .status == \"up\" and .price.numerator == \"1200\" and .checks == null and .assignedObservers == null)"
inventory_private() { ! grep -qE "$PROBER|$REAL_PROBER" "$work_dir/inventory.json"; }
check "the public inventory names no raw observer" inventory_private
# Chain economics come from BondingManager/RoundsManager at the catalog block,
# on the resource and on every endpoint of that identity.
chain_economics() {
  echo "$CHAIN" | jq -e --slurpfile inv "$work_dir/inventory.json" --arg ip "$IP_A" '
    (.block) as $block | (.current_round) as $round | (.orchestrators[0].total_stake) as $stake
    | all(.orchestrators[]; . as $o | ($o.address | ascii_downcase) as $id
        | any($inv[0].inventory.resources[]; .id == $id and .catalogSource == "contract"
            and .economics.totalStake == $o.total_stake and .economics.rewardCutPpm == $o.reward_cut
            and .economics.feeSharePpm == $o.fee_share and .economics.lastRewardRound == $o.last_reward_round
            and .economics.currentRound == $round and .economics.block == $block))
    and any($inv[0].inventory.endpoints[]; .ip == $ip and .resource.economics.totalStake == $stake)' >/dev/null
}
check "the public inventory carries each orchestrator's stake, reward cut, fee share and reward round" chain_economics

log "a live transcode through cell A's gateway"
# A 854x480@15 source keeps the work cheap: the 360p rung is transcoded and the
# 480p rung is equal-area, as in scenario 02. Two-second segments for 40 seconds.
S=$(create_stream "stack-netobs-$RUN_START" false)
SID=$(echo "$S" | jq -r '.id // empty')
UUID=$(echo "$S" | jq -r '.streamId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] || { fail "createStream: $S"; finish; }
eventually 90 "cell A's Livepeer gateway is discoverable" gateway_discoverable a
PUB=$(publish "$EDGE_A_RTMP" "$KEY" 854x480 15 40)
INTERNAL=$(internal_name_of "$UUID")
# The gateway manifest includes the admitted publisher's runtime generation,
# followed by the Livepeer process's suffix.
gateway_delivery_prefix() {
  local runtime
  runtime=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(NULLIF(runtime_name,''),'live+'||stream_internal_name)
    FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID'
      AND stream_internal_name IN ('$1', 'live+$1') ORDER BY started_at DESC LIMIT 1") || return 1
  [ -n "$runtime" ] || return 1
  printf '%s-\n' "$runtime"
}
transcoded() { video_heights "$UUID" | grep -qx 360; }
eventually 90 "the stream carries the transcoded 360p rendition" transcoded
DELIVERY_PREFIX=$(gateway_delivery_prefix "$INTERNAL") || { fail 'read the admitted gateway runtime'; finish; }
wait_publisher "$PUB" 120
PUB=""

log "ClickHouse observations"
STATE_A=$(derived_id "$RESULT_A:state")
EVENTS="'$RESULT_A','$STATE_A'"
rows_landed() {
  ROWS=$(ch "SELECT toString(event_id) AS id, kind, producer_kind, gateway_id, gateway_region, resource_id, resolved_ip,
      success, qualifying, latency_ms, failure_kind, price_numerator
    FROM periscope.network_observations FINAL WHERE $NS AND event_id IN ($EVENTS) FORMAT JSONEachRow" | jq -sc .)
  [ "$(echo "$ROWS" | jq length)" = 2 ]
}
# Periscope-ingest drains one analytics topic for every scenario, inserting
# each poll batch of up to 500 events at once; scenario 32's viewer bursts
# (about 8,000 events) are behind it within seconds.
eventually 120 "both scripted prober observations reached periscope.network_observations" rows_landed || { echo "    rows: $ROWS"; finish; }
row() { echo "$ROWS" | jq -e --arg id "$1" "any(.[]; .id == \$id and ($2))" >/dev/null; }
check "prober success: discovery of $IP_A, 42 ms, from $REGION" row "$RESULT_A" \
  ".kind == \"discovery\" and .producer_kind == \"prober\" and .gateway_id == \"$PROBER\" and .gateway_region == \"$REGION\" and .resource_id == \"$ORCH_A\" and .resolved_ip == \"$IP_A\" and .success == 1 and .qualifying == 1 and .latency_ms == 42"
check "prober success also records the quoted state" row "$STATE_A" ".kind == \"state\" and .producer_kind == \"prober\" and .price_numerator == \"1200\" and .resolved_ip == \"$IP_A\""
check "the refused conflicting body did not replace the reported latency" row "$RESULT_A" ".latency_ms == 42"
raw_copies=$(ch "SELECT count() FROM periscope.network_observations WHERE $NS AND event_id = '$RESULT_A'")
check "the replayed batch was emitted once (raw rows for its result: $raw_copies)" [ "$raw_copies" = 1 ]

GW_NS="$NS AND producer_kind='gateway' AND gateway_id='$GATEWAY' AND gateway_region='$GATEWAY_REGION' AND timestamp >= toDateTime($RUN_START)"
STREAM_SEGMENTS="$GW_NS AND kind='segment' AND startsWith(JSONExtractString(private_data, 'delivery_session_id'), '$DELIVERY_PREFIX')"
segment_count() { ch "SELECT count() FROM periscope.network_observations FINAL WHERE $STREAM_SEGMENTS"; }
# The gateway sends from its local spool; the stream's rows stop growing once
# the publisher has ended and the spool has drained.
gateway_settled() {
  local before
  before=$(segment_count)
  [ "${before:-0}" -ge 5 ] || return 1
  sleep 10
  [ "$(segment_count)" = "$before" ]
}
eventually 300 "the gateway's accepted segments for the stream reached ClickHouse and settled" gateway_settled || finish
SEGMENTS=$(segment_count)
GW_ORCH=$(ch "SELECT any(resource_id) FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='discovery' AND resolved_ip='$ORCH_IP'")
# An offchain orchestrator has no Ethereum account, so it reports the zero
# address as its identity.
check "the gateway's discovery dialed $ORCH_URI at $ORCH_IP and identified orchestrator ${GW_ORCH:-<none>}" \
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='discovery' AND success=1 AND qualifying=1
    AND resource_id='$GW_ORCH' AND endpoint_uri='$ORCH_URI' AND resolved_ip='$ORCH_IP'")" -ge 1 ]
check "the gateway reported the orchestrator's state" \
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='state' AND resource_id='$GW_ORCH' AND endpoint_uri='$ORCH_URI'")" -ge 1 ]
check "the gateway reported its admission decision" \
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='decision' AND disposition='accepted'
    AND JSONExtractString(private_data, 'stage') = 'admission'")" -ge 1 ]
# A failure without a connected socket stays unattributed (no IP); every other
# row carries the socket the gateway actually dialed.
misattributed=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_NS
  AND kind IN ('discovery','state','decision','attempt','segment')
  AND (resource_id != '$GW_ORCH' OR resolved_ip NOT IN ('$ORCH_IP', '') OR (success=1 AND resolved_ip != '$ORCH_IP'))")
check "every gateway row names the orchestrator and the socket it dialed ($misattributed other)" [ "$misattributed" = 0 ]
MANIFEST=$(ch "SELECT any(JSONExtractString(private_data, 'manifest_id_hash')) FROM periscope.network_observations FINAL WHERE $STREAM_SEGMENTS")
STREAM_ATTEMPTS="$GW_NS AND kind='attempt' AND JSONExtractString(private_data, 'manifest_id_hash') = '$MANIFEST'"
check "$SEGMENTS accepted segments for the stream, each with two renditions, the stream tenant and work accounting" \
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $STREAM_SEGMENTS AND success=1 AND qualifying=1
    AND accounting_version=1 AND accepted_pixels > 0 AND accepted_renditions = 2 AND attempts >= 1
    AND private_tenant_id='$TENANT' AND profile_key != ''")" = "$SEGMENTS" ]
attempts=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $STREAM_ATTEMPTS AND success=1
  AND disposition='workload' AND accounting_version=1 AND request_dispatched=1 AND returned_pixels_known=1 AND returned_pixels > 0
  AND source_duration_ms > 0 AND private_tenant_id='$TENANT'")
check "the stream's dispatched attempts are accounted with returned pixels ($attempts for $SEGMENTS segments)" [ "${attempts:-0}" -ge "$SEGMENTS" ]
unmatched=$(ch "SELECT count() FROM
    (SELECT JSONExtractUInt(private_data, 'seq_no') AS seq, accepted_pixels FROM periscope.network_observations FINAL WHERE $STREAM_SEGMENTS) s
  LEFT JOIN
    (SELECT JSONExtractUInt(private_data, 'seq_no') AS seq, max(returned_pixels) AS returned FROM periscope.network_observations FINAL
     WHERE $STREAM_ATTEMPTS AND success=1 GROUP BY seq) a USING seq
  WHERE a.returned != s.accepted_pixels")
check "each accepted segment's pixels equal its attempt's returned pixels ($unmatched differ)" [ "$unmatched" = 0 ]
gateway_heartbeat() {
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='coverage' AND success=1")" -ge 1 ]
}
eventually 120 "the gateway's heartbeat is a coverage row" gateway_heartbeat
GW_LATENCY=$(ch "SELECT argMax(latency_ms, timestamp) FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='discovery' AND resolved_ip='$ORCH_IP'")

log "Bridge public history"
# A public cohort is keyed by resource, IP and region; earlier scenarios leave
# rows for the same IP under other resources (a never-identified orchestrator's
# URL key), so the raw count names the cohort's resource too.
raw_count() { # raw_count <kind> <resource> <ip> <region> <since epoch> [<until epoch>]
  ch "SELECT count() FROM periscope.network_observations FINAL WHERE $NS AND kind = '$1' AND resource_id = '$2' AND resolved_ip = '$3' AND gateway_region = '$4'
    AND timestamp >= toDateTime($5) ${6:+AND timestamp < toDateTime($6)}"
}
# Bridge floors a public window's ends to 15 seconds, so a defaulted window
# leaves out the rows of the last seconds before the request. The public read
# and the raw counts therefore share one explicit window [day_ago, HISTORY_END),
# already on 15-second boundaries. The gateway's rows have settled, so none
# inside the window is still on its way.
HISTORY_END=$(($(date -u +%s) / 15 * 15))
day_ago=$((HISTORY_END - 86400))
code=$(livepeer_public "$work_dir/public.json" "$(livepeer_window "$day_ago" "$HISTORY_END")")
check "anonymous livepeerNetwork answers (HTTP $code)" [ "$code" = 200 ]
P=$(cat "$work_dir/public.json")
check "the history is available" json_has "$P" '.historyStatus == "AVAILABLE"'
samples_a=$(raw_count discovery "$ORCH_A" "$IP_A" "$REGION" "$day_ago" "$HISTORY_END")
check "summary for $IP_A from $REGION: $samples_a sample(s), all successes, p50 42 ms (the raw count, so the replay counted once)" json_has "$P" \
  "any(.history.summaries[]; .kind == \"discovery\" and .resourceId == \"$ORCH_A\" and .ip == \"$IP_A\" and .region == \"$REGION\" and .samples == $samples_a and .successes == $samples_a and .failures == 0 and .p50Ms == 42)"
check "raw samples include the 42 ms check without its observer ID" json_has "$P" \
  "any(.history.observations[]; .eventId == \"$RESULT_A\" and .latencyMs == 42 and .observerId == null)"
gw_discovery=$(raw_count discovery "$GW_ORCH" "$ORCH_IP" "$GATEWAY_REGION" "$day_ago" "$HISTORY_END")
check "the gateway's discovery of $ORCH_IP is a $GATEWAY_REGION cohort of $gw_discovery sample(s)" json_has "$P" \
  "[.history.summaries[] | select(.kind == \"discovery\" and .resourceId == \"$GW_ORCH\" and .ip == \"$ORCH_IP\" and .region == \"$GATEWAY_REGION\") | .samples] | add == $gw_discovery"
gw_segments=$(raw_count segment "$GW_ORCH" "$ORCH_IP" "$GATEWAY_REGION" "$day_ago" "$HISTORY_END")
check "the gateway's segment cohorts for $ORCH_IP hold $gw_segments sample(s)" json_has "$P" \
  "[.history.summaries[] | select(.kind == \"segment\" and .resourceId == \"$GW_ORCH\" and .ip == \"$ORCH_IP\" and .region == \"$GATEWAY_REGION\") | .samples] | add == $gw_segments"
read -r accepted_gw pixels_gw <<<"$(ch "SELECT count(), sum(accepted_pixels) FROM periscope.network_observations FINAL WHERE $NS AND kind='segment'
  AND resource_id='$GW_ORCH' AND resolved_ip='$ORCH_IP' AND gateway_region='$GATEWAY_REGION' AND success=1 AND accounting_version=1
  AND timestamp >= toDateTime($day_ago) AND timestamp < toDateTime($HISTORY_END) FORMAT TSV")"
check "work for $ORCH_IP: $accepted_gw accepted segment(s) and $pixels_gw accepted pixels, all dispatched" json_has "$P" \
  "[.history.work.summaries[] | select(.resourceId == \"$GW_ORCH\" and .ip == \"$ORCH_IP\" and .region == \"$GATEWAY_REGION\")]
    | (map(.acceptedSegments) | add) == $accepted_gw and (map(.acceptedPixels | tonumber) | add) == $pixels_gw
      and (map(.dispatchedAttempts) | add) >= $accepted_gw"
no_identities() { ! grep -qF -e "$PROBER" -e "$REAL_PROBER" -e "$GATEWAY" -e "$INTERNAL" "$work_dir/public.json"; }
check "no raw observer or gateway identity and no stream name reaches the public result" no_identities

log "GraphQL"
public_gql() {
  curl -s -m 30 "$BRIDGE_URL/graphql" -H 'Content-Type: application/json' \
    --data "$(jq -cn --arg q "$1" --argjson v "$2" '{query:$q, variables:$v}')"
}
gql_orchestrator() {
  G=$(public_gql 'query($g:String!, $a:String!){orchestrator(orchAddr:$g){orchestrator{orchAddr} instances{resolvedIp canonicalUrl capabilities} vantages{gatewayId gatewayRegion resolvedIp latestLatencyMs}} orchestratorsConnection(orchAddr:$g){totalCount nodes{orchAddr}} proberVantages: orchestratorVantages(orchAddr:$a){gatewayId}}' \
    "$(jq -cn --arg g "$GW_ORCH" --arg a "$ORCH_A" '{g:$g, a:$a}')")
  json_has "$G" "(.errors == null) and .data.orchestrator.orchestrator.orchAddr == \"$GW_ORCH\"
    and any(.data.orchestrator.vantages[]; .gatewayId == \"$GATEWAY\" and .gatewayRegion == \"$GATEWAY_REGION\" and .resolvedIp == \"$ORCH_IP\" and .latestLatencyMs == $GW_LATENCY)
    and any(.data.orchestrator.instances[]; .resolvedIp == \"$ORCH_IP\" and .canonicalUrl == \"$ORCH_URI\")
    and .data.orchestratorsConnection.totalCount >= 1"
}
eventually 90 "anonymous GraphQL answers the orchestrator with the gateway's vantage (${GW_LATENCY} ms) and instance" gql_orchestrator ||
  echo "    graphql: $(echo "$G" | jq -c .)"
check "GraphQL vantages carry gateway observations only, never the prober" json_has "$G" \
  "all(.data.proberVantages[]; .gatewayId != \"$PROBER\")"

# The gateway's discovery and dispatched attempts of $ORCH_IP, per kind as
# "kind samples successes failures", from the raw rows, Bridge's public
# livepeerNetwork and the GraphQL performance series over one window. The window ends a
# minute back so a row still in flight cannot land in one count only; the
# series' inclusive end is the last millisecond before it.
SERIES_END=0
raw_history() {
  ch "SELECT kind, count(), countIf(success=1 AND qualifying=1), countIf(success=0 AND qualifying=1)
    FROM periscope.network_observations FINAL WHERE $NS AND kind IN ('attempt','discovery') AND resource_id='$GW_ORCH'
    AND resolved_ip='$ORCH_IP' AND gateway_region='$GATEWAY_REGION'
    AND timestamp >= toDateTime($day_ago) AND timestamp < toDateTime($SERIES_END)
    GROUP BY kind ORDER BY kind FORMAT TSV" | tr '\t' ' '
}
public_history() {
  [ "$(livepeer_public "$work_dir/parity.json" "$(livepeer_window "$day_ago" "$SERIES_END" "$GW_ORCH" "$ORCH_IP" "$GATEWAY_REGION")")" = 200 ] || return 0
  jq -r --arg o "$GW_ORCH" --arg ip "$ORCH_IP" --arg r "$GATEWAY_REGION" '
      [.history.summaries[] | select((.kind == "attempt" or .kind == "discovery") and .resourceId == $o and .ip == $ip and .region == $r)]
      | group_by(.kind)[] | "\(.[0].kind) \(map(.samples) | add) \(map(.successes) | add) \(map(.failures) | add)"' "$work_dir/parity.json"
}
series_history() {
  SERIES=$(public_gql 'query($o:String!, $s:Time!, $e:Time!){orchestratorPerformanceSeries(orchAddr:$o, timeRange:{start:$s, end:$e}, interval:"5m"){timestamp gatewayId gatewayRegion resolvedIp attempts successes failures transcodeAttempts transcodeSuccesses transcodeFailures}}' \
    "$(jq -cn --arg o "$GW_ORCH" --arg s "$(date -u -d "@$day_ago" +%Y-%m-%dT%H:%M:%SZ)" --arg e "$(date -u -d "@$((SERIES_END - 1))" +%Y-%m-%dT%H:%M:%S).999Z" '{o:$o, s:$s, e:$e}')")
  echo "$SERIES" | jq -r --arg ip "$ORCH_IP" --arg r "$GATEWAY_REGION" '
    [.data.orchestratorPerformanceSeries[] | select(.resolvedIp == $ip and .gatewayRegion == $r)]
    | if (map(.transcodeAttempts) | add // 0) > 0 then "attempt \(map(.transcodeAttempts) | add) \(map(.transcodeSuccesses) | add) \(map(.transcodeFailures) | add)" else empty end,
      if (map(.attempts) | add // 0) > 0 then "discovery \(map(.attempts) | add) \(map(.successes) | add) \(map(.failures) | add)" else empty end'
}
history_parity() {
  SERIES_END=$(($(date -u +%s) - 60))
  RAW_HISTORY=$(raw_history) PUBLIC_HISTORY=$(public_history) SERIES_HISTORY=$(series_history)
  [ -n "$RAW_HISTORY" ] && [ "$(echo "$RAW_HISTORY" | wc -l)" = 2 ] &&
    [ "$RAW_HISTORY" = "$PUBLIC_HISTORY" ] && [ "$RAW_HISTORY" = "$SERIES_HISTORY" ]
}
if ! eventually 90 "GraphQL orchestratorPerformanceSeries counts the gateway's $GATEWAY_REGION discovery and attempts of $ORCH_IP as the raw rows and livepeerNetwork do" history_parity; then
  echo "    raw:     $(echo "$RAW_HISTORY" | paste -sd';')"
  echo "    public:  $(echo "$PUBLIC_HISTORY" | paste -sd';')"
  echo "    graphql: $(echo "$SERIES_HISTORY" | paste -sd';') $(echo "$SERIES" | jq -c '.errors // empty')"
fi

log "rollups"
# Snapshots must equal the deduplicated raw rows of every bucket this run
# touched, for the chain orchestrators and the gateway's orchestrator.
RUN_BUCKET_5M=$((RUN_START / 300 * 300))
RUN_BUCKET_1H=$((RUN_START / 3600 * 3600))
SCOPE="$NS AND resource_id IN ('$ORCH_A','$ORCH_B','$ORCH_C','$GW_ORCH')"
raw_cohorts() { # raw_cohorts <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(toStartOfInterval(timestamp, INTERVAL $1 SECOND)) AS b, kind, resource_id, resolved_ip, gateway_region,
      count() AS samples, countIf(success=1 AND qualifying=1) AS successes, countIf(success=0 AND qualifying=1) AS failures
    FROM periscope.network_observations FINAL WHERE $SCOPE AND toStartOfInterval(timestamp, INTERVAL $1 SECOND) >= toDateTime($2)
    GROUP BY b, kind, resource_id, resolved_ip, gateway_region ORDER BY b, kind, resource_id, resolved_ip, gateway_region FORMAT TSV"
}
rollup_cohorts() { # rollup_cohorts <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(bucket) AS b, kind, resource_id, resolved_ip, gateway_region, sum(samples), sum(successes), sum(failures)
    FROM periscope.network_observation_rollups FINAL WHERE $SCOPE AND interval_seconds = $1 AND bucket >= toDateTime($2)
    GROUP BY b, kind, resource_id, resolved_ip, gateway_region ORDER BY b, kind, resource_id, resolved_ip, gateway_region FORMAT TSV"
}
WORK_COLUMNS="countIf(kind='attempt' AND accounting_version=1 AND request_dispatched=1),
  sumIf(returned_pixels, kind='attempt' AND accounting_version=1 AND returned_pixels_known=1),
  countIf(kind='segment' AND accounting_version=1 AND success=1),
  sumIf(toUInt64(source_duration_ms), kind='segment' AND accounting_version=1 AND success=1),
  sumIf(accepted_pixels, kind='segment' AND accounting_version=1 AND success=1),
  countIf(service_charge_known=1)"
raw_work() { # raw_work <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(toStartOfInterval(timestamp, INTERVAL $1 SECOND)) AS b, resource_id, resolved_ip, gateway_region, $WORK_COLUMNS
    FROM periscope.network_observations FINAL WHERE $SCOPE AND kind IN ('attempt','segment') AND toStartOfInterval(timestamp, INTERVAL $1 SECOND) >= toDateTime($2)
    GROUP BY b, resource_id, resolved_ip, gateway_region ORDER BY b, resource_id, resolved_ip, gateway_region FORMAT TSV"
}
rollup_work() { # rollup_work <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(bucket) AS b, resource_id, resolved_ip, gateway_region, sum(dispatched_attempts), sum(returned_pixels),
      sum(accepted_segments), sum(accepted_source_ms), sum(accepted_pixels), sum(service_charge_samples)
    FROM periscope.network_work_rollups FINAL WHERE $SCOPE AND interval_seconds = $1 AND bucket >= toDateTime($2)
    GROUP BY b, resource_id, resolved_ip, gateway_region ORDER BY b, resource_id, resolved_ip, gateway_region FORMAT TSV"
}
raw_gateway() { # raw_gateway <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(toStartOfInterval(timestamp, INTERVAL $1 SECOND)) AS b, kind, resource_id, resolved_ip, gateway_id, gateway_region,
      count(), countIf(success=1 AND qualifying=1), countIf(success=0 AND qualifying=1),
      sumIf(toUInt64(latency_ms), success=1 AND qualifying=1), sumIf(returned_pixels, success=1 AND returned_pixels_known=1)
    FROM periscope.network_observations FINAL WHERE $SCOPE AND producer_kind='gateway' AND kind IN ('discovery','attempt')
      AND toStartOfInterval(timestamp, INTERVAL $1 SECOND) >= toDateTime($2)
    GROUP BY b, kind, resource_id, resolved_ip, gateway_id, gateway_region ORDER BY b, kind, resource_id, resolved_ip, gateway_id, gateway_region FORMAT TSV"
}
rollup_gateway() { # rollup_gateway <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(bucket) AS b, kind, resource_id, resolved_ip, gateway_id, gateway_region,
      sum(samples), sum(successes), sum(failures), sum(latency_sum), sum(returned_pixels)
    FROM periscope.network_gateway_rollups FINAL WHERE $SCOPE AND interval_seconds = $1 AND bucket >= toDateTime($2)
    GROUP BY b, kind, resource_id, resolved_ip, gateway_id, gateway_region ORDER BY b, kind, resource_id, resolved_ip, gateway_id, gateway_region FORMAT TSV"
}
snapshots_match() {
  local raw
  raw=$(raw_gateway 300 "$RUN_BUCKET_5M")
  [ -n "$raw" ] && [ "$raw" = "$(rollup_gateway 300 "$RUN_BUCKET_5M")" ] || return 1
  raw=$(raw_gateway 3600 "$RUN_BUCKET_1H")
  [ "$raw" = "$(rollup_gateway 3600 "$RUN_BUCKET_1H")" ] || return 1
  raw=$(raw_cohorts 300 "$RUN_BUCKET_5M")
  [ -n "$raw" ] && [ "$raw" = "$(rollup_cohorts 300 "$RUN_BUCKET_5M")" ] || return 1
  raw=$(raw_cohorts 3600 "$RUN_BUCKET_1H")
  [ "$raw" = "$(rollup_cohorts 3600 "$RUN_BUCKET_1H")" ] || return 1
  raw=$(raw_work 300 "$RUN_BUCKET_5M")
  [ -n "$raw" ] && [ "$raw" = "$(rollup_work 300 "$RUN_BUCKET_5M")" ] || return 1
  raw=$(raw_work 3600 "$RUN_BUCKET_1H")
  [ "$raw" = "$(rollup_work 3600 "$RUN_BUCKET_1H")" ]
}
# Periscope-ingest rebuilds changed buckets every five minutes, and the real
# prober reports more often than that. It stands still meanwhile, or the raw
# rows would keep moving ahead of the snapshots.
stop_real_prober() {
  STOPPED_PROBER=$(container_of network-prober)
  docker stop "$STOPPED_PROBER" >/dev/null
}
check "the real prober stops while the snapshots catch up" stop_real_prober
if ! eventually 420 "gateway, observation and work snapshots (5m and 1h) equal the deduplicated raw rows" snapshots_match; then
  echo "    raw gateway 5m:"; raw_gateway 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
  echo "    rollup gateway 5m:"; rollup_gateway 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
  echo "    raw 5m:"; raw_cohorts 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
  echo "    rollup 5m:"; rollup_cohorts 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
  echo "    raw work 5m:"; raw_work 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
  echo "    rollup work 5m:"; rollup_work 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
fi
check "the real prober runs again" start_real_prober
snapshot_has_success() {
  rollup_cohorts 300 "$RUN_BUCKET_5M" | awk -F'\t' -v ip="$IP_A" -v r="$REGION" \
    '$2 == "discovery" && $4 == ip && $5 == r && $6 >= 1 && $7 >= 1 { ok = 1 } END { exit !ok }'
}
snapshot_has_segment() {
  rollup_work 300 "$RUN_BUCKET_5M" | awk -F'\t' -v ip="$ORCH_IP" '$3 == ip && $7 >= 1 && $9 >= 1 { ok = 1 } END { exit !ok }'
}
check "the 5-minute snapshot has the success of $IP_A" snapshot_has_success
check "the work snapshot has the accepted segments of $ORCH_IP" snapshot_has_segment

log "Bridge public history from snapshots"
# A window reaching past raw retention is served from the hourly snapshots.
code=$(livepeer_public "$work_dir/rolled.json" "$(livepeer_window "$(date -u -d '31 days ago' +%s)" "$(date -u -d '2 hours' +%s)")")
check "the 31-day window answers (HTTP $code)" [ "$code" = 200 ]
R=$(cat "$work_dir/rolled.json")
all_a=$(raw_count discovery "$ORCH_A" "$IP_A" "$REGION" 0)
check "the 31-day window is served from snapshots with $all_a sample(s) for $IP_A" json_has "$R" \
  ".history.rolledUp == true and any(.history.summaries[]; .kind == \"discovery\" and .ip == \"$IP_A\" and .region == \"$REGION\" and .samples == $all_a and .p50Ms == 42)"
all_segments=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $NS AND kind='segment' AND resolved_ip='$ORCH_IP'
  AND gateway_region='$GATEWAY_REGION' AND success=1 AND accounting_version=1")
check "the 31-day window's work for $ORCH_IP comes from the work snapshots ($all_segments accepted segment(s))" json_has "$R" \
  ".history.work.intervalSeconds == 3600
    and ([.history.work.summaries[] | select(.ip == \"$ORCH_IP\" and .region == \"$GATEWAY_REGION\") | .acceptedSegments] | add) == $all_segments"

# --- Priced work -------------------------------------------------------------
# docker-compose.stack.yml starts both orchestrators offchain with
# -pricePerUnit=1500 -pixelsPerUnit=1000: they quote 3/2 wei per pixel and
# issue no ticket params, so the gateway charges what it would on a chain and
# sends no tickets. Amounts are exact rationals end to end; the sums below are
# exact too.
log "priced work"
PRICE_PER_UNIT=1500
PIXELS_PER_UNIT=1000
read -r QUOTE_NUM QUOTE_DEN <<<"$(python3 -c 'import sys; from fractions import Fraction as F; q = F(int(sys.argv[1]), int(sys.argv[2])); print(q.numerator, q.denominator)' "$PRICE_PER_UNIT" "$PIXELS_PER_UNIT")"
# rational_sum: sums "numerator<TAB>denominator" lines to "numerator/denominator".
rational_sum() {
  python3 -c 'import sys; from fractions import Fraction as F
t = sum((F(int(n), int(d)) for n, d in (line.split("\t") for line in sys.stdin.read().splitlines() if line)), F(0))
print(f"{t.numerator}/{t.denominator}")'
}
# amount_sum <json> <jq path to the amounts>: the exact sum of public amounts.
amount_sum() { printf '%s' "$1" | jq -r "$2 | \"\(.numerator)\t\(.denominator)\"" | rational_sum; }
check "the gateway's state row carries the orchestrator's quote of $QUOTE_NUM/$QUOTE_DEN wei per pixel" \
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_NS AND kind='state' AND resource_id='$GW_ORCH'
    AND price_numerator='$QUOTE_NUM' AND price_denominator='$QUOTE_DEN'")" -ge 1 ]
ch "SELECT returned_pixels_known, returned_pixels, service_charge_known, toString(service_charge_numerator), service_charge_denominator,
    ticket_credit_known, ticket_credit_numerator, tickets_sent
  FROM periscope.network_observations FINAL WHERE $STREAM_ATTEMPTS AND request_dispatched=1 FORMAT TSV" >"$work_dir/priced.tsv"
# Each dispatched attempt is charged exactly when its result reported pixels,
# at returned pixels x quote; its payment, once sent, is a known zero ticket
# credit, and no attempt sends a ticket.
read -r mispriced charged <<<"$(python3 -c 'import sys; from fractions import Fraction as F
quote = F(int(sys.argv[1]), int(sys.argv[2]))
bad = charged = 0
for line in open(sys.argv[3]).read().splitlines():
    known, pixels, ck, cn, cd, tk, tn, sent = line.split("\t")
    if known == "1":
        charged += 1
        ok = ck == "1" and F(int(cn), int(cd)) == int(pixels) * quote and tk == "1"
    else:
        ok = ck == "0"
    if not (ok and (tk == "0" or tn == "0") and sent == "0"):
        bad += 1
print(bad, charged)' "$PRICE_PER_UNIT" "$PIXELS_PER_UNIT" "$work_dir/priced.tsv")"
priced_attempts() { [ "${charged:-0}" -ge "$SEGMENTS" ] && [ "$mispriced" = 0 ]; }
check "the stream's $charged charged attempt(s) cost returned pixels x $QUOTE_NUM/$QUOTE_DEN wei with zero ticket credit (${mispriced:-?} differ)" priced_attempts

# The gateway's cohort: its orchestrator, as dialed, from its region.
COHORT="$NS AND resource_id='$GW_ORCH' AND resolved_ip='$ORCH_IP' AND gateway_region='$GATEWAY_REGION'"
raw_charges() { # raw_charges <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(toStartOfInterval(timestamp, INTERVAL $1 SECOND)) AS b, profile_key, service_charge_denominator,
      countIf(service_charge_known=1), toString(sumIf(service_charge_numerator, service_charge_known=1)), countIf(ticket_credit_known=1), sum(tickets_sent)
    FROM periscope.network_observations FINAL WHERE $COHORT AND kind IN ('attempt','segment') AND toStartOfInterval(timestamp, INTERVAL $1 SECOND) >= toDateTime($2)
    GROUP BY b, profile_key, service_charge_denominator ORDER BY b, profile_key, service_charge_denominator FORMAT TSV"
}
rollup_charges() { # rollup_charges <interval> <first bucket epoch>
  ch "SELECT toUnixTimestamp(bucket) AS b, profile_key, service_charge_denominator,
      sum(service_charge_samples), toString(sum(service_charge_numerator)), sum(ticket_credit_samples), sum(tickets_sent)
    FROM periscope.network_work_rollups FINAL WHERE $COHORT AND interval_seconds = $1 AND bucket >= toDateTime($2)
    GROUP BY b, profile_key, service_charge_denominator ORDER BY b, profile_key, service_charge_denominator FORMAT TSV"
}
charges_rolled_up() {
  local raw
  raw=$(raw_charges 300 "$RUN_BUCKET_5M")
  [ -n "$raw" ] && [ "$raw" = "$(rollup_charges 300 "$RUN_BUCKET_5M")" ] || return 1
  raw=$(raw_charges 3600 "$RUN_BUCKET_1H")
  [ "$raw" = "$(rollup_charges 3600 "$RUN_BUCKET_1H")" ]
}
if ! eventually 420 "the 5-minute and hourly work snapshots carry the cohort's exact charges and ticket credit" charges_rolled_up; then
  echo "    raw 5m:"; raw_charges 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
  echo "    rollup 5m:"; rollup_charges 300 "$RUN_BUCKET_5M" | sed 's/^/      /'
fi

# cohort_totals <since epoch>: charge samples, exact charge, ticket credit
# samples and tickets sent from the deduplicated raw rows.
cohort_totals() {
  local where="$COHORT AND kind IN ('attempt','segment') AND timestamp >= toDateTime($1)"
  printf '%s %s %s %s\n' \
    "$(ch "SELECT countIf(service_charge_known=1) FROM periscope.network_observations FINAL WHERE $where")" \
    "$(ch "SELECT toString(service_charge_numerator), service_charge_denominator FROM periscope.network_observations FINAL WHERE $where AND service_charge_known=1 FORMAT TSV" | rational_sum)" \
    "$(ch "SELECT countIf(ticket_credit_known=1) FROM periscope.network_observations FINAL WHERE $where")" \
    "$(ch "SELECT sum(tickets_sent) FROM periscope.network_observations FINAL WHERE $where")"
}
# public_cohort <json>: the same four from the public work summaries.
public_cohort() {
  local cohort=".history.work.summaries[] | select(.resourceId == \"$GW_ORCH\" and .ip == \"$ORCH_IP\" and .region == \"$GATEWAY_REGION\")"
  printf '%s %s %s %s\n' \
    "$(printf '%s' "$1" | jq "[$cohort | .serviceChargeSamples] | add // 0")" \
    "$(amount_sum "$1" "$cohort | .serviceCharge // empty")" \
    "$(printf '%s' "$1" | jq "[$cohort | .ticketCreditSamples] | add // 0")" \
    "$(printf '%s' "$1" | jq "[$cohort | .ticketsSent | tonumber] | add // 0")"
}
public_credit_zero() { # every public cohort summary with ticket credit reports exactly zero
  printf '%s' "$1" | jq -e --arg o "$GW_ORCH" --arg ip "$ORCH_IP" --arg r "$GATEWAY_REGION" '
    [.history.work.summaries[] | select(.resourceId == $o and .ip == $ip and .region == $r and .ticketCreditSamples > 0)]
    | length > 0 and all(.ticketCreditSent.numerator == "0" and (.ticketCreditIncomplete // false) == false)' >/dev/null
}

# Bridge moves the start back to a 15-second boundary, which a whole minute is.
window_start=$((($(date -u +%s) - 3600) / 60 * 60))
window_end=$(($(date -u +%s) + 60))
code=$(livepeer_public "$work_dir/priced-public.json" "$(livepeer_window "$window_start" "$window_end")")
check "livepeerNetwork for the last hour answers (HTTP $code)" [ "$code" = 200 ]
PRICED=$(cat "$work_dir/priced-public.json")
read -r raw_samples raw_charge raw_credit raw_tickets <<<"$(cohort_totals "$window_start")"
read -r pub_samples pub_charge pub_credit pub_tickets <<<"$(public_cohort "$PRICED")"
raw_cohort_charged() { [ "${raw_samples:-0}" -ge "${charged:-1}" ] && [ "${raw_charge%%/*}" != 0 ] && [ "$raw_tickets" = 0 ]; }
check "the raw cohort is charged: $raw_samples charge(s) totalling $raw_charge wei, $raw_tickets ticket(s)" raw_cohort_charged
check "public work for $ORCH_IP: $pub_samples charge(s) totalling $pub_charge wei equal the raw rows" \
  [ "$pub_samples $pub_charge $pub_credit $pub_tickets" = "$raw_samples $raw_charge $raw_credit $raw_tickets" ]
check "the public work reports the cohort's ticket credit as a known zero" public_credit_zero "$PRICED"

# A 31-day window is served from the hourly work snapshots; whole hours only.
rolled_start_epoch=$((($(date -u +%s) - 31 * 86400 + 3599) / 3600 * 3600))
ROLLED='{}'
rolled_matches() {
  local code
  [ "$(livepeer_public "$work_dir/priced-rolled.json" "$(livepeer_window "$rolled_start_epoch" "$(date -u -d '2 hours' +%s)")")" = 200 ] || return 1
  ROLLED=$(cat "$work_dir/priced-rolled.json")
  json_has "$ROLLED" '.history.rolledUp == true and .history.work.intervalSeconds == 3600' || return 1
  ROLLED_TOTALS=$(public_cohort "$ROLLED")
  [ "$ROLLED_TOTALS" = "$(cohort_totals "$rolled_start_epoch")" ]
}
if ! eventually 120 "the 31-day public window's charges for $ORCH_IP come from the snapshots and equal the raw rows" rolled_matches; then
  echo "    public: ${ROLLED_TOTALS:-}"
  echo "    raw:    $(cohort_totals "$rolled_start_epoch")"
fi
check "the 31-day window reports the cohort's ticket credit as a known zero" public_credit_zero "$ROLLED"

quote_eth=$(python3 -c 'import sys; from decimal import Decimal, getcontext; getcontext().prec = 60; print(format(Decimal(int(sys.argv[1])) / Decimal(10**18), "f").rstrip("0").rstrip("."))' "$QUOTE_NUM")
gql_priced_instance() {
  PG=$(public_gql 'query($g:String!){orchestrator(orchAddr:$g){instances{resolvedIp pricePerUnitEth pixelsPerUnit}}}' \
    "$(jq -cn --arg g "$GW_ORCH" '{g:$g}')")
  json_has "$PG" "(.errors == null) and any(.data.orchestrator.instances[]; .resolvedIp == \"$ORCH_IP\"
    and .pricePerUnitEth == \"$quote_eth\" and .pixelsPerUnit == \"$QUOTE_DEN\")"
}
eventually 90 "public GraphQL prices the $ORCH_IP instance at $quote_eth ETH per $QUOTE_DEN pixels" gql_priced_instance ||
  echo "    graphql: $(echo "$PG" | jq -c .)"
# --- End of priced work -----------------------------------------------------

log "logs"
errors=$(log_json "$SINCE" 'select(.level == "error" or .level == "fatal" or .level == "panic") | "\(.msg) \(.error // "")"' \
  network-observer network-prober decklog periscope-ingest periscope-query bridge | sort | uniq -c)
if [ -z "$errors" ]; then
  pass "no errors from the observer, the prober, Decklog, Periscope or Bridge"
else
  fail "errors from the observer, the prober, Decklog, Periscope or Bridge"
  echo "$errors" | head -20 | sed 's/^/    /'
fi
undelivered=$(logs_since "$SINCE" "$STACK_LIVEPEER_GATEWAY_A" | grep -E 'frameworks telemetry (delivery pending|spool enqueue failed|: dropping)' | head -5)
check "the gateway delivered every telemetry record without a retry or drop" [ -z "$undelivered" ]
[ -n "$undelivered" ] && echo "$undelivered" | sed 's/^/    /'

finish
