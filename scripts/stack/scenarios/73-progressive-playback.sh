#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge chandler commodore edge foghorn livepeer quartermaster signalman
# Every playback format Mist lists for the live stream, its DVR, a stored clip
# and an uploaded VoD must be advertised and play: the sources of
# json_<stream>.js plus the url_match aliases of the connectors it lists. The
# advertisement is everything the node offers, so it can hold a format whose
# connector carries none of these tracks; a request for one still reaches the
# edge, where Mist answers it. Progressive MP4 is also
# decoded through every Foghorn replica after the final PLAY_REWRITE, and HLS
# is checked independently so an unavailable source cannot masquerade as a
# format loss. The VoD has audio starting after video, which Mist's DASH
# timeline must survive.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 timeout || finish
select_playback_tools
dash_available=0
if playback_supports_dash ffmpeg && playback_supports_dash ffprobe; then dash_available=1; fi
FORMATS_JSON="$STACK_LIB_DIR/../../pkg/mist/formats.json"
[ -f "$FORMATS_JSON" ] || { blocked "the format registry export $FORMATS_JSON is missing"; finish; }
SID='' CID='' DVR_HASH='' PUB='' VID=''
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null || true
  [ -z "$CID" ] || gql 'mutation($id:ID!){deleteClip(id:$id){__typename}}' \
    "$(jq -cn --arg id "$CID" '{id:$id}')" >/dev/null
  [ -z "$DVR_HASH" ] || gql 'mutation($hash:ID!){deleteDVR(dvrHash:$hash){__typename}}' \
    "$(jq -cn --arg hash "$DVR_HASH" '{hash:$hash}')" >/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
}
cleanup_vod() {
  [ -z "$VID" ] || gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' \
    "$(jq -cn --arg id "$VID" '{id:$id}')" >/dev/null
  VID=''
}
trap 'cleanup; cleanup_vod' EXIT

# --- format matrix helpers ---------------------------------------------------

