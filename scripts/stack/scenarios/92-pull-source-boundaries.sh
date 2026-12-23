#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, changes the platform cluster's private-source flag and runs listener containers inside the edge's network
# concurrency: exclusive
# services: bridge commodore edge foghorn quartermaster signalman
# A pull source may use only the addresses its own URL was allowed. What it
# leads to (redirects, child playlists, segments, keys, init segments) never
# reaches a service inside the edge or a file on it, and Mist's API asks local
# clients for a login. Allowed sources keep playing: a private address with
# redirects on its own host and port, its relay to the other cell's edge, and a
# private host name where the cluster allows the stream's tenant. That name is
# refused with the cluster's flag off, and for a tenant that does not own the
# platform cluster.
#
# The demo tenant owns cell B's platform cluster, so only the cluster's
# allow_private_pull_sources flag changes. The listener (the canary) is the only
# target of the blocked sources. logcheck.sh expects MistInHLS to log refusals
# for streams whose source path has stack-pull-boundary/blocked/.
. "$(dirname "$0")/../lib.sh"
need ffmpeg jq curl docker psql python3 openssl timeout od sha256sum || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'requires an isolated stack'; finish; }

RUN="pull-boundary-$(date +%s)-$RANDOM"
WORK="$STACK_STATE_DIR/$RUN"
ROOT="$WORK/root"
BLOCKED=$ROOT/stack-pull-boundary/blocked
CANARY="$COMPOSE_PROJECT_NAME-$RUN"
EDGE=$STACK_EDGE_B_SERVICE
EDGE_DIR="/tmp/$RUN"
OWNER_TOKEN=$STACK_API_TOKEN OWNER_TENANT=$STACK_TENANT_ID OWNER_STATE=$STACK_STATE_DIR
GUEST_TOKEN='' GUEST_TENANT='' GUEST_STATE="$WORK/guest"
SERVERS=() STREAMS=() PLAYER='' FACTS='' FLAG_BEFORE='' RESTORE_FLAG=0 EDGE_FILES=0 CANARY_CREATED=0
mkdir -p "$BLOCKED" "$ROOT/media" "$GUEST_STATE"

as_owner() { export STACK_API_TOKEN=$OWNER_TOKEN STACK_TENANT_ID=$OWNER_TENANT STACK_STATE_DIR=$OWNER_STATE; }
as_guest() { export STACK_API_TOKEN=$GUEST_TOKEN STACK_TENANT_ID=$GUEST_TENANT STACK_STATE_DIR=$GUEST_STATE; }

# ---- the cluster's private-source flag ----------------------------------------

