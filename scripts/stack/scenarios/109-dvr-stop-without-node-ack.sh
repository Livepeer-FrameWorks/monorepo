#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, stops an edge's Helmsman and moves a stop obligation's first-seen time back
# tenant: qa
# concurrency: exclusive
# services: bridge commodore edge foghorn
# A recording whose node never acknowledges its stop settles from its segment
# ledger. The recording node's Helmsman is down when the recording is stopped
# through the API, so no stop reaches it and no DVRStopped comes back. Foghorn's
# recovery drain re-sends the stop every minute and records when it first saw
# the obligation; past the acknowledgement grace (30 minutes when the ledger
# holds no unstored segment, 2 hours otherwise) it finalizes the recording from
# the ledger and keeps the obligation. The scenario moves the first-seen time
# back by that grace instead of waiting it out. The recording must reach a
# terminal state with retention and no open chapter while the node is still
# down, and once Helmsman returns, the re-sent stop's acknowledgement must
# release the obligation without changing the settled recording.
# Catches: prod 2026-12-01 recording 202612011507152143e281d0b22515, which
# stayed 'stopping' with a stop re-sent every minute for ten days because only
# its node's DVRStopped could finalize it.
. "$(dirname "$0")/../lib.sh"
need ffmpeg jq curl psql || finish

S=$(create_stream "stack-dvr-noack-$(date +%s)" true)
KEY=$(echo "$S" | jq -r '.streamKey // empty')
UUID=$(echo "$S" | jq -r '.streamId // empty')
[ -n "$KEY" ] && [ -n "$UUID" ] || { fail "createStream: $S"; finish; }
PUB=""
EDGE=""
HELMSMAN_DOWN=0
trap '[ -n "$PUB" ] && kill "$PUB" 2>/dev/null; [ "$HELMSMAN_DOWN" = 1 ] && stack_exec "$EDGE" /command/s6-svc -u /run/service/helmsman' EXIT
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 900) || { fail "publisher was not admitted"; finish; }

# "hash|status|obligation|uploaded|unstored|node|first seen|retention|open chapters" of the stream's newest recording
row() {
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash || '|' || COALESCE(a.status,'') || '|' || COALESCE(a.dvr_start_dispatch->>'state','') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash AND s.status = 'uploaded') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash AND s.status IN ('pending','failed_upload')) || '|' ||
      COALESCE(a.dvr_start_dispatch->>'node_id','') || '|' || COALESCE(a.dvr_start_dispatch->>'stop_pending_since','') || '|' ||
      (a.retention_until IS NOT NULL)::text || '|' ||
      (SELECT count(*) FROM foghorn.dvr_chapters c WHERE c.artifact_hash = a.artifact_hash AND c.state = 'open')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$UUID'
    ORDER BY a.created_at DESC LIMIT 1"
}
field() { echo "$R" | cut -d'|' -f"$1"; }
uploading() { R=$(row); [ "$(field 2)" = recording ] && [ "$(field 4)" -ge 2 ] 2>/dev/null; }
eventually 120 "the recording uploads segments" uploading || finish
HASH=$(field 1)
NODE=$(field 6)
for svc in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  [ "$(stack_exec "$svc" printenv NODE_ID 2>/dev/null)" = "$NODE" ] && EDGE=$svc
done
[ -n "$EDGE" ] || { fail "no edge service runs recording node $NODE"; finish; }
echo "    recording $HASH on $EDGE ($NODE)"

log "the recording node goes silent and the recording is stopped"
HELMSMAN_DOWN=1
stack_exec "$EDGE" /command/s6-svc -wd -T 30000 -d /run/service/helmsman || { fail "stop Helmsman on $EDGE"; finish; }
kill "$PUB" 2>/dev/null
PUB=""
response=$(gql 'mutation($id:ID!){stopDVR(dvrHash:$id){__typename}}' "$(jq -cn --arg id "$HASH" '{id:$id}')")
check "the stop is accepted while the node is unreachable" json_has "$response" '.errors==null and .data.stopDVR.__typename=="DeleteSuccess"'
R=$(row)
check "the recording is stopping with a stop obligation ($R)" [ "$(field 2)|$(field 3)" = "stopping|stop_pending" ]

# The drain looks at an obligation once it is two minutes old, on a one-minute scan.
stamped() { R=$(row); [ -n "$(field 7)" ]; }
eventually 300 "the recovery drain records when it first saw the obligation" stamped || finish
# The ledger decides which bound applies: 30 minutes when every segment is
# stored, 2 hours when some never reached S3.
GRACE=$((31 * 60))
[ "$(field 5)" -gt 0 ] && GRACE=$((121 * 60))
echo "    unstored segments: $(field 5); first-seen time moved back ${GRACE}s"
pg_fixture "$FOGHORN_A_DB" "UPDATE foghorn.artifacts SET dvr_start_dispatch = jsonb_set(dvr_start_dispatch, '{stop_pending_since}',
    to_jsonb((dvr_start_dispatch->>'stop_pending_since')::bigint - $GRACE))
  WHERE artifact_hash = '$HASH' AND dvr_start_dispatch->>'state' = 'stop_pending'" >/dev/null ||
  { fail "move the stop obligation's first-seen time back"; finish; }

settled() {
  R=$(row)
  echo "    recording|status|obligation|uploaded|unstored|node|first seen|retention|open chapters: $R"
  [[ "$(field 2)" =~ ^(completed|completed_partial)$ ]]
}
eventually 300 "the unacknowledged recording settles from its segment ledger while its node is down" settled || finish
SETTLED=$(field 2)
check "the stop obligation is kept for the node's acknowledgement ($R)" [ "$(field 3)" = stop_pending ]
check "the settled recording keeps its uploaded segments ($R)" [ "$(field 4)" -ge 2 ]
check "the settled recording has retention ($R)" [ "$(field 8)" = true ]
check "the settled recording has no open chapter ($R)" [ "$(field 9)" = 0 ]

log "the node returns and acknowledges the stop"
stack_exec "$EDGE" /command/s6-svc -u /run/service/helmsman || { fail "start Helmsman on $EDGE"; finish; }
HELMSMAN_DOWN=0
released() {
  R=$(row)
  echo "    recording|status|obligation|uploaded|unstored|node|first seen|retention|open chapters: $R"
  [ "$(field 3)" != stop_pending ]
}
eventually 360 "the returned node's acknowledgement releases the stop obligation" released
check "the acknowledgement left the settled recording $SETTLED ($R)" [ "$(field 2)" = "$SETTLED" ]
finish