# FORMAT_JQ classifies a URL against the registry export ($F): the format whose
# handler matches the URL scheme and whose Mist path template (or path alias)
# matches the URL path, where "$" is one non-empty path segment without a dot
# (Mist stream names have none, so "x.thumb.vtt" is not WebVTT). It also yields
# the edge's HTTP base path in front of the template and the stream name.
# shellcheck disable=SC2016
FORMAT_JQ='
def handler_of($scheme): {"http":"http","https":"http","ws":"ws","wss":"ws","rtmp":"rtmp","rtmps":"rtmp","rtsp":"rtsp","srt":"srt","dtsc":"dtsc"}[$scheme];
def parts($url): $url | capture("^(?<scheme>[A-Za-z][A-Za-z0-9+.-]*)://(?<host>[^/?#]*)(?<path>[^?#]*)(?<query>[?][^#]*)?");
def tsplit($path; $t):
  ($t | split("$")) as $p
  | select(($p | length) == 2)
  | $p[0] as $before | $p[1] as $after
  | select($path | endswith($after))
  | ($path[0:(($path | length) - ($after | length))]) as $rest
  | (($rest | split("/") | last) // "") as $name
  | select($name != "" and ($name | contains(".") | not))
  | ($rest[0:(($rest | length) - ($name | length))]) as $head
  | select($head | endswith($before))
  | {base: $head[0:(($head | length) - ($before | length))], name: $name};
def classify($url):
  (parts($url) // null) as $u
  | if $u == null then {id: null, url: $url} else
      handler_of($u.scheme | ascii_downcase) as $h
      | (first($F[0][] | select(.handler == $h) as $f
          | if $f.transport == "direct" then {id: $f.id, base: "", name: ""}
            else first(([$f.path] + ($f.path_aliases // []))[] as $t | tsplit($u.path; $t) | {id: $f.id} + .) end)
         // {id: null})
      + {url: $url, origin: ($u.scheme + "://" + $u.host), query: ($u.query // "")}
    end;
'

fmt_field() { # fmt_field <format id> <field>: one registry field, or empty
  jq -r --arg id "$1" --arg field "$2" '.[] | select(.id == $id) | .[$field] // "" | tostring' "$FORMATS_JSON"
}

# advertised_formats <resolver json file>: "<format id or ?>\t<url>\t<origin+base>\t<name>\t<query>"
# for every output of the primary node.
advertised_formats() {
  jq -r --slurpfile F "$FORMATS_JSON" "$FORMAT_JQ"'
    .primary.outputs // {} | to_entries[] | .value.url // empty | classify(.)
    | [(.id // "?"), .url, ((.origin // "") + (.base // "")), (.name // ""), (.query // "")] | @tsv' "$1"
}

# mist_source_formats <json_ file>: the format id of every source Mist lists,
# "?<url>" for a source the registry does not know.
mist_source_formats() {
  jq -r --slurpfile F "$FORMATS_JSON" "$FORMAT_JQ"'
    .source // [] | .[] | select(.url != null)
    | if .type == "whep" and (.url | test("^https?://[^/]+/(.*/)?webrtc/[^/?]+([?].*)?$"))
      then "whep" else classify(.url) | (.id // ("?" + (.url | split("?")[0]))) end' "$1"
}

# expected_formats <listed ids...>: the listed formats plus the url_match aliases
# Mist routes on the same connector and handler without listing them (fmp4 and
# 3gp next to mp4, mkv next to webm, mjpg next to jpg), sorted.
expected_formats() {
  jq -rn --slurpfile F "$FORMATS_JSON" --args '
    $ARGS.positional as $src
    | [$F[0][] | select(.id as $id | $src | index($id))] as $listed
    | $F[0][]
    | select(.transport != "direct" and .kind != "page")
    | select(. as $g | ($src | index($g.id)) or
        any($listed[]; .connector == $g.connector and .handler == $g.handler and
          (($g.mist_type // "") == "" or $g.mist_type == .mist_type)))
    | .id' "$@" | sort -u
}

with_query() { # with_query <url> <extra query>: appends to an existing query string
  [ -n "$2" ] || { printf '%s' "$1"; return; }
  case "$1" in *\?*) printf '%s&%s' "$1" "$2" ;; *) printf '%s?%s' "$1" "$2" ;; esac
}

# demuxer_for <format id>: the ffprobe format name a decodable body must report.
demuxer_for() {
  case "$1" in
    mp4 | fmp4 | 3gp) echo mov ;;
    webm | mkv) echo matroska ;;
    ts) echo mpegts ;;
    hls | llhls) echo hls ;;
    *) echo "$1" ;;
  esac
}

# decodes_first_frame <input> [ffmpeg input options...]: one video frame, or
# one audio frame when the input has no video, decodes without error.
decodes_first_frame() {
  local input=$1 map=0:v:0 frames=-frames:v out
  shift
  if [ -z "$(timeout 30 ffprobe -v error "$@" -select_streams v -show_entries stream=index -of csv=p=0 "$input" </dev/null 2>/dev/null)" ]; then
    map=0:a:0 frames=-frames:a
  fi
  out=$(timeout 40 ffmpeg -nostdin -hide_banner -loglevel error -xerror "$@" -i "$input" -map "$map" "$frames" 1 -f framemd5 - 2>&1) || {
    echo "    decode $map failed: $(printf '%s' "$out" | tail -2 | tr '\n' ' ')"
    return 1
  }
  [ "$(printf '%s\n' "$out" | awk '!/^#/ && NF {count++} END {print count+0}')" -ge 1 ] || {
    echo "    decode $map produced no frame"
    return 1
  }
}

probe_container() { # probe_container <input> <format id> [ffprobe input options...]
  local input=$1 id=$2 want got
  shift 2
  want=$(demuxer_for "$id")
  got=$(timeout 30 ffprobe -v error "$@" -show_entries format=format_name -of default=nw=1:nk=1 "$input" </dev/null 2>/dev/null)
  case ",$got," in
    *,"$want",*) return 0 ;;
    *) echo "    $id probes as '${got:-nothing}', want $want"; return 1 ;;
  esac
}

# fetch_body <url> <file> <live 0|1> [max seconds]: HTTP 200 with a body. A
# live body that is still streaming when the time is up counts as delivered.
fetch_body() {
  local url=$1 file=$2 live=$3 secs=${4:-25} code rc size
  code=$(curl -sS -L --max-time "$secs" -o "$file" -D "$file.headers" -w '%{http_code}' "$url" 2>/dev/null)
  rc=$?
  size=$(wc -c <"$file" 2>/dev/null | tr -d ' ')
  if [ "$rc" = 28 ] && [ "$live" = 1 ] && [ "${size:-0}" -gt 0 ]; then rc=0; fi
  if [ "$rc" != 0 ] || [ "$code" != 200 ] || [ "${size:-0}" -eq 0 ]; then
    echo "    HTTP ${code:-none}, curl exit $rc, ${size:-0} bytes from ${url%%\?*}"
    return 1
  fi
}

# progressive_plays <id> <url> <live>: a bounded download of the format whose
# container is the format's and whose first frame decodes.
progressive_plays() {
  local id=$1 url=$2 live=$3 file query='dl=1' opts=() rc
  [ "$live" = 1 ] && query='startunix=-8&duration=4&dl=1'
  file=$(mktemp "$STACK_STATE_DIR/format-$id.XXXXXX") || return 1
  fetch_body "$(with_query "$url" "$query")" "$file" "$live" || return 1
  [ "$id" = h264 ] && opts=(-f h264)
  probe_container "$file" "$id" "${opts[@]}" && decodes_first_frame "$file" "${opts[@]}"
  rc=$?
  [ "$rc" = 0 ] && rm -f "$file" "$file.headers"
  [ "$rc" = 0 ] || echo "    evidence: $file"
  return "$rc"
}

# segmented_plays <id> <url>: ffmpeg's HLS or DASH demuxer follows the manifest
# and decodes the first frame.
segmented_plays() {
  if [ "$1" = dash ] && [ "$dash_available" = 0 ]; then return 3; fi
  probe_container "$2" "$1" -rw_timeout 15000000 && decodes_first_frame "$2" -rw_timeout 15000000
}

# body_plays <id> <url> <live>: formats ffmpeg cannot follow or decode alone,
# checked by content: the MSS manifest and its first video fragment, the HDS
# manifest and its bootstrap, an SDP description, a JPEG still or Motion JPEG
# stream, SubRip or WebVTT cues, and JSON metadata.
body_plays() {
  local id=$1 url=$2 live=$3 file query='' secs=20 live_like=$3
  if [ "$live" = 1 ]; then
    case "$id" in
      # The thumbnail metadata track emits one update every five seconds.
      json) query='startunix=-16&duration=12' ;;
      srt | webvtt) query='startunix=-8&duration=4' ;;
    esac
  fi
  file=$(mktemp "$STACK_STATE_DIR/format-$id.XXXXXX") || return 1
  # Motion JPEG is an endless stream for live and VoD alike; take what arrives in time.
  [ "$id" = mjpg ] && secs=6 live_like=1
  fetch_body "$(with_query "$url" "$query")" "$file" "$live_like" "$secs" || return 1
  if [ "$id" = jpg ] && ! decodes_first_frame "$file"; then
    echo "    evidence: $file"
    return 1
  fi
  python3 - "$id" "$url" "$file" <<'PY' || { echo "    evidence: $file"; return 1; }
import base64, re, ssl, sys, urllib.parse, urllib.request
import xml.etree.ElementTree as ET

fmt, url, path = sys.argv[1], sys.argv[2], sys.argv[3]
body = open(path, "rb").read()
headers = open(path + ".headers", "rb").read().decode("latin-1").lower()


def bad(msg):
    print(f"    {fmt}: {msg}")
    sys.exit(1)


def local(tag):
    return tag.rsplit("}", 1)[-1]


def child_data(relative):
    child = urllib.parse.urlsplit(urllib.parse.urljoin(url, relative))
    parent = urllib.parse.urlsplit(url)
    if (child.scheme, child.netloc) != (parent.scheme, parent.netloc):
        bad("manifest referenced a different origin")
    query = "&".join(q for q in (child.query, parent.query) if q)
    with urllib.request.urlopen(child._replace(query=query).geturl(), timeout=15) as response:
        return response.read()


if fmt == "mss":
    root = ET.fromstring(body)
    if local(root.tag) != "SmoothStreamingMedia":
        bad(f"root element is {local(root.tag)}")
    video = [s for s in root if local(s.tag) == "StreamIndex" and s.get("Type") == "video"]
    if not video:
        bad("no video StreamIndex")
    stream = video[0]
    levels = [q for q in stream if local(q.tag) == "QualityLevel"]
    chunks = [c for c in stream if local(c.tag) == "c"]
    if not levels or not chunks or chunks[0].get("t") is None:
        bad("no QualityLevel or timed chunk")
    frag = stream.get("Url", "").replace("{bitrate}", levels[0].get("Bitrate", ""))
    for placeholder in ("{start_time}", "{start time}"):
        frag = frag.replace(placeholder, chunks[0].get("t"))
    data = child_data(frag)
    if b"moof" not in data[:64] or b"mdat" not in data:
        bad(f"fragment {frag} is not moof+mdat ({len(data)} bytes)")
elif fmt == "hds":
    root = ET.fromstring(body)
    media = [m for m in root if local(m.tag) == "media"]
    boot = [b for b in root if local(b.tag) == "bootstrapInfo"]
    if local(root.tag) != "manifest" or not media or not boot:
        bad("manifest lacks media or bootstrapInfo")
    for info in boot:
        data = child_data(info.get("url")) if info.get("url") else base64.b64decode(info.text or "")
        if data[4:8] != b"abst" or not 8 <= int.from_bytes(data[:4], "big") <= len(data):
            bad("bootstrapInfo is not an abst box")
elif fmt == "sdp":
    text = body.decode("utf-8", "replace")
    if not text.startswith("v=0") or not re.search(r"^m=(video|audio) ", text, re.M):
        bad("not an SDP description with media")
elif fmt == "jpg":
    if not body.startswith(b"\xff\xd8\xff"):
        bad("body is not a JPEG")
elif fmt == "mjpg":
    if "multipart/x-mixed-replace" not in headers or b"\xff\xd8\xff" not in body:
        bad("not a multipart stream of JPEG frames")
elif fmt == "srt":
    if not re.search(rb"\d\d:\d\d:\d\d,\d{3} --> \d\d:\d\d:\d\d,\d{3}", body):
        bad("no SubRip cue")
elif fmt == "webvtt":
    if not body.lstrip(b"\xef\xbb\xbf").startswith(b"WEBVTT"):
        bad("no WEBVTT header")
elif fmt == "json":
    text = body.decode("utf-8", "replace").lstrip()
    if not text[:1] in ("[", "{"):
        bad("body is not JSON")
else:
    bad("no content check")
PY
  rm -f "$file" "$file.headers"
}

# ws_plays <id> <url>: the WebSocket upgrade and the first frame. Media formats
# are asked for codec data and playback, as Mist's players do; wsmp4's frames
# must decode; webrtc must answer an SDP offer.
ws_plays() {
  local id=$1 url=$2 file rc
  file=$(mktemp "$STACK_STATE_DIR/format-$id.XXXXXX") || return 1
  timeout 40 python3 - "$id" "$url" "$file" <<'PY'
import asyncio, json, os, ssl, sys
import websockets

fmt, url, out = sys.argv[1], sys.argv[2], sys.argv[3]
OFFER = "\r\n".join([
    "v=0", "o=- 4611731400430051336 2 IN IP4 127.0.0.1", "s=-", "t=0 0",
    "a=group:BUNDLE 0", "a=msid-semantic: WMS",
    "m=video 9 UDP/TLS/RTP/SAVPF 102", "c=IN IP4 0.0.0.0", "a=rtcp:9 IN IP4 0.0.0.0",
    "a=ice-ufrag:stck", "a=ice-pwd:stackscenarioformatmatrix01",
    "a=fingerprint:sha-256 " + ":".join(["AB"] * 32),
    "a=setup:actpass", "a=mid:0", "a=recvonly", "a=rtcp-mux",
    "a=rtpmap:102 H264/90000", "a=rtcp-fb:102 nack", "a=rtcp-fb:102 nack pli",
    "a=fmtp:102 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", "",
])


def context():
    if not url.startswith("wss://"):
        return {}
    ctx = ssl.create_default_context()
    trust = os.environ.get("STACK_EDGE_TRUST_FILE", "")
    if trust and os.path.exists(trust):
        ctx.load_verify_locations(trust)
    return {"ssl": ctx}


async def main():
    async with websockets.connect(url, open_timeout=10, max_size=None, **context()) as ws:
        if fmt == "webrtc":
            await ws.send(json.dumps({"type": "offer_sdp", "offer_sdp": OFFER}))
            while True:
                msg = json.loads(await asyncio.wait_for(ws.recv(), 20))
                if msg.get("type") == "on_answer_sdp":
                    answer = msg.get("answer_sdp", "")
                    if msg.get("result") is True and "m=video" in answer:
                        return 0
                    print(f"    webrtc answer refused: {json.dumps(msg)[:300]}")
                    return 1
                if msg.get("type") == "error":
                    print(f"    webrtc error: {json.dumps(msg)[:300]}")
                    return 1
        if fmt != "json_ws":
            await ws.send(json.dumps({"type": "request_codec_data"}))
            await ws.send(json.dumps({"type": "play"}))
        binary, texts = bytearray(), 0
        loop = asyncio.get_running_loop()
        deadline = loop.time() + 20
        while loop.time() < deadline and len(binary) < 256 * 1024:
            try:
                msg = await asyncio.wait_for(ws.recv(), max(0.1, deadline - loop.time()))
            except asyncio.TimeoutError:
                break
            if isinstance(msg, bytes):
                binary += msg
                if fmt != "wsmp4":
                    break
            else:
                texts += 1
                # Short clips finish before the byte cap. Mist sends on_stop
                # before closing. The collected MP4 must still decode below.
                if fmt == "wsmp4" and json.loads(msg).get("type") == "on_stop":
                    break
                if fmt == "json_ws":
                    json.loads(msg)
                    return 0
        with open(out, "wb") as f:
            f.write(binary)
        if not binary:
            print(f"    {fmt}: no binary frame after {texts} text frame(s)")
            return 1
        if fmt == "h264_ws" and b"\x00\x00\x01" not in binary:
            print("    h264_ws: the first frame carries no Annex B start code")
            return 1
        return 0


try:
    sys.exit(asyncio.run(main()))
except Exception as exc:
    print(f"    {fmt}: {type(exc).__name__}: {exc}")
    sys.exit(1)
PY
  rc=$?
  if [ "$rc" = 0 ] && [ "$id" = wsmp4 ]; then
    probe_container "$file" mp4 && decodes_first_frame "$file"
    rc=$?
  fi
  [ "$rc" = 0 ] && rm -f "$file"
  [ "$rc" = 0 ] || echo "    evidence: $file"
  return "$rc"
}

WHEP_BIN=''
whep_plays() { # whep_plays <url>: video RTP arrives over WHEP, or 3 when no client can be built
  if [ -z "$WHEP_BIN" ]; then
    command -v go >/dev/null 2>&1 || return 3
    WHEP_BIN="$STACK_STATE_DIR/whep"
    # The checkout is read-only in stack-runner, without .git.
    (cd "$STACK_LIB_DIR/whep" && go build -buildvcs=false -o "$WHEP_BIN" .) >"$STACK_STATE_DIR/whep-build.log" 2>&1 ||
      { WHEP_BIN=''; return 3; }
  fi
  local out
  out=$("$WHEP_BIN" "$1" 20 30 2>>"$STACK_STATE_DIR/whep-formats.log")
  echo "    whep: $out"
  [ "$(jq -r '.video_packets // 0' <<<"$out" 2>/dev/null)" -ge 20 ]
}

# direct_plays <id> <url>: ffprobe and the first frame through the listener;
# 3 when the runner's FFmpeg cannot read the protocol. DTSC has no FFmpeg
# reader, so its listener must accept a connection.
direct_plays() {
  local id=$1 url=$2 opts=()
  case "$id" in
    dtsc)
      python3 - "$url" <<'PY'
import socket, sys, urllib.parse
u = urllib.parse.urlsplit(sys.argv[1])
try:
    socket.create_connection((u.hostname, u.port or 4200), timeout=10).close()
except OSError as exc:
    print(f"    dtsc: {exc}")
    sys.exit(1)
PY
      return
      ;;
    rtsp) opts=(-rtsp_transport tcp -timeout 15000000) ;;
    rtmp) opts=(-rw_timeout 15000000) ;;
    srt_pull)
      playback_supports_srt ffmpeg && playback_supports_srt ffprobe || return 3
      ;;
  esac
  local got
  got=$(timeout 30 ffprobe -v error "${opts[@]}" -show_entries stream=codec_type -of csv=p=0 "$url" </dev/null 2>&1)
  case "$got" in
    *video* | *audio*) ;;
    *) echo "    $id probe: $(printf '%s' "$got" | tail -2 | tr '\n' ' ')"; return 1 ;;
  esac
  decodes_first_frame "$url" "${opts[@]}"
}

