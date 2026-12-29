#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, writes objects into the media bucket, ages bucket listings through the S3 fault proxy, changes the account's upload retention and marks a VOD deleted in Foghorn's database
# tenant: qa
# concurrency: parallel lock:s3-proxy
# services: bridge chandler cli commodore foghorn livepeer
# An operator removes objects that no record names with
# `storage audit --records --reclaim --confirm <digest>`. Cell A's bucket holds
# a .dtsh-only VOD directory and a thumbnail directory with no Foghorn row or
# Commodore entry, a stream thumbnail directory under a UUID Commodore does not
# know, a live VOD, a VOD of a keep-forever account that retention deleted after
# the 30-day substitute and whose catalog entry is gone, and a .dtsh-only
# directory written just now. The S3 proxy reports every one of them but the
# fresh one as written three days ago. The dry run lists only the old orphan
# and the stream thumbnail; the reclaim removes exactly their five objects; the
# live, the retention-deleted and the fresh objects stay, and the
# retention-deleted VOD can still be brought back.
# Catches: the records reclaim refused, or removing objects a record, a
# restore or a recent write still needs.
. "$(dirname "$0")/../lib.sh"
need curl ffmpeg jq python3 psql || finish
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
[ -n "${STACK_THUMBNAIL_FAULT_URL:-}" ] && [ -n "${SERVICE_TOKEN:-}" ] || { blocked 'the S3 fault proxy and its control credential are required'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

BUCKET=fw-stack-central-primary
work=$(mktemp -d "$STACK_STATE_DIR/storage-reclaim.XXXXXX")
stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" || { fail 'configure CLI context'; finish; }
rm -f "$work/cli-auth.env"
proxy() {
  curl -fsS -m 10 -H "Authorization: Bearer $SERVICE_TOKEN" -H 'Content-Type: application/json' "$@" "$STACK_THUMBNAIL_FAULT_URL"
}
s3_delete() {
  python3 -I - "$BUCKET" "$1" "$STACK_LIB_DIR/s3-prefix-empty.py" <<'PY'
import importlib.util, sys
spec = importlib.util.spec_from_file_location("s3", sys.argv[3])
s3 = importlib.util.module_from_spec(spec)
spec.loader.exec_module(s3)
s3.signed_request("DELETE", sys.argv[1], sys.argv[2])
PY
}
live_id='' purged_id='' fresh_key='' policy_set=0 previous_days=null previous_policy='' account_set=0 account_policy=''
cleanup() {
  proxy -d '{"age":{"prefixes":[],"seconds":0}}' >/dev/null 2>&1
  [ "$policy_set" = 0 ] || restore_policy
  [ "$account_set" = 0 ] || restore_account_policy
  local id
  for id in "$live_id" "$purged_id"; do
    [ -n "$id" ] && gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" >/dev/null
  done
  [ -n "$fresh_key" ] && s3_delete "$fresh_key" >/dev/null 2>&1
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT
proxy -d '{"age":{"prefixes":[],"seconds":0}}' >/dev/null || { blocked 'the S3 fault proxy control port is unreachable'; finish; }

jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the stack operator'; finish; }
operator_token=$(awk '$6=="access_token"{print $7}' "$work/operator.cookies" | tail -1)
[ -n "$operator_token" ] || { fail 'operator session missing'; finish; }
cli() { FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" "$@"; }

set_vod_days() { # set_vod_days <days|null>: the account's retention for new uploads; null inherits the default
  local response
  response=$(gql 'mutation($i:SetMediaRetentionPolicyInput!){setMediaRetentionPolicy(input:$i){__typename ... on MediaRetentionPolicy{defaultVodRetentionDays} ... on ValidationError{message}}}' \
    "$(jq -cn --argjson d "$1" '{i:({targetType:"VOD"} + (if $d == null then {clear:true} else {days:$d} end))}')" "$(session_token)") || return 1
  json_has "$response" ".errors==null and .data.setMediaRetentionPolicy.defaultVodRetentionDays==$1" ||
    { echo "    setMediaRetentionPolicy: $response"; return 1; }
}
# The mutation always leaves a row with a fresh updated_at, and the fixture below backdates it: cleanup puts back the
# row as it was, or removes it when the account had none.
policy_row() {
  pg_fixture_diagnostic commodore "SELECT row_to_json(p) FROM commodore.tenant_media_retention_policies p
    WHERE tenant_id = '$STACK_TENANT_ID'"
}
put_policy_row() { # put_policy_row <row json|empty>: exactly this row, or no row
  if [ -z "$1" ]; then
    pg_fixture_diagnostic commodore "DELETE FROM commodore.tenant_media_retention_policies WHERE tenant_id = '$STACK_TENANT_ID'" >/dev/null
  else
    pg_fixture_diagnostic commodore "INSERT INTO commodore.tenant_media_retention_policies SELECT * FROM
      json_populate_record(NULL::commodore.tenant_media_retention_policies,
        convert_from(decode('$(printf '%s' "$1" | base64 | tr -d '\n')', 'base64'), 'UTF8')::json)
      ON CONFLICT (tenant_id) DO UPDATE SET
      default_vod_retention_days = EXCLUDED.default_vod_retention_days, default_dvr_retention_days = EXCLUDED.default_dvr_retention_days,
      default_clip_retention_days = EXCLUDED.default_clip_retention_days, keep_vod_originals = EXCLUDED.keep_vod_originals,
      updated_by = EXCLUDED.updated_by, created_at = EXCLUDED.created_at, updated_at = EXCLUDED.updated_at" |
      grep -qx 'INSERT 0 1'
  fi
}
restore_policy() {
  policy_set=0
  set_vod_days "$previous_days" || fail "restore the account's upload retention"
  put_policy_row "$previous_policy" || fail "restore the account's retention policy row"
  local after
  after=$(policy_row)
  echo "    retention policy row before: ${previous_policy:-<none>}"
  echo "    retention policy row after:  ${after:-<none>}"
  check "the account's retention policy row is as it was before the scenario" [ "$after" = "$previous_policy" ]
}
restore_account_policy() {
  account_set=0
  put_policy_row "$account_policy" || fail "put back the account's own retention policy row"
  local after
  after=$(policy_row)
  echo "    account's own retention policy row: ${account_policy:-<none>}"
  echo "    after the scenario:                 ${after:-<none>}"
  check "the account's own retention policy row is back" [ "$after" = "$account_policy" ]
}
account_policy=$(policy_row) || { fail "read the account's own retention policy row"; finish; }
account_set=1
# The scenario starts from a choice of its own on every column, so its restore has to write a whole row back; putting
# back the account's own state afterwards covers an account without a row.
put_policy_row "$(jq -cn --arg t "$STACK_TENANT_ID" '{tenant_id:$t, default_vod_retention_days:17,
  default_dvr_retention_days:23, default_clip_retention_days:11, keep_vod_originals:true,
  updated_by:"0f0e0d0c-0b0a-4908-8706-050403020100", created_at:"2026-01-02T03:04:05.678901",
  updated_at:"2026-02-03T04:05:06.789012"}')" || { fail 'give the account a retention policy row of its own'; finish; }
previous_days=$(gql '{mediaRetentionPolicy{defaultVodRetentionDays}}' '{}' "$(session_token)" | jq -c '.data.mediaRetentionPolicy.defaultVodRetentionDays') ||
  { fail "read the account's upload retention"; finish; }
previous_policy=$(policy_row) || { fail "read the account's retention policy row"; finish; }
seeded=false
json_has "$previous_policy" '.default_vod_retention_days==17 and .default_dvr_retention_days==23 and
  .default_clip_retention_days==11 and .keep_vod_originals==true' && [ "$previous_days" = 17 ] && seeded=true
check 'the scenario starts from a retention policy row on every column' "$seeded"
policy_set=1
set_vod_days 0 || { fail 'choose keep forever for uploads'; finish; }

render_mp4 "$work/fixture.mp4" 640x360 10 6 || { fail 'render the VOD fixture'; finish; }
live=$(upload_vod "$work/fixture.mp4" 'records reclaim: live VOD') || { fail 'upload the live VOD'; finish; }
purged=$(upload_vod "$work/fixture.mp4" 'records reclaim: wrongly expired VOD') || { fail 'upload the VOD retention deletes'; finish; }
live_id=$(jq -er '.id' <<<"$live") && purged_id=$(jq -er '.id' <<<"$purged") || { fail 'VOD ids missing'; finish; }
live_hash=$(jq -er '.artifactHash' <<<"$live") && purged_hash=$(jq -er '.artifactHash' <<<"$purged") || { fail 'artifact hashes missing'; finish; }
stored() { # stored <hash>: the VOD's active media and index are listed
  cli asset inspect "$1" --output json 2>/dev/null |
    jq -e '.asset.inventory_status == "listed" and (.asset.objects | any(.role == "active")) and (.asset.objects | any(.role == "index"))' >/dev/null
}
eventually 420 'the live VOD is stored with its index' stored "$live_hash" || finish
eventually 420 'the second VOD is stored with its index' stored "$purged_hash" || finish

orphan=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
fresh=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
# Thumbnails of a stream sit under its UUID; Commodore knows none by this one.
gone_stream=$(python3 -c 'import uuid; print(uuid.uuid4())')
printf 'DTSH' >"$work/index.dtsh"
orphan_keys=("vod/$STACK_TENANT_ID/$orphan/$orphan.mov.dtsh" "thumbnails/$orphan/v/tok/poster.jpg" "thumbnails/$orphan/v/tok/sprite.jpg" "thumbnails/$orphan/v/tok/sprite.vtt" "thumbnails/$gone_stream/v/tok/poster.jpg")
fresh_key="vod/$STACK_TENANT_ID/$fresh/$fresh.mov.dtsh"
for key in "${orphan_keys[@]}" "$fresh_key"; do
  python3 -I "$STACK_LIB_DIR/s3-put-object.py" "s3://$BUCKET/$key" "$work/index.dtsh" || { fail "seed $key"; finish; }
done
aged=$(jq -cn --arg t "$STACK_TENANT_ID" --arg o "$orphan" --arg l "$live_hash" --arg p "$purged_hash" --arg g "$gone_stream" \
  '{age:{seconds:259200,prefixes:(([$o,$l,$p] | map("vod/\($t)/\(.)/", "thumbnails/\(.)/")) + ["thumbnails/\($g)/"])}}')
check 'bucket listings show the orphan, stream thumbnail, live and expired directories as three days old' proxy -d "$aged" -o /dev/null

# Retention deletes the second VOD the way a release that gave keep-forever uploads the 30-day substitute did: 30
# days and an hour after its upload, without a cause. Its row stays as the record a restore needs, and the catalog
# forgets the entry, so Commodore no longer knows the hash when the reclaim asks.
# The customers whose uploads were deleted had chosen keep forever (0 days) before uploading, so their policy row is
# older than the upload: Commodore takes a 30-day horizon on an upload made under an older choice as the substitute.
pg_fixture_diagnostic commodore "UPDATE commodore.tenant_media_retention_policies SET updated_at = NOW() - INTERVAL '31 days'
  WHERE tenant_id = '$STACK_TENANT_ID'" | grep -qx 'UPDATE 1' ||
  { fail "date the account's keep-forever choice before the upload"; finish; }
pg_fixture_diagnostic "$FOGHORN_A_DB" "UPDATE foghorn.artifacts SET created_at = NOW() - INTERVAL '30 days 1 hour',
  status = 'deleted', deletion_cause = NULL, retention_until = NOW() - INTERVAL '1 hour', updated_at = NOW()
  WHERE artifact_hash = '$purged_hash' AND tenant_id = '$STACK_TENANT_ID'" | grep -qx 'UPDATE 1' ||
  { fail 'delete the second VOD as the substitute retention did'; finish; }
catalog_forgot() { # the catalog entry is gone and the cell holds its signed deletion
  [ "$(pg commodore "SELECT count(*) FROM commodore.vod_assets WHERE vod_hash = '$purged_hash'")" = 0 ] &&
    [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.media_object_authority_projection
      WHERE artifact_hash = '$purged_hash' AND lifecycle = 'tombstone'")" -ge 1 ]
}
eventually 420 'the catalog forgot the deleted VOD' catalog_forgot || finish

orphan_json=$(printf '%s\n' "${orphan_keys[@]}" | jq -R . | jq -sc 'sort')
if cli storage audit --records --cluster "$CELL_A_CLUSTER" --output json >"$work/dry.json" 2>"$work/dry.err"; then
  check 'the dry run lists exactly the orphan objects' jq -e --argjson want "$orphan_json" '[.reclaim[]?.key] | sort == $want' "$work/dry.json"
  check 'the dry run names its list with a digest' jq -e '.reclaim_digest | type == "string" and length == 16' "$work/dry.json"
  check 'the fresh orphan is kept as a recent write' jq -e --arg a "$fresh" \
    '.assets | any(.asset_key == $a and .record == "no_record" and (.keep_reason | test("24 hours")))' "$work/dry.json"
  check 'the live and expired VODs are not listed' jq -e --arg l "$live_hash" --arg p "$purged_hash" \
    '[.reclaim[]?.key | select(contains($l) or contains($p))] | length == 0' "$work/dry.json"
  check 'nothing was enqueued by the dry run' jq -e '(.records_enqueued // 0) == 0 and .enqueued == 0' "$work/dry.json"
else
  fail 'records dry run'
  cat "$work/dry.err" >&2
fi
digest=$(jq -r '.reclaim_digest // empty' "$work/dry.json" 2>/dev/null)

if cli storage audit --records --reclaim --cluster "$CELL_A_CLUSTER" --output json >"$work/no-confirm.json" 2>"$work/no-confirm.err"; then
  fail 'a records reclaim without the dry run digest was refused'
else
  check 'a records reclaim without the dry run digest was refused' grep -q -- '--confirm <reclaim digest>' "$work/no-confirm.err"
fi
if cli storage audit --records --reclaim --confirm "${digest:-0000000000000000}" --cluster "$CELL_A_CLUSTER" --output json >"$work/reclaim.json" 2>"$work/reclaim.err"; then
  check 'the reclaim enqueued exactly the orphan objects' jq -e --argjson want "$orphan_json" \
    '.records_enqueued == 5 and ([.reclaim[] | select(.role == "enqueued") | .key] | sort == $want)' "$work/reclaim.json"
else
  fail 'records reclaim with the dry run digest'
  cat "$work/reclaim.err" >&2
fi

orphan_gone() {
  python3 -I "$STACK_LIB_DIR/s3-prefix-empty.py" "$BUCKET" "vod/$STACK_TENANT_ID/$orphan/" 2>/dev/null &&
    python3 -I "$STACK_LIB_DIR/s3-prefix-empty.py" "$BUCKET" "thumbnails/$orphan/" 2>/dev/null &&
    python3 -I "$STACK_LIB_DIR/s3-prefix-empty.py" "$BUCKET" "thumbnails/$gone_stream/" 2>/dev/null
}
eventually 180 'the cleanup queue deleted the orphan objects' orphan_gone
for prefix in "vod/$STACK_TENANT_ID/$live_hash/" "vod/$STACK_TENANT_ID/$purged_hash/" "vod/$STACK_TENANT_ID/$fresh/"; do
  if python3 -I "$STACK_LIB_DIR/s3-prefix-empty.py" "$BUCKET" "$prefix" 2>/dev/null; then
    fail "objects under $prefix survive the reclaim"
  else
    pass "objects under $prefix survive the reclaim"
  fi
done
check 'the live VOD is still stored' stored "$live_hash"

if cli asset undelete "$purged_hash" --apply --output json >"$work/undelete.json" 2>"$work/undelete.err"; then
  check 'the VOD retention deleted is brought back after the reclaim' jq -e '.applied == true' "$work/undelete.json"
  eventually 60 'the restored VOD is stored with its index' stored "$purged_hash"
else
  fail 'bring back the VOD retention deleted'
  cat "$work/undelete.err" >&2
fi
restore_policy
restore_account_policy
finish
