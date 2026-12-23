#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: commodore edge foghorn
# An RTMP viewer picks the parameters of the stream it plays, so its audio
# parameter may select tracks or add silence and never names something for the
# edge to open. Each play asks for audio from a web server on the edge's own
# loopback address, or from a file: neither is opened, and the video plays.
# Catches: an edge that fetches a viewer's audio= address with its own network
# access, or reads the file it names.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 timeout || finish

SID='' PUB=''
PORT=$((20000 + RANDOM % 10000))
ADDRESS="http://127.0.0.1:$PORT/custom.aac"
FILE="/stack-rtmp-audio-$PORT.aac"
EDGES=("${STACK_EDGE_A_SERVICE:-edge}")
if stack_service_exists "${STACK_EDGE_B_SERVICE:-edge-b}"; then EDGES+=("${STACK_EDGE_B_SERVICE:-edge-b}"); fi
request_log() { printf '%s/rtmp-audio-%s-%s.log' "$STACK_STATE_DIR" "$PORT" "$1"; }
ask_listener() { stack_exec "$1" curl -s -m 5 "http://127.0.0.1:$PORT/$2" </dev/null >/dev/null 2>&1; }
cleanup() {
  local edge
  for edge in "${EDGES[@]}"; do ask_listener "$edge" stop; done
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

# The edge image has Perl and no Python. The listener prints each connection and
# its request line here, writes nothing on the edge, and ends at /stop or by itself.
LISTENER='$| = 1; my $s = IO::Socket::INET->new(LocalAddr => "127.0.0.1", LocalPort => shift, Listen => 16, ReuseAddr => 1) or die "listen: $!\n"; print "ready\n"; while (my $c = $s->accept) { print "connection\n"; my $l = <$c>; $l = "" unless defined $l; $l =~ s/[\r\n]+//g; print "request $l\n"; print $c "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"; close $c; last if $l =~ m{^GET /stop }; }'
control_seen() { grep -q '^request GET /control ' "$(request_log "$1")"; }
log "a web server on each edge's loopback address, port $PORT"
for edge in "${EDGES[@]}"; do
  stack_exec "$edge" timeout 600 perl -MIO::Socket::INET -e "$LISTENER" "$PORT" </dev/null >"$(request_log "$edge")" 2>&1 &
  eventually 30 "$edge: the listener is up" grep -q '^ready$' "$(request_log "$edge")" || {
    sed 's/^/  listener: /' "$(request_log "$edge")" | tail -3
    finish
  }
  ask_listener "$edge" control
  check "$edge: the listener records a request made on the edge" control_seen "$edge" || finish
done
connections() { local edge; for edge in "${EDGES[@]}"; do grep -c '^connection$' "$(request_log "$edge")"; done | awk '{n += $1} END {print n + 0}'; }

S=$(create_stream "stack-rtmp-audio-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] || { fail "createStream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 600) || { PUB=''; fail "setup publisher was not admitted"; finish; }
BASE=${FOGHORN_A_URLS%% *}
rtmp_offered() {
  RTMP_URL=$(curl -s -m 10 "$BASE/play/$PB" | jq -r '[.primary.outputs // {} | .[] | .url // empty | select(startswith("rtmp"))][0] // empty' 2>/dev/null)
  [ -n "$RTMP_URL" ]
}
eventually 90 "$BASE offers an RTMP playback URL" rtmp_offered || finish

# tracks <parameters>: the track types an RTMP viewer with these receives, sorted.
tracks() {
  local url=$RTMP_URL separator='?'
  case "$url" in *\?*) separator='&' ;; esac
  [ -z "$1" ] || url="$url$separator$1"
  timeout 45 ffprobe -v error -rw_timeout 15000000 -analyzeduration 3000000 \
    -show_entries stream=codec_type -of csv=p=0 "$url" </dev/null 2>/dev/null | tr -d ',' | sort -u | tr '\n' ' '
}
plays_both() { [ "$(tracks '')" = 'audio video ' ]; }
eventually 90 "an RTMP viewer without parameters gets both tracks" plays_both || finish

encode() { python3 -c 'import sys, urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$1"; }
SINCE=$(utc_now)
# opens_nothing <what> <parameters>: this play reaches no listener and still has video.
opens_nothing() {
  local before got
  before=$(connections)
  got=$(tracks "$2")
  sleep 1
  check "$1: the edge fetches nothing" [ "$(connections)" = "$before" ]
  case "$got" in *video*) pass "$1: the video plays" ;; *) fail "$1: the viewer got '$got'" ;; esac
}
opens_nothing "an address" "audio=$(encode "$ADDRESS")"
opens_nothing "an address encoded twice" "audio=$(encode "$(encode "$ADDRESS")")"
opens_nothing "an address after a track selection" "audio=$(encode "none,$ADDRESS")"
opens_nothing "an address as replacement audio" "replace_audio=$(encode "$ADDRESS")"
opens_nothing "a file" "audio=$(encode "$FILE")"
opens_nothing "a file URL" "audio=$(encode "file://$FILE")"
for edge in "${EDGES[@]}"; do
  check "$edge: Mist tried to open no address or file of a viewer" \
    log_absent "$SINCE" "(Opening file|Error getting URI info for) '[^']*(127\.0\.0\.1:$PORT|stack-rtmp-audio-$PORT)" "$edge"
done

check "audio=none leaves the audio out" [ "$(tracks audio=none)" = 'video ' ]
check "audio=silent adds an audio track" [ "$(tracks audio=silent)" = 'audio video ' ]
for edge in "${EDGES[@]}"; do
  before=$(connections)
  ask_listener "$edge" control
  check "$edge: the listener was still recording at the end" [ "$(connections)" -gt "$before" ]
done
finish
