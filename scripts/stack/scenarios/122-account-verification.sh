#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# staging-needs: mailbox
# tenant: run
# concurrency: parallel lock:mail
# services: bridge cli commodore edge foghorn quartermaster
# A fresh Free signup ingests but is unverified: its sign-up email explains
# that, viewers are refused with STREAM_NOT_PUBLIC (reason tenant_unverified)
# while its owner's preview plays, and restream targets, pull streams and video
# imports are refused with ACCOUNT_VERIFICATION_REQUIRED and the verify URL. An
# operator verification opens public playback and restream targets; an operator
# unverify holds the account and closes public playback again.
# Catches: a trust level that never reaches the media plane, an owner who
# cannot preview, a verification refusal that loses its code or verify URL,
# and a hold that a later read does not report.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg python3 openssl || finish
need_mailbox || finish
run="verify122-$(date +%s)-$RANDOM"
export STACK_STATE_DIR="$STACK_STATE_DIR/$run"
mkdir -p "$STACK_STATE_DIR"
# shellcheck source=scripts/stack/operator-cli.sh
. "$STACK_LIB_DIR/operator-cli.sh"
# shellcheck source=scripts/stack/verification.sh
. "$STACK_LIB_DIR/verification.sh"
email=$(test_email "$run")
password="Stack-$(openssl rand -hex 8)"
cookies="$STACK_STATE_DIR/cookies"
SID="" PUB="" target=""
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
  retire_signup "$email"
}
trap 'rc=$?; cleanup || rc=1; exit "$rc"' EXIT

log 'sign up, confirm the email and log in'
code=$(register_account "$email" "$password" Stack Verify)
check 'registration accepted' [ "$code" = 201 ]
[ "$code" = 201 ] || finish
eventually 60 'sign-up email delivered' mail_seen "$email" || finish
if [ "$STACK_MAIL_MODE" = mailpit ]; then
  signup_mail=$(curl -s -m 10 "$MAILPIT_API/api/v1/search?query=to:$email" | jq -r '.messages[0].ID // empty')
  body=$(curl -s -m 10 "$MAILPIT_API/api/v1/message/$signup_mail" | jq -r '.Text // ""')
  check 'the sign-up email explains preview until verified' grep -q 'only you can watch them until you verify' <<<"$body"
  check 'the sign-up email links the verify page' grep -q '/account/verify' <<<"$body"
fi
code=$(jq -cn --arg t "$(mail_token "$email")" '{token:$t}' |
  curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
check 'email confirmation accepted' [ "$code" = 200 ]
code=$(jq -cn --arg e "$email" --arg p "$password" --argjson b "$(bot_fields)" '{email:$e,password:$p} + $b' |
  curl -s -m 20 -c "$cookies" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login")
check 'login accepted' [ "$code" = 200 ]
STACK_API_TOKEN=$(awk '$6=="access_token"{print $7}' "$cookies" | tail -1)
[ -n "$STACK_API_TOKEN" ] || { fail 'login returned no session'; finish; }
STACK_TENANT_ID=$(python3 - "$STACK_API_TOKEN" <<'PY'
import base64, json, sys
p = sys.argv[1].split('.')[1]
print(json.loads(base64.urlsafe_b64decode(p + '=' * (-len(p) % 4))).get('tenant_id', ''))
PY
)
[ -n "$STACK_TENANT_ID" ] || { fail 'session JWT has no tenant_id'; finish; }
export STACK_API_TOKEN STACK_TENANT_ID
tenant=$STACK_TENANT_ID
check 'a fresh signup is unverified' [ "$(account_verified)" = false ]

log 'the unverified tenant ingests; only its owner can watch'
S=$(create_stream "stack-verify-$run" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "create stream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900) || { fail 'the unverified tenant may ingest'; finish; }
pass 'the unverified tenant may ingest'

owner_url() {
  gql 'query($id:String!){resolveViewerEndpoint(contentId:$id){primary{url}}}' "$(jq -cn --arg id "$PB" '{id:$id}')" |
    jq -r '.data.resolveViewerEndpoint.primary.url // empty'
}
owner_preview_plays() {
  local url got
  url=$(owner_url)
  case "$url" in *fwpreview=*) ;; *) return 1 ;; esac
  got=$(segment_fetch "$url")
  case "$got" in 200\ *) [ "${got#200 }" -gt 0 ] ;; *) return 1 ;; esac
}
eventually 90 "the owner's preview plays real media" owner_preview_plays

