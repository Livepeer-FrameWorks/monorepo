#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, restreams to an edge on a private address, which staging's edges refuse as production's do
# tenant: qa
# concurrency: parallel
# services: bridge commodore edge foghorn
# A target edit during a live restream re-arms the publisher's push targets.
# The re-armed activation must address that generation's isolated runtime
# buffer, converge on the edge, and a later target revocation must stop the push.
# An authority change that leaves the target set unchanged re-arms nothing, so
# the edit renames the target: the set changes while the destination stays live.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl timeout || finish
source_id='' destination_id='' publisher=''
cleanup() {
  [ -z "$publisher" ] || stop_publisher "$publisher"
  [ -z "$source_id" ] || delete_stream "$source_id"
  [ -z "$destination_id" ] || delete_stream "$destination_id"
  return 0
}
trap cleanup EXIT

run=$(date +%s)
source=$(create_stream "rearm113-source-$run" false)
destination=$(create_stream "rearm113-destination-$run" false OFF)
source_id=$(echo "$source" | jq -r '.id // empty')
destination_id=$(echo "$destination" | jq -r '.id // empty')
source_uuid=$(echo "$source" | jq -r '.streamId // empty')
source_key=$(echo "$source" | jq -r '.streamKey // empty')
destination_key=$(echo "$destination" | jq -r '.streamKey // empty')
destination_playback=$(echo "$destination" | jq -r '.playbackId // empty')
[ -n "$source_id" ] && [ -n "$destination_id" ] || { fail 'create restream fixtures'; finish; }
internal=$(internal_name_of_key "$source_key")
destination_internal=$(internal_name_of_key "$destination_key")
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
before=$(authority_version)
[ -n "$before" ] || { fail 'source authority version is missing'; finish; }
target=$(gql 'mutation($id:ID!,$input:CreatePushTargetInput!){createPushTarget(streamId:$id,input:$input){id}}' \
  "$(jq -cn --arg id "$source_id" --arg uri "rtmp://$(push_target_host a):1935/live/$destination_key" '{id:$id,input:{name:"stack113",platform:"custom",targetUri:$uri,videoChoice:"AUTO"}}')")
check 'create restream target' json_has "$target" '.data.createPushTarget.id != null'
target_id=$(echo "$target" | jq -r '.data.createPushTarget.id // empty')
[ -n "$target_id" ] || { fail 'target identity is missing'; finish; }
eventually 90 'cell B holds the target authority' authority_ready || finish

publisher=$(publish "$EDGE_B_RTMP" "$source_key" 320x180 10 180)
generation='' runtime=''
admitted_with_target() {
  read -r generation runtime < <(pg "$FOGHORN_B_DB" "SELECT session.id, COALESCE(NULLIF(session.runtime_name,''),'live+'||session.stream_internal_name) FROM foghorn.ingest_sessions session JOIN foghorn.admission_push_target_revisions targets ON targets.source_generation=session.id AND targets.tenant_id=session.tenant_id WHERE session.tenant_id='$STACK_TENANT_ID' AND session.stream_internal_name IN ('$internal','live+$internal') AND session.ended_at IS NULL AND session.projection_state='active' AND targets.target_revision>0 ORDER BY session.started_at DESC LIMIT 1" | tr '|' ' ')
  [ -n "$generation" ] && [ -n "$runtime" ]
}
eventually 30 'publisher admitted with a target revision' admitted_with_target || finish
# The buffer name carries the generation UUID without its dashes.
check "publisher runs in an isolated generation buffer ($runtime)" [ "$runtime" = "live+${internal}_fw1p_${generation//-/}" ]
read -r -a a_bases <<< "$FOGHORN_A_URLS"
destination_live() {
  [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$destination_internal','live+$destination_internal') AND ended_at IS NULL AND projection_state='active'")" = 1 ]
}
destination_released() {
  [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE tenant_id='$STACK_TENANT_ID' AND stream_internal_name IN ('$destination_internal','live+$destination_internal') AND ended_at IS NULL")" = 0 ]
}
eventually 30 'restream destination publisher is live' destination_live || finish
eventually 60 'destination receives restream media' media_at "${a_bases[0]}" "$destination_playback" || finish

# Helmsman matches a running push by destination and track parameters, so a
# renamed target keeps its push while the desired set changes.
before=$(authority_version)
renamed=$(gql 'mutation($id:ID!,$input:UpdatePushTargetInput!){updatePushTarget(id:$id,input:$input){id name}}' \
  "$(jq -cn --arg id "$target_id" '{id:$id,input:{name:"stack113-renamed"}}')")
check 'mid-session target rename accepted' json_has "$renamed" '.errors==null and .data.updatePushTarget.name=="stack113-renamed"'
eventually 90 'cell B holds the bumped target authority' authority_ready || finish
bumped=$(authority_version)
rearm_converged() {
  [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.ingest_admission_effects WHERE tenant_id='$STACK_TENANT_ID' AND source_generation='$generation' AND target_revision>=$bumped AND activation_done AND state='applied_v2'")" = 1 ]
}
eventually 60 're-armed activation converges on the edge' rearm_converged || finish
check 'encoder stayed connected through the re-arm' kill -0 "$publisher"
check 'publisher generation unchanged by the re-arm' [ "$(pg "$FOGHORN_B_DB" "SELECT count(*) FROM foghorn.ingest_sessions WHERE id='$generation' AND ended_at IS NULL")" = 1 ]
check 'destination keeps receiving restream media' media_at "${a_bases[0]}" "$destination_playback"

before=$(authority_version)
disabled=$(gql 'mutation($id:ID!,$input:UpdatePushTargetInput!){updatePushTarget(id:$id,input:$input){id isEnabled}}' \
  "$(jq -cn --arg id "$target_id" '{id:$id,input:{isEnabled:false}}')")
check 'revoke the restream target' json_has "$disabled" '.data.updatePushTarget.isEnabled == false'
eventually 90 'cell B holds the revoked target authority' authority_ready || finish
eventually 60 'revocation stops the live push' destination_released
check 'source publisher survived the revocation' kill -0 "$publisher"
finish
