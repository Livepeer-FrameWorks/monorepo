#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bosun bridge commodore edge foghorn periscope
# A recording keeps the playback policy it was recorded under. A stream records
# under a JWT policy that allows key A and stops; the stream then allows only
# key B. Once live viewers need B, the ended recording's chapter still accepts
# A and refuses B. Changing that recording to B moves its chapter to B. A
# stream change to A with applyToExistingMedia moves the recording, its chapter
# and a clip to A, and records one stream_playback_policy_applied_to_existing
# audit summary with the rows it wrote.
# Every check is a new viewer: a freshly minted token, its own /play resolve on
# every Foghorn replica of both cells, and a TS segment read through the edge.
# A redirect or a playlist alone is not accepted as playback.
# Catches: a stream policy change rewriting ended recordings and their
# chapters; a recording change that does not reach its chapter; an
# applyToExistingMedia change that skips recordings, chapters or clips, or
# reports the wrong counts.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 psql || finish

new_key() { # new_key <name> -> {id kid pem}
  gql 'mutation($i:CreateSigningKeyInput!){createSigningKey(input:$i){__typename ... on CreateSigningKeySuccess{privateKeyPem signingKey{id kid}}}}' \
    "$(jq -cn --arg n "$1" '{i:{name:$n}}')" | jq -c '.data.createSigningKey | {id:.signingKey.id, kid:.signingKey.kid, pem:.privateKeyPem}'
}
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

PUB='' SID='' DVR_HASH='' CLIP_ID=''
KEYS=()
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$CLIP_ID" ] || gql 'mutation($id:ID!){deleteClip(id:$id){__typename}}' "$(jq -cn --arg id "$CLIP_ID" '{id:$id}')" >/dev/null
  [ -z "$DVR_HASH" ] || gql 'mutation($id:ID!){deleteDVR(dvrHash:$id){__typename}}' "$(jq -cn --arg id "$DVR_HASH" '{id:$id}')" >/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
  local k
  for k in "${KEYS[@]}"; do
    gql 'mutation($id:ID!){revokeSigningKey(id:$id){__typename}}' "$(jq -cn --arg id "$k" '{id:$id}')" >/dev/null
  done
}
trap cleanup EXIT

# probe <foghorn> <playback id> <key json>: one new viewer with a fresh token.
# Prints media (TS bytes read through the edge), denied (401/403 from Foghorn's
# resolve or from the edge) or other:<why> for an answer that decides nothing.
probe() {
  local token head code loc got
  token=$(mint "$3" "policy-viewer-$(date +%s%N)") || { echo other:mint; return; }
  head=$(curl -s -m 10 -o /dev/null -D - -w 'HTTPCODE %{http_code}\n' "$1/play/$2/hls?jwt=$token")
  code=$(awk '$1=="HTTPCODE"{print $2}' <<<"$head")
  loc=$(awk 'tolower($1)=="location:"{print $2}' <<<"$head" | tr -d '\r')
  case "$code" in
    401 | 403) echo denied; return ;;
    301 | 302 | 307 | 308) ;;
    *) echo "other:play-$code"; return ;;
  esac
  [ -n "$loc" ] || { echo other:no-location; return; }
  got=$(segment_fetch "$loc")
  case "$got" in
    "200 0") echo other:not-ts ;;
    200\ *) echo media ;;
    401\ * | 403\ *) echo denied ;;
    *) echo "other:edge-${got%% *}" ;;
  esac
}
# outcome <foghorn> <playback id> <key json>: media or denied; an undecided
# answer (a starting stream, a cold cross-cell read) is asked again with a new
# viewer, and printed as is if it stays undecided.
outcome() {
  local r
  for _ in 1 2 3 4 5; do
    r=$(probe "$@")
    case "$r" in media | denied) break ;; esac
    sleep 2
  done
  echo "$r"
}
# answers <playback id> <media|denied> <key json>: every Foghorn replica of both
# cells gives a new viewer that answer. Sets ANSWERS to what each replica gave.
ANSWERS=''
answers() {
  local base got ok=0
  ANSWERS=''
  for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
    got=$(outcome "$base" "$1" "$3")
    ANSWERS="$ANSWERS ${base#*://}=$got"
    [ "$got" = "$2" ] || ok=1
  done
  return "$ok"
}
# policy_is <playback id> <key allowed> <name> <key refused> <name>: one viewer
# per replica with each key.
policy_is() {
  local why=''
  answers "$1" media "$2" || why="$why $3:${ANSWERS}"
  answers "$1" denied "$4" || why="$why $5:${ANSWERS}"
  POLICY_WHY=$why
  [ -z "$why" ]
}
# expect_policy <description> <playback id> <allowed key> <name> <refused key> <name>: strict, one round.
expect_policy() {
  if policy_is "$2" "$3" "$4" "$5" "$6"; then pass "$1"; else fail "$1 (got$POLICY_WHY)"; fi
}
# reaches_policy: like expect_policy, waiting for a change to propagate first.
reaches_policy() {
  local what=$1 r
  shift
  settled() { policy_is "$@" || { echo "    not yet:$POLICY_WHY"; return 1; }; }
  eventually 120 "$what" settled "$@"
  r=$?
  return "$r"
}
# holds_policy <seconds> <description> <playback id> <allowed> <name> <refused> <name>:
# rounds of new viewers on every replica for the whole window; every round
# must give the expected answer. A change that reaches this content late
# fails here.
holds_policy() {
  local until=$(($(date +%s) + $1)) what=$2 rounds=0
  shift 2
  while :; do
    rounds=$((rounds + 1))
    if ! policy_is "$@"; then
      fail "$what (round $rounds:$POLICY_WHY)"
      return 1
    fi
    [ "$(date +%s)" -lt "$until" ] || break
    sleep 5
  done
  pass "$what ($rounds rounds)"
}
set_policy() { # set_policy <input json>: the setPlaybackPolicy response for a stream
  gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename
    ... on Stream{playbackPolicy{jwt{allowedKids}}}
    ... on ValidationError{message} ... on NotFoundError{message}}}' "$(jq -cn --argjson i "$1" '{i:$i}')"
}
set_recording_policy() { # set_recording_policy <input json>: the setPlaybackPolicy response for a recording
  gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename
    ... on DVRRequest{dvrHash playbackPolicy{jwt{allowedKids}}}
    ... on ValidationError{message} ... on NotFoundError{message}}}' "$(jq -cn --argjson i "$1" '{i:$i}')"
}
jwt_policy() { # jwt_policy <kid>: a JWT policy that allows only that key
  jq -cn --arg k "$1" '{type:"JWT", jwt:{allowedKids:[$k]}}'
}

