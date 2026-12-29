#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, rewrites an edge's stored index and Foghorn's artifact rows
# tenant: test
# concurrency: exclusive
# services: bridge edge foghorn livepeer
# A MistServer release can stop accepting stored indexes (.dtsh). A stored index
# of an older version must be rebuilt and replaced in storage, both when a
# viewer opens media that is only in storage, and in the background with nobody
# watching, and it must stay in use until its replacement is stored.
# Measures: the stored version and index key in Foghorn, the jobs that replaced
# them, and the bytes every replica plays afterwards.
# Catches: a rebuilt index that stayed on the edge that built it because an
# index was already stored, or because that edge did not hold the media, so
# every other edge read the whole file again. Also outdated indexes that only a
# viewer's first playback could rebuild.
# Manual: the background rebuild passes every 2 minutes.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql docker || finish
if [ "${STACK_TARGET:-stack}" = staging ]; then
  blocked "the scenario rewrites an edge's index and Foghorn rows"
  finish
fi
# Only a MistServer that advertises its index versions can take part. With one
# that does, a version Foghorn never learns is a failure below.
for edge in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  # shellcheck disable=SC2016 # expands inside the edge
  stack_exec "$edge" sh -c 'bin=$(find / -xdev -name MistInEBML -type f 2>/dev/null | head -1); [ -n "$bin" ] && "$bin" -j' 2>/dev/null |
    jq -e '.index.version >= 2' >/dev/null || {
    blocked "MistServer on $edge does not advertise its index versions"
    finish
  }
done
# require <description> <command...>: a check the rest of the scenario rests on
require() {
  local what=$1
  shift
  if "$@"; then pass "$what"; else fail "$what"; finish; fi
}
SECONDS_LONG=40
SOURCE="$STACK_STATE_DIR/media-index.mp4"
EDGES=("$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE")
VID=""
cleanup() {
  rm -f "$SOURCE"
  [ -z "$VID" ] || gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$VID" '{id:$id}')" >/dev/null
}
trap cleanup EXIT

ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i testsrc2=size=640x360:rate=25 \
  -f lavfi -i sine=frequency=440:sample_rate=48000 -t "$SECONDS_LONG" -c:v libx264 -preset ultrafast \
  -pix_fmt yuv420p -g 50 -c:a aac -movflags +faststart "$SOURCE" || { fail "render the source"; finish; }
V=$(upload_vod "$SOURCE" "stack media index")
VID=$(echo "$V" | jq -r '.id // empty')
VHASH=$(echo "$V" | jq -r '.artifactHash // empty')
VPB=$(echo "$V" | jq -r '.playbackId // empty')
[ -n "$VID" ] && [ -n "$VHASH" ] || { fail "upload: $V"; finish; }
ready() {
  local s
  s=$(vod_status "$VID")
  echo "    status=$s"
  [ "$s" = FAILED ] && return 2
  [ "$s" = READY ]
}
eventually 600 "the VOD is processed" ready || finish

