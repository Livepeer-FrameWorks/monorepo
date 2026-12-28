#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, moves retention dates and deletes recordings in Foghorn's and Commodore's databases, removes a stored object and restarts every Foghorn
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn purser
# An account chooses to keep its recordings forever. Automatic recordings run on
# edge A and edge B; a third stream overrides the choice with 14 days; a fourth
# recording is made while the plan caps retention at 7 days. Each recording, its
# chapter and its catalog entry get the retention that applies to it.
# Then every Foghorn restarts, and shortly before its retention scan the two
# keep-forever recordings get a date in the past: in cell A only at the cell, in
# cell B also with a catalog entry that says the choice could not be read when
# the recording was made. The 14-day recording is made to have ended 15 days
# ago. The scan keeps the first two, which are kept forever again, and deletes
# the third.
# Then both keep-forever recordings are deleted the way a release that did not
# ask for the choice did it: 30 days after their end, with their chapters and
# without a recorded cause. In each cell the operator finds them with
# `cluster diagnose media-retention` and `asset inspect`, and a dry run of
# `asset undelete` names what it would restore and changes nothing. In cell A the
# chapter's object is lost first: undelete then names its place and size and
# restores nothing, and works once the original is back. After --apply the
# chapter plays under its old playback ID through every Foghorn of both cells.
# Undelete refuses the 14-day recording, whose retention ended as chosen, and the
# capped recording, which the customer deletes. The purge first runs an hour
# after Foghorn starts, so the scenario waits for the files of the requested
# deletion only with STACK_RETENTION_PURGE=1.
# Catches: automatic recordings of a keep-forever account that got 30 days and
# were deleted, and deleted recordings that no command could bring back.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 psql || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'moving retention dates needs an isolated stack'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

PUSH=${STACK_RETENTION_PUSH_SECONDS:-45}
RECLAIM_BOUND=${STACK_RETENTION_RECLAIM_SECONDS:-1500}
WAIT_FOR_PURGE=${STACK_RETENTION_PURGE:-0}
# Foghorn's retention scan first runs 5 minutes after it starts.
SCAN_AFTER=300
# A daily chapter: the stop closes the one chapter the push recorded.
CHAPTER_SECONDS=86400
work=$(mktemp -d "$STACK_STATE_DIR/retention-choice.XXXXXX")

# The recordings: forever-a and forever-b by the account's choice, override by
# the stream's, capped by the plan's.
declare -A SID=() UUID=() KEY=() PUB=() DVR=() CHASH=() CPB=() ENDED=() FIRST_END=()
declare -A DB=([forever-a]=$FOGHORN_A_DB [forever-b]=$FOGHORN_B_DB [override]=$FOGHORN_A_DB [capped]=$FOGHORN_A_DB)
declare -A RTMP=([forever-a]=$EDGE_A_RTMP [forever-b]=$EDGE_B_RTMP [override]=$EDGE_A_RTMP [capped]=$EDGE_A_RTMP)
declare -A CELL=([forever-a]=a [forever-b]=b [override]=a [capped]=a)
POLICY_SET=0 CAP_SET=0 PREVIOUS_DAYS=null

set_account_days() { # set_account_days <days|null>: null inherits the system default; an account manager's right
  local response jwt
  jwt=$(session_token) || return 1
  response=$(gql 'mutation($i:SetMediaRetentionPolicyInput!){setMediaRetentionPolicy(input:$i){__typename ... on MediaRetentionPolicy{defaultDvrRetentionDays} ... on ValidationError{message}}}' \
    "$(jq -cn --argjson d "$1" '{i:({targetType:"DVR"} + (if $d == null then {clear:true} else {days:$d} end))}')" "$jwt") || return 1
  json_has "$response" ".errors==null and .data.setMediaRetentionPolicy.__typename==\"MediaRetentionPolicy\" and .data.setMediaRetentionPolicy.defaultDvrRetentionDays==$1" ||
    { echo "    setMediaRetentionPolicy: $response"; return 1; }
}

