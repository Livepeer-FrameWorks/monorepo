#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, stops an edge's Helmsman and moves the end of the upload window in Foghorn's database
# concurrency: exclusive
# services: bridge chandler cli commodore edge foghorn livepeer purser quartermaster signalman
# A signed-up account records in both cells, clips one recording and uploads a
# VOD. The account is closed and both cells erase it while cell B's edge is
# offline. Cell A finishes. Cell B names the offline edge as remaining and keeps
# its rows until the edge is back and has deleted its files. Afterwards neither
# cell has a row, a thumbnail row or an edge file of the account, and another
# account's VOD still plays.
# Catches: an erasure that counts an unreachable edge as clean, one that waits
# for the 30-day retention of deleted media, files that a returning edge brings
# back, and an erasure that reaches another account.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg python3 openssl || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'stops an edge and edits a database'; finish; }
# shellcheck source=scripts/stack/operator-cli.sh
. "$STACK_LIB_DIR/operator-cli.sh"
STORE=${STACK_EDGE_STORAGE_DIR:-/data/storage}
EDGE_A=$STACK_EDGE_A_SERVICE EDGE_B=$STACK_EDGE_B_SERVICE
EDGE_B_NODE=$(edge_node_id "$EDGE_B")
[ -n "$EDGE_B_NODE" ] || { fail "node ID of $EDGE_B"; finish; }
RUN="erase-$(date +%s)-$RANDOM"
WORK="$STACK_STATE_DIR/$RUN"
mkdir -p "$WORK"
PUBS=() EDGE_B_DOWN=0
cleanup() {
  local p
  for p in "${PUBS[@]}"; do kill "$p" 2>/dev/null; done
  [ "$EDGE_B_DOWN" = 0 ] || helmsman_ctl start "$EDGE_B"
}
trap cleanup EXIT

log 'another account has a VOD'
render_mp4 "$WORK/source.mp4" 640x360 15 12 || { fail 'render the VOD source'; finish; }
OTHER=$(upload_vod "$WORK/source.mp4" 'stack erasure bystander')
OTHER_ID=$(jq -r '.id // empty' <<<"$OTHER")
OTHER_PB=$(jq -r '.playbackId // empty' <<<"$OTHER")
[ -n "$OTHER_ID" ] && [ -n "$OTHER_PB" ] || { fail "upload of the other account: $OTHER"; finish; }
other_ready() { [ "$(vod_status "$OTHER_ID")" = READY ]; }
eventually 300 'the other account has a ready VOD' other_ready || finish

