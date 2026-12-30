#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, deletes recordings in Foghorn's database, ages a deletion past the purge interval, removes a stored object and may restart cell A's Foghorns
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn
# An account chooses to keep its recordings forever. Two recordings are made in
# cell A with fixed one-minute chapters: "chapters" spans at least three of
# them, "aged" one. Every chapter plays (`asset probe`) and its row is kept
# for comparison. Both are then deleted the way a release that did not ask for
# the choice did it, 30 days after their end, with their chapters and without a
# recorded cause; the deletion of "aged" is moreover older than the purge
# interval.
# For "chapters" the operator runs `asset undelete`: the dry run names the
# recording and every chapter under its old playback ID and changes nothing.
# The object of the middle chapter is lost: --apply restores the recording and
# the other chapters, refuses the middle one and names its object key, place
# and size. Once the original is put back from a copy, --apply restores it as
# well, and a repeat finds nothing left. Afterwards the recording and every
# chapter are kept forever at the cell and in the catalog and carry no deletion
# and no purge verdict, so neither the retention scan nor the purge can take
# them; every chapter row is rebuilt with the range and media range it had;
# every chapter plays under its old playback ID through viewer routing, HLS at
# its start, middle and end and progressive MP4 (`asset probe`).
# For "aged" Foghorn's purge, which first runs an hour after Foghorn starts,
# finds that the customer chose to keep it: the rows and objects stay, with the
# verdict "keep", and `asset undelete` still brings it back, kept forever.
# Catches: deleted chapters of a recording that undelete could not bring back
# one by one, a refusal that does not say which object to put back, restored
# media that keeps a date the customer did not choose or does not play, and a
# purge that frees media retention deleted against the customer's choice.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'moving deletion dates needs an isolated stack'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

CHAPTER=60
RECLAIM_BOUND=${STACK_RETENTION_RECLAIM_SECONDS:-1500}
# Foghorn's purge first runs this long after Foghorn starts.
PURGE_AFTER=3600
work=$(mktemp -d "$STACK_STATE_DIR/undelete-chapters.XXXXXX")

declare -A SID=() UUID=() KEY=() PUB=() DVR=() PUSH=([chapters]=170 [aged]=40)
# The chapters of each recording in playing order: "<hash> <playback id>" lines.
declare -A CHAPTERS=()
# The chapter rows as recorded, one line each: chapter id, range, media range,
# segment count, gaps, last source sequence, omitted sequences, playback hash and ID.
declare -A RANGES=()
POLICY_SET=0 PREVIOUS_DAYS=null

set_account_days() { # set_account_days <days|null>
  local response jwt
  jwt=$(session_token) || return 1
  response=$(gql 'mutation($i:SetMediaRetentionPolicyInput!){setMediaRetentionPolicy(input:$i){__typename ... on MediaRetentionPolicy{defaultDvrRetentionDays} ... on ValidationError{message}}}' \
    "$(jq -cn --argjson d "$1" '{i:({targetType:"DVR"} + (if $d == null then {clear:true} else {days:$d} end))}')" "$jwt") || return 1
  json_has "$response" ".errors==null and .data.setMediaRetentionPolicy.__typename==\"MediaRetentionPolicy\" and .data.setMediaRetentionPolicy.defaultDvrRetentionDays==$1" ||
    { echo "    setMediaRetentionPolicy: $response"; return 1; }
}

operator_token='' operator_since=0
# operator <cli arguments...>: the CLI in a session that outlives the
# scenario's waits; an access token lives 15 minutes.
operator() {
  if [ $(($(date +%s) - operator_since)) -gt 600 ]; then
    jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
      curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
      { echo 'operator login failed' >&2; return 1; }
    operator_token=$(awk '$6=="access_token"{print $7}' "$work/operator.cookies" | tail -1)
    [ -n "$operator_token" ] || { echo 'operator session missing' >&2; return 1; }
    operator_since=$(date +%s)
  fi
  FW_USER_TOKEN="$operator_token" SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" "$STACK_REPO/bin/cli" "$@"
}

