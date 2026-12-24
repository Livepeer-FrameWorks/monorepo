#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, lowers the bandwidth budget of both edges while it runs
# tenant: test
# concurrency: exclusive
# services: bridge commodore edge foghorn livepeer quartermaster
# Saving a large finished recording to object storage stays inside the edge's
# bandwidth budget, and viewers are admitted the whole time.
# Measures: the save's average rate, every node report during it, and a viewer
# request per second for an already saved recording.
# Catches: an upload that filled the outgoing budget by itself, so Foghorn
# called an edge without viewers full and refused them until it ended.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 docker psql || finish
BUDGET=37500000        # 300 Mbit/s
SAVE_CEILING=28125000  # 75 %: uploads stop at 70 %, the rest is measurement slack
USABLE_MBPS=255        # 85 %, where admission refuses viewers
SEED="$STACK_STATE_DIR/yield-seed.mp4" LARGE="$STACK_STATE_DIR/yield-large.mp4" SMALL="$STACK_STATE_DIR/yield-small.mp4"
REPORTS="$STACK_STATE_DIR/yield-reports.jsonl" CODES="$STACK_STATE_DIR/yield-codes"
VIDS=() NODES=() watcher='' viewer=''

rpc() {
  printf '%s\n' "$SERVICE_TOKEN" | stack_exec commodore sh -c '
    read -r token
    grpcurl -cacert "$GRPC_TLS_CA_PATH" -max-time 10 -H "authorization: Bearer $token" -d "$3" "$1" "$2"
  ' sh "$1" "$2" "$3"
}
node_capacity() { rpc "$STACK_QUARTERMASTER_GRPC_ADDR" quartermaster.NodeService/GetNodeCapacity "$(jq -cn --arg id "$1" '{nodeId:$id}')"; }
# set_budget <node> <egress bytes/s, or empty for the default>
set_budget() {
  local now
  now=$(node_capacity "$1") || return 1
  rpc "$STACK_QUARTERMASTER_GRPC_ADDR" quartermaster.NodeService/SetNodeCapacity "$(echo "$now" | jq -c --arg id "$1" --arg e "$2" \
    '{nodeId:$id,expectedRevision:(.revision // "0")}
      + (if $e == "" then {} else {egressBudgetBytesPerSec:$e} end)
      + (if .ingressBudgetBytesPerSec == null then {} else {ingressBudgetBytesPerSec:.ingressBudgetBytesPerSec} end)')" >/dev/null
}
node_health() { rpc "foghorn:${FOGHORN_INTERNAL_GRPC_PORT:-18019}" foghorn.NodeControlService/GetNodeHealth "$(jq -cn --arg id "$1" '{nodeId:$id}')"; }

declare -A BEFORE=()
cleanup() {
  local id
  [ -z "$watcher" ] || kill "$watcher" 2>/dev/null || true
  [ -z "$viewer" ] || kill "$viewer" 2>/dev/null || true
  for id in "${!BEFORE[@]}"; do
    set_budget "$id" "${BEFORE[$id]}" || fail "restore the bandwidth budget of $id"
  done
  for id in "${VIDS[@]}"; do
    gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" >/dev/null
  done
  rm -f "$SEED" "$LARGE" "$SMALL"
}
trap cleanup EXIT

log 'arrange: a small recording to watch and one of about 600 MB to save'
# The size is below the lowest ladder rung, so processing keeps the video as it is.
ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i 'testsrc2=size=576x324:rate=60,noise=alls=100:allf=t' \
  -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 10 -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
  -b:v 80M -minrate 80M -maxrate 80M -bufsize 20M -x264-params 'nal-hrd=cbr:keyint=15:min-keyint=15:scenecut=0' -c:a aac "$SEED" &&
  ffmpeg -nostdin -hide_banner -loglevel error -y -stream_loop 5 -i "$SEED" -c copy -movflags +faststart "$LARGE" &&
  ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i 'testsrc2=size=320x180:rate=25' -f lavfi -i 'sine=frequency=440:sample_rate=48000' \
    -t 20 -c:v libx264 -preset ultrafast -pix_fmt yuv420p -c:a aac -movflags +faststart "$SMALL" ||
  { fail 'render the sources'; finish; }