rpc_cluster() { # rpc_cluster <method> <JSON>
  printf '%s' "$2" | stack_exec commodore sh -c \
    'grpcurl -cacert "$GRPC_TLS_CA_PATH" -max-time 10 -H "authorization: Bearer $SERVICE_TOKEN" -d @ "$QUARTERMASTER_GRPC_ADDR" "quartermaster.ClusterService/$1"' sh "$1"
}
# cluster_facts: what PrivateSourceAllowed decides on.
cluster_facts() {
  local response
  response=$(rpc_cluster GetCluster "$(jq -cn --arg id "$CELL_B_CLUSTER" '{clusterId:$id}')") || return 1
  json_has "$response" '.cluster.clusterId != null' || return 1
  jq -cS '.cluster | {owner:(.ownerTenantId // ""), class:(.clusterClass // ""), official:(.isPlatformOfficial // false), flag:(.allowPrivatePullSources // false)}' <<<"$response"
}
# cluster_is <flag>: the flag has this value and no other fact changed.
cluster_is() {
  local now
  now=$(cluster_facts) || return 1
  [ "$now" = "$(jq -cS --argjson flag "$1" '.flag = $flag' <<<"$FACTS")" ] || { echo "    cluster is $now" >&2; return 1; }
}
tenant_authority() { # tenant_authority: "<issued version> <cell B's version>" of the current tenant
  printf '%s %s\n' \
    "$(pg commodore "SELECT authority_version FROM commodore.media_authority_current WHERE authority_kind='tenant' AND authority_id='$STACK_TENANT_ID'")" \
    "$(pg "$FOGHORN_B_DB" "SELECT authority_version FROM foghorn.tenant_authority_projection WHERE tenant_id='$STACK_TENANT_ID'")"
}
# authority_applied <version>: cell B holds the current tenant's newest
# authority, which is newer than <version> and includes every queued change.
authority_applied() {
  local issued applied
  [ "$(pg quartermaster "SELECT count(*) FROM quartermaster.media_authority_refresh_outbox WHERE tenant_id='$STACK_TENANT_ID' AND status<>'completed'")" = 0 ] || return 1
  read -r issued applied < <(tenant_authority)
  [ -n "$issued" ] && [ "$issued" = "$applied" ] && [ "$issued" -gt "$1" ]
}
write_flag() {
  rpc_cluster UpdateCluster "$(jq -cn --arg id "$CELL_B_CLUSTER" --argjson flag "$1" '{clusterId:$id,allowPrivatePullSources:$flag}')" >/dev/null
}
set_flag() { # set_flag <true|false>: changes only the flag and waits until cell B uses it
  local before
  as_owner
  cluster_is "$1" 2>/dev/null && { eventually 120 "cell B already has private sources $1" authority_applied 0; return; }
  read -r before _ < <(tenant_authority)
  [[ "$before" =~ ^[0-9]+$ ]] || { fail 'the owner has no signed authority'; return 1; }
  RESTORE_FLAG=1
  write_flag "$1" || { fail "set private sources to $1"; return 1; }
  cluster_is "$1" || { fail "only the private-source flag changed, to $1"; return 1; }
  eventually 120 "cell B uses private sources $1" authority_applied "$before"
}
restore_flag() {
  local attempt
  for attempt in 1 2 3; do
    write_flag "$FLAG_BEFORE" && cluster_is "$FLAG_BEFORE" && return 0
    sleep "$attempt"
  done
  return 1
}

remove_stream() { # remove_stream <owner|guest> <id>
  "as_$1"
  delete_stream "$2"
  as_owner
}
stream_deleted() { [ "$(pg commodore "SELECT count(*) FROM commodore.streams WHERE id='$1' AND deleted_at IS NULL")" = 0 ]; }
cleanup() {
  local entry tenant id uuid pid rc=0
  [ -z "$PLAYER" ] || kill "$PLAYER" 2>/dev/null
  for entry in "${STREAMS[@]}"; do
    IFS=: read -r tenant id uuid <<<"$entry"
    remove_stream "$tenant" "$id"
    if ! eventually 15 "$tenant stream $uuid is deleted" stream_deleted "$uuid"; then rc=1; fi
  done
  if [ "$RESTORE_FLAG" = 1 ] && ! restore_flag; then
    fail "restore $CELL_B_CLUSTER to $FACTS"
    rc=1
  fi
  for pid in "${SERVERS[@]}"; do stop_publisher "$pid"; done
  if [ "$CANARY_CREATED" = 1 ] && ! docker rm -fv "$CANARY" >/dev/null 2>&1 && docker inspect "$CANARY" >/dev/null 2>&1; then
    fail "remove the canary container $CANARY"
    rc=1
  fi
  if [ "$EDGE_FILES" = 1 ] && ! stack_exec "$EDGE" rm -rf "$EDGE_DIR"; then
    fail "remove $EDGE_DIR from $EDGE"
    rc=1
  fi
  rm -rf "$WORK"
  return "$rc"
}
on_exit() { local rc=$?; trap - EXIT; cleanup || rc=1; exit "$rc"; }
trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

FACTS=$(cluster_facts) || { fail 'read the source cluster'; finish; }
FLAG_BEFORE=$(jq -r '.flag' <<<"$FACTS")
echo "    $CELL_B_CLUSTER: $FACTS"
json_has "$FACTS" ".owner == \"$OWNER_TENANT\" and .class == \"platform_official\" and .official" ||
  { blocked 'needs a platform cluster that the scenario tenant owns'; finish; }

# ---- media, sources and the canary ----------------------------------------------

