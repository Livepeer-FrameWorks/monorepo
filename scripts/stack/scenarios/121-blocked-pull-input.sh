#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, changes an isolated cluster's private-source flag, adds a platform blocklist entry and blocks a stream
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn quartermaster
# Operator moderation of a running pull stream, with the real CLI as the
# fixture platform operator:
#   A. A `referrer_host` blocklist entry refuses a new viewer whose browser
#      names a page on that host (Referer) and admits one without it, while
#      the pull keeps playing.
#   B. `admin streams block` ends the running pull input on the edge: the
#      cell's durable pull session closes and the edge's Mist no longer lists
#      the input, while its upstream keeps serving. A new viewer gets no media.
# Catches: a block that denies the pull's authority but leaves its input
# running, and a referrer entry that playback admission ignores.
. "$(dirname "$0")/../lib.sh"
need ffmpeg jq curl docker psql python3 || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'requires an isolated stack'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
CLI="$STACK_REPO/bin/cli"
EDGE=$STACK_EDGE_B_SERVICE
SINCE=$(date +%s)
WORK="$STACK_STATE_DIR/blocked-pull-$SINCE"
mkdir -p "$WORK"
SOURCE_PID='' PLAYER='' SID='' ENTRY='' BLOCKED_STREAM=0 PRIVATE_BEFORE='' OWNER_BEFORE='' RESTORE_PRIVATE=0
rpc_cluster() {
  printf '%s' "$2" | stack_exec commodore sh -c \
    'grpcurl -cacert "$GRPC_TLS_CA_PATH" -max-time 10 -H "authorization: Bearer $SERVICE_TOKEN" -d @ "$QUARTERMASTER_GRPC_ADDR" "quartermaster.ClusterService/$1"' sh "$1"
}
# set_private <flag> <owner>: on a platform cluster only its owner may use
# private sources, so the fixture makes the pulling tenant the owner meanwhile.
set_private() {
  rpc_cluster UpdateCluster "$(jq -cn --arg id "$CELL_B_CLUSTER" --argjson allowed "$1" --arg owner "$2" '{clusterId:$id,allowPrivatePullSources:$allowed,ownerTenantId:$owner}')" |
    jq -e --argjson allowed "$1" --arg owner "$2" '(.cluster.allowPrivatePullSources // false)==$allowed and (.cluster.ownerTenantId // "")==$owner' >/dev/null
}
operator_cli() { FW_USER_TOKEN="$OPERATOR_TOKEN" "$CLI" "$@"; }
cleanup() {
  [ -z "$PLAYER" ] || kill "$PLAYER" 2>/dev/null || true
  [ -z "$ENTRY" ] || operator_cli admin blocklist remove "$ENTRY" --reason 'stack cleanup' >/dev/null 2>&1
  [ "$BLOCKED_STREAM" = 0 ] || operator_cli admin streams unblock "$SID" --reason 'stack cleanup' >/dev/null 2>&1
  [ -z "$SID" ] || delete_stream "$SID"
  [ -z "$SOURCE_PID" ] || kill "$SOURCE_PID" 2>/dev/null || true
  [ "$RESTORE_PRIVATE" = 0 ] || set_private "$PRIVATE_BEFORE" "$OWNER_BEFORE" || fail 'restore pull-source cluster capability and owner'
}
trap cleanup EXIT

jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$WORK/cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the fixture operator'; finish; }
OPERATOR_TOKEN=$(awk '$6=="access_token"{print $7}' "$WORK/cookies" | tail -1)
[ -n "$OPERATOR_TOKEN" ] || { fail 'operator login returned no access token'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

snapshot=$(rpc_cluster GetCluster "$(jq -cn --arg id "$CELL_B_CLUSTER" '{clusterId:$id}')") || { fail 'read source cluster capability'; finish; }
PRIVATE_BEFORE=$(jq -r '.cluster.allowPrivatePullSources // false' <<<"$snapshot")
case "$PRIVATE_BEFORE" in true | false) ;; *) fail 'cluster returned no private-source capability'; finish ;; esac
OWNER_BEFORE=$(jq -r '.cluster.ownerTenantId // empty' <<<"$snapshot")
[ -n "$OWNER_BEFORE" ] || { fail 'cluster returned no owner'; finish; }
RESTORE_PRIVATE=1
set_private true "$STACK_TENANT_ID" || { fail 'enable isolated private source fixture'; finish; }

