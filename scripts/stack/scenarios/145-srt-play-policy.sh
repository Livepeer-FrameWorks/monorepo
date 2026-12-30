#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge commodore edge foghorn
# An SRT play on an edge's protocol port gets a protected stream's media only
# with a token that passes the stream's playback policy, on the edge of either
# cell. The viewer puts the token in the SRT stream id after the playback ID.
# Mist up to 4c96dd439 counts such a play as an output session and runs no
# USER_NEW for it, so Foghorn's PLAY_REWRITE decision applies the policy; a
# Mist that counts it as a viewer session runs USER_NEW as well. A public stream
# plays over SRT without a token on both edges.
# Measures: the bytes an SRT play gets on edge A and edge B without a token,
#   with a forged token and with a valid token; the bytes an SRT play of a
#   public stream gets without a token on both edges.
# Catches: a protected stream's media served over SRT without a valid token;
#   an SRT play refused although its token passes; a public stream refused over
#   SRT.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 timeout || finish
need_srt_publisher || finish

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

KEY=$(gql 'mutation($i:CreateSigningKeyInput!){createSigningKey(input:$i){__typename ... on CreateSigningKeySuccess{privateKeyPem signingKey{id kid}}}}' \
  "$(jq -cn --arg n "stack-srt-play-$(date +%s)" '{i:{name:$n}}')" | jq -c '.data.createSigningKey | {id:.signingKey.id, kid:.signingKey.kid, pem:.privateKeyPem}')
[ -n "$(echo "$KEY" | jq -r '.kid // empty')" ] || { fail "createSigningKey: $KEY"; finish; }
P=$(create_stream "stack-srt-protected-$(date +%s)" false)
O=$(create_stream "stack-srt-public-$(date +%s)" false)
cleanup() {
  kill "${PUB_P:-}" "${PUB_O:-}" 2>/dev/null
  [ -n "${P_ID:-}" ] && delete_stream "$P_ID"
  [ -n "${O_ID:-}" ] && delete_stream "$O_ID"
  gql 'mutation($id:ID!){revokeSigningKey(id:$id){__typename}}' "$(jq -cn --arg id "$(echo "$KEY" | jq -r .id)" '{id:$id}')" >/dev/null
}
trap cleanup EXIT
P_ID=$(echo "$P" | jq -r '.id // empty')
P_PB=$(echo "$P" | jq -r '.playbackId // empty')
O_ID=$(echo "$O" | jq -r '.id // empty')
O_PB=$(echo "$O" | jq -r '.playbackId // empty')
[ -n "$P_ID" ] && [ -n "$P_PB" ] || { fail "createStream (protected): $P"; finish; }
[ -n "$O_ID" ] && [ -n "$O_PB" ] || { fail "createStream (public): $O"; finish; }
TOKEN=$(mint "$KEY" "srt-viewer") || { fail "mint a viewer token"; finish; }
# SRT reports no Origin, which a policy with allowed origins refuses, so the
# policy asks for a token only.
R=$(gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename}}' \
  "$(jq -cn --arg s "$P_ID" '{i:{streamId:$s, policy:{type:"JWT", jwt:{}}}}')")
gql_ok "$R" '.data.setPlaybackPolicy.__typename' Stream || { fail "setPlaybackPolicy: $R"; finish; }
PUB_P=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$P" | jq -r '.streamKey')" 640x360 15 600) ||
  { fail "publisher of the protected stream never admitted"; finish; }
PUB_O=$(publish_until_admitted "$EDGE_A_RTMP" "$(echo "$O" | jq -r '.streamKey')" 640x360 15 600) ||
  { fail "publisher of the public stream never admitted"; finish; }

# srt_bytes <edge host> <stream id>: the bytes of MPEG-TS an SRT play of the
# stream id gets from the edge's protocol port in six seconds.
srt_bytes() {
  local id
  id=$(jq -rn --arg s "$2" '$s | @uri')
  timeout 30 ffmpeg -hide_banner -loglevel error -rw_timeout 15000000 \
    -i "srt://$1:8889?streamid=$id&mode=caller" -t 6 -map 0 -c copy -f mpegts - 2>/dev/null | wc -c | tr -d ' '
}
plays() { # plays <edge host> <stream id>: the play gets at least 100 kB
  local got
  got=$(srt_bytes "$1" "$2")
  echo "    SRT play of ${2%%[?]*} on $1: ${got:-0} bytes"
  [ "${got:-0}" -ge 100000 ]
}
expect_no_media() { # expect_no_media <description> <edge host> <stream id>
  local got
  got=$(srt_bytes "$2" "$3")
  if [ "${got:-0}" = 0 ]; then
    pass "$1"
  else
    fail "$1: the play got $got bytes"
  fi
}

for edge in "$EDGE_A_HOST" "$EDGE_B_HOST"; do
  cell=A
  [ "$edge" = "$EDGE_B_HOST" ] && cell=B
  # Edge B gets the stream by pulling it from edge A, so the first plays there
  # may meet a starting source.
  eventually 120 "an SRT play of the protected stream with a valid token gets media on edge $cell" \
    plays "$edge" "$P_PB?fwjwt=$TOKEN"
  expect_no_media "an SRT play of the protected stream without a token gets no media on edge $cell" "$edge" "$P_PB"
  expect_no_media "an SRT play of the protected stream with a forged token gets no media on edge $cell" "$edge" "$P_PB?fwjwt=e30.e30.c2ln"
  eventually 120 "an SRT play of the public stream without a token gets media on edge $cell" plays "$edge" "$O_PB"
done
finish
