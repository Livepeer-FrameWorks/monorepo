#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, places a chapter file on an edge and publishes repaired chapter media as the stack's operator
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn quartermaster
# An operator repairs a DVR chapter with `asset restore --repair` while an edge
# holds a complete copy of the stored version and a viewer plays it there.
# A short recording on edge A finalizes and freezes one chapter, whose
# finalized file stays on edge A. Two repairs follow, each with a file of
# another length served over HTTP byte ranges, as an operator restores from a
# CDN: first a truncated cut of the chapter, then, after edge A again holds a
# complete copy of the stored (now truncated) version, the full chapter.
# During each repair a viewer reads the chapter's HLS from edge A, so its
# MistServer has the old file open.
# Before the repairs, a file whose audio stops long before its video is
# refused by the CLI and nothing is published.
# After each repair, for any node and any copy: the CLI's repair returns only
# once no node lists a copy of another size and the stored index describes the
# repaired media, and names no node it could not tell; no edge keeps a
# canonical copy of another size than the published media and Foghorn lists
# none; the catalog has the repaired size and duration; the operator probe
# reads HLS and MP4 to the catalog duration through viewer routing; the stored
# active index describes the repaired media, judged by the duration in the
# index against the file's own; `asset inspect` reports no index problem; the
# cell's stored-index verification lists no index of other media; before and
# after each repair a viewer routed to each cell's edge reads the chapter's HLS
# there, first at the stored version's duration and then at the repaired
# media's, so every edge that held the previous version replaced it; edge A's
# relay serves the repaired bytes; `asset inspect` lists no relay cache of
# another size, and every online node told to drop the previous version
# answered that it dropped it or held none; and no service logged a
# PermissionDenied. After the truncated cut is published,
# the probe holds the stored media to the cut's duration and reports the
# operator restore instead of a stored-media-end failure, and a truncation of
# that restored file in storage still fails the stored-media-end step.
# Before repair 2 a range read through edge A's relay caches blocks of the
# stored version, and `asset inspect` lists that relay cache, and edge A holds
# an index of the stored version with no media next to it, which repair 2 also
# drops. After repair 2
# a whole copy of the previous version placed on edge A, which no drop
# reaches, is not served by edge A's relay and is dropped. Then the chapter's
# stored index is replaced by the index
# of the truncated version, bound to that version's media, as an index stored
# from a previous copy would be: the records audit lists it as an index of
# other media, and Foghorn's verifier retires it and rebuilds the index from
# the stored media without an operator, counted in
# foghorn_media_index_repairs_total, after which the audit, `asset inspect`
# and the verification list nothing. Last, under a JWT playback policy on the
# recording that refuses a viewer without a token, the operator probe plays the
# repaired chapter with an operator viewer grant and reads it green.
# Catches: prod, a repaired chapter whose edge kept serving the previous
# 12.8 s copy because a probe-booted stream held it, whose stored index was
# built from that copy, whose node fan-out failed with PermissionDenied, and a
# rebuilt file whose audio ended at 12.8 s of 46.8 s that restore accepted;
# a stored index of other media that the verifier only logged; protected
# chapters that no operator command could probe on an edge; a deliberately
# shorter repair that the probe reported as a truncation; and edge relays that
# served a warm copy of the previous version, caches no drop targeted, and
# drops no node answered; edges that kept playing the previous version after
# a repair.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'placing a chapter file on an edge needs an isolated stack'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

