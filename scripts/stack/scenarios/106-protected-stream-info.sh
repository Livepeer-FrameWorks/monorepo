#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge commodore edge foghorn
# A protected stream's stream info (json_ and info_ on the edge) lists its
# tracks and source URLs, so the edge answers it only to a request that passes
# the stream's playback policy: a valid token (fwjwt or a bearer token) from an
# allowed origin. Mist opens no viewer session for stream info, so the check is
# Foghorn's PLAY_REWRITE decision on the Origin, Referer and token Mist reports.
# Mist counts a DTSC play as an output session and runs no USER_NEW for it, so
# the same decision covers DTSC: only a request that passes the policy gets
# media, while the platform's own DTSC pull still brings the protected stream to
# the other cell's edge.
# Measures: the edge's stream info answer for each combination of token and
#   origin; the media packets a DTSC play gets with and without a token; the
#   protected stream's playlist on edge B.
# Catches: stream info or DTSC media of a protected stream served without a
#   token or to another site; Mist not reporting the request headers to
#   PLAY_REWRITE; a protected stream that no longer replicates.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish

mint() { # mint <key json> <subject>: an ES256 viewer JWT valid for an hour
  python3 - "$1" "$2" <<'PY'
import base64, json, sys, time
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.asymmetric.utils import decode_dss_signature
key = json.loads(sys.argv[1])
b64 = lambda raw: base64.urlsafe_b64encode(raw).rstrip(b"=").decode()
now = int(time.time())
head = b64(json.dumps({"alg": "ES256", "typ": "JWT", "kid": key["kid"]}).encode())
body = b64(json.dumps({"sub": sys.argv[2], "iat": now, "exp": now + 3600}).encode())
private = serialization.load_pem_private_key(key["pem"].encode(), password=None)
r, s = decode_dss_signature(private.sign(f"{head}.{body}".encode(), ec.ECDSA(hashes.SHA256())))
print(f"{head}.{body}.{b64(r.to_bytes(32, 'big') + s.to_bytes(32, 'big'))}")
PY
}

ALLOWED="https://embed.stack.example"
KEY=$(gql 'mutation($i:CreateSigningKeyInput!){createSigningKey(input:$i){__typename ... on CreateSigningKeySuccess{privateKeyPem signingKey{id kid}}}}' \
  "$(jq -cn --arg n "stack-stream-info-$(date +%s)" '{i:{name:$n}}')" | jq -c '.data.createSigningKey | {id:.signingKey.id, kid:.signingKey.kid, pem:.privateKeyPem}')
[ -n "$(echo "$KEY" | jq -r '.kid // empty')" ] || { fail "createSigningKey: $KEY"; finish; }
S=$(create_stream "stack-stream-info-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
cleanup() {
  kill "${PUB:-}" 2>/dev/null
  [ -n "${SID:-}" ] && delete_stream "$SID"
  gql 'mutation($id:ID!){revokeSigningKey(id:$id){__typename}}' "$(jq -cn --arg id "$(echo "$KEY" | jq -r .id)" '{id:$id}')" >/dev/null
}
trap cleanup EXIT
[ -n "$SID" ] && [ -n "$PB" ] || { fail "createStream: $S"; finish; }
TOKEN=$(mint "$KEY" "stream-info-viewer") || { fail "mint a viewer token"; finish; }
R=$(gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename}}' \
  "$(jq -cn --arg s "$SID" --arg o "$ALLOWED" '{i:{streamId:$s, policy:{type:"JWT", jwt:{}, allowedOrigins:[$o]}}}')")
gql_ok "$R" '.data.setPlaybackPolicy.__typename' Stream || { fail "setPlaybackPolicy: $R"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$S" | jq -r '.streamKey')" 640x360 15 600) ||
  { fail "publisher never admitted"; finish; }

# Ingest admission arrives before Foghorn sees a playable source. Wait on the
# resolver without following the redirect to the edge.
source_ready() {
  [ -n "$(location_at "${FOGHORN_A_URLS%% *}" "$PB" -H "Origin: $ALLOWED" -H "Authorization: Bearer $TOKEN")" ]
}
eventually 120 "Foghorn resolves the protected live source" source_ready || finish