public_refusal() { curl -s -m 10 -w '\n%{http_code}' "$FOGHORN_A_URL/play/$PB/hls"; }
not_public() {
  local result
  result=$(public_refusal)
  [ "${result##*$'\n'}" = 403 ] && json_has "${result%$'\n'*}" '.code == "STREAM_NOT_PUBLIC" and .reason == "tenant_unverified"'
}
check 'a public viewer is refused with STREAM_NOT_PUBLIC (tenant_unverified)' not_public
anonymous=$(curl -s -m 15 -H 'Content-Type: application/json' \
  --data "$(jq -cn --arg id "$PB" '{query:"query($id:String!){resolveViewerEndpoint(contentId:$id){primary{url}}}",variables:{id:$id}}')" "$BRIDGE_URL/graphql")
check 'an anonymous resolve is refused as not public' json_has "$anonymous" \
  '.errors[0].extensions.code == "STREAM_NOT_PUBLIC" and .errors[0].extensions.reason == "tenant_unverified"'

verification_refusal='.errors[0].extensions.code == "ACCOUNT_VERIFICATION_REQUIRED" and (.errors[0].extensions.verify_url | endswith("/account/verify")) and (.errors[0].message | startswith("Verify your account"))'
create_target() {
  gql 'mutation($id:ID!,$input:CreatePushTargetInput!){createPushTarget(streamId:$id,input:$input){id}}' \
    "$(jq -cn --arg id "$SID" --arg uri "rtmp://$(push_target_host a):1935/live/stack-verify-$run" '{id:$id,input:{name:"stack122",platform:"custom",targetUri:$uri,videoChoice:"AUTO"}}')"
}
refused=$(create_target)
check 'a restream target is refused with ACCOUNT_VERIFICATION_REQUIRED and the verify URL' json_has "$refused" "$verification_refusal"
pull=$(gql 'mutation($i:CreateStreamInput!){createStream(input:$i){__typename ... on Stream{id} ... on ValidationError{message}}}' \
  "$(jq -cn --arg name "stack-verify-pull-$run" '{i:{name:$name,record:false,liveVideoAbr:"OFF",ingestMode:"PULL",pullSource:{sourceUri:"https://example.com/live.m3u8",enabled:true}}}')")
check 'a pull stream is refused with ACCOUNT_VERIFICATION_REQUIRED' json_has "$pull" "$verification_refusal"
import=$(gql 'mutation($i:ImportVodAssetInput!){importVodAsset(input:$i){__typename ... on VodAsset{id} ... on ValidationError{message}}}' \
  "$(jq -cn --arg title "stack-verify-import-$run" '{i:{url:"https://example.com/video.mp4",title:$title}}')")
check 'a video import is refused with ACCOUNT_VERIFICATION_REQUIRED' json_has "$import" "$verification_refusal"
pull_id=$(echo "$pull" | jq -r '.data.createStream.id // empty')
[ -z "$pull_id" ] || delete_stream "$pull_id"

log 'an operator verifies the tenant'
state=$(operator_verify_tenant "$tenant" 'stack 122 verifies the tenant') || { fail 'operator verify'; finish; }
check 'the operator verification is recorded' json_has "$state" '.verified == true and .method == "operator"'
check 'the tenant reads itself verified' [ "$(account_verified)" = true ]
eventually 90 'a public viewer plays real media once verified' media_at "$FOGHORN_A_URL" "$PB"
target=$(create_target | jq -r '.data.createPushTarget.id // empty')
check 'a restream target is saved once verified' [ -n "$target" ]
[ -z "$target" ] || gql 'mutation($id:ID!){deletePushTarget(id:$id){__typename}}' "$(jq -cn --arg id "$target" '{id:$id}')" >/dev/null

log 'an operator unverifies and holds the tenant'
state=$(operator_unverify_tenant "$tenant" 'stack 122 holds the tenant') || { fail 'operator unverify'; finish; }
check 'the hold is recorded' json_has "$state" '.verified == false and .operator_hold == true'
eventually 90 'a public viewer is refused again after the hold' not_public
history=$(operator_tenant_verification "$tenant") || fail 'read the verification audit'
check 'the audit names both operator changes with their reasons' json_has "$history" \
  '([.history[] | select(.actor_kind == "operator") | .reason] | index("stack 122 verifies the tenant") != null and index("stack 122 holds the tenant") != null)'
finish
