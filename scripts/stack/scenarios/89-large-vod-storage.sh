#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, removes an edge's local copy of more than 5 GiB of media through Docker, and staging's edges have no disk to spare for it
# tenant: test
# concurrency: exclusive
# services: bridge edge foghorn livepeer
# A processed VOD larger than one object-store request reaches storage with its
# index, and once its edge has lost the local copy both cells still play it from
# storage, up to its last segment.
# The source is smaller than the lowest ladder rung, so processing keeps its
# video as it is. A larger one at this bitrate would be replaced by renditions of
# a few hundred megabytes, which never reach the limit.
# Measures: the processed size before the save, the stored size, the multipart completion of the published object,
# the playlist's length and the last segment's bytes through every replica.
# Catches: a freeze that sent the whole file in one PUT and published it with one
# copy, both limited to 5 GiB, so larger media failed with EntityTooLarge on
# every retry and only its edge ever held it.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 docker || finish
if [ "${STACK_TARGET:-stack}" = staging ]; then
  blocked "the scenario removes an edge's local copy"
  finish
fi
LIMIT=5368709120
SECONDS_LONG=360
SOURCE="$STACK_STATE_DIR/large-vod.mp4"
SEED="$STACK_STATE_DIR/large-vod-seed.mp4"
LOG_SINCE=$(utc_now)
VID=""
cleanup() {
  rm -f "$SOURCE" "$SEED"
  [ -z "$VID" ] || gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$VID" '{id:$id}')" >/dev/null
}
trap cleanup EXIT

log "arrange: a six minute source above 5 GiB"
# Keyframes every quarter second keep each GOP near 4 MB at this bitrate. The
# noise makes the bits picture data: filler would be dropped on the way.
ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i 'testsrc2=size=576x324:rate=60,noise=alls=100:allf=t' \
  -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 10 -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
  -b:v 124M -minrate 124M -maxrate 124M -bufsize 31M -x264-params 'nal-hrd=cbr:keyint=15:min-keyint=15:scenecut=0' \
  -c:a aac "$SEED" &&
  ffmpeg -nostdin -hide_banner -loglevel error -y -stream_loop $((SECONDS_LONG / 10 - 1)) -i "$SEED" -c copy -movflags +faststart "$SOURCE" ||
  { fail "render the large source"; finish; }
rm -f "$SEED"
size=$(stat -c %s "$SOURCE")
check "the source is larger than one request allows ($size bytes)" [ "$size" -gt "$LIMIT" ]
V=$(upload_vod "$SOURCE" "stack large vod")
VID=$(echo "$V" | jq -r '.id // empty')
VHASH=$(echo "$V" | jq -r '.artifactHash // empty')
VPB=$(echo "$V" | jq -r '.playbackId // empty')
[ -n "$VID" ] && [ -n "$VHASH" ] || { fail "upload: $V"; finish; }
rm -f "$SOURCE"

