#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, uses the isolated stack's internal RTMP addresses
# concurrency: parallel
# services: bridge commodore edge foghorn livepeer
# The live ladder replaces an original it cannot keep (here 648p with B-frames)
# and hides it from viewers. SOURCE_VIDEO and AUTO restreams must keep sending
# that original after it is replaced.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish
SOURCE_SIZE=1152x648
source_id='' publisher=''
destination_ids=()
cleanup() {
  [ -z "$publisher" ] || stop_publisher "$publisher"
  [ -z "$source_id" ] || delete_stream "$source_id"
  for id in "${destination_ids[@]}"; do delete_stream "$id"; done
  return 0
}
trap cleanup EXIT

run=$(date +%s)
source=$(create_stream "stack-restream-original-$run" false INHERIT)
source_id=$(echo "$source" | jq -r '.id // empty')
source_uuid=$(echo "$source" | jq -r '.streamId // empty')
source_key=$(echo "$source" | jq -r '.streamKey // empty')
source_playback=$(echo "$source" | jq -r '.playbackId // empty')
[ -n "$source_id" ] || { fail 'create the source stream'; finish; }
internal=$(internal_name_of "$source_uuid")
# Destinations make no renditions, so their only video is what the restream sends.
create_destination() { # create_destination <label>: sets new_key and new_internal
  local created id
  created=$(create_stream "stack-restream-$1-$run" false OFF)
  id=$(echo "$created" | jq -r '.id // empty')
  [ -n "$id" ] || { fail "create the $1 destination"; return 1; }
  destination_ids+=("$id")
  new_key=$(echo "$created" | jq -r '.streamKey // empty')
  new_internal=$(internal_name_of_key "$new_key")
  [ -n "$new_key" ] && [ -n "$new_internal" ] || { fail "read the $1 destination"; return 1; }
}
create_destination required || finish
required_key=$new_key required_internal=$new_internal
create_destination automatic || finish
automatic_key=$new_key automatic_internal=$new_internal