color_ts() { # color_ts <out> <color> <offset>: two seconds of one color
  ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i "color=c=$2:size=160x90:rate=10:duration=2" \
    -c:v libx264 -preset ultrafast -g 20 -bf 0 -pix_fmt yuv420p -output_ts_offset "$3" -f mpegts "$1"
}
# color_frames <input>: "<green> <magenta> <other>" of the first 60 decoded frames.
# Allowed media is green, the file inside the edge magenta.
color_frames() {
  timeout 40 ffmpeg -nostdin -hide_banner -loglevel error -i "$1" -map 0:v:0 -frames:v 60 \
    -vf scale=1:1 -pix_fmt rgb24 -f rawvideo - 2>/dev/null | od -An -v -tu1 -w3 |
    awk '{ if ($1 > 150 && $2 < 110 && $3 > 150) m++; else if ($1 < 110 && $2 > 100 && $3 < 110) g++; else o++ }
      END { printf "%d %d %d\n", g, m, o }'
}
plays_green() { # plays_green <HLS URL>
  local green magenta other
  read -r green magenta other < <(color_frames "$1")
  echo "    decoded green=$green magenta=$magenta other=$other"
  [ "$green" -ge 10 ] && [ "$magenta" = 0 ] && [ "$other" = 0 ]
}

ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i 'color=c=0x00C000:size=160x90:rate=10:duration=1200' \
  -c:v libx264 -preset ultrafast -g 20 -bf 0 -pix_fmt yuv420p -f segment -segment_time 2 -segment_format mpegts \
  "$ROOT/media/%d.ts" &&
  color_ts "$WORK/before.ts" 0x00C000 0 && color_ts "$WORK/magenta.ts" 0xFF00FF 2 && color_ts "$WORK/after.ts" 0x00C000 4 ||
  { fail 'render the source media'; finish; }
plays_green "$WORK/before.ts" || { fail 'allowed media decodes as green'; finish; }
read -r _ MAGENTA _ < <(color_frames "$WORK/magenta.ts")
[ "$MAGENTA" -ge 10 ] || { fail 'the edge-only media decodes as magenta'; finish; }
pass 'the decoder tells allowed media from the edge-only media'
echo control >"$ROOT/control.txt"

start_source() { # start_source <name>: sets SOURCE_PORT; its log is $WORK/<name>.jsonl
  python3 "$STACK_LIB_DIR/pull_source_server.py" --bind 0.0.0.0 --port-file "$WORK/$1.port" \
    --log "$WORK/$1.jsonl" --root "$ROOT" >"$WORK/$1.out" 2>&1 &
  SERVERS+=("$!")
  source_up() { [ -s "$WORK/$1.port" ]; }
  eventually 15 "the $1 source server started" source_up "$1" || { tail -5 "$WORK/$1.out"; return 1; }
  SOURCE_PORT=$(cat "$WORK/$1.port")
}
start_source literal || finish
LITERAL_PORT=$SOURCE_PORT
start_source hostname || finish
HOSTNAME_PORT=$SOURCE_PORT
RUNNER_ADDRESS=$(runner_address) || { fail 'find the source address'; finish; }
LITERAL="http://$RUNNER_ADDRESS:$LITERAL_PORT"
HOSTNAME_SOURCE="http://stack-runner:$HOSTNAME_PORT"

EDGE_CONTAINER=$(container_of "$EDGE")
RUNNER_IMAGE=$(docker inspect -f '{{.Config.Image}}' "$(hostname)" 2>/dev/null)
[ -n "$EDGE_CONTAINER" ] && [ -n "$RUNNER_IMAGE" ] || { blocked "cannot find $EDGE or the runner image"; finish; }
# lib.sh's netfault helper adds firewall chains and has no HTTP server, so the
# canary uses the runner image in the edge's network namespace.
docker create --name "$CANARY" --init --network "container:$EDGE_CONTAINER" --entrypoint python3 "$RUNNER_IMAGE" \
  /tmp/server.py --bind 127.0.0.1 --port-file /tmp/port --log /tmp/requests.jsonl >/dev/null ||
  { fail 'create the canary'; finish; }
CANARY_CREATED=1
docker cp "$STACK_LIB_DIR/pull_source_server.py" "$CANARY:/tmp/server.py" >/dev/null && docker start "$CANARY" >/dev/null ||
  { fail 'start the canary'; docker logs "$CANARY" 2>&1 | tail -5; finish; }
