#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, deletes ledger rows, stored segments and edge files of a recording and repairs them as the stack's operator
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn purser quartermaster
# An operator restores DVR segments the recording's ledger lacks with
# `asset restore-segments`, into a chapter that was reclaimed without them.
# A recording on edge A runs while five of its segments lose their ledger rows
# and stored copies, as segments Helmsman never recorded: three keep their
# files on edge A, two survive only as copies in a folder and lose their edge
# files too. The chapter finalizes from the rows left, with four holes, freezes
# and is reclaimed, so no stored segment of it is left.
# Before the repair the ledger has four gaps and the published chapter four
# timestamp jumps. A dry run from the edge changes no ledger row, chapter,
# publication or audit. Applied from the edge, the three edge files fill two
# gaps, timed from their media, and the chapter is rebuilt from its published
# media and the restored segments and published as an operator repair; the
# rows' stored copies are reclaimed like the rest of the chapter. Applied from
# the folder, the copies fill the other two gaps and a 3 s cut of one copy is
# refused with the reason. Then: the ledger has no gap, the published chapter
# no jump, every replica of the cell's Foghorn routes a viewer that reads the
# chapter's whole span, and repeated runs from either source add nothing.
# Catches: prod, recordings whose untracked segment files were never added to
# the ledger, leaving chapters with holes that no operator command could fill.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 docker || finish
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
# rows: two runs restored from the edge and two from the folder, so each
# source has two runs to time its media by.
EDGE_RANKS='4 7 8'
FOLDER_RANKS='11 14'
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
  operator_token=$(jar_session_token "$work/operator.cookies") && [ -n "$operator_token" ] ||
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

log "a recording on edge A loses five segments' ledger rows and stored copies while it runs"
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
for rank in $EDGE_RANKS $FOLDER_RANKS; do
  object=$(key_at "$rank")
  [ -z "$PREFIX" ] || object="${PREFIX%/}/$object"
  s3_delete "s3://$BUCKET/$object" || { fail "delete the stored copy of segment $rank"; finish; }
done
names_sql=$(printf "'%s'," "${LOST[@]}")
fpg "DELETE FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND segment_name IN (${names_sql%,})" >/dev/null
echo "    lost: ${LOST[*]}"
stop_publisher "$PUB" || { fail 'the publisher did not end'; finish; }
PUB=''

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

log "before the repair the ledger has four gaps and the published chapter four jumps"
check 'the ledger has four gaps' test "$(ledger_gaps)" = 4
read -r JUMPS SPAN <<<"$(published_jumps)"
echo "    published chapter: $JUMPS jumps over a ${SPAN} ms span"
check 'the published chapter has four timestamp jumps' test "$JUMPS" = 4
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
check 'the dry run shows the chapter going from 4 holes to 2' grep -q 'holes 4 -> 2' "$work/dry.out"
check 'the dry run says nothing changed' grep -q '^Dry run' "$work/dry.out"
check 'the dry run left the ledger, the publications and the audit alone' test "$(audit_counts)" = "$BEFORE"
check 'the chapter is still reclaimed' test "$(fpg "SELECT state FROM foghorn.dvr_chapters WHERE chapter_id='$CHAPTER_ID'")" = reclaimed

log "applied from the edge, the edge files fill two gaps and the chapter is rebuilt"
if ! operator asset restore-segments "$DVR" --from-edge --apply >"$work/edge.out" 2>"$work/edge.err"; then
  fail "apply from the edge: $(tail -5 "$work/edge.err")"
  finish
fi
sed 's/^/    /' "$work/edge.out"
check 'the edge repair is audited with its three segments' test \
  "$(fpg "SELECT source || ' ' || cardinality(segment_names) || ' ' || cardinality(chapter_ids) FROM foghorn.operator_dvr_segment_repairs WHERE artifact_hash='$DVR'")" = 'edge 3 1'
check 'the rebuilt chapter is published as an operator repair' test \
  "$(fpg "SELECT count(*) FROM foghorn.operator_asset_restores WHERE artifact_hash='$CHASH'")" -gt "$(cut -d'|' -f2 <<<"$BEFORE")"
check 'the ledger has two gaps left' test "$(ledger_gaps)" = 2
read -r JUMPS _ <<<"$(published_jumps)"
check 'the published chapter has two jumps left' test "$JUMPS" = 2
check "the restored rows' stored copies are reclaimed with the chapter" test \
  "$(fpg "SELECT count(*) FROM foghorn.dvr_segments WHERE artifact_hash='$DVR' AND segment_name IN (${names_sql%,}) AND status <> 'reclaimed'")" = 0

log "applied from the folder, the copies fill the other gaps and a misfit is refused"
first_copy=$(name_at "${FOLDER_RANKS%% *}")
ffmpeg -nostdin -hide_banner -loglevel error -y -i "$work/copies/$first_copy" -t 3 -map 0 -c copy -f mpegts "$work/copies/misfit-$first_copy" ||
  { fail 'cut a misfit copy'; finish; }
if ! operator asset restore-segments "$DVR" --from "$work/copies" --apply >"$work/folder.out" 2>"$work/folder.err"; then
  fail "apply from the folder: $(tail -5 "$work/folder.err")"
  finish
fi
sed 's/^/    /' "$work/folder.out"
check 'the folder repair adds the two copies' grep -q 'Segments to add (2)' "$work/folder.out"
check 'the 3 s cut is refused with the reason' grep -Eq "misfit-$first_copy: .*(fills|overlaps)" "$work/folder.out"
check 'the ledger has no gap' test "$(ledger_gaps)" = 0
read -r JUMPS FULL <<<"$(published_jumps)"
echo "    published chapter: $JUMPS jumps over a ${FULL} ms span"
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