# format_plays <id> <url> <live 0|1>: 0 plays, 3 cannot be checked here, else fails.
format_plays() {
  local id=$1 url=$2 live=$3 transport kind
  transport=$(fmt_field "$id" transport)
  kind=$(fmt_field "$id" kind)
  case "$transport:$kind:$id" in
    direct:*) direct_plays "$id" "$url" ;;
    webrtc:*:whep) whep_plays "$url" ;;
    webrtc:*:webrtc | ws:*) ws_plays "$id" "$url" ;;
    http:media:hls | http:media:llhls | http:media:dash) segmented_plays "$id" "$url" ;;
    http:media:mss | http:media:hds | http:media:sdp) body_plays "$id" "$url" "$live" ;;
    http:media:*) progressive_plays "$id" "$url" "$live" ;;
    http:image:* | http:subtitle:* | http:metadata:*) body_plays "$id" "$url" "$live" ;;
    http:page:*) fetch_body "$url" "$(mktemp "$STACK_STATE_DIR/format-page.XXXXXX")" 0 10 ;;
    *) echo "    no check for $id ($transport/$kind)"; return 1 ;;
  esac
}

# A cold pull can answer with a loading state before the source publishes its tracks.
mist_sources_ready() {
  local url=$1 file=$2 deadline=$(($(date +%s) + 30))
  while curl -sS -f -m 10 -A 'FrameWorks stack' -o "$file" "$url"; do
    jq -e '.source | length > 0' "$file" >/dev/null 2>&1 && return 0
    jq -e '.error == "Stream is booting" or .error == "Stream is initializing" or .error == "Stream is waiting for data"' "$file" >/dev/null 2>&1 || return 1
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    sleep 1
  done
  return 1
}

