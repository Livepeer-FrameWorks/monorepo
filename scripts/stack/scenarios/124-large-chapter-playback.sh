#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, stores more than 4 GiB of live media, and staging's edges have no disk to spare for it
# tenant: qa
# concurrency: exclusive
# services: bridge commodore edge foghorn livepeer
# A DVR chapter larger than 4 GiB plays from its start, middle and end. A live
# push at a constant high bitrate records one chapter whose finalized MKV is
# well past 4294967296 bytes; once it is frozen with its .dtsh, a viewer opens
# it over HLS as a player does and takes segments at the start, the middle and
# the end, first openly and then under a JWT playback policy on the recording.
# Measures: the chapter MKV's size on the edge, the playlist's total length
# against the chapter's media span, and for each sampled segment its decoded
# video frames, its first video timestamp against the playlist time of that
# segment, and how long it took to arrive.
# Catches: prod, chapters of 4.01 to 5.17 GiB on edge-us-1 played only their
# last few seconds or nothing at all, while chapters below 4 GiB played.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 docker || finish
if [ "${STACK_TARGET:-stack}" = staging ]; then
  blocked "the scenario stores more than 4 GiB of media"
  finish
fi
# 44 Mbit/s for 900 s is about 4.9 GB, past 4 GiB. A quarter-second GOP is
# then 1.4 MB, the size of a 2 s GOP at 5 Mbit/s as production chapters hold,
# so Mist pages hold as many keys as theirs and the edge's 2 GB of shared
# memory holds minutes of them, as a production edge holds hours.
PUSH=${STACK_LARGE_CHAPTER_SECONDS:-900}
FOUR_GIB=4294967296
# A daily chapter: the stop closes the one chapter the whole push recorded.
CHAPTER=86400
SEED="$STACK_STATE_DIR/large-chapter-seed.mp4"
PUB='' SID='' KEY_ID=''
cleanup() {
  [ -z "$PUB" ] || stop_publisher "$PUB"
  rm -f "$SEED"
  [ -z "$SID" ] || delete_stream "$SID"
  [ -z "$KEY_ID" ] || gql 'mutation($id:ID!){revokeSigningKey(id:$id){__typename}}' "$(jq -cn --arg id "$KEY_ID" '{id:$id}')" >/dev/null
}
trap cleanup EXIT

log "arrange: a 10 s constant 44 Mbit/s source, looped by the publisher"
# The noise makes the bits picture data: filler would be dropped on the way.
ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i 'testsrc2=size=576x324:rate=60,noise=alls=100:allf=t' \
  -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 10 -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
  -b:v 44M -minrate 44M -maxrate 44M -bufsize 11M -x264-params 'nal-hrd=cbr:keyint=15:min-keyint=15:scenecut=0' \
  -c:a aac "$SEED" || { fail "render the seed"; finish; }

S=$(create_stream "stack-large-chapter-$(date +%s)" true OFF)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
set_fixed_chapters "$SID" "$CHAPTER" || { fail "the stream saves daily chapters"; finish; }
# The push must not cross a UTC midnight, which would split it in two chapters.
next_midnight=$(next_chapter_boundary "$CHAPTER" "$(date +%s)")
[ $((next_midnight - $(date +%s))) -gt $((PUSH + 180)) ] || sleep_until $((next_midnight + 5))
PUB=$(PUBLISH_SOURCE=$SEED publish_until_admitted "$EDGE_A_RTMP" "$KEY" - - "$PUSH" 300) ||
  { fail "publisher was not admitted"; finish; }
log "pushing for ${PUSH}s"
dvr_hash() {
  pg "$FOGHORN_A_DB" "SELECT artifact_hash FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID'
    AND artifact_type='dvr' AND stream_id='$UUID' ORDER BY created_at DESC LIMIT 1"
}
has_dvr() { DVR=$(dvr_hash); [ -n "$DVR" ]; }
eventually 60 "the stream records" has_dvr || finish
wait_publisher "$PUB" $((PUSH + 120)) || { fail "the publisher did not end"; finish; }
PUB=''
grep -v '^$' "$STACK_STATE_DIR/publish-$KEY.log" | tail -3 | sed 's/^/    publisher: /'

