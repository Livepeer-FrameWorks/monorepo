#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, rewrites an edge's processing slot setting, which edge provisioning owns, and delays other tenants' uploads
# tenant: qa
# concurrency: exclusive
# services: bridge commodore edge foghorn livepeer
# A clip of the live buffer on an edge whose processing slots are all taken is
# cut and published while uploads still hold and wait for the slots: its range
# would have left the buffer by the time a slot is free.
# Catches: the clip queued behind the uploads and failed on an empty range.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked "the scenario gives a stack edge one processing slot"; finish; }

EDGE_SERVICE=${STACK_EDGE_A_SERVICE:-edge}
# Helmsman loads this file over its environment at every start.
EDGE_ENV=/opt/frameworks/helmsman/.env
PUB="" SID="" LIMITED="" VODS=() HASHES=""
edge_sh() { stack_exec "$EDGE_SERVICE" sh -c "$1"; }
helmsman_restart() { stack_exec "$EDGE_SERVICE" /command/s6-svc -r /run/service/helmsman; }
cleanup() {
  local id
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  for id in "${VODS[@]}"; do
    gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" >/dev/null
  done
  [ -z "$SID" ] || delete_stream "$SID"
  [ -z "$LIMITED" ] || { edge_sh "rm -f $EDGE_ENV" && helmsman_restart; }
}
trap cleanup EXIT
edge_sh "[ ! -e $EDGE_ENV ]" || { blocked "$EDGE_ENV already exists on $EDGE_SERVICE"; finish; }
NODE=$(stack_exec "$EDGE_SERVICE" printenv NODE_ID | tr -d '\r')
[ -n "$NODE" ] || { fail "read the edge's node id"; finish; }

log "arrange: one processing slot, held by an upload while others wait"
render_mp4 "$STACK_STATE_DIR/full-edge.mp4" 1280x720 30 300 || { fail "render the uploads' source"; finish; }
LIMITED=1
edge_sh "printf 'HELMSMAN_MAX_TRANSCODES=1\n' >$EDGE_ENV && chmod 0644 $EDGE_ENV" && helmsman_restart ||
  { fail "give $EDGE_SERVICE one processing slot"; finish; }
one_slot() {
  local slots
  slots=$(pg "$FOGHORN_A_DB" "SELECT lifecycle->'limits'->'processing_classes'->0->>'slots_total' FROM foghorn.node_lifecycle WHERE node_id='$NODE'")
  echo "    slots reported: ${slots:-none}"
  [ "$slots" = 1 ]
}
eventually 90 "$EDGE_SERVICE reports one processing slot" one_slot || finish

S=$(create_stream "stack-full-edge-clip-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
[ -n "$SID" ] || { fail "createStream: $S"; finish; }
PUB=$(publish "$EDGE_A_RTMP" "$(echo "$S" | jq -r '.streamKey')" 640x360 15 900 metadata)
eventually 90 "stream live" media_at "${FOGHORN_A_URLS%% *}" "$PB" || finish

for n in 1 2 3 4 5 6; do
  V=$(upload_vod "$STACK_STATE_DIR/full-edge.mp4" "stack full edge $n" '{"keepOriginal":false,"transcodeLadder":"standard"}') || { fail "upload $n"; finish; }
  VODS+=("$(echo "$V" | jq -r '.id // empty')")
  HASHES="$HASHES${HASHES:+,}'$(echo "$V" | jq -r '.artifactHash // empty')'"
done
# running|waiting for a slot: the uploads' jobs on this edge and in the queue.
upload_jobs() {
  pg "$FOGHORN_A_DB" "SELECT count(*) FILTER (WHERE status IN ('dispatched','processing') AND processing_node_id='$NODE')
      || '|' || count(*) FILTER (WHERE status='queued' AND wait_reason='slots')
    FROM foghorn.processing_jobs WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash IN ($HASHES)"
}
edge_full() { # edge_full <uploads that wait at least>
  local row
  row=$(upload_jobs)
  echo "    uploads running|waiting for a slot: $row"
  [ "${row%%|*}" = 1 ] && [ "${row#*|}" -ge "$1" ] 2>/dev/null
}
eventually 180 "an upload holds the edge's only slot and others wait for it" edge_full 3 || finish

log "act: a clip of the live buffer"
create_clip() {
  local now
  now=$(date +%s)
  R=$(gql 'mutation($i:CreateClipInput!){createClip(input:$i){__typename ... on Clip{id clipHash playbackId status} ... on ValidationError{message}}}' \
    "$(jq -cn --arg s "$SID" --argjson start $((now - 20)) '{i:{streamId:$s,title:"stack full edge clip",mode:"DURATION",startUnix:$start,duration:10}}')")
  json_has "$R" '.data.createClip.__typename == "Clip"' && return 0
  echo "$R" | grep -q "no source with at least one whole second" && return 1
  echo "    createClip: $(echo "$R" | jq -c '.data.createClip // .errors')"
  return 2
}
eventually 90 "clip request accepted" create_clip || finish
CHASH=$(echo "$R" | jq -r '.data.createClip.clipHash // empty')
CPB=$(echo "$R" | jq -r '.data.createClip.playbackId // empty')
clip_job() {
  pg "$FOGHORN_A_DB" "SELECT status || '|' || retry_count || '|' || COALESCE(source_params->>'source_kind','') || '|' || COALESCE(source_params->>'cut_node_id','')
    FROM foghorn.processing_jobs WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$CHASH' AND job_type='process'"
}
clip_published() {
  local row
  row=$(clip_job)
  echo "    clip job status|retries|source|node: $row"
  case "$row" in completed\|*) return 0 ;; failed\|*) return 2 ;; esac
  return 1
}
eventually 120 "the clip is published within the live buffer's window" clip_published || finish
# Between two uploads the slot is free for a moment.
eventually 20 "the edge's slot is still taken and uploads still wait for it" edge_full 1
check "the clip was cut from the live buffer on the full edge at its first attempt" [ "$(clip_job)" = "completed|0|live|$NODE" ]

clip_decodes() {
  local url
  url=$(location_at "$1" "$CPB") || return 1
  [ -n "$url" ] || return 1
  python3 "$STACK_LIB_DIR/decode_asset.py" "$url" 10 15
}
for replica in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
  eventually 60 "the whole clip decodes via $replica" clip_decodes "$replica"
done

# Helmsman keeps the cut until Foghorn says the job ended.
cut_removed() { edge_sh "! ls /data/storage/processing/$CHASH.* >/dev/null 2>&1"; }
eventually 150 "the edge removed the clip's cut" cut_removed
finish