# format_matrix <label> <foghorn> <playback id> <live 0|1>: the advertisement of
# the node Foghorn places the viewer on leaves out nothing Mist lists for the
# stream, every format Mist lists plays, and any other is handed to the edge.
format_matrix() {
  local label=$1 base=$2 playback=$3 live=$4 resolved json_url json_file rows row id url prefix name query
  local advertised=() unknown=() listed=() expected='' got missing rc
  resolved=$(mktemp "$STACK_STATE_DIR/format-resolve.XXXXXX") || return
  if ! curl -sS -f -m 20 -o "$resolved" "$base/play/$playback" ||
    ! jq -e '.primary.outputs | length > 0' "$resolved" >/dev/null 2>&1; then
    fail "$label: $base resolves $playback with outputs ($(head -c 300 "$resolved" 2>/dev/null))"
    return
  fi
  mapfile -t rows < <(advertised_formats "$resolved")
  json_url=''
  for row in "${rows[@]}"; do
    IFS=$'\t' read -r id url prefix name query <<<"$row"
    case "$id" in
      '?')
        # player.js is the HTTP connector's asset next to the player page.
        case "${url%%\?*}" in */player.js) ;; *) unknown+=("$url") ;; esac
        continue
        ;;
    esac
    advertised+=("$id"$'\t'"$url")
    if [ -z "$json_url" ] && [ "$(fmt_field "$id" handler)" = http ] && [ -n "$name" ]; then
      json_url="$prefix/json_$name.js$query"
    fi
  done
  check "$label: every advertised URL through $base is a registry format${unknown[*]:+ (not: ${unknown[*]})}" \
    test "${#unknown[@]}" = 0
  check "$label: $base advertises hls" grep -q $'^hls\t' <(printf '%s\n' "${advertised[@]}")

  if [ -n "$json_url" ]; then
    json_file=$(mktemp "$STACK_STATE_DIR/format-json_.XXXXXX")
    if mist_sources_ready "$json_url" "$json_file"; then
      mapfile -t listed < <(mist_source_formats "$json_file" | grep -v '^?' | sort -u)
      mist_source_formats "$json_file" | grep '^?' | sed 's/^?/    json_ lists an unknown source: /'
      expected=$(expected_formats "${listed[@]}")
      got=$(printf '%s\n' "${advertised[@]}" | cut -f1 | while read -r id; do
        case "$(fmt_field "$id" transport):$(fmt_field "$id" kind)" in direct:* | *:page) ;; *) echo "$id" ;; esac
      done | sort -u)
      missing=$(comm -23 <(printf '%s\n' "$expected") <(printf '%s\n' "$got") | tr '\n' ' ')
      check "$label: the advertisement through $base leaves out none of Mist's json_ sources and url_match aliases (missing: ${missing:-none})" \
        test -z "$missing"
    else
      fail "$label: Mist's $(printf '%s' "${json_url%%\?*}") lists sources ($(head -c 300 "$json_file" 2>/dev/null))"
    fi
  else
    fail "$label: no advertised HTTP format through $base to derive Mist's json_ URL from"
  fi
  check "$label: $base advertises rtmp, which the edge's RTMP connector serves" \
    grep -q $'^rtmp\t' <(printf '%s\n' "${advertised[@]}")

  for row in "${advertised[@]}"; do
    IFS=$'\t' read -r id url <<<"$row"
    case "$(fmt_field "$id" transport):$(fmt_field "$id" kind)" in
      direct:* | *:page) ;;
      *)
        if ! grep -qx "$id" <<<"$expected"; then
          [ "$(fmt_field "$id" handler)" != http ] ||
            check "$label: $id, which Mist lists no tracks for, is handed to the edge through $base" \
              test "$(curl -s -m 10 -o /dev/null -w '%{http_code}' "$base/play/$playback/$id")" = 307
          continue
        fi
        ;;
    esac
    format_plays "$id" "$url" "$live"
    rc=$?
    case "$rc" in
      0) pass "$label: $id plays through $base" ;;
      3) blocked "$label: $id cannot be checked from this runner" ;;
      *) fail "$label: $id plays through $base (${url%%\?*})" ;;
    esac
  done
}

