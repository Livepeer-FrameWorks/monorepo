#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, deletes ledger rows, stored segments and edge files of a recording and repairs them as the stack's operator
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn purser quartermaster
# An operator restores DVR segments the recording's ledger lacks with
# `asset restore-segments`, into a chapter that was reclaimed without them.
# A recording on edge A runs while six of its segments lose their stored
# copies. Three, as segments Helmsman never recorded, lose their ledger rows
# and their entries in edge A's playlist and segment clock journal, so no
# startup reconcile can record them again; their files stay on edge A. Three
# lose their edge files too and survive only as copies in a folder; their rows
# keep their timing as lost_local, as Helmsman's startup reconcile leaves a
# row whose file is gone. Two of the folder's segments directly follow edge
# ones, so the edge repair fills each of its holes only in part, and the
# publisher's B-frames put each segment's first picture after its earliest
# packet. The chapter finalizes from the stored rows, with three holes,
# freezes and is reclaimed, so no stored segment of it is left.
# Before the repair the ledger has two gaps and three lost rows, and the
# published chapter three timestamp jumps. A dry run from the edge changes no
# ledger row, chapter, publication or audit. Applied from the edge, the three
# edge files fill the two gaps, timed from their media, and the chapter is
# rebuilt from its published media and the restored segments and published as
# an operator repair; the rows' stored copies are reclaimed like the rest of
# the chapter. Applied from the folder, each copy restores its lost row at the
# row's own timing and a 3 s cut of one copy is refused with the reason. One
# copy is encoded again at 25 fps against the recording's 15, its audio 30 ms
# later than its picture, as a segment from another encoder. Then: the ledger
# has no gap and no lost row, the published chapter no jump, every replica of
# the cell's Foghorn routes a viewer that reads the chapter's whole span, and
# repeated runs from either source add nothing.
# Reads across the splice: at every joint of each rebuilt file, where the
# repair's JSON report puts its pieces, the picture before the joint ends
# within a frame of where the next piece's picture starts and no picture plays
# out of order. Each rebuilt file starts where the finalized one did, so its
# published runs keep their times. Just after each joint of the edge repair,
# where its holes are filled in part, the rebuilt file holds the edge file's
# own pictures. A viewer reading through Mist over HLS and over MP4 gets, just
# before and just after each restored segment's start and after its end, the
# pictures the published file holds there.
# Catches: prod, recordings whose untracked segment files were never added to
# the ledger, or whose rows a startup reconcile left lost_local, leaving
# chapters with holes that no operator command could fill.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 docker sha256sum || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'removing ledger rows and edge files needs an isolated stack'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