ORIGIN_DB=""
for db in "$FOGHORN_A_DB" "$FOGHORN_B_DB"; do
  [ -z "$(pg "$db" "SELECT 1 FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$VHASH' AND federated_pointer=false")" ] || ORIGIN_DB=$db
done
[ -n "$ORIGIN_DB" ] || { fail "no cell owns $VHASH"; finish; }
artifact() { pg "$ORIGIN_DB" "SELECT $1 FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$VHASH'"; }
ready() {
  local s
  s=$(vod_status "$VID")
  echo "    status=$s"
  [ "$s" = FAILED ] && return 2
  [ "$s" = READY ]
}
eventually 2400 "the large VOD is processed" ready || finish
# Only a processed file above the limit tests the save: stop here otherwise.
processed=$(pg "$ORIGIN_DB" "SELECT COALESCE(MAX(size_bytes),0) FROM foghorn.artifact_nodes WHERE artifact_hash='$VHASH' AND is_complete AND NOT is_orphaned")
check "the processed file to save is larger than one request allows (${processed:-0} bytes)" [ "${processed:-0}" -gt "$LIMIT" ]
[ "${processed:-0}" -gt "$LIMIT" ] || finish
saved() {
  echo "    error: $(artifact "COALESCE(sync_error,'')" | cut -c1-160)"
  synced_with_index "$ORIGIN_DB" "$VHASH"
}
eventually 1500 "the large VOD is saved with its index" saved || finish
stored=$(artifact "size_bytes")
check "the saved object is larger than one request allows ($stored bytes)" [ "${stored:-0}" -gt "$LIMIT" ]
key=$(artifact "COALESCE(active_object_key,'')")
completed=$(log_json "$LOG_SINCE" "select(.msg == \"Completed multipart upload\") | select((.key // \"\") | endswith(\"$key\")) | .parts" \
  "${FOGHORN_A_SERVICES[@]}" "${FOGHORN_B_SERVICES[@]}" | head -1)
check "Foghorn completed the published object from its parts (${completed:-none})" [ "${completed:-0}" -gt 1 ]
upload_left() { [ -z "$(pg "$ORIGIN_DB" "SELECT 1 FROM foghorn.freeze_publication_ledger WHERE artifact_hash='$VHASH' AND upload_id IS NOT NULL")" ]; }
check "no unfinished upload is recorded for it" upload_left

log "the edges lose their local copies"
local_copies() {
  local edge
  for edge in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
    stack_exec "$edge" find /data/storage/vod -maxdepth 1 -type f -name "$VHASH.*" ! -name '*.blocks' 2>/dev/null
  done
}
check "an edge holds the only local copy before the removal" [ -n "$(local_copies)" ]
for edge in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  stack_exec "$edge" find /data/storage/vod -maxdepth 1 -type f -name "$VHASH.*" -delete
done
check "no edge holds a local copy" [ -z "$(local_copies)" ]
# Playback starts now, while Foghorn's database still lists the removed copy until
# a later sweep: routing must follow the edges' own file reports.

# last_segment <foghorn>: decoded frames of the last segment of the first variant
last_segment() {
  local loc out frames
  loc=$(location_at "$1" "$VPB")
  [ -n "$loc" ] || { echo "    no redirect (HTTP $(play_status "$1" "$VPB"))"; return 1; }
  out=$STACK_STATE_DIR/large-vod-last.ts
  python3 - "$loc" "$out" <<'PY' || return 1
import sys, urllib.parse, urllib.request
def get(url):
    with urllib.request.urlopen(url, timeout=120) as r:
        return r.read()
url, out = sys.argv[1:]
for pick in (0, -1):
    entries = [l.strip() for l in get(url).decode().splitlines() if l.strip() and not l.startswith("#")]
    if not entries:
        sys.exit("    empty playlist")
    url = urllib.parse.urljoin(url, entries[pick])
open(out, "wb").write(get(url))
print("    last segment:", url.split("?")[0].rsplit("/", 1)[-1])
PY
  frames=$(ffprobe -v error -select_streams v:0 -count_frames -show_entries stream=nb_read_frames -of csv=p=0 "$out" | head -1 | tr -dc 0-9)
  echo "    bytes=$(stat -c %s "$out") frames=${frames:-0}"
  rm -f "$out"
  [ "${frames:-0}" -gt 0 ]
}
for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
  eventually 240 "the full ${SECONDS_LONG}s plays from storage through $base" full_length "$base" "$VPB" "$SECONDS_LONG"
  eventually 120 "the last segment decodes through $base" last_segment "$base"
done
# Playback keeps the index and the blocks it read, never the media as a whole.
no_local_media() {
  local edge found=''
  for edge in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
    found+=$(stack_exec "$edge" find /data/storage/vod -maxdepth 1 -type f -name "$VHASH.*" ! -name '*.dtsh' \
      ! -name '*.dtsh.tmp' -exec stat -c "$edge %n %s bytes" {} + 2>/dev/null)
  done
  [ -z "$found" ] || { echo "    $found"; return 1; }
}
check "playback made no new full local copy" no_local_media
finish