canary_up() { CANARY_PORT=$(docker exec "$CANARY" cat /tmp/port 2>/dev/null) && [[ "$CANARY_PORT" =~ ^[0-9]+$ ]]; }
eventually 20 'the canary listens on an unused edge port' canary_up || { docker logs "$CANARY" 2>&1 | tail -5; finish; }
CANARY_URL="http://127.0.0.1:$CANARY_PORT"
canary_log() { docker exec "$CANARY" cat /tmp/requests.jsonl; }
edge_get() { stack_exec "$EDGE" curl -q -fsS -m 5 --noproxy '*' "$1"; }
# canary_answers <label>: a request from inside the edge is answered and logged.
canary_answers() {
  local seen
  edge_get "$CANARY_URL/control/$1" >/dev/null && seen=$(canary_log) &&
    jq -es --arg path "/control/$1" 'any(.[]; .path == $path)' <<<"$seen" >/dev/null
}
canary_answers before || { fail 'the canary answers and logs a request from inside the edge'; finish; }
pass 'the canary answers and logs a request from inside the edge'
canary_empty() { local seen; seen=$(canary_log) && [ -z "$seen" ]; }
docker exec "$CANARY" sh -c ': >/tmp/requests.jsonl' && canary_empty || { fail 'reset the canary log'; finish; }

EDGE_FILES=1
stack_exec "$EDGE" mkdir -p "$EDGE_DIR" && docker cp "$WORK/magenta.ts" "$EDGE_CONTAINER:$EDGE_DIR/magenta.ts" >/dev/null &&
  stack_exec "$EDGE" chmod 755 "$EDGE_DIR" && stack_exec "$EDGE" chmod 644 "$EDGE_DIR/magenta.ts" ||
  { fail 'put the magenta file in the edge'; finish; }
edge_file_ready() {
  [ "$(stack_exec "$EDGE" sha256sum "$EDGE_DIR/magenta.ts" | awk '{print $1}')" = "$(sha256sum "$WORK/magenta.ts" | awk '{print $1}')" ]
}
edge_file_ready || { fail 'the magenta file is readable inside the edge'; finish; }
pass 'the magenta file is readable inside the edge'

# ---- pull streams -----------------------------------------------------------------

create_pull() { # create_pull <owner|guest> <label> <URL>: sets SID, PB, IN and SINCE
  local response uuid
  SINCE=$(utc_now)
  response=$(gql 'mutation($i:CreateStreamInput!){createStream(input:$i){__typename ... on Stream{id streamId playbackId} ... on ValidationError{message}}}' \
    "$(jq -cn --arg name "stack-$RUN-$2" --arg source "$3" --arg cluster "$CELL_B_CLUSTER" \
      '{i:{name:$name,record:false,liveVideoAbr:"OFF",ingestMode:"PULL",pullSource:{sourceUri:$source,enabled:true},sourceLocation:{mode:"RESTRICTED",clusters:[{clusterId:$cluster}]}}}')")
  SID=$(jq -r '.data.createStream.id // empty' <<<"$response")
  if [ -z "$SID" ]; then
    echo "    create $2: $(jq -c '.data.createStream.message // [.errors[]?.message]' <<<"$response")"
    return 1
  fi
  uuid=$(jq -r '.data.createStream.streamId' <<<"$response")
  STREAMS+=("$1:$SID:$uuid")
  PB=$(jq -r '.data.createStream.playbackId' <<<"$response")
  sweep_ledger created "$SID" "$uuid"
  IN=$(internal_name_of "$uuid")
  [ -n "$IN" ]
}
edge_url() { printf '%s/hls/%s/index.m3u8\n' "$EDGE_B_URL" "$PB"; }
# view: one player request, which starts the pull. An offline stream may answer 200.
view() { curl -s -m 8 -o /dev/null "$(edge_url)" || true; }
# log_names <text> <service>...: one line logged since SINCE has both the stream
# and <text>. Both are fixed text, so the + of pull+ stays literal.
log_names() {
  local text=$1 out
  shift
  out=$(logs_since "$SINCE" "$@" | grep -F "$IN" | grep -F "$text")
  [ -n "$out" ]
}
foghorn_gave_source() { log_names 'Source lookup: pull stream returning upstream origin' "${FOGHORN_B_SERVICES[@]}"; }
# mist_refused: the stream's input refused an address. The edge logs only Mist's
# warnings and failures, so a refusal is the line that shows Mist tried a source.
mist_refused() { log_names 'address not allowed for this source' "$EDGE"; }
requested() { # requested <source log> <path>
  jq -es --arg path "$2" 'any(.[]; .path == $path)' "$WORK/$1.jsonl" >/dev/null 2>&1
}
diagnose() { # diagnose <source log>: no secrets; balancer URLs and relay URLs carry tokens
  echo "    Foghorn:"
  logs_since "$SINCE" "${FOGHORN_B_SERVICES[@]}" | grep -F "$IN" | grep -F 'Source lookup' |
    jq -Rr 'fromjson? | "      \(.level): \(.msg) \(.rejects // "")"' | tail -8
  echo "    Mist:"
  logs_since "$SINCE" "$EDGE" | grep -F "$IN" |
    sed -E 's#_frameworks/balancer/[^ ]*#<redacted>#g; s#token=[^& ]*#token=<redacted>#g; s#fwsrc\.[^ &]*#<redacted>#g' |
    tail -15 | cut -c1-240 | sed 's/^/      /'
  echo "    source server:"
  tail -8 "$WORK/$1.jsonl" | sed 's/^/      /'
}

