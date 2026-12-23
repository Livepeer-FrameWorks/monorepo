#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, reads the edge's Mist API and pushes to the stack's private address ranges
# concurrency: parallel
# services: bridge commodore edge foghorn
# Mist checks the address a multistream push connects to against the edge's
# destination policy, which Helmsman writes into the live template. A target
# whose name passes Commodore's save check and Helmsman's pre-start check (the
# publishing edge's own address lies in the slot subnet the stack excepts) is
# refused at connect time, because an edge never pushes to its own interfaces.
# A target on the other edge, in the same excepted subnet, keeps pushing: the
# exception reached Mist too.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'requires an isolated stack'; finish; }
EDGE=$STACK_EDGE_B_SERVICE
source_id='' publisher=''
destination_ids=()
cleanup() {
  [ -z "$publisher" ] || stop_publisher "$publisher"
  [ -z "$source_id" ] || delete_stream "$source_id"
  for id in "${destination_ids[@]}"; do delete_stream "$id"; done
  return 0
}
trap cleanup EXIT

# The live template on the publishing edge carries the edge's own policy.
excepted=$(stack_exec "$EDGE" printenv RESTREAM_ALLOWED_PRIVATE_CIDRS | tr -d '\r') || finish
[ -n "$excepted" ] || { fail "$EDGE has no RESTREAM_ALLOWED_PRIVATE_CIDRS to check"; finish; }
template_carries_policy() {
  local response
  response=$(mist_api "$EDGE" '{"config_backup":true}') || return
  jq -e --arg cidrs "$excepted" '.config_backup.streams as $streams | ["live", "pull"] | all($streams[.] |
      .public_push_targets == true and .push_allow_private == false
      and .push_allowed_cidrs == $cidrs and .push_denied_cidrs == "")' <<<"$response" >/dev/null
}
check "the live and pull templates on $EDGE carry the push destination policy" template_carries_policy

run=$(date +%s)
source=$(create_stream "stack-push-policy-$run" false OFF)
source_id=$(echo "$source" | jq -r '.id // empty')
source_uuid=$(echo "$source" | jq -r '.streamId // empty')
source_key=$(echo "$source" | jq -r '.streamKey // empty')
[ -n "$source_id" ] || { fail 'create the source stream'; finish; }
internal=$(internal_name_of "$source_uuid")
create_destination() { # create_destination <label>: sets new_key and new_internal
  local created id
  created=$(create_stream "stack-push-policy-$1-$run" false OFF)
  id=$(echo "$created" | jq -r '.id // empty')
  [ -n "$id" ] || { fail "create the $1 destination"; return 1; }
  destination_ids+=("$id")
  new_key=$(echo "$created" | jq -r '.streamKey // empty')
  new_internal=$(internal_name_of_key "$new_key")
  [ -n "$new_key" ] && [ -n "$new_internal" ] || { fail "read the $1 destination"; return 1; }
}
create_destination other || finish
other_key=$new_key other_internal=$new_internal
create_destination own || finish
own_key=$new_key own_internal=$new_internal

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
create_target() { # create_target <name> <host> <destination key>
  local response
  before=$(authority_version)
  [ -n "$before" ] || { fail 'source authority version is missing'; return 1; }
  response=$(gql 'mutation($id:ID!,$input:CreatePushTargetInput!){createPushTarget(streamId:$id,input:$input){id}}' \
    "$(jq -cn --arg id "$source_id" --arg name "$1" --arg uri "rtmp://$2:1935/live/$3" \
      '{id:$id,input:{name:$name,platform:"custom",targetUri:$uri,videoChoice:"AUTO"}}')")
  json_has "$response" '.data.createPushTarget.id != null' || { fail "save the $1 target"; return 1; }
  eventually 90 "cell B holds the $1 target authority" authority_ready
}
# The other edge and the publishing edge both resolve into the excepted subnet.
create_target other "$STACK_EDGE_A_SERVICE" "$other_key" || finish
create_target own "$EDGE" "$own_key" || finish

since=$(utc_now)
publisher=$(publish "$EDGE_B_RTMP" "$source_key" 320x180 10 600)
admitted() { [ -n "$(admitted_generation "$FOGHORN_B_DB" "$internal" "$run")" ]; }
eventually 60 'the source publish is admitted' admitted || finish

target_status() { # target_status <name>
  pg commodore "SELECT status FROM commodore.push_targets WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$source_uuid' AND name='$1'"
}
other_pushing() { [ "$(target_status other)" = pushing ]; }
other_live_in_a() {
  [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$other_internal','live+$other_internal') AND ended_at IS NULL AND projection_state='active'")" = 1 ]
}
eventually 60 'the target on the other edge reports pushing' other_pushing
eventually 60 'the other edge admits the allowed push' other_live_in_a

# The refusal counts only on a line that names this source's stream or the own
# target's key: other scenarios push from the same edge.
own_refused() {
  local out
  out=$(logs_since "$since" "$EDGE") || return 1
  printf '%s\n' "$out" | grep -F "could not connect to $EDGE:1935: address not allowed" | grep -E "$internal|$own_key" >/dev/null
}
eventually 60 "Mist on $EDGE refuses to connect to its own address" own_refused

# The refused push is retried; it must never reach the edge over the whole watch.
own_reached=0 own_pushing=0
watch_until=$(($(date +%s) + 45))
while [ "$(date +%s)" -lt "$watch_until" ]; do
  [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$own_internal','live+$own_internal')")" = 0 ] || own_reached=1
  [ "$(target_status own)" != pushing ] || own_pushing=1
  sleep 5
done
check 'no publish reached the own-edge destination' [ "$own_reached" = 0 ]
check 'the own-edge target never reported pushing' [ "$own_pushing" = 0 ]
check 'the target on the other edge is still pushing' other_pushing
check 'the source publisher stayed connected' kill -0 "$publisher"
finish
