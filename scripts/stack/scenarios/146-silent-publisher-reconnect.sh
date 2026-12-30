#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, drops one publisher's packets in the edge's network namespace
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# An encoder's network vanishes: no FIN or RST reaches the edge, so MistServer
# keeps the dead connector. The encoder publishes the same key again 5 s later
# on a new connection. The edge finds that the old connector delivers nothing,
# ends it, and the new publisher is admitted within seconds on the same
# recording. A second publisher next to the live one stays refused, and the live
# one keeps its session.
# Catches: the reconnect refused as DUPLICATE_INGEST until MistServer's idle
# limit ends the dead connector minutes later, and a takeover of a publisher
# that still delivers.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked "dropping a publisher's packets needs an isolated stack"; finish; }

# MistServer's buffer ends a publisher of this stream by itself about 13 s after
# its last media. The pause and the edge's watch (silentPublisherWatch) stay
# below that, so it is the edge that ends the connector, and the recording's
# source is still up when the new publisher takes it over.
RECONNECT_PAUSE=5
# The watch of the old connector, its close and the admission.
ADMIT_BOUND=${STACK_SILENT_PUBLISHER_SECONDS:-20}
FIRST=''
SECOND=''
cleanup() {
  [ -z "$FIRST" ] || kill -KILL "$FIRST" 2>/dev/null || true
  [ -z "$SECOND" ] || kill "$SECOND" 2>/dev/null || true
  netfault_stop edge
}
trap cleanup EXIT

S=$(create_stream "stack-silent-publisher-$(date +%s)" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
INTERNAL=$(internal_name_of "$UUID") || { fail "resolve the stream's internal name"; finish; }
netfault_start edge || finish

# rtmp_peers: "address port" of every RTMP connection into the edge.
rtmp_peers() {
  netfault edge ss -Htn state established '( sport = :1935 )' | awk '{print $NF}' |
    sed -E 's/^\[?(::ffff:)?([^]]*)\]?:([0-9]+)$/\2 \3/' | sort
}
recordings() {
  pg "$FOGHORN_A_DB" "SELECT artifact_hash FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID'
    AND artifact_type='dvr' AND stream_id='$UUID' ORDER BY created_at"
}
segments() {
  pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
    WHERE a.tenant_id='$STACK_TENANT_ID' AND s.artifact_hash='$DVR'"
}

BEFORE=$(rtmp_peers)
FIRST=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 600) || { fail "the first publisher was not admitted"; finish; }
OLD_SESSION=$(open_generation "$FOGHORN_A_DB" "$INTERNAL")
has_dvr() { DVR=$(recordings); [ -n "$DVR" ] && [ "$(segments)" -gt 0 ]; }
eventually 90 "the stream records" has_dvr || finish
PEER=$(comm -13 <(echo "$BEFORE") <(rtmp_peers) | grep .)
[ "$(wc -l <<<"$PEER" | tr -d ' ')" = 1 ] && [ -n "$PEER" ] || { blocked "cannot tell the publisher's connection apart: '$PEER'"; finish; }
read -r PEER_IP PEER_PORT <<<"$PEER"

log "the publisher's packets are dropped both ways"
netfault edge sh -c 'iptables -A FW_FAULT_IN -p tcp -s "$1" --sport "$2" --dport 1935 -j DROP &&
  iptables -A FW_FAULT_OUT -p tcp -d "$1" --dport "$2" --sport 1935 -j DROP' sh "$PEER_IP" "$PEER_PORT" ||
  { blocked "could not drop the publisher's packets"; finish; }
sleep "$RECONNECT_PAUSE"
check "MistServer still holds the silent publisher" [ "$(open_generation "$FOGHORN_A_DB" "$INTERNAL")" = "$OLD_SESSION" ]
SEGMENTS=$(segments)

log "the encoder publishes again on a new connection"
AGAIN=$(date +%s)
AGAIN_LOG=$(utc_now)
SECOND=$(publish "$EDGE_A_RTMP" "$KEY" 640x360 15 600)
replaced() {
  NEW_SESSION=$(open_generation "$FOGHORN_A_DB" "$INTERNAL")
  [ -n "$NEW_SESSION" ] && [ "$NEW_SESSION" != "$OLD_SESSION" ]
}
eventually "$ADMIT_BOUND" "the new publisher is admitted within ${ADMIT_BOUND}s" replaced || finish
echo "    admitted after $(($(date +%s) - AGAIN))s"
check "the new publisher is still connected" kill -0 "$SECOND"
old_session_ended() { ingest_sessions "$FOGHORN_A_DB" "$INTERNAL" | awk -F'|' -v id="$OLD_SESSION" '$1 == id && $5 > 0 {found=1} END {exit !found}'; }
check "the silent publisher's session ended" old_session_ended
edge_ended_it() {
  [ -n "$(log_json "$AGAIN_LOG" "select(.generation == \"$OLD_SESSION\" and .reason == \"the publisher delivered nothing\") | .reason" edge)" ]
}
check "the edge ended the silent publisher" edge_ended_it
records_on() { [ "$(segments)" -gt "$((SEGMENTS + 1))" ]; }
eventually 90 "the recording goes on with the new publisher" records_on
check "the reconnect continued the same recording" [ "$(recordings)" = "$DVR" ]
sweep_allow dvr "dvr $DVR" "has gaps" "the publisher vanishes and reconnects on purpose; the recording carries the gap"

log "a second publisher next to the live one"
check "a publisher next to a delivering one is refused" publish_refused "$FOGHORN_A_DB" "$INTERNAL" "$EDGE_A_RTMP" "$KEY"
check "the delivering publisher kept its session" [ "$(open_generation "$FOGHORN_A_DB" "$INTERNAL")" = "$NEW_SESSION" ]
check "the delivering publisher is still connected" kill -0 "$SECOND"

stop_publisher "$SECOND" || fail "the publisher did not stop"
SECOND=''
delete_stream "$SID"
finish