DVR_ID=$(pg commodore "SELECT id FROM commodore.dvr_recordings WHERE tenant_id='$STACK_TENANT_ID' AND dvr_hash='$DVR'")
[ -n "$DVR_ID" ] || { fail "resolve the recording's id"; finish; }
largest_chapter() {
  gql 'query($d:ID!){dvrRecording(id:$d){chapters(page:{first:50}){nodes{chapterId state playbackId startMs endMs lastFailureReason}}}}' \
    "$(jq -cn --arg d "$DVR_ID" '{d:$d}')" | jq -c '[.data.dvrRecording.chapters.nodes[]?] | max_by(.endMs - .startMs) // empty'
}
chapter_finalized() {
  C=$(largest_chapter)
  echo "    chapter: $(jq -c '{id:.chapterId[0:8],state,startMs,endMs,lastFailureReason}' <<<"${C:-null}")"
  json_has "$C" '.state | startswith("FAILED")' && return 2
  json_has "$C" "${PLAYABLE_CHAPTER}playable"
}
eventually 1800 "the chapter finalizes" chapter_finalized || finish
CHAPTER_ID=$(jq -r '.chapterId' <<<"$C")
CPB=$(jq -r '.playbackId // empty' <<<"$C")
SPAN=$(jq -r '((.endMs - .startMs) / 1000) | floor' <<<"$C")
CHASH=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(playback_artifact_hash,'') FROM foghorn.dvr_chapters WHERE chapter_id='$CHAPTER_ID'")
[ -n "$CPB" ] && [ -n "$CHASH" ] || { fail "chapter $CHAPTER_ID has no playback id or artifact"; finish; }
echo "    chapter $CHAPTER_ID: playback $CPB, artifact $CHASH, ${SPAN}s"
frozen() {
  local row
  row=$(pg "$FOGHORN_A_DB" "SELECT c.frozen_at IS NOT NULL, COALESCE(a.dtsh_synced,false)
    FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
    WHERE c.chapter_id='$CHAPTER_ID' AND a.tenant_id='$STACK_TENANT_ID'")
  echo "    frozen|dtsh_synced: $row"
  [ "$row" = "t|t" ]
}
eventually 1800 "the chapter is frozen with its .dtsh" frozen || finish
# The size that matters is the file Mist reads: the edge's local copy.
mkv_size() {
  stack_exec "$STACK_EDGE_A_SERVICE" find /data/storage/vod -maxdepth 1 -type f -name "$CHASH.mkv" -printf '%s\n' 2>/dev/null | head -1
}
SIZE=$(mkv_size)
check "the chapter MKV on the edge is larger than 4 GiB (${SIZE:-no file} bytes)" [ "${SIZE:-0}" -gt "$FOUR_GIB" ]
[ "${SIZE:-0}" -gt "$FOUR_GIB" ] || finish

# view <master url>: one HLS session as a player opens it: the master playlist,
# the first variant, its first, second, middle and last segment, then 30
# segments back to back from the start and 30 across the file's 4 GiB mark. Prints a JSON object with the
# playlist's total length; per sampled segment its playlist start, decoded
# video frames, first video timestamp and fetch time; per run the segments
# played, the slowest fetch, the fewest frames, the most frames a segment
# lacks for its playlist length and the largest timestamp gap.
view() {
  python3 - "$1" "$STACK_STATE_DIR/large-chapter-segment.ts" "$(awk -v a="$FOUR_GIB" -v b="$SIZE" 'BEGIN { print a / b }')" <<'PY'
import json, subprocess, sys, time, urllib.parse, urllib.request
master, out, mark = sys.argv[1], sys.argv[2], float(sys.argv[3])
RUN = 30
# The frame rate of the pushed source: a whole segment holds its length of frames.
FPS = 60
def get(url):
    with urllib.request.urlopen(url, timeout=120) as r:
        return r.read()
def entries(url):
    body = get(url).decode("utf-8", "replace")
    return body, [urllib.parse.urljoin(url, l.strip()) for l in body.splitlines() if l.strip() and not l.startswith("#")]
result = {"total": 0, "segments": {}}
try:
    _, variants = entries(master)
    body, segments = entries(variants[0])
    durations = [float(l.split(":", 1)[1].split(",")[0]) for l in body.splitlines() if l.startswith("#EXTINF:")]
    result["total"] = round(sum(durations), 1)
    result["count"] = len(segments)
    result["endlist"] = "#EXT-X-ENDLIST" in body
    if not segments:
        raise SystemExit(json.dumps(result))
    for name, index in (("first", 0), ("second", min(1, len(segments) - 1)), ("middle", len(segments) // 2), ("last", len(segments) - 1)):
        seg = {"index": index, "playlist_start": round(sum(durations[:index]), 3)}
        began = time.monotonic()
        try:
            data = get(segments[index])
        except Exception as exc:
            seg["error"] = str(exc)[:200]
            result["segments"][name] = seg
            continue
        seg["seconds"] = round(time.monotonic() - began, 1)
        seg["bytes"] = len(data)
        open(out, "wb").write(data)
        probe = subprocess.run(["ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames", "-show_entries",
                                "stream=nb_read_frames,start_time", "-of", "json", out], capture_output=True, text=True)
        stream = (json.loads(probe.stdout or "{}").get("streams") or [{}])[0]
        seg["frames"] = int(stream.get("nb_read_frames") or 0)
        seg["start"] = float(stream.get("start_time") or -1)
        result["segments"][name] = seg
    # A player then reads on: RUN segments back to back from the start, and RUN
    # around the segment that holds the file's 4 GiB mark (at that share of
    # the constant-bitrate chapter's length).
    def probe(data):
        open(out, "wb").write(data)
        res = subprocess.run(["ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames", "-show_entries",
                              "stream=nb_read_frames,start_time", "-of", "json", out], capture_output=True, text=True)
        stream = (json.loads(res.stdout or "{}").get("streams") or [{}])[0]
        return int(stream.get("nb_read_frames") or 0), float(stream.get("start_time") or -1)
    result["runs"] = {}
    for name, first in (("opening", 0), ("past4g", max(0, min(len(segments) - RUN, int(len(segments) * mark) - RUN // 2)))):
        run = {"from": first, "played": 0, "errors": 0, "max_seconds": 0, "min_frames": None, "max_gap": 0, "max_missing": 0}
        previous = None
        for index in range(first, min(first + RUN, len(segments))):
            began = time.monotonic()
            try:
                data = get(segments[index])
            except Exception as exc:
                run["errors"] += 1
                run["error"] = "segment %d: %s" % (index, str(exc)[:160])
                break
            run["max_seconds"] = max(run["max_seconds"], round(time.monotonic() - began, 1))
            frames, start = probe(data)
            run["min_frames"] = frames if run["min_frames"] is None else min(run["min_frames"], frames)
            run["max_missing"] = max(run["max_missing"], round(durations[index] * FPS) - frames)
            if previous is not None:
                run["max_gap"] = max(run["max_gap"], round(abs(start - previous - durations[index - 1]), 3))
            previous = start
            run["played"] += 1
        result["runs"][name] = run
except SystemExit:
    raise
except Exception as exc:
    result["error"] = str(exc)[:200]
print(json.dumps(result))
PY
  rm -f "$STACK_STATE_DIR/large-chapter-segment.ts"
}

# watch <label> <foghorn url> [query]: opens the chapter through one Foghorn
# and checks the playlist and the sampled segments.
watch() {
  local label=$1 base=$2 query=${3:-} loc v name
  loc=$(curl -s -m 10 -o /dev/null -D - "$base/play/$CPB/hls$query" | awk 'tolower($1)=="location:"{print $2}' | tr -d '\r')
  [ -n "$loc" ] || { fail "$label: no playback redirect"; return 1; }
  v=$(view "$loc")
  echo "    $label: $(jq -c '{total,count,endlist,error}' <<<"$v")"
  check "$label: the playlist spans the chapter's ${SPAN}s" json_has "$v" ".total >= $SPAN - 4 and .total <= $SPAN + 4"
  check "$label: the playlist is a finished VOD playlist" json_has "$v" '.endlist == true'
  for name in first second middle last; do
    echo "    $label $name: $(jq -c ".segments.$name" <<<"$v")"
    check "$label: the $name segment decodes video frames" json_has "$v" ".segments.$name.frames > 0"
    check "$label: the $name segment arrives within 20 s" json_has "$v" ".segments.$name.seconds < 20"
    # Timestamps are compared from the first segment's: the TS timeline may
    # carry a constant offset, but never a different spacing than the playlist.
    check "$label: the $name segment starts at its playlist time" json_has "$v" \
      ".segments.first.start >= 0 and (((.segments.$name.start - .segments.first.start) - .segments.$name.playlist_start) | if . < 0 then -. else . end) <= 1.5"
  done
  local where
  for name in opening past4g; do
    where="from the start"
    [ "$name" = opening ] || where="across the 4 GiB mark"
    echo "    $label run $where: $(jq -c ".runs.$name" <<<"$v")"
    check "$label: 30 segments $where play back to back" json_has "$v" \
      ".runs.$name.played == ([30, .count] | min) and .runs.$name.errors == 0 and .runs.$name.min_frames > 0"
    check "$label: every segment $where arrives within 20 s" json_has "$v" ".runs.$name.max_seconds < 20"
    check "$label: the segments $where follow each other at their playlist lengths" json_has "$v" ".runs.$name.max_gap <= 0.1"
    check "$label: every segment $where holds all frames of its playlist length" json_has "$v" ".runs.$name.max_missing <= 1"
  done
}

log "open playback"
for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
  watch "open via $base" "$base"
done

log "JWT playback policy on the recording"
new_key() {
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
SKEY=$(new_key "stack-large-chapter-$(date +%s)")
KEY_ID=$(jq -r '.id // empty' <<<"$SKEY")
[ -n "$KEY_ID" ] || { fail "createSigningKey: $SKEY"; finish; }
TOKEN=$(mint "$SKEY" "large-chapter-viewer") || { fail "mint a viewer token"; finish; }
# The recording is addressed by its DVR hash; any other id answers with an
# error type in the result union, which is not a policy change.
R=$(gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename
    ... on DVRRequest{dvrHash} ... on ValidationError{message} ... on NotFoundError{message}}}' \
  "$(jq -cn --arg d "$DVR" '{i:{dvrRecordingId:$d, policy:{type:"JWT", jwt:{}}}}')")
json_has "$R" ".errors == null and .data.setPlaybackPolicy.__typename == \"DVRRequest\" and .data.setPlaybackPolicy.dvrHash == \"$DVR\"" ||
  { fail "setPlaybackPolicy on the recording: $R"; finish; }
refused_without_token() { [ -z "$(location_at "$FOGHORN_A_URL" "$CPB")" ]; }
eventually 120 "the chapter refuses a viewer without a token" refused_without_token || finish
for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
  watch "JWT via $base" "$base" "?jwt=$TOKEN"
done
finish