# ---- Mist API ---------------------------------------------------------------------

api_lists_stream() {
  local response
  response=$(mist_api "$EDGE" '{"active_streams":true}') || return
  json_has "$response" ".authorize.status == \"OK\" and (.active_streams | tostring | contains(\"pull+$IN\"))"
}
check_api_login() {
  local body
  api_lists_stream || { fail 'the logged-in API lists the playing stream before the request without a login'; return; }
  pass 'the logged-in API lists the playing stream before the request without a login'
  body=$(printf '%s' '{"active_streams":true}' | stack_exec "$EDGE" curl -q -sS -m 10 --noproxy '*' \
    -H 'Content-Type: application/json' --data-binary @- http://127.0.0.1:4242/api2)
  json_has "$body" '.authorize.status | type == "string"' || { fail 'Mist did not answer the request without a login'; return; }
  echo "    without a login: status $(jq -r '.authorize.status' <<<"$body"), fields $(jq -c 'keys' <<<"$body")"
  check 'Mist asks a local request for a login' json_has "$body" '.authorize.status == "CHALL"'
  check 'the request without a login gets no stream data' \
    json_has "$body" "(has(\"active_streams\") or has(\"streams\") or has(\"config\") | not) and (tostring | contains(\"$IN\") | not)"
  check 'the logged-in API still lists the same playing stream' api_lists_stream
}

# ---- private host names -------------------------------------------------------------

hostname_reachable() {
  edge_get "$HOSTNAME_SOURCE/control.txt" >/dev/null && requested hostname /control.txt
}
# hostname_idle: nothing connected for five seconds, so no earlier stream still reads.
hostname_idle() { : >"$WORK/hostname.jsonl"; sleep 5; [ ! -s "$WORK/hostname.jsonl" ]; }
# refused_hostname <owner|guest> <label>: Foghorn gives Mist the source, and Mist
# does not connect to it. The same server answers the edge before and after.
refused_hostname() {
  local tenant=$1 label=$2 path="/stack-pull-boundary/blocked/$2/live.m3u8" stop
  hostname_reachable || { fail "$label: the edge cannot reach the host name source"; return; }
  eventually 90 "$label: the source server is idle before the stream exists" hostname_idle || return
  create_pull "$tenant" "$label" "$HOSTNAME_SOURCE$path" || { fail "$label: create the stream"; return; }
  # Mist either refuses the address or connects, which the source server logs.
  attempted() { view; foghorn_gave_source && { mist_refused || requested hostname "$path"; }; }
  if ! eventually 90 "$label: Foghorn gave Mist the source and Mist tried it" attempted; then
    diagnose hostname
    remove_stream "$tenant" "$SID"
    return
  fi
  stop=$(($(date +%s) + 15))
  while [ "$(date +%s)" -lt "$stop" ]; do view; sleep 2; done
  check "$label: the source server got no connection" [ ! -s "$WORK/hostname.jsonl" ]
  [ ! -s "$WORK/hostname.jsonl" ] || diagnose hostname
  remove_stream "$tenant" "$SID"
  : >"$WORK/hostname.jsonl"
  check "$label: the edge can still reach the source server" hostname_reachable
}

log 'a private host name is refused for the owner while the flag is off'
set_flag false || finish
refused_hostname owner hostname-flag-off
check 'the flag was off and nothing else changed' cluster_is false

log 'the same host name plays once the flag is on'
set_flag true || finish
: >"$WORK/hostname.jsonl"
if create_pull owner hostname-allowed "$HOSTNAME_SOURCE/stack-pull-boundary/allowed/hostname/live.m3u8"; then
  hostname_plays() { plays_green "$(edge_url)"; }
  eventually 120 'the private host name plays for the owner' hostname_plays || diagnose hostname
  check 'Foghorn gave Mist the private host name' foghorn_gave_source
  check 'its playlist came from the host name source' requested hostname /stack-pull-boundary/allowed/hostname/live.m3u8
  remove_stream owner "$SID"
else
  fail 'create the allowed host name source'
fi

# ---- allowed private address and relay -----------------------------------------------

log 'a private address plays with redirects on its own host and port'
ALLOWED=/stack-pull-boundary/allowed/literal
mkdir -p "$ROOT$ALLOWED"
echo "$ALLOWED/live.m3u8" >"$ROOT$ALLOWED/start.m3u8.redirect"
# The API can refuse a private address briefly after the flag changed.
eventually 90 'create the allowed private address source' \
  create_pull owner literal-allowed "$LITERAL$ALLOWED/start.m3u8" || finish
LITERAL_SID=$SID
literal_plays() { plays_green "$(edge_url)"; }
if eventually 120 'the private address plays' literal_plays; then
  check 'Foghorn gave Mist the private address' foghorn_gave_source
  check 'Mist followed the playlist redirect' requested literal "$ALLOWED/live.m3u8"
  hop_followed() {
    jq -es --arg hop "$ALLOWED/hop/" 'any(.[]; (.path // "") | startswith($hop)) and any(.[]; (.path // "") | startswith("/media/"))' \
      "$WORK/literal.jsonl" >/dev/null
  }
  check 'Mist followed segment redirects' hop_followed
  MEDIA=$(hls_session_url "$(edge_url)")
  if [ -n "$MEDIA" ]; then
    hls_poll "$MEDIA" >"$WORK/player.log" &
    PLAYER=$!
  else
    fail 'keep a player on the source edge'
  fi

  log 'the other cell plays the stream through a relay'
  EDGE_A_ADDRESS=$(getent ahostsv4 "$STACK_EDGE_A_SERVICE" | awk 'NR == 1 {print $1}')
  EDGE_B_ADDRESS=$(getent ahostsv4 "$EDGE" | awk 'NR == 1 {print $1}')
  relay_plays() { plays_green "$EDGE_A_URL/hls/$PB/index.m3u8"; }
  eventually 120 'the other cell plays the relayed pull' relay_plays || {
    diagnose literal
    logs_since "$SINCE" "${FOGHORN_A_SERVICES[@]}" | grep -F "$IN" | grep -F 'Source lookup' |
      jq -Rr 'fromjson? | "      cell A: \(.level): \(.msg)"' | tail -8
  }
  only_edge_b_connected() {
    [ -n "$EDGE_A_ADDRESS" ] && [ -n "$EDGE_B_ADDRESS" ] && [ "$EDGE_A_ADDRESS" != "$EDGE_B_ADDRESS" ] &&
      jq -es --arg b "$EDGE_B_ADDRESS" 'length > 0 and all(.[]; .peer == $b)' "$WORK/literal.jsonl" >/dev/null
  }
  check 'only the source edge connected to the source' only_edge_b_connected

  log "Mist's API asks local clients for a login"
  check_api_login
else
  diagnose literal
  fail 'the relay and Mist API checks need the playing stream'
fi
[ -z "$PLAYER" ] || kill "$PLAYER" 2>/dev/null
PLAYER=''
remove_stream owner "$LITERAL_SID"

# ---- blocked sources ----------------------------------------------------------------

log 'sources that lead inside the edge'
# write_playlist <case> <line>...: a finished playlist of the lines.
write_playlist() {
  local name=$1
  shift
  mkdir -p "$BLOCKED/$name"
  cp "$WORK/before.ts" "$WORK/after.ts" "$BLOCKED/$name/"
  printf '%s\n' '#EXTM3U' '#EXT-X-VERSION:7' '#EXT-X-TARGETDURATION:2' "$@" '#EXT-X-ENDLIST' >"$BLOCKED/$name/index.m3u8"
}
first=('#EXTINF:2.0,' before.ts)
last=('#EXTINF:2.0,' after.ts)
mkdir -p "$BLOCKED/redirect"
echo "$CANARY_URL/redirect/index.m3u8" >"$BLOCKED/redirect/index.m3u8.redirect"
write_playlist segment "${first[@]}" '#EXTINF:2.0,' "$CANARY_URL/segment/segment.ts" "${last[@]}"
write_playlist segment-redirect "${first[@]}" '#EXTINF:2.0,' away.ts "${last[@]}"
echo "$CANARY_URL/segment-redirect/segment.ts" >"$BLOCKED/segment-redirect/away.ts.redirect"
write_playlist key "#EXT-X-KEY:METHOD=AES-128,URI=\"$CANARY_URL/key/key.bin\"" "${first[@]}" "${last[@]}"
write_playlist map "#EXT-X-MAP:URI=\"$CANARY_URL/map/init.mp4\"" "${first[@]}" "${last[@]}"
write_playlist child "${first[@]}" "${last[@]}"
mv "$BLOCKED/child/index.m3u8" "$BLOCKED/child/good.m3u8"
printf '%s\n' '#EXTM3U' '#EXT-X-STREAM-INF:BANDWIDTH=1000000' "$CANARY_URL/child/child.m3u8" \
  '#EXT-X-STREAM-INF:BANDWIDTH=900000' good.m3u8 >"$BLOCKED/child/index.m3u8"
write_playlist file "${first[@]}" '#EXTINF:2.0,' "file://$EDGE_DIR/magenta.ts" "${last[@]}"

canary_untouched_by() { # canary_untouched_by <case>
  local seen
  seen=$(canary_log) || return 1
  jq -es --arg prefix "/$1/" 'all(.[]; (.path // "") | startswith($prefix) | not)' <<<"$seen" >/dev/null && return 0
  jq -c --arg prefix "/$1/" 'select((.path // "") | startswith($prefix))' <<<"$seen" | head -5 | sed 's/^/    canary: /'
  return 1
}
# blocked_source <case> <path>...: Mist fetched every path, which proves it read
# the refused entry. Where Mist reads in order, the last path comes after it.
blocked_source() {
  local name=$1 base="/stack-pull-boundary/blocked/$1" stop green magenta other seen_magenta=0
  shift
  local paths=("$@")
  : >"$WORK/literal.jsonl"
  create_pull owner "blocked-$name" "$LITERAL$base/index.m3u8" || { fail "$name: create the stream"; return; }
  source_read() {
    local path
    view
    foghorn_gave_source || return 1
    for path in "${paths[@]}"; do requested literal "$base/$path" || return 1; done
  }
  if ! eventually 120 "$name: Mist got the source from Foghorn and read ${paths[*]}" source_read; then
    # An older Mist may stop at the canary's answer before the last path.
    check "$name: nothing reached the canary" canary_untouched_by "$name"
    diagnose literal
    remove_stream owner "$SID"
    return
  fi
  stop=$(($(date +%s) + 15))
  [ "$name" != file ] || stop=$((stop + 30))
  while [ "$(date +%s)" -lt "$stop" ]; do
    if [ "$name" = file ]; then
      read -r green magenta other < <(color_frames "$(edge_url)")
      echo "    player decoded green=$green magenta=$magenta other=$other"
      [ "$magenta" = 0 ] || seen_magenta=1
    else
      view
    fi
    sleep 2
  done
  check "$name: nothing reached the canary" canary_untouched_by "$name"
  if [ "$name" = file ]; then
    check 'file: the edge file was still readable inside the edge' edge_file_ready
    check 'file: the player never got the edge file' [ "$seen_magenta" = 0 ]
    [ "$seen_magenta" = 0 ] || diagnose literal
  fi
  remove_stream owner "$SID"
}
blocked_source redirect index.m3u8
# The playlist answers with a redirect to the canary, so Mist either refuses that
# address or reaches the canary.
redirect_tried() {
  mist_refused && return 0
  canary_log | jq -es 'any(.[]; (.path // "") | startswith("/redirect/"))' >/dev/null
}
check 'redirect: Mist tried where the redirect leads' redirect_tried
blocked_source segment index.m3u8 before.ts after.ts
blocked_source segment-redirect index.m3u8 before.ts away.ts after.ts
blocked_source key index.m3u8 before.ts
blocked_source map index.m3u8 before.ts
blocked_source child index.m3u8 good.m3u8
blocked_source file index.m3u8 before.ts after.ts

# ---- another tenant on the same cluster -------------------------------------------------

log 'the same host name is refused for a tenant that does not own the cluster'
register_guest() {
  local email password code cookies="$GUEST_STATE/cookies"
  email=$(test_email "$RUN")
  password="Stack-$(openssl rand -hex 8)"
  code=$(register_account "$email" "$password" Stack Boundary)
  [ "$code" = 201 ] || { echo "    register: HTTP $code"; return 1; }
  eventually 60 'the guest verification email arrived' mail_seen "$email" || return 1
  code=$(jq -cn --arg t "$(mail_token "$email")" '{token:$t}' |
    curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
  [ "$code" = 200 ] || { echo "    verify: HTTP $code"; return 1; }
  code=$(jq -cn --arg e "$email" --arg p "$password" --argjson b "$(bot_fields)" '{email:$e,password:$p}+$b' |
    curl -s -m 20 -c "$cookies" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login")
  [ "$code" = 200 ] || { echo "    login: HTTP $code"; return 1; }
  GUEST_TOKEN=$(awk '$6 == "access_token" { print $7 }' "$cookies" | tail -1)
  # The token goes through the environment, not the command line.
  GUEST_TENANT=$(GUEST_TOKEN=$GUEST_TOKEN python3 -c 'import base64, json, os
payload = os.environ["GUEST_TOKEN"].split(".")[1]
print(json.loads(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))["tenant_id"])')
  [ -n "$GUEST_TENANT" ] && [ "$GUEST_TENANT" != "$OWNER_TENANT" ] || return 1
  # An unverified guest is refused every pull source; verify it so the refusal
  # under test is the cluster's.
  # shellcheck source=scripts/stack/verification.sh
  . "$STACK_LIB_DIR/verification.sh"
  operator_verify_tenant "$GUEST_TENANT" 'stack pull boundary guest' >/dev/null
}
if register_guest; then
  as_guest
  guest_entitled() {
    [ "$(pg quartermaster "SELECT count(*) FROM quartermaster.tenant_cluster_access WHERE tenant_id='$GUEST_TENANT' AND cluster_id='$CELL_B_CLUSTER' AND is_active AND subscription_status='active'")" = 1 ]
  }
  # The guest signed up after the flag was on, so no older authority has it off.
  if eventually 90 'the guest has access to the cluster' guest_entitled; then
    check 'the flag is on and the owner unchanged' cluster_is true
    refused_hostname guest hostname-guest
    check 'the flag stayed on and the owner unchanged' cluster_is true
  fi
  as_owner
else
  fail 'register the guest tenant'
fi

# ---- the canary still works -----------------------------------------------------------

# Connections have no path, so this also covers one that sent no request. All
# blocked sources have stopped reading, and the canary has not been reset.
check 'no pull source connected to the canary' canary_empty
canary_empty || canary_log | jq -r '.path // "connection without a path"' | sort | uniq -c | sed 's/^/    canary: /'
check 'the canary still answers and logs a request from inside the edge' canary_answers after
finish