# info <kind json|info> <query> [curl header args...]: the edge's stream info
# answer as JSON; info_ wraps it in a mistvideo["<stream>"] = ...; assignment,
# with the name in single quotes before Mist v0.3.65.
info() {
  local kind=$1 query=$2 body
  shift 2
  body=$(curl -s -m 15 "$@" "$EDGE_A_URL/${kind}_$PB.js${query}")
  if [ "$kind" = info ]; then
    printf '%s\n' "$body" | sed -n "s/^mistvideo\[[\"'][^\"']*[\"']\] = \(.*\);[[:space:]]*$/\1/p"
  else
    printf '%s' "$body"
  fi
}
served() { json_has "$1" '(.error // "") == "" and ((.source // []) | length) > 0'; }
refused() { json_has "$1" '.error == "Playback rejected by PLAY_REWRITE trigger" and (has("source") | not) and (has("meta") | not)'; }

expect_info() { # expect_info <description> <served|refused> <kind> <query> [curl header args...]
  local description=$1 want=$2 kind=$3 query=$4 body
  shift 4
  body=$(info "$kind" "$query" "$@")
  if "$want" "$body"; then
    pass "$description"
  else
    fail "$description: the edge answered ${body:0:300}"
  fi
}
expect_info "stream info is served to a valid fwjwt from the allowed origin" served json "?fwjwt=$TOKEN" \
  -H "Origin: $ALLOWED"
expect_info "json_ with a bearer token from the allowed origin is served" served json "" \
  -H "Origin: $ALLOWED" -H "Authorization: Bearer $TOKEN"
expect_info "json_ with the allowed page as Referer is served" served json "?fwjwt=$TOKEN" -H "Referer: $ALLOWED/watch"
expect_info "json_ without a token is refused" refused json "" -H "Origin: $ALLOWED"
expect_info "info_ without a token is refused" refused info "" -H "Origin: $ALLOWED"
expect_info "json_ with a forged token is refused" refused json "?fwjwt=e30.e30.c2ln" -H "Origin: $ALLOWED"
expect_info "json_ with a valid token from another site is refused" refused json "?fwjwt=$TOKEN" -H "Origin: https://other.stack.example"
expect_info "json_ with a valid token and no Origin or Referer is refused" refused json "?fwjwt=$TOKEN"

# replica_plays: the resolver of the other cell sends the viewer to its own
# edge, whose HLS playlist lists the stream's variants. The edge has them only
# by pulling the protected stream from edge A over DTSC.
replica_plays() {
  local loc
  loc=$(location_at "${FOGHORN_B_URLS%% *}" "$PB" -H "Origin: $ALLOWED" -H "Authorization: Bearer $TOKEN")
  case "$loc" in
    *"$EDGE_B_HOST"*) ;;
    *) echo "    cell B resolves to ${loc%%[?]*}"; return 1 ;;
  esac
  curl -s -m 15 -H "Origin: $ALLOWED" -H "Authorization: Bearer $TOKEN" "$loc" | grep -q '^#EXT-X-STREAM-INF'
}
eventually 120 "the protected stream plays on edge B, pulled from edge A over DTSC" replica_plays

# dtsc_packets [name=value]: media packets a DTSC play on edge A gets.
dtsc_packets() { python3 "$STACK_LIB_DIR/dtsc_play.py" "$EDGE_A_HOST" 4200 "$PB" 12 "$@"; }
# DTSC reports no Origin, which a policy with allowed origins refuses, so the
# policy asks for a token only.
R=$(gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename}}' \
  "$(jq -cn --arg s "$SID" '{i:{streamId:$s, policy:{type:"JWT", jwt:{}}}}')")
gql_ok "$R" '.data.setPlaybackPolicy.__typename' Stream || { fail "setPlaybackPolicy: $R"; finish; }
dtsc_with_token() {
  local got
  got=$(dtsc_packets "fwjwt=$TOKEN") || return 1
  echo "    DTSC play with a token: $got media packets"
  [ "${got:-0}" -ge 25 ]
}
eventually 60 "a DTSC play with a valid token gets the stream" dtsc_with_token
expect_no_dtsc() { # expect_no_dtsc <description> [name=value]
  local description=$1 got
  shift
  if got=$(dtsc_packets "$@") && [ "$got" = 0 ]; then
    pass "$description"
  else
    fail "$description: the play got ${got:-no answer} media packets"
  fi
}
expect_no_dtsc "a DTSC play without a token gets no media"
expect_no_dtsc "a DTSC play with a forged token gets no media" "fwjwt=e30.e30.c2ln"
expect_no_dtsc "a DTSC play with an unknown source credential gets no media" "token=unknown"
finish