ready() {
  local s
  s=$(vod_status "$1")
  echo "    status=$s"
  [ "$s" = FAILED ] && return 2
  [ "$s" = READY ]
}
owner_db() {
  local db
  for db in "$FOGHORN_A_DB" "$FOGHORN_B_DB"; do
    [ -z "$(pg "$db" "SELECT 1 FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1' AND federated_pointer=false")" ] || { echo "$db"; return; }
  done
}
small=$(upload_vod "$SMALL" 'stack yield small') || { fail 'upload the small recording'; finish; }
VIDS+=("$(echo "$small" | jq -r .id)")
small_hash=$(echo "$small" | jq -r .artifactHash) small_playback=$(echo "$small" | jq -r .playbackId)
eventually 300 'the small recording is processed' ready "${VIDS[0]}" || finish
small_db=$(owner_db "$small_hash")
[ -n "$small_db" ] || { fail 'a cell owns the small recording'; finish; }
eventually 180 'the small recording is saved' synced_with_index "$small_db" "$small_hash" || finish

for service in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  id=$(stack_exec "$service" printenv NODE_ID) && [ -n "$id" ] || { fail "node of $service"; finish; }
  before=$(node_capacity "$id") || { fail "read the budget of $id"; finish; }
  BEFORE[$id]=$(echo "$before" | jq -r '.egressBudgetBytesPerSec // empty')
  set_budget "$id" "$BUDGET" || { fail "lower the budget of $id"; finish; }
  NODES+=("$id")
done
budget_applied() { node_health "$1" | jq -e '.bwLimitMbps==300 and .capacityRevisionComposed==.capacityRevisionApplied' >/dev/null; }
budgeted=0
for id in "${NODES[@]}"; do
  # A node of the other cell is unknown to this Foghorn; its Helmsman applies the same seed.
  node_health "$id" >/dev/null 2>&1 || continue
  eventually 120 "$id applies the lower budget" budget_applied "$id" || finish
  budgeted=$((budgeted + 1))
done
check 'Foghorn reports the lower budget of at least one edge' [ "$budgeted" -gt 0 ]

admitted() {
  local base
  for base in $FOGHORN_A_URLS; do
    case "$(play_status "$base" "$small_playback")" in 200 | 302 | 307) ;; *) return 1 ;; esac
  done
}
eventually 60 'the saved recording plays before the large save' admitted || finish

log 'act: save the large recording while viewers keep asking'
SINCE=$(utc_now)
large=$(upload_vod "$LARGE" 'stack yield large') || { fail 'upload the large recording'; finish; }
VIDS+=("$(echo "$large" | jq -r .id)")
large_hash=$(echo "$large" | jq -r .artifactHash)
eventually 900 'the large recording is processed' ready "${VIDS[1]}" || finish
large_db=$(owner_db "$large_hash")
: >"$REPORTS"
: >"$CODES"
(while :; do
  for id in "${NODES[@]}"; do node_health "$id" 2>/dev/null | jq -c '{node:"'"$id"'",up:(.bandwidthUpMbps // 0),at:.lastHeartbeat}' >>"$REPORTS"; done
  sleep 2
done) &
watcher=$!
(while :; do
  for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do play_status "$base" "$small_playback" >>"$CODES"; echo >>"$CODES"; done
  sleep 1
done) &
viewer=$!
eventually 300 'the large recording is saved with its index' synced_with_index "$large_db" "$large_hash" || finish
sleep 12 # the report that covers the end of the save
kill "$watcher" "$viewer" 2>/dev/null || true
watcher='' viewer=''

save=$(log_json "$SINCE" "select(.msg==\"Asset synced to S3 (local copy retained)\" and .asset_hash==\"$large_hash\") | \"\(.size_mb) \(.duration)\"" \
  "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE" | tail -1)
rate=$(python3 - $save <<'PY'
import re, sys
size, duration = float(sys.argv[1]) * 1048576, sys.argv[2]
unit = {"h": 3600, "m": 60, "s": 1, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}
try:
    seconds = float(duration) / 1e9
except ValueError:
    seconds = sum(float(n) * unit[u] for n, u in re.findall(r"([0-9.]+)(h|ms|us|µs|ns|m|s)", duration))
print(int(size / seconds))
PY
) || rate=0
echo "    save: ${save:-none} = $rate bytes/s, budget $BUDGET"
check 'the large recording was big enough to fill the budget' [ "$(echo "${save%% *}" | cut -d. -f1)" -gt 400 ]
check 'the save stayed inside the share left for uploads' [ "$rate" -gt 0 -a "$rate" -le "$SAVE_CEILING" ]
peak=$(jq -s 'map(.up)|max // 0' "$REPORTS")
echo "    highest reported outgoing rate: $peak Mbit/s, viewers are refused at $USABLE_MBPS"
check 'no edge report reached the refusal threshold during the save' jq -en --argjson p "$peak" --argjson u "$USABLE_MBPS" '$p > 0 and $p < $u'
sort "$CODES" | uniq -c | sed 's/^/    /'
check 'every viewer request during the save was admitted' [ -s "$CODES" -a "$(grep -cvE '^(200|302|307)$' "$CODES")" = 0 ]
finish