operator_token='' operator_since=0
# operator <cli arguments...>: the CLI in a session that outlives the scenario's
# waits; an access token lives 15 minutes.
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
in_cell() { # in_cell <a|b>: the CLI context reaches that cell
  if [ "$1" = b ]; then stack_cli_cluster_context "$work" "$CELL_B_CLUSTER" b; else stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" a; fi
}
plan_cap() { # plan_cap <entitlements arguments...>
  operator admin billing entitlements --tenant-id "$STACK_TENANT_ID" "$@" --reason 'stack retention cap' --output json >"$work/entitlements.json" 2>"$work/entitlements.err" ||
    { cat "$work/entitlements.err"; return 1; }
  wait_billing_entitlement_reconcile "$STACK_TENANT_ID"
}

cleanup() {
  local r
  for r in "${!PUB[@]}"; do [ -z "${PUB[$r]}" ] || stop_publisher "${PUB[$r]}"; done
  await_api
  [ "$CAP_SET" = 0 ] || plan_cap --unset recording_retention_days || fail 'remove the plan cap'
  [ "$POLICY_SET" = 0 ] || set_account_days "$PREVIOUS_DAYS" || fail "restore the account's retention"
  for r in "${!SID[@]}"; do [ -z "${SID[$r]}" ] || delete_stream "${SID[$r]}"; done
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT

new_stream() { # new_stream <recording>
  local s
  s=$(create_stream "stack-retention-$1-$(date +%s)" true)
  SID[$1]=$(jq -r '.id // empty' <<<"$s")
  UUID[$1]=$(jq -r '.streamId // empty' <<<"$s")
  KEY[$1]=$(jq -r '.streamKey // empty' <<<"$s")
  [ -n "${SID[$1]}" ] && [ -n "${UUID[$1]}" ] && [ -n "${KEY[$1]}" ] || { echo "    createStream: $s"; return 1; }
  set_fixed_chapters "${SID[$1]}" "$CHAPTER_SECONDS"
}
record() { # record <recording>...: publishes to each stream and waits for the ends
  local r
  for r in "$@"; do
    PUB[$r]=$(publish_until_admitted "${RTMP[$r]}" "${KEY[$r]}" 640x360 15 "$PUSH") || { fail "publisher of $r was not admitted"; finish; }
  done
  for r in "$@"; do
    wait_publisher "${PUB[$r]}" $((PUSH + 120)) || { fail "publisher of $r did not end"; finish; }
    PUB[$r]=''
  done
}
of_tenant() { printf "tenant_id='%s'" "$STACK_TENANT_ID"; }
# recorded <recording>: reads the recording's row; true when the ended recording's
# one chapter is ready and its segments are gone, as in any older recording.
recorded() {
  local row status state ready
  row=$(pg "${DB[$1]}" "SELECT a.artifact_hash, a.status, COALESCE(c.state,''), COALESCE(p.artifact_hash,''),
      COALESCE(p.status,''), COALESCE(c.playback_id,''), COALESCE(a.ended_at::text,'')
    FROM foghorn.artifacts a LEFT JOIN foghorn.dvr_chapters c ON c.artifact_hash=a.artifact_hash
    LEFT JOIN foghorn.artifacts p ON p.artifact_hash=c.playback_artifact_hash
    WHERE a.$(of_tenant) AND a.artifact_type='dvr' AND a.stream_id='${UUID[$1]}' ORDER BY a.created_at DESC, c.start_ms LIMIT 1")
  echo "    $1: ${row:-no recording}"
  IFS='|' read -r "DVR[$1]" status state "CHASH[$1]" ready "CPB[$1]" "ENDED[$1]" <<<"$row"
  case "$status$state" in *failed*) return 2 ;; esac
  [ "$status|$state|$ready" = 'completed|reclaimed|ready' ] && [ -n "${CPB[$1]}" ]
}
# kept <recording>: "<recording>|<chapter>|<catalog choice>": the hours after its
# end that the cell keeps each, or forever, and the days the catalog recorded.
kept() {
  local cell choice
  cell=$(pg "${DB[$1]}" "SELECT string_agg(COALESCE(round(EXTRACT(EPOCH FROM m.retention_until - a.ended_at) / 3600)::text, 'forever'), '|'
      ORDER BY (m.artifact_hash = a.artifact_hash) DESC)
    FROM foghorn.artifacts a JOIN foghorn.artifacts m ON m.artifact_hash IN ('${DVR[$1]}', '${CHASH[$1]}') AND m.tenant_id=a.tenant_id
    WHERE a.artifact_hash='${DVR[$1]}' AND a.$(of_tenant)")
  choice=$(pg commodore "SELECT CASE WHEN retention_unresolved THEN 'unknown' ELSE COALESCE(retention_choice_days::text,'none') END
      || CASE WHEN (retention_until IS NULL) = (retention_choice_days = 0) THEN '' ELSE ' with another date' END
    FROM commodore.dvr_recordings WHERE dvr_hash='${DVR[$1]}' AND $(of_tenant)")
  printf '%s|%s\n' "$cell" "$choice"
}
is_kept() { # is_kept <recording> <expected>
  local got
  got=$(kept "$1")
  echo "    $1: kept $got"
  [ "$got" = "$2" ]
}

log "the account keeps recordings forever; one stream chooses 14 days"
policy=$(gql '{mediaRetentionPolicy{defaultDvrRetentionDays bounds{maxRecordingRetentionDays}}}')
json_has "$policy" '.errors==null and .data.mediaRetentionPolicy.bounds.maxRecordingRetentionDays==0' ||
  { fail "the QA account's plan does not cap retention: $policy"; finish; }
PREVIOUS_DAYS=$(jq -c '.data.mediaRetentionPolicy.defaultDvrRetentionDays' <<<"$policy")
POLICY_SET=1
set_account_days 0 || { fail 'choose keep forever for recordings'; finish; }
for r in forever-a forever-b override; do new_stream "$r" || { fail "create the stream of $r"; finish; }; done
override=$(gql 'mutation($id:ID!){setStreamRetentionOverrides(input:{streamId:$id,dvrRetentionDaysOverride:14}){__typename ... on StreamRetentionOverrides{dvrRetentionDaysOverride}}}' \
  "$(jq -cn --arg id "${SID[override]}" '{id:$id}')")
json_has "$override" '.data.setStreamRetentionOverrides.dvrRetentionDaysOverride==14' || { fail "override the stream's retention: $override"; finish; }
next_midnight=$(next_chapter_boundary "$CHAPTER_SECONDS" "$(date +%s)")
[ $((next_midnight - $(date +%s))) -gt $((4 * PUSH + 900)) ] || sleep_until $((next_midnight + 5))
record forever-a forever-b override

log "a recording under a plan that caps retention at 7 days"
in_cell a || { fail 'configure the CLI for cell A'; finish; }
CAP_SET=1
plan_cap --set recording_retention_days=7 || { fail 'cap the plan'; finish; }
capped() { json_has "$(gql '{mediaRetentionPolicy{bounds{maxRecordingRetentionDays}}}')" '.data.mediaRetentionPolicy.bounds.maxRecordingRetentionDays==7'; }
eventually 60 'the account sees the 7-day cap' capped || finish
new_stream capped || { fail 'create the stream of capped'; finish; }
record capped
for r in forever-a forever-b override capped; do
  eventually "$RECLAIM_BOUND" "the recording $r has its chapter and no segments left" recorded "$r" || finish
done
if plan_cap --unset recording_retention_days; then CAP_SET=0; else fail 'remove the plan cap'; finish; fi

for r in forever-a forever-b; do FIRST_END[$r]=${ENDED[$r]}; done
eventually 60 'cell A keeps the recording forever, as the account chose' is_kept forever-a 'forever|forever|0' || finish
eventually 60 'cell B keeps the recording forever, as the account chose' is_kept forever-b 'forever|forever|0' || finish
eventually 60 "the stream's 14 days come before the account's choice" is_kept override '336|336|14' || finish
eventually 60 "the plan's 7 days cap the account's choice" is_kept capped '168|168|7'

log "a date in the past does not delete what the customer keeps"
RESTARTED=$(utc_now)
restarted_at=$(date +%s)
stack_ctl restart "${FOGHORN_SERVICES[@]}" || { fail 'restart the Foghorns'; finish; }
for service in "${FOGHORN_SERVICES[@]}"; do eventually 120 "$service is healthy again" stack_healthy "$service" || finish; done
# A minute before the scan, so that the scan meets the date before Commodore's
# own five-minute pass can have corrected it.
sleep_until $((restarted_at + SCAN_AFTER - 45))
passed() { # passed <recording> <ended> <until>: moves the end and the horizon at the cell
  pg_fixture_diagnostic "${DB[$1]}" "UPDATE foghorn.artifacts SET started_at=started_at - (ended_at - ($2)), ended_at=$2 WHERE artifact_hash='${DVR[$1]}' AND $(of_tenant);
    UPDATE foghorn.artifacts SET retention_until=$3 WHERE artifact_hash IN ('${DVR[$1]}','${CHASH[$1]}') AND $(of_tenant)" >/dev/null
}
pg_fixture_diagnostic commodore "UPDATE commodore.dvr_recordings SET retention_unresolved=true, retention_choice_days=NULL, retention_settled_at=NULL,
    retention_until=NOW() - INTERVAL '1 minute' WHERE dvr_hash='${DVR[forever-b]}' AND $(of_tenant)" >/dev/null || { fail 'make the choice unknown'; finish; }
passed forever-a ended_at "NOW() - INTERVAL '1 minute'" && passed forever-b ended_at "NOW() - INTERVAL '1 minute'" &&
  passed override "NOW() - INTERVAL '15 days'" "NOW() - INTERVAL '1 day'" || { fail 'move the retention dates'; finish; }
for service in "${FOGHORN_SERVICES[@]}"; do
  eventually 180 "$service ran its retention scan" log_has "$RESTARTED" 'Starting retention scan' "$service" || finish
done
deleted_for() { # deleted_for <recording> <cause>: the recording and its chapter
  local row
  row=$(pg "${DB[$1]}" "SELECT string_agg(status || ' ' || COALESCE(deletion_cause,'unknown'), '|') FROM foghorn.artifacts
    WHERE artifact_hash IN ('${DVR[$1]}','${CHASH[$1]}') AND $(of_tenant)")
  echo "    $1: $row"
  [ "$row" = "deleted $2|deleted $2" ]
}
eventually 120 'the recording whose 14 days are over is deleted' deleted_for override retention || finish
eventually 420 'cell A keeps the recording and its chapter forever again' is_kept forever-a 'forever|forever|0' || finish
eventually 420 'cell B keeps the recording whose choice was unknown' is_kept forever-b 'forever|forever|0' || finish
for r in forever-a forever-b; do
  check "$r and its chapter were not deleted" [ "$(pg "${DB[$r]}" "SELECT count(*) FROM foghorn.artifacts
    WHERE artifact_hash IN ('${DVR[$r]}','${CHASH[$r]}') AND status IN ('completed','ready')")" = 2 ]
done

# catalog_forgot <recording>: Commodore removed the entries and the cell holds
# the signed deletions, which carry the old playback IDs.
catalog_forgot() {
  local left signed
  left=$(pg commodore "SELECT (SELECT count(*) FROM commodore.dvr_recordings WHERE dvr_hash='${DVR[$1]}')
    + (SELECT count(*) FROM commodore.vod_assets WHERE vod_hash='${CHASH[$1]}')")
  signed=$(pg "${DB[$1]}" "SELECT count(DISTINCT artifact_hash) FROM foghorn.media_object_authority_projection
    WHERE artifact_hash IN ('${DVR[$1]}','${CHASH[$1]}') AND lifecycle='tombstone' AND $(of_tenant)")
  echo "    $1: catalog entries $left, signed deletions $signed"
  [ "$left|$signed" = '0|2' ]
}
# delete_unasked <recording>: 30 days after its end, without a cause and without
# the event of a request; the chapter rows go, the segment history stays.
delete_unasked() {
  pg_fixture_diagnostic "${DB[$1]}" "UPDATE foghorn.artifacts SET started_at=started_at - (ended_at - (NOW() - INTERVAL '30 days 1 hour')), ended_at=NOW() - INTERVAL '30 days 1 hour' WHERE artifact_hash='${DVR[$1]}' AND $(of_tenant);
    UPDATE foghorn.artifacts SET status='deleted', deletion_cause=NULL, retention_until=NOW() - INTERVAL '1 hour', updated_at=NOW()
      WHERE artifact_hash IN ('${DVR[$1]}','${CHASH[$1]}') AND $(of_tenant);
    DELETE FROM foghorn.dvr_chapters WHERE artifact_hash='${DVR[$1]}'" >/dev/null
}
undelete() { # undelete <recording> [--apply]: the report in $work/undelete.json
  local r=$1
  shift
  operator asset undelete "${DVR[$r]}" "$@" --output json >"$work/undelete.json" 2>"$work/undelete.err" && return 0
  sed 's/^/    /' "$work/undelete.err"
  return 1
}
reports() { jq -e --arg dvr "${DVR[$1]}" --arg chapter "${CHASH[$1]}" --arg pb "${CPB[$1]}" "$2" "$work/undelete.json" >/dev/null || { jq -c . "$work/undelete.json"; return 1; }; }
refuses() { # refuses <recording> <reason>
  if undelete "$1" --apply >/dev/null; then jq -c . "$work/undelete.json"; return 1; fi
  sed 's/^/    /' "$work/undelete.err"
  grep -qF "$2" "$work/undelete.err"
}
still_deleted() {
  [ "$(pg "${DB[$1]}" "SELECT count(*) FROM foghorn.artifacts WHERE artifact_hash IN ('${DVR[$1]}','${CHASH[$1]}') AND status='deleted'")" = 2 ]
}
audit() { # audit <jq over the cell's answer>: of this account
  operator cluster diagnose media-retention --tenant "$STACK_TENANT_ID" --output json >"$work/audit.json" 2>"$work/audit.err" ||
    { sed 's/^/    /' "$work/audit.err"; return 1; }
  jq -e --arg dvr "$1" ".[0] | $2" "$work/audit.json" >/dev/null || { jq -c '.[0].mismatches' "$work/audit.json"; return 1; }
}

BUCKET=''
for r in forever-a forever-b; do
  cell=${CELL[$r]}
  playback=${CPB[$r]}
  log "cell $cell: a recording deleted against the customer's choice comes back"
  in_cell "$cell" || { fail "configure the CLI for cell $cell"; finish; }
  delete_unasked "$r" || { fail "delete $r without asking"; finish; }
  eventually 420 "the catalog forgot $r" catalog_forgot "$r" || finish
  undelete "$r" || { fail "undelete $r reports"; finish; }
  check 'the dry run names the recording and its chapter, kept forever, with their playback IDs' reports "$r" \
    '.applied == false and .retention_until == null and (.refused | length) == 0 and ([.media[].artifact_hash] | sort) == ([$dvr, $chapter] | sort)
      and all(.media[]; .playback_id_kept) and any(.media[]; .artifact_hash == $chapter and .playback_id == $pb)'
  check 'the dry run restored nothing' still_deleted "$r"
  check 'inspect says retention deleted it' json_has "$(operator asset inspect "${DVR[$r]}" --output json 2>/dev/null)" \
    '.asset.status == "deleted" and .asset.deletion_cause == "retention" and (.asset.chapters | length) == 1'
  check 'the audit lists it as chosen forever' audit "${DVR[$r]}" '.mismatches | any(.artifact_hash == $dvr and .status == "deleted" and .choice == "forever")'

  if [ "$cell" = a ]; then
    key=$(pg "${DB[$r]}" "SELECT active_object_key FROM foghorn.artifacts WHERE artifact_hash='${CHASH[$r]}' AND $(of_tenant)")
    url=$(pg "${DB[$r]}" "SELECT s3_url FROM foghorn.artifacts WHERE artifact_hash='${CHASH[$r]}' AND $(of_tenant)")
    BUCKET=${url#s3://}
    BUCKET=${BUCKET%%/*}
    [ -n "$key" ] && [ -n "$BUCKET" ] || { fail "chapter object unknown (key $key, URL $url)"; finish; }
    python3 "$STACK_LIB_DIR/s3-take-object.py" "s3://$BUCKET/$key" "$work/original" || { fail "remove s3://$BUCKET/$key"; finish; }
    size=$(wc -c <"$work/original" | tr -d ' ')
    undelete "$r" --apply || { fail "undelete $r reports the lost object"; finish; }
    check "a lost object is named with its place and $size bytes" reports "$r" \
      "(.media | length) == 0 and (.refused | length) == 1 and (.refused[0] | .artifact_hash == \$chapter and .needs_reupload
        and .object_url == \"s3://$BUCKET/$key\" and (.expected_size_bytes | tonumber) == $size)"
    check 'nothing is restored without it' still_deleted "$r"
    python3 "$STACK_LIB_DIR/s3-put-object.py" "$(jq -r '.refused[0].object_url' "$work/undelete.json")" "$work/original" ||
      { fail 'put the original back'; finish; }
  fi

  undelete "$r" --apply || { fail "undelete $r --apply"; finish; }
  check 'the recording and its chapter are restored' reports "$r" '.applied and (.media | length) == 2 and (.refused | length) == 0'
  eventually 120 "$r is kept forever" is_kept "$r" 'forever|forever|0'
  eventually 120 'the restored recording has its chapter' recorded "$r"
  check 'the chapter kept its playback ID' [ "${CPB[$r]}" = "$playback" ]
  for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
    eventually 300 "the chapter plays under its old playback ID via $base" media_at "$base" "$playback"
  done
  check 'a repeated undelete finds nothing left to do' undelete "$r" --apply
  check 'the audit lists nothing of it' audit "${DVR[$r]}" '.error == null and (.mismatches | any(.artifact_hash == $dvr or .recording_hash == $dvr) | not)'
done
in_cell a || { fail 'configure the CLI for cell A'; finish; }

log "undelete refuses what the customer chose to let go"
eventually 420 'the catalog forgot the 14-day recording' catalog_forgot override || finish
check 'a recording whose retention ended as chosen stays deleted' refuses override "the customer's retention ended"
capped_key=$(pg "$FOGHORN_A_DB" "SELECT active_object_key FROM foghorn.artifacts WHERE artifact_hash='${CHASH[capped]}' AND $(of_tenant)")
answer=$(gql 'mutation($id:ID!){deleteDVR(dvrHash:$id){__typename}}' "$(jq -cn --arg id "${DVR[capped]}" '{id:$id}')")
json_has "$answer" '.data.deleteDVR.__typename=="DeleteSuccess"' || { fail "delete the capped recording: $answer"; finish; }
eventually 60 'the requested deletion is recorded as one, with its chapter' deleted_for capped other || finish
eventually 420 'the catalog forgot the requested recording' catalog_forgot capped || finish
check 'a recording deleted on request stays deleted' refuses capped 'deleted on request'
for r in override capped; do check "$r is still deleted" still_deleted "$r"; done

if [ "$WAIT_FOR_PURGE" = 1 ]; then
  log "the purge frees the files of the requested deletion"
  pg_fixture_diagnostic "$FOGHORN_A_DB" "UPDATE foghorn.artifacts SET updated_at=NOW() - INTERVAL '31 days'
    WHERE artifact_hash IN ('${DVR[capped]}','${CHASH[capped]}') AND $(of_tenant)" >/dev/null || { fail 'age the deletion'; finish; }
  purged() {
    [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.artifacts WHERE artifact_hash IN ('${DVR[capped]}','${CHASH[capped]}')")" = 0 ] &&
      python3 "$STACK_LIB_DIR/s3-prefix-empty.py" "$BUCKET" "$capped_key"
  }
  eventually $((restarted_at + 3600 + 600 - $(date +%s))) 'the rows and the chapter object of the requested deletion are gone' purged
else
  echo "    the purge of the requested deletion is not waited for (STACK_RETENTION_PURGE=1)"
fi

# The sweep compares each recording's chapters with its recorded range.
for r in forever-a forever-b; do
  pg_fixture_diagnostic "${DB[$r]}" "UPDATE foghorn.artifacts SET started_at=started_at + ('${FIRST_END[$r]}'::timestamp - ended_at), ended_at='${FIRST_END[$r]}' WHERE artifact_hash='${DVR[$r]}' AND $(of_tenant)" >/dev/null ||
    fail "put back the time of $r"
done
finish