EDGE=${STACK_EDGE_A_SERVICE:-edge}
STORAGE=${STACK_EDGE_STORAGE_DIR:-/data/storage}
EDGES=("$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE")
PUSH=${STACK_REPAIR_PUSH_SECONDS:-45}
# A daily chapter: the stop closes the one chapter the push recorded.
CHAPTER_SECONDS=86400
START=$(utc_now)
work=$(mktemp -d "$STACK_STATE_DIR/chapter-repair.XXXXXX")
PUB='' SID='' VIEWER='' SERVER='' KEY_ID=''
cleanup() {
  [ -z "$KEY_ID" ] || gql 'mutation($id:ID!){revokeSigningKey(id:$id){__typename}}' "$(jq -cn --arg id "$KEY_ID" '{id:$id}')" >/dev/null
  [ -z "$PUB" ] || stop_publisher "$PUB"
  [ -z "$VIEWER" ] || kill "$VIEWER" 2>/dev/null
  [ -z "$SERVER" ] || kill "$SERVER" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT

stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" || { fail 'configure CLI context'; finish; }
# The manifest names cli-auth.env; an empty one keeps the stack's service token
# out of the operator's commands.
: >"$work/cli-auth.env"
jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the stack operator'; finish; }
[ -n "$(jar_session_token "$work/operator.cookies")" ] || { fail 'operator session missing'; finish; }
# The session's access token outlives no long step: each command takes a fresh one.
operator() {
  local token
  token=$(jar_session_token "$work/operator.cookies") || return 1
  FW_USER_TOKEN="$token" SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" "$STACK_REPO/bin/cli" "$@"
}

log "a short recording on edge A finalizes and freezes one chapter"
S=$(create_stream "stack-chapter-repair-$(date +%s)" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
set_fixed_chapters "$SID" "$CHAPTER_SECONDS" || { fail 'the stream saves daily chapters'; finish; }
next_midnight=$(next_chapter_boundary "$CHAPTER_SECONDS" "$(date +%s)")
[ $((next_midnight - $(date +%s))) -gt $((PUSH + 180)) ] || sleep_until $((next_midnight + 5))
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 "$PUSH") || { fail 'publisher was not admitted'; finish; }
wait_publisher "$PUB" $((PUSH + 120)) || { fail 'the publisher did not end'; finish; }
PUB=''
DVR=$(pg "$FOGHORN_A_DB" "SELECT artifact_hash FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID'
  AND artifact_type='dvr' AND stream_id='$UUID' ORDER BY created_at DESC LIMIT 1")
DVR_ID=$(pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND dvr_hash='$DVR'")
[ -n "$DVR" ] && [ -n "$DVR_ID" ] || { fail "the stream recorded nothing ($DVR)"; finish; }
chapter_playable() {
  C=$(gql 'query($d:ID!){dvrRecording(id:$d){chapters(page:{first:10}){nodes{chapterId state playbackId startMs endMs}}}}' \
    "$(jq -cn --arg d "$DVR_ID" '{d:$d}')" | jq -c '[.data.dvrRecording.chapters.nodes[]?] | max_by(.endMs - .startMs) // empty')
  echo "    chapter: $(jq -c '{id:.chapterId[0:8],state}' <<<"${C:-null}")"
  json_has "$C" '.state | startswith("FAILED")' && return 2
  json_has "$C" "${PLAYABLE_CHAPTER}playable"
}
eventually 900 'the chapter finalizes' chapter_playable || finish
CHAPTER_ID=$(jq -r '.chapterId' <<<"$C")
CPB=$(jq -r '.playbackId // empty' <<<"$C")
CHASH=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(playback_artifact_hash,'') FROM foghorn.dvr_chapters WHERE chapter_id='$CHAPTER_ID'")
[ -n "$CPB" ] && [[ "$CHASH" =~ ^[a-zA-Z0-9]+$ ]] || { fail "chapter $CHAPTER_ID has no playback id or artifact"; finish; }
frozen() {
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT c.frozen_at IS NOT NULL, COALESCE(a.dtsh_synced,false)
    FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
    WHERE c.chapter_id='$CHAPTER_ID' AND a.tenant_id='$STACK_TENANT_ID'")
  echo "    frozen|dtsh_synced: $row"
  [ "$row" = "t|t" ]
}
eventually 900 'the chapter is frozen with its index' frozen || finish
NODE=$(edge_node_id "$EDGE")
# Where edge A keeps its finalized copy: the path a complete copy is read from.
COPY_PATH=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(file_path,'') FROM foghorn.artifact_nodes WHERE artifact_hash='$CHASH' AND node_id='$NODE' AND is_complete AND NOT is_orphaned")
[ -n "$COPY_PATH" ] || { fail "edge A lists no complete copy of the finalized chapter"; finish; }
echo "    chapter $CHAPTER_ID: playback $CPB, artifact $CHASH, edge A copy $COPY_PATH"

# Edge A's relay URL of the chapter: its storage kind and file name.
RELAY_URL="http://127.0.0.1:18007/internal/artifact/$(basename "$(dirname "$COPY_PATH")")/${COPY_PATH##*/}"

log "the stored chapter and a truncated cut of it are served over HTTP byte ranges"
operator asset share "$CPB" --output json >"$work/grant.json" || { fail 'share the stored chapter'; finish; }
curl -sf --max-time 120 -o "$work/full.mkv" "$(jq -er '.download_url' "$work/grant.json")" || { fail 'download the stored chapter'; finish; }
ffmpeg -nostdin -hide_banner -loglevel error -y -i "$work/full.mkv" -t 12 -map 0 -c copy -f matroska "$work/short.mkv" ||
  { fail 'cut the chapter'; finish; }
ffmpeg -nostdin -hide_banner -loglevel error -y -t 8 -i "$work/full.mkv" -i "$work/full.mkv" -map 1:v -map 0:a -c copy -f matroska "$work/badaudio.mkv" ||
  { fail 'build a file whose audio ends early'; finish; }
# duration_ms <file>: the container duration, or where Mist's Matroska leaves
# it out, the end of the last video packet.
duration_ms() {
  local d
  d=$(ffprobe -v error -show_entries format=duration -of csv=p=0 "$1")
  case "$d" in '' | N/A)
    d=$(ffprobe -v error -select_streams v:0 -show_entries packet=pts_time,duration_time -of csv=p=0 "$1" |
      awk -F, '$1 != "N/A" { e = $1 + ($2 == "N/A" ? 0 : $2); if (e > m) m = e } END { print m + 0 }') ;;
  esac
  awk -v d="$d" 'BEGIN { printf "%d\n", d * 1000 + 0.5 }'
}
# The duration of the stored version, which each repair replaces.
STORED_MS=$(duration_ms "$work/full.mkv")
for f in full short; do echo "    $f.mkv: $(wc -c <"$work/$f.mkv") bytes, $(duration_ms "$work/$f.mkv") ms"; done
[ "$(wc -c <"$work/full.mkv")" != "$(wc -c <"$work/short.mkv")" ] || { fail 'the cut has the chapter size'; finish; }
PORT=$((20000 + RANDOM % 10000))
python3 -I "$STACK_LIB_DIR/range-file-server.py" "$work" "$PORT" &
SERVER=$!
eventually 10 'the range server answers' curl -sf -o /dev/null -r 0-0 "http://127.0.0.1:$PORT/short.mkv" || finish

# copies_of_other_size <size>: "<edge> <bytes>" per canonical edge copy of the
# chapter of another size, and "foghorn <node> <bytes>" per listed node copy.
copies_of_other_size() {
  local edge
  for edge in "${EDGES[@]}"; do
    stack_exec "$edge" find "$STORAGE" -type f -name "$CHASH.*" -printf '%f %s\n' 2>/dev/null |
      awk -v want="$1" -v h="$CHASH" -v e="$edge" '$1 !~ "^" h "\\.[a-z0-9]+$" {next} $2 != want {print e, $1, $2}'
  done
  local db
  for db in "$FOGHORN_A_DB" "$FOGHORN_B_DB"; do
    pg "$db" "SELECT '$db ' || node_id || ' copy ' || size_bytes FROM foghorn.artifact_nodes
      WHERE artifact_hash='$CHASH' AND is_complete AND NOT is_orphaned AND size_bytes <> $1
      UNION ALL
      SELECT '$db ' || node_id || ' relay cache ' || total_size_bytes FROM foghorn.node_relay_caches
      WHERE artifact_hash='$CHASH' AND total_size_bytes <> $1"
  done
}
# peer_cell_drops_answered <size>: the cell that relays the chapter from its
# origin cell told its own nodes to drop the previous version, at the repaired
# size, and every node it told answered dropped or not held.
peer_cell_drops_answered() {
  local rows
  rows=$(pg "$FOGHORN_B_DB" "SELECT node_id || ' ' || current_size_bytes || ' ' || outcome FROM foghorn.replaced_copy_drops
    WHERE artifact_hash='$CHASH' ORDER BY node_id")
  echo "    cell B drops: $(tr '\n' ';' <<<"$rows")"
  awk -v want="$1" 'NF == 3 && $2 == want {n++; if ($3 != "dropped" && $3 != "not_held") bad++} END {exit !(n > 0 && bad == 0)}' <<<"$rows"
}
no_copy_of_other_size() {
  local left
  left=$(copies_of_other_size "$1")
  [ -z "$left" ] || echo "    still held: $(tr '\n' ';' <<<"$left")"
  [ -z "$left" ]
}
catalog_matches() {
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(size_bytes,0) || '|' || COALESCE(duration_ms,0) FROM foghorn.artifacts
    WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")
  echo "    catalog size|duration: $row, want $1|$2"
  [ "${row%%|*}" = "$1" ] && [ $(( ${row##*|} - $2 )) -le 1000 ] && [ $(( $2 - ${row##*|} )) -le 1000 ]
}
# probe_matches [short]: the operator probe of the chapter passes. With short,
# the repaired media is a cut shorter than the recording: the stored-media step
# holds it to the restored duration and reports the operator restore, the cut's
# duration against the recording's span.
probe_matches() {
  operator asset probe "$CPB" --output json >"$work/probe.json" 2>"$work/probe.err"
  local rc=$?
  echo "    probe: $(jq -c '{edge, catalog_duration_seconds, first_failure, failed: [.steps[]? | select(.error != null and .error != "") | {name, error, observed_seconds}],
    restore: ([.steps[]? | select(.name == "stored media end")][0].operator_restore)}' "$work/probe.json" 2>/dev/null)"
  [ "$rc" = 0 ] && jq -e '(.first_failure // "") == "" and (.edge | length > 0)' "$work/probe.json" >/dev/null || return 1
  [ "${1:-}" = short ] || return 0
  jq -e '[.steps[] | select(.name == "stored media end")][0].operator_restore as $r
    | $r != null and ($r.operator_id | length > 0) and ($r.committed_at | length > 0)
    and (($r.restored_seconds - .catalog_duration_seconds) | fabs) <= 1.5
    and $r.original_seconds > $r.restored_seconds + 10' "$work/probe.json" >/dev/null
}
# stored_index_url: the s3:// URL of the chapter's active stored index.
stored_index_url() {
  local row key url bucket
  row=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(active_dtsh_key,'') || '|' || COALESCE(s3_url,'')
    FROM foghorn.artifacts WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")
  IFS='|' read -r key url <<<"$row"
  [ -n "$key" ] && [ -n "$url" ] || return 1
  bucket=${url#s3://}
  echo "s3://${bucket%%/*}/$key"
}
index_matches() {
  local row key url bucket got
  row=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(dtsh_synced,false) || '|' || COALESCE(active_dtsh_key,'') || '|' || COALESCE(s3_url,'')
    FROM foghorn.artifacts WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")
  IFS='|' read -r _ key url <<<"$row"
  case "$row" in true\|?*) ;; *) echo "    index: $row"; return 1 ;; esac
  bucket=${url#s3://}
  bucket=${bucket%%/*}
  got=$(python3 -I "$STACK_LIB_DIR/stored-index-duration.py" "s3://$bucket/$key" 2>&1) || { echo "    index $key: $got"; return 1; }
  echo "    stored index $key describes ${got} ms, the media is $1 ms"
  [ $((got - $1)) -le 1500 ] && [ $(($1 - got)) -le 1500 ]
}
# watch_on_edge_a: a viewer reads the chapter's HLS from edge A until stopped.
watch_on_edge_a() {
  local loc
  loc=$(location_at "$FOGHORN_A_URL" "$CPB")
  edge_a_location "$loc" || { echo "    viewer routed to ${loc:-nowhere}"; return 1; }
  SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" ffmpeg -nostdin -hide_banner -loglevel error -re -i "$loc" -t 120 -f null - &
  VIEWER=$!
  sleep 5
  kill -0 "$VIEWER" 2>/dev/null
}
# repair_with <file> [short]: the operator repairs the chapter from the file
# while a viewer plays it on edge A, then every invariant of a repair is
# checked. short marks a file shorter than the recording.
repair_with() {
  local file=$1 cut=${2:-} size ms
  size=$(wc -c <"$work/$file")
  ms=$(duration_ms "$work/$file")
  # A failure here is the previous repair's, already reported; this repair's
  # checks still run.
  eventually 120 "a viewer gets the stored ${STORED_MS} ms version from every edge before the repair" every_edge_plays "$STORED_MS"
  eventually 60 'a viewer plays the chapter on edge A' watch_on_edge_a || return 1
  if ! operator asset restore "$CPB" --from "http://127.0.0.1:$PORT/$file" --repair --output json >"$work/restore.json" 2>"$work/restore.err"; then
    fail "repair the chapter from $file: $(tail -3 "$work/restore.err")"
    return 1
  fi
  check "the repair from $file is published at $size bytes" jq -e --argjson size "$size" '.status == "published" and (.size_bytes | tonumber) == $size' "$work/restore.json"
  check "the repair from $file told every node to drop the previous version" jq -e '(.drop_failures // []) | length == 0' "$work/restore.json"
  eventually 180 "no node of any cell keeps a copy or relay cache of another size than the repaired $size bytes" no_copy_of_other_size "$size"
  eventually 180 "the cell that relays the chapter told its nodes to drop the previous version and each answered" peer_cell_drops_answered "$size"
  kill "$VIEWER" 2>/dev/null
  VIEWER=''
  check "the catalog has the repaired size and duration" catalog_matches "$size" "$ms"
  # The stored version the next repair starts from moves only once every edge serves it.
  if eventually 180 "every edge that held the previous version replaced it: a viewer gets the repaired $ms ms media from every edge" every_edge_plays "$ms"; then
    STORED_MS=$ms
  fi
  eventually 120 'viewer routing serves HLS and MP4 of the catalog duration' probe_matches "$cut"
  eventually 420 'the stored active index describes the repaired media' index_matches "$ms"
  check 'asset inspect reports no index problem' inspect_clean
  check "the cell's stored-index verification lists no index of other media" verification_clean
  eventually 120 "edge A's relay serves the repaired $size bytes" relay_serves "$size"
  eventually 180 'no relay cache of another size is listed and every online node told answered its drop' drops_answered "$size"
}
# edge_viewer_ms <foghorn> <edge host>: the duration of the chapter's HLS a
# viewer that Foghorn routes to the edge reads there; fails when the viewer is
# routed to another edge.
edge_viewer_ms() {
  local loc
  loc=$(location_at "$1" "$CPB")
  [[ "$loc" == "https://$2/"* ]] || { echo "    $1 routed the viewer to ${loc:-nowhere}, want $2" >&2; return 1; }
  SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" ffprobe -v error -show_entries format=duration -of csv=p=0 "$loc" 2>/dev/null |
    awk '$1 ~ /^[0-9.]+$/ { printf "%d\n", $1 * 1000 + 0.5; found = 1 } END { exit !found }'
}
# every_edge_plays <ms>: a viewer of each cell's Foghorn, routed to that
# cell's edge, reads HLS of the chapter that lasts <ms> ms, within 2 s.
every_edge_plays() {
  local foghorn host got rc=0
  for foghorn in "$FOGHORN_A_URL" "$FOGHORN_B_URL"; do
    host=$EDGE_A_HOST
    [ "$foghorn" = "$FOGHORN_A_URL" ] || host=$EDGE_B_HOST
    got=$(edge_viewer_ms "$foghorn" "$host") || { echo "    $host: no HLS duration"; rc=1; continue; }
    echo "    $host: HLS of $got ms, want $1 ms"
    [ $((got - $1)) -le 2000 ] && [ $(($1 - got)) -le 2000 ] || rc=1
  done
  return "$rc"
}
# relay_read <edge> [range]: "<status> <bytes>" the edge's relay serves Mist.
relay_read() {
  stack_exec "$1" curl -s -m 60 -A MistServer/stack ${2:+-r "$2"} -o /dev/null -w '%{http_code} %{size_download}' "$RELAY_URL"
}
relay_serves() {
  local got
  got=$(relay_read "$EDGE")
  echo "    edge A relay: $got, want 200 $1"
  [ "$got" = "200 $1" ]
}
# drops_answered <size>: inspect lists no relay cache of another size, at
# least one node was told to drop the previous version, and every online node
# told answered dropped or not held.
drops_answered() {
  operator asset inspect "$CPB" --output json >"$work/inspect.json" 2>"$work/inspect.err" || { tail -3 "$work/inspect.err"; return 1; }
  echo "    relay caches: $(jq -c '[.asset.relay_caches[]? | {node_id, total_size_bytes}]' "$work/inspect.json")"
  echo "    drops: $(jq -c '[.asset.version_drops[]? | {node_id, current_size_bytes, outcome, reason, node_online}]' "$work/inspect.json")"
  jq -e --arg size "$1" '[.asset.relay_caches[]? | select(.total_size_bytes != $size)] == []
    and ([.asset.version_drops[]? | select(.current_size_bytes == $size)] | length > 0)
    and [.asset.version_drops[]? | select(.current_size_bytes == $size and .node_online and (.outcome == "told" or .outcome == "refused"))] == []' \
    "$work/inspect.json" >/dev/null
}
relay_cache_listed() {
  operator asset inspect "$CPB" --output json >"$work/inspect.json" 2>"$work/inspect.err" || { tail -3 "$work/inspect.err"; return 1; }
  echo "    relay caches: $(jq -c '[.asset.relay_caches[]? | {node_id, total_size_bytes, cached_bytes}]' "$work/inspect.json")"
  jq -e --arg node "$1" --arg size "$2" '[.asset.relay_caches[]? | select(.node_id == $node and .total_size_bytes == $size)] | length == 1' \
    "$work/inspect.json" >/dev/null
}
# place_on_edge_a <file> [path]: a whole copy of the file on edge A, at its copy
# path unless another is given, with the owner and mode of the files Helmsman
# writes there.
place_on_edge_a() {
  local path=${2:-$COPY_PATH}
  docker cp "$1" "$(container_of "$EDGE"):$path" >/dev/null &&
    docker exec -u 0 "$(container_of "$EDGE")" sh -c 'chown "$(stat -c %u:%g "$(dirname "$1")")" "$1" && chmod 0644 "$1"' _ "$path"
}
inspect_clean() {
  operator asset inspect "$CPB" --output json >"$work/inspect.json" 2>"$work/inspect.err" || { tail -3 "$work/inspect.err"; return 1; }
  echo "    inspect: $(jq -c '.asset | {index_end_ms, duration_ms, index_problem, node_copies}' "$work/inspect.json")"
  jq -e '(.asset.index_problem // "") == "" and (.asset.index_end_ms // 0 | tonumber) > 0' "$work/inspect.json" >/dev/null
}
# The cell-wide verification is a service-token command; the token is in the
# manifest's env file only while it runs.
verification_clean() {
  local rc=0
  cp "$STACK_STATE_DIR/cli-auth.env" "$work/cli-auth.env" || return 1
  operator cluster diagnose media-indexes --verify-durations --limit 1000 --output json >"$work/verify.json" 2>"$work/verify.err" || rc=$?
  : >"$work/cli-auth.env"
  [ "$rc" = 0 ] || { tail -3 "$work/verify.err"; return 1; }
  local listed
  listed=$(jq -r --arg h "$CHASH" '[.[].diagnosis.mismatched[]? | select(.artifact_hash == $h) | .reason] | join("; ")' "$work/verify.json")
  echo "    verified $(jq '[.[].diagnosis.verified // 0 | tonumber] | add' "$work/verify.json") stored indexes; this chapter: ${listed:-ok}"
  [ -z "$listed" ]
}

log "a restore source whose audio stops long before its video is refused"
STORED=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(size_bytes,0) FROM foghorn.artifacts WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")
if operator asset restore "$CPB" --from "http://127.0.0.1:$PORT/badaudio.mkv" --repair --output json >"$work/bad.json" 2>"$work/bad.err"; then
  fail "a file whose audio ends early was published: $(cat "$work/bad.json")"
else
  echo "    refused: $(grep -m1 refusing "$work/bad.err")"
  check 'the CLI names the audio track that ends early' grep -q 'audio track .* ends at' "$work/bad.err"
fi
check 'the refused restore left the stored media alone' test "$(pg "$FOGHORN_A_DB" "SELECT COALESCE(size_bytes,0) FROM foghorn.artifacts WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")" = "$STORED"

log "repair 1: the chapter is repaired to a truncated cut while edge A holds and plays the finalized file"
repair_with short.mkv short
# The truncated version's media and index, for the stored index of other media below.
SHORT_MEDIA=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(NULLIF(active_object_key,''), sync_object_key, '') FROM foghorn.artifacts WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")
if ! SHORT_INDEX=$(stored_index_url) || ! python3 -I "$STACK_LIB_DIR/s3-object.py" get "$SHORT_INDEX" "$work/short.dtsh"; then
  fail "save the truncated version's stored index"
fi

log "a truncation of the restored cut in storage still fails the stored-media-end step"
# The stored file keeps its size, but its bytes past the first quarter are
# lost, as a partial write leaves them: its media ends well before the cut's.
STORED_URL=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(s3_url,'') FROM foghorn.artifacts WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'")
python3 -I -c 'import sys
data = bytearray(open(sys.argv[1], "rb").read())
keep = len(data) // 4
data[keep:] = bytes(len(data) - keep)
open(sys.argv[2], "wb").write(data)' "$work/short.mkv" "$work/lost.mkv" || { fail 'build the truncated copy'; finish; }
python3 -I "$STACK_LIB_DIR/s3-put-object.py" "$STORED_URL" "$work/lost.mkv" || { fail "overwrite $STORED_URL"; finish; }
operator asset probe "$CPB" --output json >"$work/probe.json" 2>"$work/probe.err"
echo "    probe: $(jq -c '[.steps[]? | select(.name == "stored media end")][0] | {error, observed_seconds, requested_seconds, operator_restore}' "$work/probe.json" 2>/dev/null)"
check 'the probe fails the truncated restored media at its stored end' jq -e '(.first_failure // "") != ""
  and ([.steps[] | select(.name == "stored media end")][0] | (.error // "" | contains("of the restored"))
  and .operator_restore != null and .observed_seconds < .requested_seconds - 3)' "$work/probe.json"
python3 -I "$STACK_LIB_DIR/s3-put-object.py" "$STORED_URL" "$work/short.mkv" || { fail "put the cut back at $STORED_URL"; finish; }

log "repair 2: edge A caches blocks of and holds a full copy of the truncated version; the full chapter is restored"
SHORT=$(wc -c <"$work/short.mkv")
# Without a whole copy on edge A, its relay reads the stored object into blocks.
stack_exec "$EDGE" rm -f "$COPY_PATH" || { fail 'clear the whole copy on edge A'; finish; }
check "edge A's relay serves a range of the stored version" test "$(relay_read "$EDGE" 0-65535)" = "206 65536"
eventually 180 "asset inspect lists edge A's relay cache of the $SHORT-byte version" relay_cache_listed "$NODE" "$SHORT"
place_on_edge_a "$work/short.mkv" || { fail 'place the copy on edge A'; finish; }
# The first repair dropped edge A's row; a node's report only ever records a
# cache copy, so the full file comes back as an incomplete cache row.
edge_lists_copy() {
  echo "    edge A disk: $(stack_exec "$EDGE" find "$STORAGE" -maxdepth 3 -name "$CHASH.*" -printf '%f:%s ' 2>/dev/null)"
  echo "    foghorn: $(pg "$FOGHORN_A_DB" "SELECT string_agg(node_id || ':' || COALESCE(size_bytes,0) || ':' || is_complete || ':' || is_orphaned, ' ')
    FROM foghorn.artifact_nodes WHERE artifact_hash='$CHASH'")"
  [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.artifact_nodes WHERE artifact_hash='$CHASH' AND node_id='$NODE'
    AND NOT is_orphaned AND size_bytes = $SHORT")" = 1 ]
}
eventually 180 "edge A reports its copy of the stored version" edge_lists_copy || finish
# An index alone: a second name of the chapter, so the viewers of the repair
# put neither media nor blocks next to it.
LONE_INDEX="${COPY_PATH%.*}.lone.dtsh"
place_on_edge_a "$work/short.dtsh" "$LONE_INDEX" || { fail 'place an index without its media on edge A'; finish; }
check 'edge A holds an index of the previous version without its media' stack_exec "$EDGE" test -s "$LONE_INDEX"
repair_with full.mkv
check 'edge A dropped the index of the previous version that has no media next to it' stack_exec "$EDGE" test ! -e "$LONE_INDEX"

log "a whole copy of the previous version that no drop reaches is not served by edge A's relay"
FULL=$(wc -c <"$work/full.mkv")
place_on_edge_a "$work/short.mkv" || { fail 'place the previous version on edge A'; finish; }
got=$(relay_read "$EDGE")
echo "    edge A relay with the previous version on disk: $got"
check "edge A's relay serves the repaired $FULL bytes, not the $SHORT-byte copy on its disk" test "$got" = "200 $FULL"
eventually 120 "edge A dropped the previous version's copy" no_copy_of_other_size "$FULL"

log "a stored index of the truncated version is retired and rebuilt from the stored media"
FULL_MS=$(duration_ms "$work/full.mkv")
GOOD_URL=$(stored_index_url) || { fail 'the repaired chapter has no stored index'; finish; }
WRONG_URL="$GOOD_URL.stack-previous-media"
python3 -I "$STACK_LIB_DIR/s3-object.py" put "$work/short.dtsh" "$WRONG_URL" || { fail 'store the index of the truncated version'; finish; }
# An index stored from a previous copy: the truncated version's index, bound
# to that version's media where Foghorn records an index's media.
media_column=$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM information_schema.columns WHERE table_schema='foghorn' AND table_name='artifacts' AND column_name='dtsh_media_key'")
bind=''
[ "$media_column" = 1 ] && bind=", dtsh_media_key='$SHORT_MEDIA'"
pg "$FOGHORN_A_DB" "UPDATE foghorn.artifacts SET active_dtsh_key='${WRONG_URL#s3://*/}'$bind
  WHERE artifact_hash='$CHASH' AND tenant_id='$STACK_TENANT_ID'" >/dev/null
repairs_queued() {
  local base
  # shellcheck disable=SC2086 # one URL per replica
  for base in $FOGHORN_A_URLS; do curl -fsS -m 5 "$base/metrics" 2>/dev/null; done |
    awk '/^foghorn_media_index_repairs_total\{.*outcome="queued"/ {n += $NF} END {printf "%d\n", n}'
}
REPAIRS_BEFORE=$(repairs_queued)
# audit_index_problem: this chapter's index finding in the records audit, or "".
audit_index_problem() {
  operator storage audit --records --tenant "$STACK_TENANT_ID" --cluster "$CELL_A_CLUSTER" --output json >"$work/audit.json" 2>"$work/audit.err" ||
    { tail -3 "$work/audit.err" >&2; return 1; }
  jq -r --arg h "$CHASH" '[.index_problems[]? | select(.artifact_hash == $h) | "\(.kind) \(.repair_state)"] | join("; ")' "$work/audit.json"
}
listed_as_other_media() {
  local found
  found=$(audit_index_problem) || return 1
  echo "    audit: ${found:-nothing listed}"
  [[ "$found" == identity* ]]
}
check 'the records audit lists the stored index of the truncated version as an index of other media' listed_as_other_media
index_rebuilt() {
  local url
  url=$(stored_index_url) || { echo "    no stored index yet"; return 1; }
  [ "$url" != "$WRONG_URL" ] || { echo "    still serving the index of the truncated version"; return 1; }
  index_matches "$FULL_MS"
}
eventually 600 'Foghorn retires the index of other media and stores one rebuilt from the stored media' index_rebuilt
check 'the rebuild is counted in foghorn_media_index_repairs_total' test "$(repairs_queued)" -gt "$REPAIRS_BEFORE"
audit_clean() {
  local found
  found=$(audit_index_problem) || return 1
  echo "    audit: ${found:-nothing listed}"
  [ -z "$found" ]
}
eventually 300 'the records audit lists no index problem for the chapter once the rebuilt index is verified' audit_clean
check 'asset inspect reports no index problem after the rebuild' inspect_clean
check "the cell's stored-index verification lists no index of other media after the rebuild" verification_clean

check 'no service logged a PermissionDenied during the repairs' log_absent "$START" 'PermissionDenied|permission denied' \
  foghorn foghorn-2 commodore quartermaster bridge "$EDGE"

log "the repaired chapter under a JWT playback policy probes green with an operator viewer grant"
# A protected recording as a tenant runs it: a JWT policy with an active key.
KEY_ID=$(gql 'mutation($i:CreateSigningKeyInput!){createSigningKey(input:$i){__typename ... on CreateSigningKeySuccess{signingKey{id}}}}' \
  "$(jq -cn --arg n "stack-chapter-repair-$(date +%s)" '{i:{name:$n}}')" | jq -r '.data.createSigningKey.signingKey.id // empty')
[ -n "$KEY_ID" ] || { fail "createSigningKey"; finish; }
# The recording is addressed by its DVR hash; any other id answers with an
# error type in the result union, which is not a policy change.
R=$(gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename
    ... on DVRRequest{dvrHash} ... on ValidationError{message} ... on NotFoundError{message}}}' \
  "$(jq -cn --arg d "$DVR" '{i:{dvrRecordingId:$d, policy:{type:"JWT", jwt:{}}}}')")
json_has "$R" ".errors == null and .data.setPlaybackPolicy.__typename == \"DVRRequest\" and .data.setPlaybackPolicy.dvrHash == \"$DVR\"" ||
  { fail "setPlaybackPolicy on the recording: $R"; finish; }
refused_without_token() {
  echo "    requires_auth: recording $(pg commodore "SELECT requires_auth FROM commodore.dvr_recordings WHERE dvr_hash='$DVR'"), chapter playback $(play_status "$FOGHORN_A_URL" "$CPB")"
  [ -z "$(location_at "$FOGHORN_A_URL" "$CPB")" ]
}
eventually 120 "the chapter refuses a viewer without a token" refused_without_token || finish
eventually 300 "the protected chapter probes green" probe_matches
check 'the probe played the protected chapter with an operator viewer grant' jq -e '.operator_viewer_grant == true' "$work/probe.json"
finish