STORAGE=${STACK_EDGE_STORAGE_DIR:-/data/storage}
# The publisher runs until the first LAST_RANK segments are stored, at most
# PUSH seconds; the wait follows the segment length the recording reports,
# which the tier's DVR window decides (6 s up to 24 s).
PUSH=${STACK_SEGMENT_REPAIR_PUSH_SECONDS:-600}
CHAPTER_SECONDS=86400
# Ledger ranks (1-based, in sequence order) of the segments that lose their
# media: two runs restored from the edge, whose rows go, and three from the
# folder, whose rows become lost_local. Ranks 5 and 9 follow edge runs, so no
# hole the edge repair fills is filled whole.
EDGE_RANKS='4 7 8'
FOLDER_RANKS='5 9 14'
LAST_RANK=16
work=$(mktemp -d "$STACK_STATE_DIR/segment-repair.XXXXXX")
mkdir -p "$work/copies"
PUB='' SID=''
cleanup() {
  [ -z "$PUB" ] || stop_publisher "$PUB"
  [ -z "$SID" ] || delete_stream "$SID"
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT

stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" || { fail 'configure CLI context'; finish; }
: >"$work/cli-auth.env"
jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the stack operator'; finish; }
operator_token=$(awk '$6=="access_token"{print $7}' "$work/operator.cookies" | tail -1)
[ -n "$operator_token" ] || { fail 'operator session missing'; finish; }
# operator: the CLI as the stack operator, with the session refreshed first;
# the access token lives 15 minutes and the scenario runs longer.
operator() {
  local session=jar_session_token
  # An apply can spend several minutes waiting for the repaired index.
  # Start it with a full session even if the previous one has a minute left.
  if [[ $1 == asset && $2 == restore-segments && " $* " == *" --apply "* ]]; then
    session=refresh_session_token
  fi
  operator_token=$("$session" "$work/operator.cookies") && [ -n "$operator_token" ] ||
    { echo "    the operator session could not be refreshed" >&2; return 1; }
  FW_USER_TOKEN="$operator_token" SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" "$STACK_REPO/bin/cli" "$@"
}
fpg() { pg "$FOGHORN_A_DB" "$1"; }
s3_delete() {
  python3 -I - "$STACK_LIB_DIR/s3-prefix-empty.py" "$1" <<'PY'
import importlib.util, sys
spec = importlib.util.spec_from_file_location("s3_prefix_empty", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
bucket, _, key = sys.argv[2][len("s3://"):].partition("/")
module.signed_request("DELETE", bucket, key)
PY
}

log "a recording on edge A loses six segments' ledger rows and stored copies while it runs"
S=$(create_stream "stack-segment-repair-$(date +%s)" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
set_fixed_chapters "$SID" "$CHAPTER_SECONDS" || { fail 'the stream saves daily chapters'; finish; }
next_midnight=$(next_chapter_boundary "$CHAPTER_SECONDS" "$(date +%s)")
[ $((next_midnight - $(date +%s))) -gt $((PUSH + 180)) ] || sleep_until $((next_midnight + 5))
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 "$PUSH") || { fail 'publisher was not admitted'; finish; }
# recording_row: "<hash>|<status>|<recording node>|<rows by status>" of the
# stream's newest recording.
recording_row() {
  fpg "SELECT a.artifact_hash || '|' || COALESCE(a.status,'') || '|' || COALESCE(a.dvr_start_dispatch->>'node_id','') || '|' ||
      COALESCE((SELECT string_agg(status || '=' || n, ',' ORDER BY status) FROM (SELECT status, count(*) AS n
        FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash GROUP BY status) c), '')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$UUID'
    ORDER BY a.created_at DESC LIMIT 1"
}
# rank_rows: "<rank>|<segment>|<status>|<s3 key>" of every row, in sequence order.
rank_rows() {
  fpg "SELECT row_number() OVER (ORDER BY sequence) || '|' || segment_name || '|' || status || '|' || COALESCE(s3_key,'')
    FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' ORDER BY sequence"
}
recording_started() {
  local row
  row=$(recording_row)
  DVR=${row%%|*}
  REC_NODE=$(cut -d'|' -f3 <<<"$row")
  [ -n "$DVR" ] || { echo "    no recording yet"; return 1; }
  SEGMENT_MS=$(fpg "SELECT COALESCE(max(duration_ms),0) FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND status='uploaded'")
  echo "    recording: $row; longest stored segment: ${SEGMENT_MS:-0} ms"
  [ "${SEGMENT_MS:-0}" -gt 0 ]
}
eventually 120 'the recording stores its first segment' recording_started || finish
uploaded_through() {
  local row n
  row=$(recording_row)
  n=$(rank_rows | awk -F'|' -v last="$LAST_RANK" '$1 <= last && $3 == "uploaded"' | wc -l)
  echo "    recording: $row; uploaded among the first $LAST_RANK: $n"
  [ "$n" -ge "$LAST_RANK" ]
}
store_wait=$(((LAST_RANK + 1) * SEGMENT_MS / 1000 + 60))
echo "    segments of $SEGMENT_MS ms: waiting up to ${store_wait}s for the first $LAST_RANK"
eventually "$store_wait" "the first $LAST_RANK segments are stored" uploaded_through || finish
REC_EDGE=$(edge_on_node "$REC_NODE") || { fail "no edge service runs recording node $REC_NODE"; finish; }
echo "    recording $DVR on $REC_EDGE ($REC_NODE)"
rank_rows >"$work/ranks"
# The cell's storage descriptor: the bucket and key prefix every durable
# write of edge A's cluster goes to.
storage=$(pg quartermaster "SELECT COALESCE(s3_bucket,'') || '|' || COALESCE(s3_prefix,'') FROM quartermaster.infrastructure_clusters
  WHERE cluster_id = (SELECT COALESCE(NULLIF(control_cell_id,''),NULLIF(cell_id,''),cluster_id)
    FROM quartermaster.infrastructure_clusters WHERE cluster_id='$CELL_A_CLUSTER')")
BUCKET=${storage%%|*}
PREFIX=${storage#*|}
[ -n "$BUCKET" ] || { fail "setup: cluster $CELL_A_CLUSTER has no storage bucket (${storage:-no row})"; finish; }
segments_dir=$(stack_exec "$REC_EDGE" find "$STORAGE/dvr" -maxdepth 3 -type d -path "*/$DVR/segments" | head -1)
[ -n "$segments_dir" ] || { fail "setup: $REC_EDGE holds no segments directory of $DVR under $STORAGE/dvr"; finish; }
echo "    storage s3://$BUCKET/${PREFIX}, edge segments in $segments_dir"
name_at() { awk -F'|' -v r="$1" '$1 == r {print $2}' "$work/ranks"; }
key_at() { awk -F'|' -v r="$1" '$1 == r {print $4}' "$work/ranks"; }
LOST=()
for rank in $EDGE_RANKS $FOLDER_RANKS; do LOST+=("$(name_at "$rank")"); done
for rank in $FOLDER_RANKS; do
  docker cp "$(container_of "$REC_EDGE"):$segments_dir/$(name_at "$rank")" "$work/copies/" >/dev/null ||
    { fail "copy segment $rank off $REC_EDGE"; finish; }
  stack_exec "$REC_EDGE" rm -f "$segments_dir/$(name_at "$rank")"
done
# The edge files stay on edge A; the scenario keeps a copy to compare the
# rebuilt file's pictures with.
mkdir -p "$work/edge-files"
for rank in $EDGE_RANKS; do
  docker cp "$(container_of "$REC_EDGE"):$segments_dir/$(name_at "$rank")" "$work/edge-files/" >/dev/null ||
    { fail "copy edge file $rank off $REC_EDGE"; finish; }
done
# The last folder copy, encoded again at 25 fps with B-frames and its audio
# 30 ms later, keeping its timestamps: a restored segment whose pictures last
# other than the recording's and whose audio leads differently.
other=$(name_at "${FOLDER_RANKS##* }")
mv "$work/copies/$other" "$work/$other.orig"
ffmpeg -nostdin -hide_banner -loglevel error -y -copyts -i "$work/$other.orig" -itsoffset 0.03 -i "$work/$other.orig" \
  -map 0:v:0 -map 1:a:0 -vf fps=25 -c:v libx264 -preset veryfast -bf 3 -g 50 -pix_fmt yuv420p -c:a copy \
  -muxdelay 0 -f mpegts "$work/copies/$other" || { fail "encode $other again at 25 fps"; finish; }
for rank in $EDGE_RANKS $FOLDER_RANKS; do
  object=$(key_at "$rank")
  [ -z "$PREFIX" ] || object="${PREFIX%/}/$object"
  s3_delete "s3://$BUCKET/$object" || { fail "delete the stored copy of segment $rank"; finish; }
done
# objects_gone <rank...>: succeeds once the bucket lists none of the ranks'
# segment objects. A settle queues them for the staging cleanup worker, which
# drains about once a minute.
objects_gone() {
  local rank object listed=0
  for rank in "$@"; do
    object=$(key_at "$rank")
    [ -z "$PREFIX" ] || object="${PREFIX%/}/$object"
    # Exit 1 means not listed; a listing that fails counts as still there.
    python3 -I - "$STACK_LIB_DIR/s3-prefix-empty.py" "$BUCKET" "$object" <<'PY'
import importlib.util, sys
spec = importlib.util.spec_from_file_location("s3_prefix_empty", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
keys, _ = module.list_prefix(sys.argv[2], sys.argv[3])
sys.exit(0 if sys.argv[3] in keys else 1)
PY
    [ "$?" = 1 ] || listed=$((listed + 1))
  done
  echo "    segment objects still in the bucket: $listed"
  [ "$listed" = 0 ]
}
EDGE_LOST=() FOLDER_LOST=()
for rank in $EDGE_RANKS; do EDGE_LOST+=("$(name_at "$rank")"); done
for rank in $FOLDER_RANKS; do FOLDER_LOST+=("$(name_at "$rank")"); done
edge_sql=$(printf "'%s'," "${EDGE_LOST[@]}")
folder_sql=$(printf "'%s'," "${FOLDER_LOST[@]}")
fpg "DELETE FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND segment_name IN (${edge_sql%,})" >/dev/null
fpg "UPDATE foghorn.dvr_segments SET status='lost_local', drop_reason='missing_at_startup', dropped_at=NOW(), size_bytes=NULL
  WHERE artifact_hash='$DVR' AND segment_name IN (${folder_sql%,})" >/dev/null
echo "    rows gone: ${EDGE_LOST[*]}; rows lost_local: ${FOLDER_LOST[*]}"
stop_publisher "$PUB" || { fail 'the publisher did not end'; finish; }
PUB=''
recording_ended() {
  local ended
  ended=$(fpg "SELECT status || '|' || COALESCE(ended_at::text,'') FROM foghorn.artifacts WHERE artifact_hash='$DVR'")
  echo "    recording: $ended"
  [[ "$ended" != *'|' ]]
}
eventually 600 'the recording ends' recording_ended || finish
# The writer has ended: drop the edge files' entries from the playlist and the
# segment clock journal, the timing sources of Helmsman's startup reconcile.
# Every entry carries its own program date time; an entry after a dropped one
# without it would take the dropped entry's clock, so the setup stops there.
recording_dir=${segments_dir%/segments}
drop=$(printf '%s|' "${EDGE_LOST[@]}")
stack_exec "$REC_EDGE" sh -c '
  set -e
  m="$1/$2.m3u8"; j="$1/.segment-clocks"
  if [ -f "$m" ]; then
    awk -v drop="$3" '"'"'BEGIN { n = split(drop, d, "|"); for (i = 1; i <= n; i++) if (d[i] != "") gone[d[i]] = 1 }
      /^#EXTINF|^#EXT-X-PROGRAM-DATE-TIME/ { held = held $0 "\n"; next }
      /^#/ { if (held == "") print; else held = held $0 "\n"; next }
      { f = $0; sub(/.*\//, "", f); if (f in gone) { held = ""; cut = 1; next }
        if (cut && held !~ /PROGRAM-DATE-TIME/) exit 3
        printf "%s%s\n", held, $0; held = ""; cut = 0 }'"'"' "$m" >"$m.tmp"
    mv "$m.tmp" "$m"
  fi
  if [ -f "$j" ]; then
    awk -F"\t" -v drop="$3" '"'"'BEGIN { n = split(drop, d, "|"); for (i = 1; i <= n; i++) if (d[i] != "") gone[d[i]] = 1 } !($1 in gone)'"'"' "$j" >"$j.tmp"
    mv "$j.tmp" "$j"
  fi' sh "$recording_dir" "$DVR" "$drop" ||
  { fail 'drop the edge files from the playlist and clock journal (exit 3: an entry after one has no clock of its own)'; finish; }
for name in "${EDGE_LOST[@]}"; do
  if stack_exec "$REC_EDGE" grep -qs "$name" "$recording_dir/$DVR.m3u8" "$recording_dir/.segment-clocks"; then
    fail "setup: $name is still in the playlist or clock journal"
    finish
  fi
done

DVR_ID=$(pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND dvr_hash='$DVR'")
chapter_reclaimed() {
  CROW=$(fpg "SELECT chapter_id || '|' || state || '|' || COALESCE(playback_artifact_hash,'') || '|' || start_ms || '|' || end_ms
    FROM foghorn.dvr_chapters WHERE artifact_hash='$DVR' ORDER BY (end_ms - start_ms) DESC LIMIT 1")
  echo "    chapter: $CROW"
  case "$CROW" in *'|failed'*) return 2 ;; esac
  [[ "$CROW" == *'|reclaimed|'* ]]
}
eventually 1200 'the chapter finalizes, freezes and is reclaimed' chapter_reclaimed || finish
IFS='|' read -r CHAPTER_ID _ CHASH _ _ <<<"$CROW"
CPB=$(pg commodore "SELECT COALESCE(playback_id,'') FROM commodore.dvr_chapters WHERE chapter_id='$CHAPTER_ID'" 2>/dev/null)
[ -n "$CPB" ] || CPB=$(gql 'query($d:ID!){dvrRecording(id:$d){chapters(page:{first:10}){nodes{chapterId playbackId}}}}' \
  "$(jq -cn --arg d "$DVR_ID" '{d:$d}')" | jq -r --arg c "$CHAPTER_ID" '.data.dvrRecording.chapters.nodes[]? | select(.chapterId == $c) | .playbackId')
[ -n "$CPB" ] && [ -n "$CHASH" ] || { fail "chapter $CHAPTER_ID has no playback id or artifact"; finish; }
echo "    chapter $CHAPTER_ID: playback $CPB, artifact $CHASH"

# ledger_gaps: the gaps between consecutive ledger rows longer than 20 ms.
ledger_gaps() {
  fpg "SELECT count(*) FROM (SELECT media_start_ms - LAG(media_end_ms) OVER (ORDER BY media_start_ms) AS gap
    FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND media_start_ms IS NOT NULL) g WHERE gap > 20"
}
# published_jumps: the timestamp jumps over one second in the published
# chapter's video, and its span in ms, as "<jumps> <span>".
published_jumps() {
  operator asset share "$CPB" --output json >"$work/grant.json" 2>"$work/grant.err" || { tail -2 "$work/grant.err"; return 1; }
  ffprobe -v error -select_streams v:0 -show_entries packet=pts_time,duration_time -of csv=p=0 "$(jq -er '.download_url' "$work/grant.json")" |
    media_timeline | cut -d' ' -f1,2
}
audit_counts() {
  fpg "SELECT (SELECT count(*) FROM foghorn.operator_dvr_segment_repairs WHERE artifact_hash='$DVR') || '|' ||
    (SELECT count(*) FROM foghorn.operator_asset_restores WHERE artifact_hash='$CHASH') || '|' ||
    (SELECT count(*) FROM foghorn.dvr_segments WHERE artifact_hash='$DVR')"
}

lost_rows() { fpg "SELECT count(*) FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND status='lost_local'"; }
log "before the repair the ledger has two gaps and three lost rows, and the published chapter three jumps"
check 'the ledger has two gaps' test "$(ledger_gaps)" = 2
check 'the ledger has three lost rows' test "$(lost_rows)" = 3
read -r JUMPS SPAN <<<"$(published_jumps)"
echo "    published chapter: $JUMPS jumps over a ${SPAN} ms span"
check 'the published chapter has three timestamp jumps' test "$JUMPS" = 3
curl -fsS -o "$work/finalized.mkv" "$(jq -er '.download_url' "$work/grant.json" 2>/dev/null)" 2>"$work/download.err" ||
  sed 's/[?].*//' "$work/download.err"
# first_picture_ms <file>: the presentation time of the file's first picture.
first_picture_ms() {
  ffprobe -v error -select_streams v:0 -read_intervals '%+10' -show_entries packet=pts_time -of csv=p=0 "$1" |
    awk -F, '$1 != "" && (m == "" || $1 < m) {m = $1} END {if (m != "") printf "%.0f", m * 1000}'
}
finalized_first=$(first_picture_ms "$work/finalized.mkv")
finalized_start_ms=$(ffprobe -v error -show_entries format=start_time -of csv=p=0 "$work/finalized.mkv" | awk '{printf "%d", $1 * 1000 + 0.5}')
echo "    finalized chapter: first picture at ${finalized_first:-?} ms, file start ${finalized_start_ms:-?} ms"
# starts_as_finalized <file>: the rebuilt file's first picture plays where the
# finalized file's did, within a ms.
starts_as_finalized() {
  local got
  got=$(first_picture_ms "$1")
  echo "    first picture at ${got:-?} ms, the finalized file's at ${finalized_first:-?} ms"
  [ -n "$got" ] && [ -n "$finalized_first" ] && [ $((got - finalized_first)) -le 1 ] && [ $((finalized_first - got)) -le 1 ]
}
operator asset inspect "$CPB" --output json >"$work/inspect.json" 2>/dev/null &&
  echo "    inspect: $(jq -c '.asset | {duration_ms, size_bytes}' "$work/inspect.json")"

log "a dry run from the edge changes nothing"
BEFORE=$(audit_counts)
if ! operator asset restore-segments "$DVR" --from-edge >"$work/dry.out" 2>"$work/dry.err"; then
  fail "dry run from the edge: $(tail -3 "$work/dry.err")"
  finish
fi
sed 's/^/    /' "$work/dry.out"
check 'the dry run places the three edge files' grep -q 'Segments to add (3)' "$work/dry.out"
check 'the dry run reports the three lost rows' grep -q '3 rows without media (lost)' "$work/dry.out"
check 'the dry run shows the chapter keeping 3 holes, each filled in part' grep -q 'holes 3 -> 3' "$work/dry.out"
check 'the dry run says nothing changed' grep -q '^Dry run' "$work/dry.out"
check 'the dry run left the ledger, the publications and the audit alone' test "$(audit_counts)" = "$BEFORE"
check 'the chapter is still reclaimed' test "$(fpg "SELECT state FROM foghorn.dvr_chapters WHERE chapter_id='$CHAPTER_ID'")" = reclaimed

log "applied from the edge, the edge files fill two gaps and the chapter is rebuilt"
if ! operator asset restore-segments "$DVR" --from-edge --apply --output json >"$work/edge.json" 2>"$work/edge.out"; then
  fail "apply from the edge: $(tail -5 "$work/edge.out")"
  finish
fi
sed 's/^/    /' "$work/edge.out"
check 'the edge repair is audited with its three segments' test \
  "$(fpg "SELECT source || ' ' || cardinality(segment_names) || ' ' || cardinality(chapter_ids) FROM foghorn.operator_dvr_segment_repairs WHERE artifact_hash='$DVR'")" = 'edge 3 1'
check 'the rebuilt chapter is published as an operator repair' test \
  "$(fpg "SELECT count(*) FROM foghorn.operator_asset_restores WHERE artifact_hash='$CHASH'")" -gt "$(cut -d'|' -f2 <<<"$BEFORE")"
check 'the ledger has no gap left, only the three lost rows' test "$(ledger_gaps)/$(lost_rows)" = 0/3
read -r JUMPS _ <<<"$(published_jumps)"
check 'the published chapter keeps its three jumps' test "$JUMPS" = 3
# Only the edge files are restored here; the folder rows stay lost_local.
check "the edge-restored rows' stored copies are reclaimed with the chapter" test \
  "$(fpg "SELECT count(*) FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND segment_name IN (${edge_sql%,}) AND status <> 'reclaimed'")" = 0
eventually 300 "the edge-restored segments' stored objects are deleted" objects_gone $EDGE_RANKS
# The stored object the edge repair published is the file the CLI uploaded,
# and ffprobe reads it, with the flags the CLI reads published media with,
# both downloaded and from its share URL.
cli_probe() {
  ffprobe -v error -protocol_whitelist "$1" -format_whitelist matroska,webm,mov,mp4,mpegts \
    -show_entries stream=index,codec_name,codec_type -show_entries packet=stream_index,pts_time,duration_time \
    -of compact "$2" 2>"$work/probe.err" >/dev/null || { sed 's/[?].*//; s/^/    ffprobe: /' "$work/probe.err" >&2; return 1; }
}
operator asset share "$CPB" --output json >"$work/grant.json" 2>"$work/grant.err" || tail -2 "$work/grant.err"
published_url=$(jq -er '.download_url' "$work/grant.json" 2>/dev/null || true)
curl -fsS -o "$work/published.mkv" "$published_url" 2>"$work/download.err" || sed 's/[?].*//' "$work/download.err"
uploaded_sha=$(fpg "SELECT sha256 FROM foghorn.operator_asset_restores WHERE artifact_hash='$CHASH' AND committed_at IS NOT NULL ORDER BY committed_at DESC LIMIT 1")
check 'the published object is the file the CLI uploaded' test "$(sha256sum "$work/published.mkv" 2>/dev/null | cut -d' ' -f1)" = "$uploaded_sha"
check 'ffprobe reads the downloaded published object as the CLI does' cli_probe file "$work/published.mkv"
check "ffprobe reads the published object's share URL as the CLI does" cli_probe http,https,tcp,tls,crypto "$published_url"
# joints <report> <file>: one line per joint between adjacent pieces of the
# report's last chapter: "<joint ms> <overlap ms> <frame ms> <out of order>",
# where overlap is how far the pictures before the joint end past the next
# piece's first picture (negative: a gap), frame the duration of the last
# picture before it, and out of order the pictures before the joint that play
# at or after that first picture.
joints() {
  ffprobe -v error -select_streams v:0 -show_entries packet=pts_time,duration_time -of csv=p=0 "$2" >"$work/joint-packets.csv" || return 1
  python3 -I "$STACK_LIB_DIR/splice_joints.py" "$1" "$work/joint-packets.csv"
}
# joints_hold <report> <file>: every joint is within a frame and in order.
joints_hold() {
  local out bad
  out=$(joints "$1" "$2") || { echo "    the joints of $2 could not be read"; return 1; }
  [ -n "$out" ] || { echo "    the report names no joint"; return 1; }
  sed 's/^/    joint at /; s/$/ (ms: overlap, frame, pictures out of order)/' <<<"$out"
  bad=$(awk '{o = $2 < 0 ? -$2 : $2; if (o > $3 + 1 || $4 > 0) n++} END {print n + 0}' <<<"$out")
  [ "$bad" = 0 ]
}
check 'the report of the edge repair names the published file' test "$(jq -r '.chapters[-1].sha256' "$work/edge.json")" = "$uploaded_sha"
# keep_media_evidence <name> <file...>: each file's packets and key-frame
# hashes as text in the scenario state, which keeps text but no media, so a
# failed run can be read without running it again.
keep_media_evidence() {
  local name=$1 f
  shift
  mkdir -p "$work/evidence/$name"
  for f in "$@"; do
    ffprobe -v error -show_entries stream=index,codec_type,start_time:format=start_time \
      -show_entries packet=stream_index,pts_time,dts_time,duration_time,flags -of compact "$f" \
      >"$work/evidence/$name/$(basename "$f").packets.txt" 2>&1 || true
    ffmpeg -nostdin -v error -skip_frame nokey -copyts -i "$f" -map 0:v:0 -fps_mode passthrough -enc_time_base:v demux \
      -f framemd5 - >"$work/evidence/$name/$(basename "$f").keys.txt" 2>&1 || true
  done
}
keep_media_evidence edge "$work/published.mkv" "$work/finalized.mkv" "$work"/edge-files/*.ts
check "every joint of the edge repair's rebuild is within a frame and in order" joints_hold "$work/edge.json" "$work/published.mkv"
check "the edge repair's rebuild starts where the finalized chapter did" starts_as_finalized "$work/published.mkv"
# pictures <source> <seconds>: the hashes of the two pictures from that many
# seconds after the source's start.
pictures() {
  SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" ffmpeg -nostdin -hide_banner -loglevel error -ss "$2" -i "$1" -map 0:v:0 -frames:v 2 \
    -f framemd5 - 2>"$work/pictures.err" | awk -F', *' '!/^#/ {print $NF}' | paste -sd' ' -
}
# Half a second before and after the start of each edge-restored segment's
# first picture, in seconds from the finalized file's start: the published
# run before the joint, then the restored segment.
EDGE_POINTS=$(jq -r --argjson s "${finalized_start_ms:-0}" '.chapters[-1].pieces[] | select(.segment != null) |
  ((.picture_start_ms // .file_start_ms) - $s) / 1000 | ((. - 0.5), (. + 0.5)) | tostring' "$work/edge.json")
# pictures_at <file> <seconds>: the hashes of the first two pictures that
# play at or after that presentation time, read on the file's own timestamps
# (-copyts). Seeking from the file's start instead counts from a zero ffmpeg
# picks per file: on an edge MPEG-TS file it is the video's first picture,
# not the format start, which moved the read two frames on that side only.
pictures_at() {
  ffmpeg -nostdin -hide_banner -loglevel error -copyts -i "$1" -map 0:v:0 -vf "select=gte(t\\,$2)" -frames:v 2 \
    -f framemd5 - 2>"$work/pictures.err" | awk -F', *' '!/^#/ {print $NF}' | paste -sd' ' -
}
# holds_edge_pictures: half a second after each edge-restored segment's first
# picture, the rebuilt file holds the pictures the edge file holds half a
# second after its own first picture. Both files keep the published
# timestamps, so both are read at the same presentation time.
holds_edge_pictures() {
  local seg at want got bad=0
  while IFS=' ' read -r seg at; do
    want=$(pictures_at "$work/edge-files/$seg" "$(awk -v f="$(first_picture_ms "$work/edge-files/$seg")" 'BEGIN {printf "%.3f", f / 1000 + 0.5}')")
    got=$(pictures_at "$work/published.mkv" "$at")
    if [ -z "$want" ] || [ "$got" != "$want" ]; then
      echo "    $seg at ${at}s: the rebuilt file holds [${got:-nothing}], the edge file [${want:-nothing}]"
      bad=1
    fi
  done < <(jq -r '.chapters[-1].pieces[] | select(.segment != null) | "\(.segment) \((.picture_start_ms // .file_start_ms) / 1000 + 0.5)"' "$work/edge.json")
  [ "$bad" = 0 ] && echo "    the edge files' pictures are where the report puts them"
}
check "just after each joint of the edge repair the rebuilt file holds the edge file's pictures" holds_edge_pictures

log "applied from the folder, the copies restore the lost rows and a misfit is refused"
first_copy=$(name_at "${FOLDER_RANKS%% *}")
# A 3 s cut of a lost row's segment, under that segment's name, is refused
# for lasting other than its row, and the refusal changes nothing.
mkdir -p "$work/misfit"
ffmpeg -nostdin -hide_banner -loglevel error -y -i "$work/copies/$first_copy" -t 3 -map 0 -c copy -f mpegts "$work/misfit/$first_copy" ||
  { fail 'cut a misfit copy'; finish; }
BEFORE=$(audit_counts)
if ! operator asset restore-segments "$DVR" --from "$work/misfit" >"$work/misfit.out" 2>"$work/misfit.err"; then
  fail "dry run of the misfit: $(tail -5 "$work/misfit.err")"
  finish
fi
sed 's/^/    /' "$work/misfit.out"
check 'the 3 s cut is refused for lasting other than its lost row' grep -Eq "$first_copy: its media lasts [0-9.]+ s, its lost ledger row" "$work/misfit.out"
check 'the refused cut changed nothing' test "$(audit_counts)" = "$BEFORE"
if ! operator asset restore-segments "$DVR" --from "$work/copies" --apply --output json >"$work/folder.json" 2>"$work/folder.out"; then
  fail "apply from the folder: $(tail -5 "$work/folder.out")"
  finish
fi
sed 's/^/    /' "$work/folder.out"
check 'the folder repair places the three copies' grep -q 'Segments to add (3)' "$work/folder.out"
check 'each copy is placed on its lost row' test "$(grep -c 'on its lost row' "$work/folder.out")" = 3
check 'the folder repair restores three lost rows' grep -q 'restored the media of 3 lost rows' "$work/folder.out"
check 'the ledger has no gap and no lost row' test "$(ledger_gaps)/$(lost_rows)" = 0/0
check "the restored lost rows keep their sequence and are reclaimed with the chapter" test \
  "$(fpg "SELECT count(*) FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND segment_name IN (${folder_sql%,}) AND status = 'reclaimed'")" = 3
eventually 300 "the folder-restored segments' stored objects are deleted" objects_gone $FOLDER_RANKS
# The sweep's reclaim invariant, on the repaired recording's reclaimed rows:
# each describes deleted copies its owning chapter's artifact holds.
fpg "SELECT json_build_object('segments', COALESCE(json_agg(json_build_object(
    'dvr', s.artifact_hash, 'name', s.segment_name, 'sequence', s.sequence,
    'startMs', s.media_start_ms, 'endMs', s.media_end_ms, 'dropReason', COALESCE(s.drop_reason, ''),
    'ownerState', COALESCE(o.state, ''), 'mediaStartMs', o.actual_media_start_ms, 'mediaEndMs', o.actual_media_end_ms,
    'sourceMaxSequence', o.source_max_sequence, 'omittedSequences', COALESCE(o.source_omitted_sequences, '{}'),
    'objectListed', NULL)), '[]'::json))
  FROM foghorn.dvr_segments s LEFT JOIN LATERAL (
    SELECT c.state, c.actual_media_start_ms, c.actual_media_end_ms, c.source_max_sequence, c.source_omitted_sequences
    FROM foghorn.dvr_chapters c WHERE c.artifact_hash = s.artifact_hash
      AND c.start_ms <= s.media_start_ms AND c.end_ms > s.media_start_ms ORDER BY c.start_ms DESC LIMIT 1) o ON true
  WHERE s.artifact_hash = '$DVR' AND s.status = 'reclaimed'" >"$work/reclaimed.json"
python3 "$STACK_LIB_DIR/sweep.py" reclaimed "$work/reclaimed.json" | sed 's/^/    /'
check "every reclaimed row of the repaired recording is held by its chapter's artifact" \
  python3 "$STACK_LIB_DIR/sweep.py" reclaimed "$work/reclaimed.json"
check 'the sweep judged the six restored segments among the reclaimed rows' test \
  "$(jq --argjson n "$(printf '%s\n' "${LOST[@]}" | jq -R . | jq -s .)" \
     '[.segments[].name] as $s | [$n[] | select(. as $x | $s | index($x))] | length' "$work/reclaimed.json")" = 6
read -r JUMPS FULL <<<"$(published_jumps)"
echo "    published chapter: $JUMPS jumps over a ${FULL} ms span"
operator asset share "$CPB" --output json >"$work/grant.json" 2>"$work/grant.err" || tail -2 "$work/grant.err"
curl -fsS -o "$work/published.mkv" "$(jq -er '.download_url' "$work/grant.json" 2>/dev/null)" 2>"$work/download.err" || sed 's/[?].*//' "$work/download.err"
check 'the report of the folder repair names the published file' test \
  "$(jq -r '.chapters[-1].sha256' "$work/folder.json")" = "$(sha256sum "$work/published.mkv" 2>/dev/null | cut -d' ' -f1)"
keep_media_evidence folder "$work/published.mkv" "$work"/copies/*.ts
check "every joint of the folder repair's rebuild is within a frame and in order" joints_hold "$work/folder.json" "$work/published.mkv"
check "the folder repair's rebuild starts where the finalized chapter did" starts_as_finalized "$work/published.mkv"
check 'the published chapter has no jump' test "$JUMPS" = 0
check 'the rebuilt chapter spans the recording' test $((FULL - SPAN)) -le 1000 -a $((SPAN - FULL)) -le 1000

log "every Foghorn replica routes a viewer that reads the whole chapter"
reads_whole_chapter() {
  local base=$1 loc got
  loc=$(location_at "$base" "$CPB")
  [ -n "$loc" ] || { echo "    $base routed nowhere ($(play_status "$base" "$CPB"))"; return 1; }
  got=$(SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" ffprobe -v error -select_streams v:0 -show_entries packet=pts_time -of csv=p=0 "$loc" | media_timeline | cut -d' ' -f1,2)
  echo "    $base -> ${loc%%\?*}: jumps and span $got"
  read -r j span <<<"$got"
  [ "$j" = 0 ] && [ $((SPAN - span)) -le 2000 ]
}
while read -r base; do
  eventually 180 "$base routes a viewer through the whole chapter" reads_whole_chapter "$base"
done < <(foghorn_replica_urls a)

log "a viewer reads across the splice through Mist over HLS and MP4"
# viewer_url <foghorn> <playback id> <hls|mp4>: the viewer redirect, or empty.
viewer_url() {
  local path="$2/hls"
  [ "$3" = hls ] || path="$2.$3"
  curl -s -m 10 -o /dev/null -D - "$1/play/$path" | awk 'tolower($1)=="location:"{print $2}' | tr -d '\r'
}
file_start_ms=$(ffprobe -v error -show_entries format=start_time -of csv=p=0 "$work/published.mkv" | awk '{printf "%d", $1 * 1000 + 0.5}')
# Half a second before, inside and after each segment the folder repair
# restored, in seconds from the published file's start, and around each
# joint of the edge repair, whose times the folder repair kept.
POINTS=$(jq -r --argjson s "${file_start_ms:-0}" '.chapters[-1].pieces[] | select(.segment != null) |
  ((.file_start_ms - $s) / 1000 | (. - 0.5), (. + 0.5)), ((.file_end_ms - $s) / 1000 + 0.5) | tostring' "$work/folder.json")
POINTS="$POINTS
$EDGE_POINTS"
reads_across_splice() {
  local proto=$1 base loc t want got bad=0
  base=$(foghorn_replica_urls a | head -1)
  loc=$(viewer_url "$base" "$CPB" "$proto")
  [ -n "$loc" ] || { echo "    $base routed no $proto viewer ($(play_status "$base" "$CPB"))"; return 1; }
  for t in $POINTS; do
    want=$(pictures "$work/published.mkv" "$t")
    got=$(pictures "$loc" "$t")
    if [ -z "$want" ] || [ "$got" != "$want" ]; then
      echo "    $proto at ${t}s: got [${got:-nothing: $(tail -1 "$work/pictures.err")}], the published file holds [$want]"
      bad=1
    fi
  done
  [ "$bad" = 0 ] && echo "    $proto: the pictures at $(tr '\n' ' ' <<<"$POINTS")s are the published file's"
}
check 'the repairs restored six segments to read across' test "$(wc -w <<<"$POINTS")" = 15
eventually 120 'over HLS a viewer gets the published pictures across the splice' reads_across_splice hls
eventually 120 'over MP4 a viewer gets the published pictures across the splice' reads_across_splice mp4

log "repeated runs from either source add nothing"
AFTER=$(audit_counts)
# repeat <name> <args...>: a repeated apply run that must succeed and find
# nothing to repair; its output is printed when it does not.
repeat() {
  local name=$1 rc=0
  shift
  operator asset restore-segments "$DVR" "$@" --apply >"$work/again-$name.out" 2>&1 || rc=$?
  if [ "$rc" = 0 ] && grep -q 'Nothing to repair' "$work/again-$name.out"; then
    pass "a repeated $name run finds nothing to repair"
  else
    fail "a repeated $name run finds nothing to repair (exit $rc)"
    sed 's/^/      /' "$work/again-$name.out" | tail -20
  fi
}
repeat folder --from "$work/copies"
repeat edge --from-edge
check 'the repeated runs changed no row, publication or audit' test "$(audit_counts)" = "$AFTER"
finish