log 'sign up the account that is erased'
EMAIL=$(test_email "$RUN") PASSWORD="Stack-$(openssl rand -hex 8)"
CODE=$(register_account "$EMAIL" "$PASSWORD" Stack Erasure)
[ "$CODE" = 201 ] || { fail "registration returned $CODE"; finish; }
eventually 60 'verification email delivered' mail_seen "$EMAIL" || finish
CODE=$(jq -cn --arg t "$(mail_token "$EMAIL")" '{token:$t}' |
  curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
[ "$CODE" = 200 ] || { fail "verification returned $CODE"; finish; }
CODE=$(jq -cn --arg e "$EMAIL" --arg p "$PASSWORD" --argjson b "$(bot_fields)" '{email:$e,password:$p} + $b' |
  curl -s -m 20 -c "$WORK/cookies" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login")
[ "$CODE" = 200 ] || { fail "login returned $CODE"; finish; }
TENANT=$(pg commodore "SELECT tenant_id FROM commodore.users WHERE email='$EMAIL'")
[[ "$TENANT" =~ ^[0-9a-f-]{36}$ ]] || { fail "tenant of $EMAIL: $TENANT"; finish; }
STACK_API_TOKEN=$(awk '$6=="access_token"{print $7}' "$WORK/cookies" | tail -1)
STACK_TENANT_ID=$TENANT
export STACK_API_TOKEN STACK_TENANT_ID
plan_active() { [ "$(pg purser "SELECT count(*) FROM purser.tenant_subscriptions WHERE tenant_id='$TENANT' AND status='active'")" = 1 ]; }
eventually 90 'the account has an active plan' plan_active || finish

log 'record in both cells, clip and upload'
STREAMS=()
for ingest in "$EDGE_A_RTMP" "$EDGE_B_RTMP"; do
  S=$(create_stream "$RUN-${#STREAMS[@]}" true)
  STREAMS+=("$(jq -r '.streamId // empty' <<<"$S")")
  SID=$(jq -r '.id // empty' <<<"$S") KEY=$(jq -r '.streamKey // empty' <<<"$S")
  [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
  [ -n "${CLIP_SOURCE:-}" ] || CLIP_SOURCE=$SID
  PUB=$(publish_until_admitted "$ingest" "$KEY" 640x360 15 240) || { fail "publisher at $ingest was not admitted"; finish; }
  PUBS+=("$PUB")
done
recorded() { # <db> <stream uuid>
  [ "$(pg "$1" "SELECT count(*) FROM foghorn.artifacts a JOIN foghorn.dvr_segments s USING (artifact_hash)
    WHERE a.tenant_id='$TENANT' AND a.stream_id='$2' AND s.status='uploaded'")" -ge 4 ] 2>/dev/null
}
eventually 180 'cell A stored part of a recording' recorded "$FOGHORN_A_DB" "${STREAMS[0]}" || finish
eventually 180 'cell B stored part of a recording' recorded "$FOGHORN_B_DB" "${STREAMS[1]}" || finish
CLIP=$(gql 'mutation($i:CreateClipInput!){createClip(input:$i){__typename ... on Clip{id clipHash} ... on ValidationError{message}}}' \
  "$(jq -cn --arg s "$CLIP_SOURCE" --argjson start "$(($(date +%s) - 20))" '{i:{streamId:$s,title:"stack erasure",mode:"DURATION",startUnix:$start,duration:10}}')")
CLIP_HASH=$(jq -r '.data.createClip.clipHash // empty' <<<"$CLIP")
[ -n "$CLIP_HASH" ] || { fail "createClip: $CLIP"; finish; }
VOD=$(upload_vod "$WORK/source.mp4" 'stack erased VOD')
VOD_ID=$(jq -r '.id // empty' <<<"$VOD") VOD_HASH=$(jq -r '.artifactHash // empty' <<<"$VOD")
[ -n "$VOD_ID" ] && [ -n "$VOD_HASH" ] || { fail "upload: $VOD"; finish; }
media_ready() {
  [ "$(vod_status "$VOD_ID")" = READY ] &&
    [ "$(pg "$FOGHORN_A_DB" "SELECT status FROM foghorn.artifacts WHERE artifact_hash='$CLIP_HASH' AND tenant_id='$TENANT'")" = ready ]
}
eventually 300 'the clip and the VOD are ready' media_ready || finish
HASHES=$(for db in "$FOGHORN_A_DB" "$FOGHORN_B_DB"; do pg "$db" "SELECT artifact_hash FROM foghorn.artifacts WHERE tenant_id='$TENANT'"; done | sort -u)
edge_files() { # <service>: paths under the edge's storage named after the account's media
  local hash
  stack_exec "$1" sh -c "find $STORE -maxdepth 4 2>/dev/null" >"$WORK/files" || return 1
  for hash in $HASHES; do grep -F "/$hash" "$WORK/files"; done
  return 0
}
FILES=$(edge_files "$EDGE_B")
check "cell B's edge has files of the account" [ -n "$FILES" ]

log "close the account and erase it while $EDGE_B is offline"
helmsman_ctl stop "$EDGE_B" || { fail "stop Helmsman on $EDGE_B"; finish; }
EDGE_B_DOWN=1
OPERATOR_JWT=$(jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c - -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" | awk '$6=="access_token"{print $7}' | tail -1)
[ -n "$OPERATOR_JWT" ] || { fail 'log in as the fixture operator'; finish; }
export FW_USER_TOKEN=$OPERATOR_JWT
NAME=$(operator_cli admin tenants get "$TENANT" --output json | jq -r '.tenant.name // empty')
CLOSED=$(operator_cli admin tenants deactivate "$TENANT" --yes --tenant-name "$NAME" --reason 'stack media erasure' --output json 2>&1) ||
  { fail "close the account: $CLOSED"; finish; }
for p in "${PUBS[@]}"; do kill "$p" 2>/dev/null; done
PUBS=()

erase() { # <foghorn service>: one pass; its answer, or the error
  # shellcheck disable=SC2016 # the container's shell expands it
  jq -cn --arg t "$TENANT" '{tenantId:$t,requestedByUserId:"stack-operator"}' | stack_exec commodore sh -c \
    'grpcurl -cacert "$GRPC_TLS_CA_PATH" -max-time 100 -H "authorization: Bearer $SERVICE_TOKEN" -d @ "$1:18019" foghorn.TenantControlService/EraseTenantMedia' sh "$1" 2>&1
}
pass_leaves() { # <foghorn service> <jq filter>: one pass whose answer the filter accepts
  local out
  out=$(erase "$1")
  echo "    $1: $(jq -c '[.remaining[]? | "\(.kind) \(.name // "") \(.count): \(.detail // "")"]' <<<"$out" 2>/dev/null || echo "$out")"
  jq -e "$2" <<<"$out" >/dev/null 2>&1
}
only() { printf '[.remaining[]?.kind] | unique == %s' "$1"; }
# The cell waits for uploads that were allowed before the deletion. Nothing here
# uploads any more, so the scenario ends that wait.
end_upload_window() {
  pg_fixture "$1" "UPDATE foghorn.tenant_erasures SET media_deleted_at = media_deleted_at - INTERVAL '31 minutes' WHERE tenant_id='$TENANT'" >/dev/null
}
eventually 420 'cell A deleted all media and waits only for late uploads' pass_leaves foghorn "$(only '["upload"]')" || finish
end_upload_window "$FOGHORN_A_DB"
eventually 180 'cell A holds nothing of the account' pass_leaves foghorn "$(only '[]')"
eventually 420 "cell B waits for $EDGE_B_NODE and names it" pass_leaves foghorn-b \
  "[.remaining[]? | select(.kind==\"edge_copy\") | .name] == [\"$EDGE_B_NODE\"] and ([.remaining[]? | select(.kind==\"artifact\" or .kind==\"catalog\")] == [])" || finish
rows() { pg "$1" "SELECT count(*) FROM foghorn.artifacts WHERE tenant_id='$TENANT'"; }
check 'cell B keeps the rows of what the offline edge still has' [ "$(rows "$FOGHORN_B_DB")" -gt 0 ]
LEFT=$(edge_files "$EDGE_B")
check 'the offline edge still has the files' [ -n "$LEFT" ]

log "$EDGE_B returns"
helmsman_ctl start "$EDGE_B" || { fail "start Helmsman on $EDGE_B"; finish; }
EDGE_B_DOWN=0
eventually 420 'cell B deleted all media and waits only for late uploads' pass_leaves foghorn-b "$(only '["upload"]')" || finish
end_upload_window "$FOGHORN_B_DB"
eventually 180 'cell B holds nothing of the account' pass_leaves foghorn-b "$(only '[]')"

no_files() {
  local service files
  for service in "$EDGE_A" "$EDGE_B"; do
    files=$(edge_files "$service") || return 1
    [ -z "$files" ] || { echo "    $service keeps: $(tr '\n' ' ' <<<"$files")"; return 1; }
  done
}
check 'no edge has a file of the account' no_files
# Longer than the reconciliation pass that indexes files edges report.
sleep 330
for cell in "foghorn $FOGHORN_A_DB" "foghorn-b $FOGHORN_B_DB"; do
  read -r service db <<<"$cell"
  check "no artifact of the account came back in $db" [ "$(rows "$db")" = 0 ]
  check "another pass finds nothing in $db" pass_leaves "$service" "$(only '[]')"
done
other_plays() { media_at "${FOGHORN_A_URLS%% *}" "$OTHER_PB" && media_at "${FOGHORN_B_URLS%% *}" "$OTHER_PB"; }
eventually 120 "the other account's VOD plays in both cells" other_plays
finish