render_mp4 "$WORK/loop.mp4" 640x360 15 12 || { fail 'render the pull source'; finish; }
python3 "$STACK_LIB_DIR/native-source.py" "$WORK/loop.mp4" >"$WORK/source.log" 2>&1 &
SOURCE_PID=$!
SOURCE_ADDRESS=$(runner_address) || { fail 'find the pull source address'; finish; }
UPSTREAM="http://$SOURCE_ADDRESS:18948/loop.ts"
create_pull() {
  local response
  response=$(gql 'mutation($i:CreateStreamInput!){createStream(input:$i){__typename ... on Stream{id streamId playbackId} ... on ValidationError{message}}}' \
    "$(jq -cn --arg name "stack-blocked-pull-$SINCE" --arg source "$UPSTREAM" --arg cluster "$CELL_B_CLUSTER" '{i:{name:$name,record:false,liveVideoAbr:"OFF",ingestMode:"PULL",pullSource:{sourceUri:$source,enabled:true},sourceLocation:{mode:"RESTRICTED",clusters:[{clusterId:$cluster}]}}}')") || return 1
  SID=$(jq -r '.data.createStream.id // empty' <<<"$response")
  [ -n "$SID" ] || { echo "    pull create: $(jq -c '.data.createStream // .errors' <<<"$response")"; return 1; }
  UUID=$(jq -r '.data.createStream.streamId // empty' <<<"$response")
  PB=$(jq -r '.data.createStream.playbackId // empty' <<<"$response")
  sweep_ledger created "$SID" "$UUID"
}
eventually 90 'create a private HTTP TS pull in cell B' create_pull || finish
INTERNAL=$(internal_name_of "$UUID")
open_pull() { MEDIA=$(hls_session_url "$EDGE_B_URL/hls/$PB/index.m3u8"); [ -n "$MEDIA" ]; }
eventually 120 'the pull opens HLS playback' open_pull || finish
hls_poll "$MEDIA" >"$WORK/player.log" &
PLAYER=$!
playing() { [ "$(hls_poll_state "$WORK/player.log" 0)" = ok ]; }
eventually 45 'the pull plays transport-stream media' playing || finish
session_live() {
  [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.pull_ingest_sessions
    WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID' AND ended_at IS NULL AND admission_state='active'")" = 1 ]
}
eventually 60 'the pull has one live input session on cell B' session_live || finish
edge_lists_input() {
  local response
  response=$(mist_api "$EDGE" '{"active_streams":true}') || return
  json_has "$response" ".authorize.status == \"OK\" and (.active_streams | tostring | contains(\"pull+$INTERNAL\"))"
}
check "edge B's Mist lists the pull input" edge_lists_input

# new_viewer_media <referer>: a new viewer, with its own User-Agent so Mist
# opens a new session, gets TS bytes. An empty referer sends no header.
new_viewer_media() {
  python3 - "$EDGE_B_URL/hls/$PB/index.m3u8" "$1" <<'PY' 2>/dev/null
import sys, uuid, urllib.request, urllib.parse
url, referer = sys.argv[1], sys.argv[2]
headers = {"User-Agent": "stack-blocked-pull-" + uuid.uuid4().hex}
if referer:
    headers["Referer"] = referer
    headers["Origin"] = urllib.parse.urlsplit(referer)._replace(path="", query="", fragment="").geturl()
def get(u):
    with urllib.request.urlopen(urllib.request.Request(u, headers=headers), timeout=8) as r:
        return r.read()
body = get(url).decode("utf-8", "replace")
media = urllib.parse.urljoin(url, next(l.strip() for l in body.splitlines() if l.strip() and not l.startswith("#")))
playlist = get(media).decode("utf-8", "replace")
segs = [l.strip() for l in playlist.splitlines() if l.strip() and not l.startswith("#")]
data = get(urllib.parse.urljoin(media, segs[-1]))
sys.exit(0 if len(data) >= 3 * 188 and data[0] == 0x47 else 1)
PY
}

log "A. a blocked referrer host refuses a new viewer"
ADDED=$(operator_cli admin blocklist add --type referrer_host --value pirate-embed.example --reason 'stack pirate embed' --output json 2>&1)
ENTRY=$(jq -r '.entry.id // empty' <<<"$ADDED" 2>/dev/null)
if [ -n "$ENTRY" ]; then
  pass 'blocklist add stored the referrer host'
  # Foghorn reloads the blocklist every 15 seconds.
  sleep 20
  refused_embed() { ! new_viewer_media 'https://www.pirate-embed.example/watch'; }
  check 'a viewer embedded on a subdomain of the blocked host gets no media' refused_embed
  check 'a viewer without a referrer still gets media' new_viewer_media ''
  check 'a viewer from another site still gets media' new_viewer_media 'https://fan.example/watch'
  check 'blocklist remove deletes the referrer entry' grep -q 'Removed referrer_host' \
    <<<"$(operator_cli admin blocklist remove "$ENTRY" --reason 'stack cleanup' 2>&1)"
  ENTRY=''
else
  fail "blocklist add: $ADDED"
fi

log "B. an operator block ends the running pull input"
BLOCK_OUT=$(operator_cli admin streams block "$SID" --reason 'stack piracy' 2>&1)
grep -q 'Blocked stream' <<<"$BLOCK_OUT" && BLOCKED_STREAM=1
if [ "$BLOCKED_STREAM" = 1 ]; then pass 'streams block blocks the pull stream'; else fail "streams block blocks the pull stream: $BLOCK_OUT"; fi
check 'streams block queues the stop of the pull input' grep -q 'Disconnect queued' <<<"$BLOCK_OUT"
session_ended() {
  [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.pull_ingest_sessions
    WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID' AND ended_at IS NULL AND admission_state='active'")" = 0 ]
}
eventually 60 "the blocked pull's input session ends on cell B" session_ended
edge_dropped_input() { ! edge_lists_input; }
eventually 60 "edge B's Mist no longer runs the pull input" edge_dropped_input
check 'the upstream source is still serving' kill -0 "$SOURCE_PID"
kill "$PLAYER" 2>/dev/null || true
PLAYER=''
no_media() { ! new_viewer_media ''; }
check 'a new viewer of the blocked pull gets no media' no_media
still_dropped() { sleep 20 && edge_dropped_input && session_ended; }
check 'the pull input does not start again while the stream is blocked' still_dropped

finish
