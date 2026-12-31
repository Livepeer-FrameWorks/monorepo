#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: commodore edge foghorn periscope
# Viewers of the cell that does not hold the publisher ask for explicit formats
# from the first moment the stream is live. Their edge's copy then ends: the
# viewers leave, Mist closes the pull and erases the copy's audio and video
# tracks one by one, so its last list names metadata at most. The publisher is
# still live, so every replica of that cell must keep sending each format to an
# edge, and again after the publisher reconnected. Only a stream that really is
# starting or offline may answer so, and only until the replica first redirects.
# Catches: explicit formats refused with 503 in the other cell because Foghorn
# filtered Mist's formats by the last track list of a copy that had ended.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish
FORMATS=(hls/index.m3u8 hls cmaf/index.m3u8 dash whep mp4)
ROUNDS=5
read -r -a REMOTE <<<"$FOGHORN_B_URLS"
PUB='' SID='' ORIGIN='' COPY_NODE='' MARK=''
cleanup() {
  [ -z "$PUB" ] || stop_publisher "$PUB"
  [ -z "$SID" ] || delete_stream "$SID"
}
trap cleanup EXIT

S=$(create_stream "stack-ended-copy-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
UUID=$(echo "$S" | jq -r '.streamId // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }

INTERNAL=$(internal_name_of "$UUID") || { fail "find the logical stream for the copy"; finish; }

# ask <foghorn> <format path>: sets CODE and REASON, and LOCATION on a redirect.
ask() {
  local headers body
  headers=$(mktemp "$STACK_STATE_DIR/ended-copy.XXXXXX") || return 1
  body=$(curl -s -m 10 -D "$headers" -w '\n%{http_code}' "$1/play/$PB/$2")
  CODE=${body##*$'\n'}
  REASON=$(printf '%s' "${body%$'\n'*}" | jq -r '.code // empty' 2>/dev/null)
  LOCATION=$(awk 'tolower($1)=="location:"{print $2}' "$headers" | tr -d '\r')
  rm -f "$headers"
}

# live_without_refusal <moment> <seconds>: asks every remote replica for every
# format until all redirect. "starting" and "offline" are answers about the
# stream and accepted until the replica's first redirect; nothing else is, and
# after it only redirects are.
live_without_refusal() {
  local moment=$1 deadline=$(($(date +%s) + $2)) base format refused=0 waiting
  local -A redirected=()
  while :; do
    waiting=0
    for base in "${REMOTE[@]}"; do
      for format in "${FORMATS[@]}"; do
        ask "$base" "$format"
        if [ "$CODE" = 307 ] && [ -n "$LOCATION" ]; then
          redirected[$base]=1
          continue
        fi
        case "${redirected[$base]:-0}:$REASON" in
          0:STREAM_STARTING | 0:STREAM_OFFLINE) waiting=1 ;;
          *) refused=$((refused + 1)); printf '    %s: %s via %s -> %s %s\n' "$moment" "$format" "$base" "$CODE" "$REASON" ;;
        esac
      done
    done
    [ "$waiting" = 1 ] && [ "$refused" = 0 ] && [ "$(date +%s)" -lt "$deadline" ] || break
    sleep 1
  done
  check "$moment: every remote replica redirects every format ($refused refused)" test "$refused$waiting" = 00
}

# strictly_redirected <moment>: only redirects, for a number of rounds.
strictly_redirected() {
  local moment=$1 base format round refused=0
  for ((round = 1; round <= ROUNDS; round++)); do
    for base in "${REMOTE[@]}"; do
      for format in "${FORMATS[@]}"; do
        ask "$base" "$format"
        [ "$CODE" = 307 ] && [ -n "$LOCATION" ] && continue
        refused=$((refused + 1))
        printf '    %s, round %d: %s via %s -> %s %s\n' "$moment" "$round" "$format" "$base" "$CODE" "$REASON"
      done
    done
    sleep 1
  done
  check "$moment: no explicit format is refused ($refused refused)" test "$refused" = 0
}

ch_now() { ch "SELECT toUnixTimestamp(now())"; }

# find_copy: COPY_NODE is a node other than the publisher's that listed audio
# or video for the stream since MARK.
find_copy() {
  COPY_NODE=$(ch "SELECT node_id FROM periscope.track_list_events
    WHERE tenant_id = toUUID('$STACK_TENANT_ID') AND stream_id = toUUID('$UUID') AND node_id != '$ORIGIN'
      AND timestamp >= toDateTime($MARK) AND video_track_count + audio_track_count > 0
    ORDER BY timestamp DESC LIMIT 1")
  [[ "$COPY_NODE" =~ ^[A-Za-z0-9._-]+$ ]]
}

# copy_ended: the copy's newest list has no audio or video, or Mist reported the
# end of the stream on that node after the copy last listed any.
copy_ended() {
  local row last ended since events
  row=$(ch "WITH (SELECT max(timestamp) FROM periscope.track_list_events
      WHERE tenant_id = toUUID('$STACK_TENANT_ID') AND stream_id = toUUID('$UUID') AND node_id = '$COPY_NODE'
        AND video_track_count + audio_track_count > 0) AS last_media
    SELECT toUnixTimestamp(last_media), (SELECT count() FROM periscope.track_list_events
      WHERE tenant_id = toUUID('$STACK_TENANT_ID') AND stream_id = toUUID('$UUID') AND node_id = '$COPY_NODE'
        AND timestamp > last_media)
      + (SELECT count() FROM periscope.stream_event_log
      WHERE tenant_id = toUUID('$STACK_TENANT_ID') AND stream_id = toUUID('$UUID') AND node_id = '$COPY_NODE'
        AND event_type = 'stream_end' AND timestamp > last_media)")
  read -r last ended <<<"$row"
  [[ $last =~ ^[1-9][0-9]*$ && $ended =~ ^[0-9]+$ ]] && [ "$last" -ge "$MARK" ] || return 1
  [ "$ended" -gt 0 ] && return 0

  # A relay can close with media still in its last list. Foghorn handles its
  # STREAM_END locally so the origin stays online. Require that exact copy's
  # end after its last media, even when the stream has already had another copy.
  since=$(jq -nr --argjson last "$last" '$last + 1 | todateiso8601') || return 1
  events=$(log_runtime_json "$since" "$INTERNAL" \
    "select(.node_id == \"$COPY_NODE\" and .msg == \"Node-local STREAM_END; suppressing stream-wide effects\") | .node_id" \
    "${FOGHORN_B_SERVICES[@]}") || return 1
  [ -n "$events" ]
}

# copy_plays_and_ends <moment>: a viewer in the other cell plays the stream on
# an edge that pulls it, leaves, and that copy ends.
copy_plays_and_ends() {
  local moment=$1
  eventually 60 "$moment: a viewer of the other cell gets media" media_at "${REMOTE[0]}" "$PB" || return 1
  eventually 90 "$moment: a pulling edge listed audio or video" find_copy || return 1
  eventually 240 "$moment: the copy on $COPY_NODE ended without viewers" copy_ended || return 1
  MARK=$(ch_now)
}

log "explicit formats in the other cell from the first live moment"
MARK=$(ch_now)
[[ "$MARK" =~ ^[0-9]+$ ]] || { fail "read the analytics clock ($MARK)"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 1800) || { fail "publisher was not admitted"; finish; }
live_without_refusal "first publish" 60
strictly_redirected "stream live"

ORIGIN=$(stream_origin_node "$UUID") || { fail "find the publisher's node"; finish; }

log "the other cell's copy ends while the publisher stays live"
copy_plays_and_ends "first copy" || finish
check "the publisher is still live" media_at "$FOGHORN_A_URL" "$PB"
strictly_redirected "after the copy ended"
for base in "${REMOTE[@]}"; do
  eventually 60 "after the copy ended: explicit HLS delivers media through $base" media_at "$base" "$PB"
done

log "the publisher reconnects after another copy ended"
copy_plays_and_ends "second copy" || finish
stop_publisher "$PUB"
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900) || { fail "the publisher was not admitted again"; finish; }
live_without_refusal "reconnect" 90
strictly_redirected "after the reconnect"
for base in "${REMOTE[@]}"; do
  eventually 60 "after the reconnect: explicit HLS delivers media through $base" media_at "$base" "$PB"
done
finish