DB=""
for db in "$FOGHORN_A_DB" "$FOGHORN_B_DB"; do
  [ -z "$(pg "$db" "SELECT 1 FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$VHASH' AND federated_pointer=false")" ] || DB=$db
done
[ -n "$DB" ] || { fail "no cell owns $VHASH"; finish; }
WHERE="tenant_id='$STACK_TENANT_ID' AND artifact_hash='$VHASH'"
artifact() { pg "$DB" "SELECT $1 FROM foghorn.artifacts WHERE $WHERE"; }
eventually 300 "the VOD is saved with its index" synced_with_index "$DB" "$VHASH" || finish
has_version() { [ -n "$(artifact "dtsh_version")" ]; }
eventually 180 "Foghorn knows the stored index version" has_version || finish
CURRENT=$(artifact "dtsh_version")
OLD=$((CURRENT - 1))
# The index is rewritten in place, so a version with fewer digits (10 to 9) is
# padded with a space to the same length, which is still valid JSON.
OLD_TEXT=$(printf "%${#CURRENT}s" "$OLD")
lowerable() { [ "$CURRENT" -ge 2 ]; }
require "the index version can be lowered in place ($CURRENT)" lowerable
EXT=$(artifact "LOWER(format)")

local_files() { # local_files <name pattern>
  local edge
  for edge in "${EDGES[@]}"; do
    stack_exec "$edge" find /data/storage/vod -maxdepth 1 -type f -name "$1" 2>/dev/null | sed "s|^|$edge |"
  done
}
drop_local_copies() {
  local edge
  for edge in "${EDGES[@]}"; do
    stack_exec "$edge" find /data/storage/vod -maxdepth 1 -name "$VHASH.*" ! -type d -delete
    stack_exec "$edge" find /data/storage/vod -maxdepth 1 -type d -name "$VHASH.*" -exec rm -r {} + 2>/dev/null
  done
  [ -z "$(local_files "$VHASH.$EXT*")" ]
}
# A listed full copy lets its edge upload an index on its own, so the storage-only
# paths below start once none is listed. An edge left without any file reports an
# empty inventory, which runs no sweep of its own, so its copy stays listed until
# Foghorn's five-minute pass finds it unseen for 15 minutes: up to 21 minutes,
# including the edge's next file scan.
NO_COPY_WAIT=1500
no_copy_recorded() {
  local listed
  listed=$(pg "$DB" "SELECT node_id, role, round(extract(epoch FROM NOW() - last_seen_at)) FROM foghorn.artifact_nodes WHERE artifact_hash='$VHASH' AND is_complete AND NOT is_orphaned") || return 1
  [ -z "$listed" ] && return 0
  # One line a minute shows whether the copy ages or something keeps refreshing it.
  [ $(($(date +%s) % 60)) -ge 4 ] || echo "    still listed (node|role|seconds unseen): ${listed//$'\n'/ }"
  return 1
}
stored_is() { # stored_is <version> <key that must not be current>
  local row
  row=$(artifact "COALESCE(dtsh_version,-1), COALESCE(active_dtsh_key,''), COALESCE(dtsh_synced,false), COALESCE(dtsh_status,'')")
  echo "    version|key|synced|attempt: $row"
  [[ "$row" == "$1|"*"|t|" ]] && [[ "$row" != *"|$2|"* ]]
}
jobs_done() {
  local n
  n=$(pg "$DB" "SELECT COUNT(*) FROM foghorn.processing_jobs WHERE $WHERE AND job_type='index' AND status='completed'")
  echo "    index jobs: $(pg "$DB" "SELECT status, COALESCE(processing_node_id,''), COALESCE(error_message,'') FROM foghorn.processing_jobs WHERE $WHERE AND job_type='index'" | tr '\n' ' ')"
  [ "${n:-0}" -ge "$1" ]
}

# index_writes <since>: how often a MistServer stored an index of a VOD it
# built, whether the stored one was missing or outdated. Helmsman logs the path
# without the artifact hash; the scenario runs alone, so every write is this VOD's.
index_writes() {
  log_json "$1" "select(.msg == \"HTTP request\" and .method == \"PUT\") | .path | select(startswith(\"/internal/artifact/vod/\") and endswith(\".dtsh\"))" "${EDGES[@]}" | wc -l | tr -d ' '
}

log "arrange: storage holds an index of version $OLD"
HELD=$(local_files "$VHASH.$EXT.dtsh" | head -1)
EDGE=${HELD%% *}
INDEX=${HELD#* }
[ -n "$HELD" ] || { fail "no edge holds the index"; finish; }
case "$EXT" in
mkv | webm) FIELD=version ;;
mp4 | mov) FIELD=mp4_input_version ;;
*) fail "no index version field for $EXT"; finish ;;
esac
first_key=$(artifact "active_dtsh_key")
stack_exec "$EDGE" sed -i "s/\"$FIELD\":$CURRENT\\b/\"$FIELD\":$OLD_TEXT/" "$INDEX"
require "the edge's index says version $OLD" stack_exec "$EDGE" grep -aqE "\"$FIELD\": *$OLD([^0-9]|$)" "$INDEX"
# The row is young, so the background rebuild leaves it alone until it is aged
# below. With an even older stored version, the edge's report replaces it.
pg "$DB" "UPDATE foghorn.artifacts SET dtsh_version=$((OLD - 1)) WHERE $WHERE" >/dev/null
eventually 240 "the outdated index replaces the stored one through the normal upload" stored_is "$OLD" "$first_key" || finish
old_key=$(artifact "active_dtsh_key")

log "a viewer opens media that is only in storage"
require "no edge holds the media or its index" drop_local_copies
eventually "$NO_COPY_WAIT" "Foghorn lists no local copy" no_copy_recorded || finish
check "the outdated index is still in use" stored_is "$OLD" "$first_key"
opened=$(utc_now)
eventually 240 "the full VOD plays from storage" full_length "${FOGHORN_A_URLS%% *}" "$VPB" "$SECONDS_LONG"
eventually 240 "an index job stored what the playback rebuilt" jobs_done 1
built=$(index_writes "$opened")
check "the playback rebuilt the index, so counting index writes sees rebuilds ($built)" [ "$built" -ge 1 ]
eventually 120 "storage holds version $CURRENT after the playback" stored_is "$CURRENT" "$old_key" || finish
viewer_key=$(artifact "active_dtsh_key")

# Another edge must take the stored index instead of rebuilding it.
require "the edges lose their copies again" drop_local_copies
since=$(utc_now)
every_replica "the VOD plays with the stored index" "$VPB" media_at
rebuilds=$(index_writes "$since")
check "no edge built the index again ($rebuilds)" [ "$rebuilds" = 0 ]

log "the background rebuild with nobody watching"
require "no edge holds the media or its index" drop_local_copies
eventually "$NO_COPY_WAIT" "Foghorn lists no local copy" no_copy_recorded || finish
pg "$DB" "DELETE FROM foghorn.processing_jobs WHERE $WHERE AND job_type='index';
  UPDATE foghorn.artifacts SET dtsh_version=NULL, created_at=NOW() - INTERVAL '2 hours' WHERE $WHERE" >/dev/null
eventually 600 "the background rebuild completed an index job" jobs_done 1
eventually 120 "its index was stored as version $CURRENT" stored_is "$CURRENT" "$viewer_key"
check "the media and its state were left alone" [ "$(artifact "status, sync_status")" = 'ready|synced' ]
every_replica "the VOD still plays after the rebuilds" "$VPB" media_at
finish