cleanup() {
  local r
  for r in "${!PUB[@]}"; do [ -z "${PUB[$r]}" ] || stop_publisher "${PUB[$r]}"; done
  await_api
  [ "$POLICY_SET" = 0 ] || set_account_days "$PREVIOUS_DAYS" || fail "restore the account's retention"
  for r in "${!SID[@]}"; do [ -z "${SID[$r]}" ] || delete_stream "${SID[$r]}"; done
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT

of_tenant() { printf "tenant_id='%s'" "$STACK_TENANT_ID"; }
chapter_hashes() { awk '{print $1}' <<<"${CHAPTERS[$1]}"; }
# in_list <recording>: the SQL list of the recording's hash and its chapters'.
in_list() { { echo "${DVR[$1]}"; chapter_hashes "$1"; } | sed "s/.*/'&'/" | paste -sd, -; }
chapter_count() { chapter_hashes "$1" | grep -c .; }

# recorded <recording> <minimum chapters>: true once the ended recording's
# chapters are all ready and its segments are gone, as in any older recording.
recorded() {
  local row status open
  row=$(pg "$FOGHORN_A_DB" "SELECT a.artifact_hash, a.status FROM foghorn.artifacts a
    WHERE a.$(of_tenant) AND a.artifact_type='dvr' AND a.stream_id='${UUID[$1]}' ORDER BY a.created_at DESC LIMIT 1")
  IFS='|' read -r "DVR[$1]" status <<<"$row"
  [ -n "${DVR[$1]}" ] || { echo "    $1: no recording"; return 1; }
  CHAPTERS[$1]=$(pg "$FOGHORN_A_DB" "SELECT c.playback_artifact_hash || ' ' || c.playback_id FROM foghorn.dvr_chapters c
    JOIN foghorn.artifacts p ON p.artifact_hash=c.playback_artifact_hash
    WHERE c.artifact_hash='${DVR[$1]}' AND c.state='reclaimed' AND p.status='ready' AND COALESCE(c.playback_id,'') <> '' ORDER BY c.start_ms")
  open=$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.dvr_chapters c LEFT JOIN foghorn.artifacts p ON p.artifact_hash=c.playback_artifact_hash
    WHERE c.artifact_hash='${DVR[$1]}' AND (c.state <> 'reclaimed' OR COALESCE(p.status,'') <> 'ready')")
  echo "    $1: recording ${DVR[$1]} $status, $(chapter_count "$1") chapters ready, $open not"
  case "$status" in *failed*) return 2 ;; esac
  [ "$status" = completed ] && [ "$open" = 0 ] && [ "$(chapter_count "$1")" -ge "$2" ]
}
# kept_forever <recording>: the cell keeps the recording and every chapter
# forever with no deletion and no purge verdict, and the catalog records the
# choice of keep forever for the recording and every chapter.
kept_forever() {
  local n cell catalog chapters
  n=$(($(chapter_count "$1") + 1))
  cell=$(pg "$FOGHORN_A_DB" "SELECT count(*) FILTER (WHERE status IN ('completed','ready') AND retention_until IS NULL
      AND deletion_cause IS NULL AND purge_verdict IS NULL), string_agg(artifact_type || ' ' || status || ' ' || COALESCE(retention_until::text,'forever')
      || ' ' || COALESCE(deletion_cause,'-') || ' ' || COALESCE(purge_verdict,'-'), ', ')
    FROM foghorn.artifacts WHERE artifact_hash IN ($(in_list "$1")) AND $(of_tenant)")
  catalog=$(pg commodore "SELECT count(*) FROM commodore.dvr_recordings WHERE dvr_hash='${DVR[$1]}' AND $(of_tenant)
    AND retention_until IS NULL AND retention_choice_days = 0 AND NOT retention_unresolved")
  chapters=$(pg commodore "SELECT count(*) FROM commodore.vod_assets WHERE vod_hash IN ($(chapter_hashes "$1" | sed "s/.*/'&'/" | paste -sd, -))
    AND $(of_tenant) AND retention_until IS NULL")
  echo "    $1: cell ${cell#*|}; catalog recording $catalog, chapters $chapters"
  [ "${cell%%|*}|$catalog|$chapters" = "$n|1|$(chapter_count "$1")" ]
}
# catalog_forgot <recording>: Commodore removed every entry and the cell holds
# the signed deletions, which carry the old playback IDs.
catalog_forgot() {
  local left signed
  left=$(pg commodore "SELECT (SELECT count(*) FROM commodore.dvr_recordings WHERE dvr_hash='${DVR[$1]}')
    + (SELECT count(*) FROM commodore.vod_assets WHERE vod_hash IN ($(in_list "$1")))")
  signed=$(pg "$FOGHORN_A_DB" "SELECT count(DISTINCT artifact_hash) FROM foghorn.media_object_authority_projection
    WHERE artifact_hash IN ($(in_list "$1")) AND lifecycle='tombstone' AND $(of_tenant)")
  echo "    $1: catalog entries $left, signed deletions $signed"
  [ "$left|$signed" = "0|$(($(chapter_count "$1") + 1))" ]
}
# delete_unasked <recording> [days ago]: deleted 30 days after its end, without
# a cause and without the event of a request; the chapter rows go, the segment
# history stays. Without days ago the recording keeps its own times, so the
# chapters undelete derives from them are the ones it had, and its deletion is
# dated 30 days after its end. With days ago it ended that long ago, for a
# deletion the purge can already reach; its chapters then reach to its media's
# end, since its segments keep their own times.
delete_unasked() {
  local shift=''
  if [ -n "${2:-}" ]; then
    shift="UPDATE foghorn.artifacts SET started_at=started_at - (ended_at - (NOW() - INTERVAL '$2 days 1 hour')), ended_at=NOW() - INTERVAL '$2 days 1 hour' WHERE artifact_hash='${DVR[$1]}' AND $(of_tenant);"
  fi
  pg_fixture_diagnostic "$FOGHORN_A_DB" "$shift
    UPDATE foghorn.artifacts a SET status='deleted', deletion_cause=NULL, retention_until=d.ended_at + INTERVAL '30 days',
        updated_at=d.ended_at + INTERVAL '30 days 1 hour'
      FROM foghorn.artifacts d WHERE d.artifact_hash='${DVR[$1]}' AND a.artifact_hash IN ($(in_list "$1")) AND a.$(of_tenant);
    DELETE FROM foghorn.dvr_chapters WHERE artifact_hash='${DVR[$1]}'" >/dev/null
}
undelete() { # undelete <recording> [--apply]: the report in $work/undelete.json
  local r=$1
  shift
  # A failed call leaves no report, so no check reads the previous one.
  rm -f "$work/undelete.json"
  operator asset undelete "${DVR[$r]}" "$@" --output json >"$work/undelete.json" 2>"$work/undelete.err" && return 0
  sed 's/^/    /' "$work/undelete.err"
  return 1
}
# reports <recording> <jq>: $dvr, $chapters (hashes in order) and $pbs (their
# playback IDs) are bound.
reports() {
  # jq -e passes on an empty file, which is what a failed call leaves.
  [ -s "$work/undelete.json" ] || { echo '    no report from the last call'; return 1; }
  jq -e --arg dvr "${DVR[$1]}" --argjson chapters "$(chapter_hashes "$1" | jq -Rn '[inputs]')" \
    --argjson pbs "$(awk '{print $2}' <<<"${CHAPTERS[$1]}" | jq -Rn '[inputs]')" "$2" "$work/undelete.json" >/dev/null ||
    { jq -c . "$work/undelete.json"; return 1; }
}
statuses() { # statuses <recording>: the status of the recording and each chapter, in order
  local h out=''
  for h in "${DVR[$1]}" $(chapter_hashes "$1"); do
    out+="$(pg "$FOGHORN_A_DB" "SELECT COALESCE((SELECT status FROM foghorn.artifacts WHERE artifact_hash='$h' AND $(of_tenant)),'gone')") "
  done
  echo "${out% }"
}
has_statuses() { # has_statuses <recording> <expected>
  local got
  got=$(statuses "$1")
  echo "    $1: $got"
  [ "$got" = "$2" ]
}
inspected() { # inspected <recording> <jq over the report's asset>
  operator asset inspect "${DVR[$1]}" --output json >"$work/inspect.json" 2>"$work/inspect.err" || { sed 's/^/    /' "$work/inspect.err"; return 1; }
  jq -e ".asset | $2" "$work/inspect.json" >/dev/null || { jq -c '.asset | {status, deletion_cause, purge_verdict, deleted_at, retention_until, chapters: (.chapters | length)}' "$work/inspect.json"; return 1; }
}
# plays <playback id>: the operator probe resolves the chapter through viewer
# routing and reads HLS at its start, middle and end; any failed step, MP4
# included, is its first failure.
plays() {
  operator asset probe "$1" --output json >"$work/probe.json" 2>"$work/probe.err"
  local rc=$?
  echo "    probe $1: $(jq -c '{edge, first_failure, steps: [.steps[]? | {name, error}]}' "$work/probe.json" 2>/dev/null || sed -n 1p "$work/probe.err")"
  [ "$rc" = 0 ] && jq -e '(.first_failure // "") == "" and (.edge | length > 0) and (.steps as $s
    | all("HLS start", "HLS middle", "HLS end"; . as $n | any($s[]; .name == $n and (.error // "") == "")))' "$work/probe.json" >/dev/null
}
object_url() { # object_url <chapter hash>: s3://bucket/key of its media
  pg "$FOGHORN_A_DB" "SELECT regexp_replace(s3_url, '^(s3://[^/]+)/.*$', '\1') || '/' || active_object_key FROM foghorn.artifacts
    WHERE artifact_hash='$1' AND $(of_tenant) AND COALESCE(active_object_key,'') <> ''"
}
objects_kept() { # objects_kept <recording>: every chapter's media is still stored
  local h url
  for h in $(chapter_hashes "$1"); do
    url=$(object_url "$h")
    if [ -z "$url" ] || ! python3 -I "$STACK_LIB_DIR/s3-object.py" get "$url" "$work/kept.bin" >/dev/null 2>&1; then
      echo "    $h: media ${url:-unknown} not in storage"
      return 1
    fi
  done
}

log "the account keeps recordings forever; two recordings with one-minute chapters"
policy=$(gql '{mediaRetentionPolicy{defaultDvrRetentionDays bounds{maxRecordingRetentionDays}}}')
json_has "$policy" '.errors==null and .data.mediaRetentionPolicy.bounds.maxRecordingRetentionDays==0' ||
  { fail "the QA account's plan does not cap retention: $policy"; finish; }
PREVIOUS_DAYS=$(jq -c '.data.mediaRetentionPolicy.defaultDvrRetentionDays' <<<"$policy")
POLICY_SET=1
set_account_days 0 || { fail 'choose keep forever for recordings'; finish; }
for r in chapters aged; do
  s=$(create_stream "stack-undelete-$r-$(date +%s)" true)
  SID[$r]=$(jq -r '.id // empty' <<<"$s")
  UUID[$r]=$(jq -r '.streamId // empty' <<<"$s")
  KEY[$r]=$(jq -r '.streamKey // empty' <<<"$s")
  [ -n "${SID[$r]}" ] && [ -n "${UUID[$r]}" ] && [ -n "${KEY[$r]}" ] || { fail "createStream $r: $s"; finish; }
  set_fixed_chapters "${SID[$r]}" "$CHAPTER" || { fail "the stream of $r saves ${CHAPTER}s chapters"; finish; }
done
# Both start just after a chapter boundary: "aged" stops inside its first
# chapter, "chapters" in its third.
sleep_until $(($(next_chapter_boundary "$CHAPTER" "$(date +%s)") + 2))
for r in chapters aged; do
  PUB[$r]=$(publish_until_admitted "$EDGE_A_RTMP" "${KEY[$r]}" 640x360 15 "${PUSH[$r]}") || { fail "publisher of $r was not admitted"; finish; }
done
for r in chapters aged; do
  wait_publisher "${PUB[$r]}" $((PUSH[$r] + 120)) || { fail "publisher of $r did not end"; finish; }
  PUB[$r]=''
done
eventually "$RECLAIM_BOUND" 'the recording "chapters" has three chapters and no segments left' recorded chapters 3 || finish
eventually "$RECLAIM_BOUND" 'the recording "aged" has its chapter and no segments left' recorded aged 1 || finish
for r in chapters aged; do
  eventually 120 "$r and its chapters are kept forever, as the account chose" kept_forever "$r" || finish
done

ranges() { # ranges <recording>: its chapter rows, as RANGES holds them
  pg "$FOGHORN_A_DB" "SELECT string_agg(concat_ws(' ', chapter_id, start_ms, end_ms, COALESCE(actual_media_start_ms::text,'-'),
      COALESCE(actual_media_end_ms::text,'-'), segment_count, has_gaps, COALESCE(source_max_sequence::text,'-'),
      COALESCE(source_omitted_sequences::text,'{}'), playback_artifact_hash, playback_id), E'\n' ORDER BY start_ms)
    FROM foghorn.dvr_chapters WHERE artifact_hash='${DVR[$1]}' AND state='reclaimed'"
}
stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" a || { fail 'configure the CLI for cell A'; finish; }
for r in chapters aged; do
  RANGES[$r]=$(ranges "$r")
  echo "    $r chapter rows:"
  sed 's/^/      /' <<<"${RANGES[$r]}"
  while read -r hash playback; do
    eventually 300 "$r chapter $hash plays at its start, middle and end before the deletion" plays "$playback"
  done <<<"${CHAPTERS[$r]}"
done

log "both recordings are deleted 30 days after their end, against the choice"
delete_unasked chapters || { fail 'delete "chapters" without asking'; finish; }
delete_unasked aged 61 || { fail 'delete "aged" without asking'; finish; }
for r in chapters aged; do eventually 420 "the catalog forgot $r" catalog_forgot "$r" || finish; done
# The purge reads a deletion only once it is older than its interval. Foghorn
# must not have run its first purge before that.
foghorn_started() { # the latest start of cell A's Foghorns, in Unix seconds
  local s latest=0 at
  for s in "${FOGHORN_A_SERVICES[@]}"; do
    at=$(docker inspect -f '{{.State.StartedAt}}' "$(container_of "$s")" 2>/dev/null) || return 1
    at=$(python3 -c 'import sys, datetime; print(int(datetime.datetime.fromisoformat(sys.argv[1][:19]).replace(tzinfo=datetime.timezone.utc).timestamp()))' "$at") || return 1
    [ "$at" -le "$latest" ] || latest=$at
  done
  echo "$latest"
}
started=$(foghorn_started) || { fail "read when cell A's Foghorns started"; finish; }
if [ $((started + PURGE_AFTER - $(date +%s))) -lt 300 ]; then
  echo "    cell A's Foghorns started at $started; restarting them so that the purge runs after the deletion is aged"
  stack_ctl_or_finish restart "${FOGHORN_A_SERVICES[@]}"
  for s in "${FOGHORN_A_SERVICES[@]}"; do eventually 120 "$s is healthy again" stack_healthy "$s" || finish; done
  started=$(foghorn_started) || { fail "read when cell A's Foghorns started"; finish; }
fi
pg_fixture_diagnostic "$FOGHORN_A_DB" "UPDATE foghorn.artifacts SET updated_at=NOW() - INTERVAL '31 days'
  WHERE artifact_hash IN ($(in_list aged)) AND $(of_tenant)" >/dev/null || { fail 'age the deletion of "aged"'; finish; }

log "chapters: undelete restores every chapter, the one whose object was lost once it is back"
stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" a || { fail 'configure the CLI for cell A'; finish; }
N=$(chapter_count chapters)
undelete chapters || { fail 'undelete "chapters" reports'; finish; }
check "the dry run names the recording and its $N chapters, kept forever, under their playback IDs" reports chapters \
  '.applied == false and .retention_until == null and (.refused | length) == 0
    and ([.media[] | select(.artifact_type == "dvr") | .artifact_hash] == [$dvr])
    and ([.media[] | select(.artifact_type == "chapter") | .artifact_hash] == $chapters)
    and ([.media[] | select(.artifact_type == "chapter") | .playback_id] == $pbs) and all(.media[]; .playback_id_kept)'
check 'the dry run restored nothing' has_statuses chapters "$(printf 'deleted%.0s ' $(seq 0 "$N") | sed 's/ $//')"
check 'inspect says retention deleted it, with every chapter, and its bytes wait for the check of the choice' inspected chapters \
  ".status == \"deleted\" and .deletion_cause == \"retention\" and (.purge_verdict // \"\") == \"\" and (.chapters | length) == $N"

LOST=$(chapter_hashes chapters | sed -n 2p)
LOST_PB=$(awk 'NR == 2 {print $2}' <<<"${CHAPTERS[chapters]}")
url=$(object_url "$LOST")
[ -n "$url" ] || { fail "the object of chapter $LOST is unknown"; finish; }
key=${url#s3://*/}
python3 -I "$STACK_LIB_DIR/s3-take-object.py" "$url" "$work/original" || { fail "remove $url"; finish; }
size=$(wc -c <"$work/original" | tr -d ' ')
expected=''
for i in $(seq 0 "$N"); do
  if [ "$i" = 2 ]; then expected+='deleted '; elif [ "$i" = 0 ]; then expected+='completed '; else expected+='ready '; fi
done
undelete chapters --apply || { fail 'undelete "chapters" --apply with a lost object'; finish; }
check "the recording and the other $((N - 1)) chapters are restored; the lost one is named with its key, place and $size bytes" reports chapters \
  ".applied and (.refused | length) == 1 and (.refused[0] | .artifact_hash == \$chapters[1] and .needs_reupload
      and .object_key == \"$key\" and .object_url == \"$url\" and (.expected_size_bytes | tonumber) == $size)
    and ([.media[].artifact_hash] | sort) == ([\$dvr] + \$chapters[0:1] + \$chapters[2:] | sort)"
check 'the chapter whose object is lost stays deleted, the others are back' has_statuses chapters "${expected% }"

python3 -I "$STACK_LIB_DIR/s3-put-object.py" "$url" "$work/original" || { fail "put the copy back at $url"; finish; }
undelete chapters --apply || { fail 'undelete "chapters" --apply once the object is back'; finish; }
check 'the chapter put back from the copy is restored under its playback ID' reports chapters \
  ".applied and (.refused | length) == 0 and (.media | length) == 1 and .media[0].artifact_hash == \$chapters[1]
    and .media[0].playback_id == \"$LOST_PB\" and .media[0].playback_id_kept"
check 'a repeated undelete finds nothing left to do' undelete chapters --apply
check 'the repeat restored nothing more' reports chapters '(.media | length) == 0 and (.refused | length) == 0'

log "chapters: kept forever, not purgeable, and every chapter plays"
check 'the recording and every chapter are kept forever at the cell and in the catalog' kept_forever chapters
check 'inspect shows the recording as it was: no deletion, no purge verdict, no retention date' inspected chapters \
  '.status == "completed" and .deleted_at == null and (.deletion_cause // "") == "" and (.purge_verdict // "") == "" and .retention_until == null'
rebuilt=$(pg "$FOGHORN_A_DB" "SELECT string_agg(playback_artifact_hash || ' ' || playback_id, E'\n' ORDER BY start_ms) FROM foghorn.dvr_chapters
  WHERE artifact_hash='${DVR[chapters]}' AND state='reclaimed'")
# The cell's chapter rows are what undelete rebuilds; the probe below can find a
# chapter's media through its catalog entry without them, so this check, not the
# probe, shows that the recording has its chapters again.
check 'the recording has every chapter again, under its old playback ID' [ "$rebuilt" = "${CHAPTERS[chapters]}" ]
now=$(ranges chapters)
echo "    chapter rows now:"
sed 's/^/      /' <<<"$now"
same_rows() { # same_rows <recorded> <now>: names each field that differs
  [ "$1" = "$2" ] && return 0
  paste -d'\n' <(printf '%s\n' "$1") <(printf '%s\n' "$2") | awk 'BEGIN { split("chapter_id start_ms end_ms actual_media_start_ms actual_media_end_ms segment_count has_gaps source_max_sequence source_omitted_sequences playback_artifact_hash playback_id", f, " ") }
    NR % 2 { split($0, a, " "); next }
    { n = split($0, b, " "); for (i = 1; i <= n; i++) if (a[i] != b[i]) printf "      chapter %s %s: recorded %s, rebuilt %s\n", a[1], f[i], a[i], b[i] }'
  return 1
}
check 'every rebuilt chapter row equals the row it was recorded with, field by field' same_rows "${RANGES[chapters]}" "$now"
while read -r hash playback; do
  eventually 300 "chapter $hash plays at its start, middle and end through viewer routing" plays "$playback"
done <<<"${CHAPTERS[chapters]}"

log "aged: the purge keeps what the customer chose to keep"
judged() { # the purge decided on the aged chapter, or freed it
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT COALESCE((SELECT COALESCE(purge_verdict,'none') FROM foghorn.artifacts
    WHERE artifact_hash='$(chapter_hashes aged)' AND $(of_tenant)),'gone')")
  echo "    aged chapter: verdict $row"
  [ "$row" != none ]
}
eventually $((started + PURGE_AFTER + 600 - $(date +%s))) 'the purge ran over the aged deletion' judged || finish
# The verdict and the purge of the same pass are seconds apart.
sleep 60
check 'the purge kept the rows of the media deleted against the choice, with the verdict keep' [ \
  "$(pg "$FOGHORN_A_DB" "SELECT string_agg(status || ' ' || COALESCE(purge_verdict,'-'), ',') FROM foghorn.artifacts
    WHERE artifact_hash IN ($(in_list aged)) AND $(of_tenant)")" = 'deleted keep,deleted keep' ]
check 'the purge kept the stored media' objects_kept aged
check 'inspect says its bytes stay' inspected aged '.status == "deleted" and .deletion_cause == "retention" and .purge_verdict == "keep"'
undelete aged --apply || fail 'undelete "aged" --apply'
check 'undelete brings the kept recording and its chapter back' reports aged \
  '.applied and (.refused | length) == 0 and ([.media[].artifact_hash] | sort) == ([$dvr] + $chapters | sort) and all(.media[]; .playback_id_kept)'
check 'it is kept forever, with no verdict left' kept_forever aged
eventually 300 'the aged chapter plays through viewer routing' plays "$(awk '{print $2}' <<<"${CHAPTERS[aged]}")"
finish