# --- live, DVR and stored clip ------------------------------------------------

run_source_case() {
  local ingest=$1
  BASE=$2
  shift 2
  local matrix_bases=("$@")
  log "publish to $ingest; resolve through both cells"
  S=$(create_stream "stack-progressive-$(date +%s)" true)
  SID=$(echo "$S" | jq -r '.id // empty')
  UUID=$(echo "$S" | jq -r '.streamId // empty')
  PB=$(echo "$S" | jq -r '.playbackId // empty')
  KEY=$(echo "$S" | jq -r '.streamKey // empty')
  [ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || {
    fail "create the progressive playback source"
    finish
  }
  # The publisher outlives the live, DVR and clip matrices; cleanup stops it.
  # WHEP and WebRTC offer H.264 video. Mist excludes tracks with B-frames.
  PUB=$(publish_until_admitted "$ingest" "$KEY" 320x180 10 1200 120 webrtc) || {
    fail "publish the progressive playback source"
    finish
  }
  eventually 60 "live HLS delivers media" media_at "$BASE" "$PB" || finish

  # A finite range avoids leaving a progressive live download connected until
  # the publisher stops. Both HTTP errors and valid-but-wrong formats fail.
  mp4_at() {
    local base=$1 playback=$2 query=${3:-} file format code frames count rc
    file=$(mktemp "$STACK_STATE_DIR/progressive-mp4.XXXXXX") || return 1
    code=$(curl -sS -fL --max-time 25 -o "$file" -w '%{http_code}' \
      "$base/play/$playback.mp4$query" 2>/dev/null)
    rc=$?
    if [ "$rc" != 0 ]; then
      echo "    MP4 HTTP $code, curl exit $rc, $(wc -c <"$file" | tr -d ' ') bytes; evidence: $file"
      ffprobe -v error -show_entries format=format_name,duration -of json "$file" 2>/dev/null || true
      return 1
    fi
    [ "$code" = 200 ] || { rm -f "$file"; return 1; }
    # Inspect the container as well as decoding: HLS served under .mp4 is wrong.
    format=$(ffprobe -v error -show_entries format=format_name -of default=nw=1:nk=1 "$file" 2>/dev/null)
    case ",$format," in
      *,mp4,*) ;;
      *) rm -f "$file"; return 1 ;;
    esac
    # A requested duration bounds the media: one keyframe interval of slack at each end.
    local want got
    want=$(printf '%s\n' "$query" | sed -n 's/.*[?&]duration=\([0-9][0-9]*\).*/\1/p')
    if [ -n "$want" ]; then
      got=$(ffprobe -v error -show_entries format=duration -of default=nw=1:nk=1 "$file" 2>/dev/null)
      if ! awk -v got="$got" -v want="$want" 'BEGIN { exit !(got != "" && got + 0 <= want + 4) }'; then
        echo "    MP4 holds ${got:-no}s for duration=$want; evidence: $file"
        return 1
      fi
    fi
    frames=$(ffmpeg -nostdin -hide_banner -loglevel error -xerror -i "$file" -map 0:v:0 -frames:v 3 -f framemd5 - 2>/dev/null)
    rc=$?
    rm -f "$file"
    [ "$rc" = 0 ] || return "$rc"
    count=$(printf '%s\n' "$frames" | awk '!/^#/ && NF {count++} END {print count+0}')
    [ "$count" = 3 ]
  }
  # The live HLS check guarantees media exists; wait for enough history to cut
  # the requested interval, independently of the protocol under test.
  sleep 12
  for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
    check "live MP4 decodes through $base" mp4_at "$base" "$PB" '?startunix=-8&duration=4&dl=1'
  done
  for base in "${matrix_bases[@]}"; do
    format_matrix live "$base" "$PB" 1
  done

  dvr_started() {
    local row
    row=$(pg commodore "SELECT playback_id, dvr_hash FROM commodore.dvr_recordings
      WHERE tenant_id='$STACK_TENANT_ID' AND stream_id='$UUID'
      ORDER BY created_at DESC LIMIT 1")
    IFS='|' read -r DVR_PB DVR_HASH <<<"$row"
    [ -n "$DVR_PB" ] && [ -n "$DVR_HASH" ]
  }
  if eventually 45 "DVR registered for this source" dvr_started; then
    eventually 45 "live DVR HLS delivers media" media_at "$BASE" "$DVR_PB"
    for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
      check "live DVR MP4 decodes through $base" mp4_at "$base" "$DVR_PB" '?startunix=-8&duration=4&dl=1'
    done
    for base in "${matrix_bases[@]}"; do
      format_matrix DVR "$base" "$DVR_PB" 1
    done
  fi

  R=$(gql 'mutation($i:CreateClipInput!){createClip(input:$i){__typename ... on Clip{id playbackId} ... on ValidationError{message}}}' \
    "$(jq -cn --arg id "$SID" --argjson start $(($(date +%s) - 10)) \
      '{i:{streamId:$id,title:"stack progressive clip",mode:"DURATION",startUnix:$start,duration:4}}')")
  CID=$(echo "$R" | jq -r '.data.createClip.id // empty')
  CPB=$(echo "$R" | jq -r '.data.createClip.playbackId // empty')
  if [ -n "$CID" ] && [ -n "$CPB" ]; then
    if eventually 90 "stored clip HLS delivers media" media_at "$BASE" "$CPB"; then
      for base in $FOGHORN_A_URLS $FOGHORN_B_URLS; do
        check "stored clip MP4 decodes through $base" mp4_at "$base" "$CPB" '?dl=1'
      done
      for base in "${matrix_bases[@]}"; do
        format_matrix clip "$base" "$CPB" 0
      done
    fi
  else
    fail "create the stored clip for progressive playback"
  fi
}

