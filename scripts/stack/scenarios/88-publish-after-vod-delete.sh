#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge commodore edge foghorn livepeer
# Viewers play a VOD over keep-alive HLS through an edge's public /view base,
# the VOD is deleted, and Matroska pushes through that same base start at once.
# Deleting the VOD stops its Mist sessions, which closes upstream connections
# the edge's Caddy may hold idle. A push body streamed from the client cannot
# be replayed, so a push must not depend on one of those connections. Every
# push must be accepted. The edge's own Caddy, with the Caddyfile Helmsman
# renders, is on this path.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish
PUSHES=${STACK_POOL_PUSHES:-6}
VIEWERS=${STACK_POOL_VIEWERS:-16}
work="$STACK_STATE_DIR/publish-after-vod-delete"
mkdir -p "$work"
VID='' deleted=0 streams=() keys=()
cleanup() {
  local id
  for id in "${streams[@]}"; do delete_stream "$id"; done
  if [ -n "$VID" ] && [ "$deleted" = 0 ]; then
    gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$VID" '{id:$id}')" >/dev/null
  fi
}
trap cleanup EXIT

render_mp4 "$work/source.mp4" 640x360 15 12 || { fail 'render VOD source'; finish; }
V=$(upload_vod "$work/source.mp4" "stack publish after vod delete")
VID=$(echo "$V" | jq -r '.id // empty')
VPB=$(echo "$V" | jq -r '.playbackId // empty')
[ -n "$VID" ] && [ -n "$VPB" ] || { fail "upload: $V"; finish; }
vod_ready() {
  local s
  s=$(vod_status "$VID")
  [ "$s" = FAILED ] && return 2
  [ "$s" = READY ]
}
eventually 300 'VOD ready' vod_ready || finish

for i in $(seq 1 "$PUSHES"); do
  S=$(create_stream "stack-pool-push-$i-$(date +%s)" false)
  id=$(echo "$S" | jq -r '.id // empty')
  key=$(echo "$S" | jq -r '.streamKey // empty')
  [ -n "$id" ] && [ -n "$key" ] || { fail "createStream: $S"; finish; }
  streams+=("$id") keys+=("$key")
done

LOC=''
resolved() { LOC=$(location_at "${FOGHORN_A_URLS%% *}" "$VPB") && [[ "$LOC" == https://*/hls/* ]]; }
eventually 120 'the VOD resolves to an edge over HTTPS' resolved || finish
# The edge's public playback base (its EDGE_PUBLIC_URL), which a Matroska
# ingest URL for that edge also names; the pushes go to the edge the viewers
# use, whose Caddy pools the viewers' Mist connections.
BASE=${LOC%%/hls/*}
log "viewers and pushes through $BASE"

# keepalive_viewers <master url> <viewers>: that many viewers at once, each on
# its own keep-alive connection, read the master, its first variant and the
# first segment twice. Prints the number of viewers that got every response.
keepalive_viewers() {
  python3 - "$1" "$2" <<'PY'
import http.client, ssl, sys, threading, urllib.parse
master, count = sys.argv[1], int(sys.argv[2])
context = ssl.create_default_context()
ok = []
def path_of(url):
    parts = urllib.parse.urlsplit(url)
    return parts.path + ("?" + parts.query if parts.query else "")
def entry(base, body):
    line = next(l.strip() for l in body.decode("utf-8", "replace").splitlines() if l.strip() and not l.startswith("#"))
    return urllib.parse.urljoin(base, line)
def view():
    parts = urllib.parse.urlsplit(master)
    conn = http.client.HTTPSConnection(parts.hostname, parts.port or 443, context=context, timeout=20)
    def get(url):
        conn.request("GET", path_of(url))
        response = conn.getresponse()
        body = response.read()
        if response.status != 200:
            raise RuntimeError(f"{response.status} for {url}")
        return body
    try:
        variant = entry(master, get(master))
        segment = entry(variant, get(variant))
        for _ in range(2):
            get(segment)
            get(variant)
        ok.append(1)
    except Exception as exc:
        print(f"viewer failed: {exc}", file=sys.stderr)
threads = [threading.Thread(target=view) for _ in range(count)]
for thread in threads:
    thread.start()
for thread in threads:
    thread.join()
print(len(ok))
PY
}
viewers_ok=$(keepalive_viewers "$LOC" "$VIEWERS")
check "$VIEWERS keep-alive HLS viewers play the VOD through the edge ($viewers_ok succeeded)" [ "${viewers_ok:-0}" = "$VIEWERS" ]

R=$(gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename ... on DeleteSuccess{success}}}' "$(jq -cn --arg id "$VID" '{id:$id}')")
deleted=1
check "deleteVodAsset succeeds ($R)" json_has "$R" '.data.deleteVodAsset.success == true'

# Each push streams four seconds of Matroska from ffmpeg; Mist answers 200
# once it has ingested the whole body.
for i in "${!keys[@]}"; do
  (
    ffmpeg -hide_banner -loglevel error -re -f lavfi -i 'testsrc2=size=320x180:rate=15' \
      -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t 4 -c:v libx264 -preset veryfast -g 15 \
      -pix_fmt yuv420p -c:a aac -b:a 64k -f matroska - 2>"$work/push-$i.ffmpeg" |
      curl -s -m 60 -T - -o "$work/push-$i.body" -w '%{http_code}' "$BASE/${keys[$i]}.mkv" >"$work/push-$i.code"
  ) &
done
wait
for i in "${!keys[@]}"; do
  code=$(cat "$work/push-$i.code" 2>/dev/null)
  check "Matroska push $((i + 1)) through the edge right after the VOD delete is accepted (HTTP ${code:-none})" [ "$code" = 200 ]
done

finish