eventually 90 'cell B Livepeer gateway is discoverable' gateway_discoverable stack-livepeer-gateway-b || finish
publisher=$(publish_until_admitted "$EDGE_B_RTMP" "$source_key" 320x180 10 90 90) || { fail 'prepare source authority'; finish; }
stop_publisher "$publisher"
publisher=''
released() {
  [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$internal','live+$internal') AND ended_at IS NULL")" = 0 ]
}
eventually 45 'the preparing publish ended' released || finish

authority_version() {
  pg commodore "SELECT current.authority_version FROM commodore.media_authority_current current JOIN commodore.streams source ON current.authority_kind='media_object' AND current.authority_id='live_stream:' || source.id::text WHERE source.tenant_id='$STACK_TENANT_ID' AND source.id='$source_uuid'"
}
authority_ready() {
  local current
  current=$(authority_version)
  [ -n "$current" ] && [ "$current" -gt "$before" ] &&
    [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.media_object_authority_projection WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$source_uuid' AND authority_version=$current AND local_ingest_ready")" = 1 ]
}
# create_target <name> <destination key> <video choice>
create_target() {
  local response
  before=$(authority_version)
  [ -n "$before" ] || { fail 'source authority version is missing'; return 1; }
  response=$(gql 'mutation($id:ID!,$input:CreatePushTargetInput!){createPushTarget(streamId:$id,input:$input){id videoChoice}}' \
    "$(jq -cn --arg id "$source_id" --arg name "$1" --arg uri "rtmp://edge:1935/live/$2" --arg choice "$3" \
      '{id:$id,input:{name:$name,platform:"custom",targetUri:$uri,videoChoice:$choice}}')")
  json_has "$response" ".data.createPushTarget.videoChoice == \"$3\"" || { fail "create the $3 target"; return 1; }
  eventually 90 "cell B holds the $3 target authority" authority_ready
}
create_target required "$required_key" SOURCE_VIDEO || finish
create_target automatic "$automatic_key" AUTO || finish

# B-frames keep the live ladder from using the original as one of its rungs,
# and 648p is too far from every rung's size to be mistaken for one.
ffmpeg -hide_banner -loglevel error -re -f lavfi -i "testsrc2=size=$SOURCE_SIZE:rate=10" \
  -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 900 \
  -c:v libx264 -preset veryfast -bf 2 -b_strategy 0 -g 20 -pix_fmt yuv420p -c:a aac -b:a 96k \
  -flvflags no_metadata -f flv "$EDGE_B_RTMP/$source_key" >"$STACK_STATE_DIR/publish-$source_key.log" 2>&1 &
publisher=$!
admitted() { [ -n "$(admitted_generation "$FOGHORN_B_DB" "$internal" "$run")" ]; }
eventually 60 'the source publish is admitted' admitted || finish

# received <internal name>: the sizes of the destination's video tracks on edge A.
received() {
  local response
  response=$(mist_api edge '{"active_streams":{"longform":true,"fields":["health"]}}') || return
  jq -r --arg prefix "live+$1" '[.active_streams // {} | to_entries[] | select(.key | startswith($prefix))
      | .value.health // {} | to_entries[] | .value
      | select(type=="object" and (.codec // "") != "" and (.codec | ascii_upcase) != "JPEG" and (.width // 0) > 0)
      | "\(.width)x\(.height)"] | sort | join(",")' <<<"$response" 2>/dev/null || :
}
gets_original() { # gets_original <SOURCE_VIDEO|AUTO> <internal name>
  local got
  got=$(received "$2") || return
  [ "$got" = "$SOURCE_SIZE" ] || { echo "    $1 destination video: ${got:-<none>}"; return 1; }
}

# viewers_see_ladder_only: viewers get renditions and no longer the original.
read -r -a b_bases <<<"$FOGHORN_B_URLS"
viewers_see_ladder_only() {
  local url
  url=$(location_at "${b_bases[0]}" "$source_playback")
  [ -n "$url" ] || return 1
  python3 - "$url" <<'PY'
import re, sys, urllib.request
with urllib.request.urlopen(sys.argv[1], timeout=20) as response:
    master = response.read().decode()
sizes = sorted({min(map(int, pair)) for pair in re.findall(r"RESOLUTION=(\d+)x(\d+)", master)})
print("    HLS variant short sides:", sizes)
sys.exit(0 if sizes and 648 not in sizes else 1)
PY
}
eventually 180 'the ladder replaced the original for viewers' viewers_see_ladder_only || finish

target_pushing() { # target_pushing <target name>
  [ "$(pg commodore "SELECT status FROM commodore.push_targets WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$source_uuid' AND name='$1'")" = pushing ]
}
eventually 60 'SOURCE_VIDEO sends the replaced original' gets_original SOURCE_VIDEO "$required_internal"
eventually 60 'AUTO sends the replaced original' gets_original AUTO "$automatic_internal"
eventually 60 'the SOURCE_VIDEO target reports pushing' target_pushing required
eventually 60 'the AUTO target reports pushing' target_pushing automatic

# A restream that cannot find its video fails after 30 seconds, so watch for longer.
# Both are watched over the same 45 s, and each one's loss is reported on its own.
source_kept=1 auto_kept=1
watch_until=$(($(date +%s) + 45))
while [ "$(date +%s)" -lt "$watch_until" ]; do
  gets_original SOURCE_VIDEO "$required_internal" || source_kept=0
  gets_original AUTO "$automatic_internal" || auto_kept=0
  sleep 5
done
check 'SOURCE_VIDEO keeps sending the original for 45 s' [ "$source_kept" = 1 ]
check 'AUTO keeps sending the original for 45 s' [ "$auto_kept" = 1 ]
check 'the SOURCE_VIDEO target is still pushing' target_pushing required
check 'the AUTO target is still pushing' target_pushing automatic
check 'viewers still do not get the original' viewers_see_ladder_only
check 'the source publisher stayed connected' kill -0 "$publisher"
finish