# Each cell's first Foghorn places on its own cell's edges; the source cell's
# matrix covers the origin edge and the other cell's covers a pulling edge.
run_source_case "$EDGE_A_RTMP" "${FOGHORN_A_URLS%% *}" "${FOGHORN_A_URLS%% *}" "${FOGHORN_B_URLS%% *}"
cleanup
SID='' CID='' DVR_HASH='' PUB=''
run_source_case "$EDGE_B_RTMP" "${FOGHORN_B_URLS%% *}" "${FOGHORN_B_URLS%% *}"
cleanup
SID='' CID='' DVR_HASH='' PUB=''

# --- uploaded VoD with audio starting after video -----------------------------

# Mist's VoD DASH timeline subtracted the audio track's first timestamp from
# the video timing track's key times, so audio that starts after the video got
# an S@t near 2^64 and every audio segment answered 404.
log "uploaded VoD whose audio starts after its video"
VOD_FILE="$STACK_STATE_DIR/progressive-late-audio.mp4"
if ffmpeg -nostdin -hide_banner -loglevel error -y -f lavfi -i 'testsrc2=size=640x360:rate=25' \
  -itsoffset 0.5 -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 20 \
  -c:v libx264 -preset veryfast -profile:v baseline -bf 0 -g 50 -pix_fmt yuv420p -c:a aac -movflags +faststart "$VOD_FILE"; then
  V=$(upload_vod "$VOD_FILE" "stack late-audio vod")
  VID=$(echo "$V" | jq -r '.id // empty')
  VPB=$(echo "$V" | jq -r '.playbackId // empty')