# ---- keys and stream ---------------------------------------------------------
STAMP=$(date +%s)
KEY_A=$(new_key "stack-policy-a-$STAMP")
KEY_B=$(new_key "stack-policy-b-$STAMP")
for k in "$KEY_A" "$KEY_B"; do
  [ -n "$(jq -r '.kid // empty' <<<"$k")" ] || { fail "createSigningKey: $k"; finish; }
  KEYS+=("$(jq -r .id <<<"$k")")
done
KID_A=$(jq -r .kid <<<"$KEY_A")
KID_B=$(jq -r .kid <<<"$KEY_B")
echo "    key A $KID_A, key B $KID_B"

S=$(create_stream "stack-policy-snapshot-$STAMP" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
PB=$(jq -r '.playbackId // empty' <<<"$S")
STREAM_KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$STREAM_KEY" ] || { fail "createStream: $S"; finish; }
R=$(set_policy "$(jq -cn --arg s "$SID" --argjson p "$(jwt_policy "$KID_A")" '{streamId:$s, policy:$p}')")
json_has "$R" ".errors == null and .data.setPlaybackPolicy.__typename == \"Stream\" and .data.setPlaybackPolicy.playbackPolicy.jwt.allowedKids == [\"$KID_A\"]" ||
  { fail "setPlaybackPolicy on the stream (A): $R"; finish; }

# ---- 1: record under A -------------------------------------------------------
log "record under key A"
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$STREAM_KEY" 640x360 15 40 120) || { fail "publisher never admitted"; finish; }
recording_row() {
  REC=$(pg commodore "SELECT id || '|' || dvr_hash FROM commodore.dvr_recordings
    WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID' ORDER BY created_at LIMIT 1")
  [ -n "$REC" ]
}
eventually 60 "the stream records" recording_row || finish
DVR_ID=${REC%%|*}
DVR_HASH=${REC##*|}
echo "    recording $DVR_ID ($DVR_HASH)"
wait_publisher "$PUB" 120 || { fail "publisher still running 120s after it started"; finish; }
PUB=''

chapters() {
  gql 'query($d:ID!){dvrRecording(id:$d){endedAt chapters(page:{first:50}){nodes{chapterId state playbackId}}}}' \
    "$(jq -cn --arg d "$DVR_ID" '{d:$d}')"
}
ended_and_playable() {
  local c
  c=$(chapters)
  echo "    $(jq -c '.data.dvrRecording | {endedAt, chapters: [.chapters.nodes[]? | {id: .chapterId[0:8], state}]}' <<<"$c" 2>/dev/null)"
  json_has "$c" '.data.dvrRecording.endedAt != null and (.data.dvrRecording.chapters.nodes | length > 0
    and all(.state == "FINALIZED" or .state == "FROZEN") and all((.playbackId // "") != ""))' || return 1
  CHAPTER_PB=$(jq -r '.data.dvrRecording.chapters.nodes[0].playbackId' <<<"$c")
}
eventually 360 "the recording ended and every chapter finalized" ended_and_playable || finish
echo "    chapter playback id $CHAPTER_PB"
reaches_policy "the ended recording's chapter plays with a key-A token on every replica" \
  "$CHAPTER_PB" "$KEY_A" A "$KEY_B" B || finish

# ---- 2: the stream moves to B; the ended recording stays on A ----------------
log "stream to key B; the ended recording keeps key A"
R=$(gql 'mutation($id:ID!){updateStream(id:$id,input:{record:false}){__typename ... on Stream{record}}}' "$(jq -cn --arg id "$SID" '{id:$id}')")
json_has "$R" '.errors == null and .data.updateStream.record == false' || { fail "updateStream record:false: $R"; finish; }
R=$(set_policy "$(jq -cn --arg s "$SID" --argjson p "$(jwt_policy "$KID_B")" '{streamId:$s, policy:$p}')")
check "setPlaybackPolicy moves the stream to key B" json_has "$R" \
  ".errors == null and .data.setPlaybackPolicy.__typename == \"Stream\" and .data.setPlaybackPolicy.playbackPolicy.jwt.allowedKids == [\"$KID_B\"]"
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$STREAM_KEY" 640x360 15 900 120) || { fail "second publisher never admitted"; finish; }
SECOND_ADMITTED_AT=$(date +%s)
reaches_policy "the live stream refuses key A and plays with key B (the change reached the edges)" \
  "$PB" "$KEY_B" B "$KEY_A" A || finish
holds_policy 30 "the ended recording's chapter still plays with key A and refuses key B" \
  "$CHAPTER_PB" "$KEY_A" A "$KEY_B" B

# ---- 3: the recording itself moves to B --------------------------------------
log "recording to key B"
R=$(set_recording_policy "$(jq -cn --arg d "$DVR_HASH" --argjson p "$(jwt_policy "$KID_B")" '{dvrRecordingId:$d, policy:$p}')")
json_has "$R" ".errors == null and .data.setPlaybackPolicy.__typename == \"DVRRequest\" and .data.setPlaybackPolicy.dvrHash == \"$DVR_HASH\"
  and .data.setPlaybackPolicy.playbackPolicy.jwt.allowedKids == [\"$KID_B\"]" ||
  { fail "setPlaybackPolicy on the recording (B): $(jq -c '.errors // .data' <<<"$R" 2>/dev/null || echo "$R")"; finish; }
pass "setPlaybackPolicy moves the recording to key B"
reaches_policy "the recording's chapter moves to key B" "$CHAPTER_PB" "$KEY_B" B "$KEY_A" A
expect_policy "the recording's chapter refuses key A and plays with key B on a second round" "$CHAPTER_PB" "$KEY_B" B "$KEY_A" A

# ---- 4: a clip, then the stream to A for all existing media ------------------
log "clip under key B"
create_clip() {
  local now
  now=$(date +%s)
  R=$(gql 'mutation($i:CreateClipInput!){createClip(input:$i){__typename ... on Clip{id clipHash playbackId status} ... on ValidationError{message}}}' \
    "$(jq -cn --arg s "$SID" --argjson start $((now - 20)) '{i:{streamId:$s,title:"stack policy snapshot clip",mode:"DURATION",startUnix:$start,duration:10}}')")
  json_has "$R" '.data.createClip.__typename == "Clip"' && return 0
  grep -q "no source with at least one whole second" <<<"$R" && return 1
  echo "    createClip: $(jq -c '.data.createClip // .errors' <<<"$R")"
  return 2
}
# The clip asks for 20 s back from now: the second publisher's buffer must hold
# 25 s, most of which the policy checks above already spent.
sleep_until $((SECOND_ADMITTED_AT + 25))
eventually 90 "clip request accepted" create_clip || finish
CLIP_ID=$(jq -r '.data.createClip.id // empty' <<<"$R")
CLIP_PB=$(jq -r '.data.createClip.playbackId // empty' <<<"$R")
clip_ready() {
  local s
  s=$(gql 'query($id:ID!){node(id:$id){... on Clip{status}}}' "$(jq -cn --arg id "$CLIP_ID" '{id:$id}')" | jq -r '.data.node.status // "?"')
  echo "    clip status: $s"
  case "$s" in done | ready | READY | DONE) return 0 ;; failed | FAILED) return 2 ;; esac
  return 1
}
eventually 240 "clip reaches ready" clip_ready || finish
reaches_policy "the clip took the stream's key-B policy" "$CLIP_PB" "$KEY_B" B "$KEY_A" A

# Rows the change writes: the stream's one recording, its chapters, its one clip.
WANT_CHAPTERS=$(pg commodore "SELECT count(*) FROM commodore.dvr_chapter_playback link
  JOIN commodore.vod_assets chapter ON chapter.vod_hash = link.artifact_hash AND chapter.tenant_id = link.tenant_id
  WHERE link.tenant_id='$STACK_TENANT_ID' AND link.dvr_hash='$DVR_HASH' AND COALESCE(chapter.lifecycle_status,'') <> 'deleted'")
WANT_RECORDINGS=$(pg commodore "SELECT count(*) FROM commodore.dvr_recordings
  WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID' AND COALESCE(lifecycle_status,'') <> 'deleted'")
WANT_CLIPS=$(pg commodore "SELECT count(*) FROM commodore.clips
  WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID' AND COALESCE(lifecycle_status,'') <> 'deleted'")
echo "    the stream has $WANT_RECORDINGS recording(s), $WANT_CHAPTERS chapter(s), $WANT_CLIPS clip(s)"
expected_media() { [ "$WANT_RECORDINGS" = 1 ] && [ "${WANT_CHAPTERS:-0}" -ge 1 ] && [ "$WANT_CLIPS" = 1 ]; }
check "the stream has one recording with chapters and one clip" expected_media

log "stream to key A with applyToExistingMedia"
AUDIT_SINCE=$(date -u -d '-60 seconds' '+%Y-%m-%d %H:%M:%S' 2>/dev/null || date -u -v-60S '+%Y-%m-%d %H:%M:%S')
R=$(set_policy "$(jq -cn --arg s "$SID" --argjson p "$(jwt_policy "$KID_A")" '{streamId:$s, policy:$p, applyToExistingMedia:true}')")
json_has "$R" ".errors == null and .data.setPlaybackPolicy.__typename == \"Stream\" and .data.setPlaybackPolicy.playbackPolicy.jwt.allowedKids == [\"$KID_A\"]" ||
  { fail "setPlaybackPolicy on the stream (A, applyToExistingMedia): $(jq -c '.errors // .data' <<<"$R" 2>/dev/null || echo "$R")"; finish; }
pass "setPlaybackPolicy with applyToExistingMedia moves the stream to key A"
reaches_policy "the live stream moves back to key A" "$PB" "$KEY_A" A "$KEY_B" B
reaches_policy "the recording's chapter moves to key A" "$CHAPTER_PB" "$KEY_A" A "$KEY_B" B
reaches_policy "the clip moves to key A" "$CLIP_PB" "$KEY_A" A "$KEY_B" B
expect_policy "on a second round the chapter refuses key B and plays with key A" "$CHAPTER_PB" "$KEY_A" A "$KEY_B" B
expect_policy "on a second round the clip refuses key B and plays with key A" "$CLIP_PB" "$KEY_A" A "$KEY_B" B
R=$(gql 'query($d:ID!){dvrRecording(id:$d){playbackPolicy{type jwt{allowedKids}}}}' "$(jq -cn --arg d "$DVR_ID" '{d:$d}')")
check "the recording's own policy is key A" json_has "$R" ".errors == null and .data.dvrRecording.playbackPolicy.jwt.allowedKids == [\"$KID_A\"]"

# The audit summary: Commodore's service event, stored by Periscope Ingest in
# api_events with the counts in details. It is internal: no webhook carries it.
AUDIT_RAW=''
audit_summary() {
  AUDIT_RAW=$(ch "SELECT details FROM periscope.api_events_deduped
    WHERE tenant_id = toUUID('$STACK_TENANT_ID') AND event_type = 'stream_playback_policy_applied_to_existing'
      AND timestamp >= toDateTime64('$AUDIT_SINCE', 3, 'UTC')
      AND (resource_id = '$UUID' OR JSONExtractString(details, 'stream_id') = '$UUID')
    FORMAT JSONEachRow")
  [ "$(jq -s 'length' <<<"$AUDIT_RAW" 2>/dev/null || echo 0)" -ge 1 ]
}
if eventually 180 "the audit summary reached periscope.api_events" audit_summary; then
  echo "    audit details: $(jq -c '.details' <<<"$AUDIT_RAW")"
  check "exactly one audit summary for the change" [ "$(jq -s 'length' <<<"$AUDIT_RAW")" = 1 ]
  check "the audit summary counts $WANT_RECORDINGS recording, $WANT_CHAPTERS chapter(s) and $WANT_CLIPS clip" \
    json_has "$(jq -r '.details' <<<"$AUDIT_RAW" | head -1)" \
    ".recordings_updated == $WANT_RECORDINGS and .chapters_updated == $WANT_CHAPTERS and .clips_updated == $WANT_CLIPS"
else
  echo "    periscope.api_events answered: ${AUDIT_RAW:-<empty>}"
fi
finish