else
  V='render failed'
fi
vod_ready() {
  local s
  s=$(vod_status "$VID")
  echo "    status=$s"
  [ "$s" = FAILED ] && return 2
  [ "$s" = READY ]
}
# dash_timeline_sane <mpd url>: every SegmentTimeline start lies within the
# presentation, and both an audio and a video AdaptationSet exist.
dash_timeline_sane() {
  python3 - "$1" <<'PY'
import re, sys, urllib.request
import xml.etree.ElementTree as ET

def local(tag):
    return tag.rsplit("}", 1)[-1]

def seconds(iso):
    m = re.fullmatch(r"PT(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?", iso or "")
    if not m:
        return None
    h, mi, s = (float(x) if x else 0.0 for x in m.groups())
    return h * 3600 + mi * 60 + s

with urllib.request.urlopen(sys.argv[1], timeout=15) as r:
    root = ET.fromstring(r.read())
total = seconds(root.get("mediaPresentationDuration"))
if total is None:
    print(f"    no mediaPresentationDuration: {root.get('mediaPresentationDuration')}")
    sys.exit(1)
kinds, ok = set(), True
for aset in root.iter():
    if local(aset.tag) != "AdaptationSet":
        continue
    kind = (aset.get("contentType") or aset.get("mimeType") or "").split("/")[0]
    for node in aset.iter():
        if local(node.tag) == "Representation" and not kind:
            kind = (node.get("mimeType") or "").split("/")[0]
    kinds.add(kind)
    for tmpl in aset.iter():
        if local(tmpl.tag) != "SegmentTemplate":
            continue
        scale = int(tmpl.get("timescale", "1"))
        for s in tmpl.iter():
            if local(s.tag) == "S" and s.get("t") is not None and int(s.get("t")) / scale > total + 60:
                print(f"    {kind} S@t={s.get('t')} at timescale {scale} lies past the {total}s presentation")
                ok = False
if not {"audio", "video"} <= kinds:
    print(f"    AdaptationSets: {sorted(kinds)}")
    ok = False
sys.exit(0 if ok else 1)
PY
}
if [ -n "$VID" ] && [ -n "$VPB" ]; then
  if eventually 420 "late-audio VoD reaches READY" vod_ready; then
    VOD_BASE="${FOGHORN_A_URLS%% *}"
    VOD_JSON=$(mktemp "$STACK_STATE_DIR/format-vod.XXXXXX")
    curl -sS -f -m 20 -o "$VOD_JSON" "$VOD_BASE/play/$VPB" >/dev/null
    DASH_URL=$(advertised_formats "$VOD_JSON" | awk -F '\t' '$1 == "dash" {print $2; exit}')
    if [ -n "$DASH_URL" ]; then
      check "VoD DASH timeline stays within the presentation when audio starts after video" dash_timeline_sane "$DASH_URL"
      if [ "$dash_available" = 0 ]; then
        blocked "VoD DASH decoding needs an FFmpeg and FFprobe build with the DASH demuxer"
      else
        check "VoD DASH decodes a first video frame" decodes_first_frame "$DASH_URL" -rw_timeout 15000000
        # shellcheck disable=SC2016
        check "VoD DASH decodes a first audio frame" bash -c \
          'timeout 40 ffmpeg -nostdin -hide_banner -loglevel error -xerror -rw_timeout 15000000 -i "$1" -map 0:a:0 -frames:a 1 -f framemd5 - | grep -qv "^#"' \
          _ "$DASH_URL"
      fi
    else
      fail "VoD advertises dash through $VOD_BASE"
    fi
    format_matrix VoD "$VOD_BASE" "$VPB" 0
  fi
else
  fail "upload the late-audio VoD: $V"
fi
cleanup_vod
finish
