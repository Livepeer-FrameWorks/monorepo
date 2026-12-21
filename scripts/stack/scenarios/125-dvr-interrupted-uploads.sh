#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, cuts an edge's object-store traffic
# tenant: qa
# concurrency: exclusive
# services: commodore edge foghorn
# Recordings whose uploads stop mid-capture settle from their segment ledger
# and are repaired once the uploads resume. Two recordings run on one edge
# while the edge cannot reach the object store: one that uploaded segments
# before the outage, and one that started during it and uploaded none. Both
# end during the outage, so FinalizeDVR closes its upload window on segments
# still on the edge: the first settles completed_partial, the second failed
# with no playable segments. Once the object store is reachable again the
# edge's stopped-recording sync uploads the rest, and the upload reports, the
# settled-recording repair, chapter finalization, freeze and reclaim run in
# whatever order they get to them. Both recordings must end completed with
# every segment stored and every chapter finalized, and the sweep's recording
# status invariant judges the ledger they leave.
# Catches: prod 2026-12 recordings stuck completed_partial with segments that
# never uploaded, failed recordings not repaired without an upload report, and
# failed recordings whose segments were reclaimed into their chapter before the
# settled repair saw them.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'cutting an edge from the object store needs an isolated stack'; finish; }

SETTLE_BOUND=${STACK_INTERRUPTED_SETTLE_SECONDS:-300}
REPAIR_BOUND=${STACK_INTERRUPTED_REPAIR_SECONDS:-720}
EARLY_PUB='' LATE_PUB='' EDGE='' FAULTED=0
cleanup() {
  [ -z "$EARLY_PUB" ] || kill "$EARLY_PUB" 2>/dev/null
  [ -z "$LATE_PUB" ] || kill "$LATE_PUB" 2>/dev/null
  [ "$FAULTED" = 0 ] || netfault_stop "$EDGE"
}
trap cleanup EXIT

# row <stream uuid>: "hash|status|node|stored|unstored|chapters|finalized chapters|error"
# of the stream's newest recording. Stored segments are in S3 or reclaimed into
# their chapter; unstored ones are pending, failed_upload or lost_local.
row() {
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash || '|' || COALESCE(a.status,'') || '|' ||
      COALESCE(a.dvr_start_dispatch->>'node_id','') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash
        AND s.status IN ('uploaded','deleted_local','orphan_unreachable','reclaimed')) || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash
        AND s.status IN ('pending','failed_upload','lost_local')) || '|' ||
      (SELECT count(*) FROM foghorn.dvr_chapters c WHERE c.artifact_hash = a.artifact_hash) || '|' ||
      (SELECT count(*) FROM foghorn.dvr_chapters c WHERE c.artifact_hash = a.artifact_hash
        AND c.state IN ('finalized','frozen','reclaimed')) || '|' || COALESCE(a.error_message,'')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$1'
    ORDER BY a.created_at DESC LIMIT 1"
}
field() { cut -d'|' -f"$2" <<<"$1"; }
start_recording() { # start_recording <label> -> "uuid key"
  local s
  s=$(create_stream "stack-dvr-interrupted-$1-$(date +%s)" true)
  printf '%s %s\n' "$(jq -r '.streamId // empty' <<<"$s")" "$(jq -r '.streamKey // empty' <<<"$s")"
}

log "a recording uploads segments before its edge loses the object store"
read -r EARLY_UUID EARLY_KEY < <(start_recording early)
[ -n "$EARLY_KEY" ] && [ -n "$EARLY_UUID" ] || { fail "create the early recording's stream"; finish; }
EARLY_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$EARLY_KEY" 640x360 15 900) || { fail "early publisher was not admitted"; finish; }
early_uploading() { R=$(row "$EARLY_UUID"); [ "$(field "$R" 2)" = recording ] && [ "$(field "$R" 4)" -ge 2 ] 2>/dev/null; }
eventually 120 "the early recording stores segments" early_uploading || finish
EARLY_HASH=$(field "$R" 1)
NODE=$(field "$R" 3)
for svc in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
  [ "$(stack_exec "$svc" printenv NODE_ID 2>/dev/null)" = "$NODE" ] && EDGE=$svc
done
[ -n "$EDGE" ] || { fail "no edge service runs recording node $NODE"; finish; }
S3_ADDR=$(stack_ipv4 s3-proxy)
[ -n "$S3_ADDR" ] || { blocked "no address for the object store proxy"; finish; }
echo "    early recording $EARLY_HASH on $EDGE ($NODE); object store at $S3_ADDR"

log "the edge loses the object store; a second recording starts during the outage"
netfault_start "$EDGE" || finish
FAULTED=1
# REJECT with a reset, so pooled upload connections fail at once instead of
# waiting out a silent peer.
netfault "$EDGE" iptables -A FW_FAULT_OUT -d "$S3_ADDR" -p tcp -j REJECT --reject-with tcp-reset ||
  { fail "cut $EDGE from the object store"; finish; }
read -r LATE_UUID LATE_KEY < <(start_recording late)
[ -n "$LATE_KEY" ] && [ -n "$LATE_UUID" ] || { fail "create the late recording's stream"; finish; }
LATE_PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$LATE_KEY" 640x360 15 900) || { fail "late publisher was not admitted"; finish; }
late_recording() { L=$(row "$LATE_UUID"); [ "$(field "$L" 2)" = recording ] && [ "$(field "$L" 5)" -ge 2 ] 2>/dev/null; }
eventually 120 "the late recording records segments it cannot upload" late_recording || finish
LATE_HASH=$(field "$L" 1)
echo "    late recording $LATE_HASH on $(field "$L" 3)"
[ "$(field "$L" 3)" = "$NODE" ] || { blocked "the late recording runs on $(field "$L" 3), not the cut-off $NODE"; finish; }
check "the late recording stored nothing during the outage ($L)" [ "$(field "$L" 4)" = 0 ]
sleep 20

log "both recordings end during the outage and settle from their ledgers"
stop_publisher "$EARLY_PUB"
EARLY_PUB=''
stop_publisher "$LATE_PUB"
LATE_PUB=''
settled_partial() { R=$(row "$EARLY_UUID"); echo "    early: $R"; [ "$(field "$R" 2)" = completed_partial ]; }
settled_failed() { L=$(row "$LATE_UUID"); echo "    late: $L"; [ "$(field "$L" 2)" = failed ]; }
eventually "$SETTLE_BOUND" "the early recording settles completed_partial with its unuploaded segments" settled_partial
eventually "$SETTLE_BOUND" "the late recording settles failed with no stored segment" settled_failed
check "the late recording failed for having no playable segments ($L)" [ "$(field "$L" 8)" = "no playable segments" ]

log "the object store returns; the edge uploads the rest and both recordings are repaired"
netfault_stop "$EDGE"
FAULTED=0
repaired() { # repaired <uuid> <label>
  local r
  r=$(row "$1")
  echo "    $2: $r"
  [ "$(field "$r" 2)" = completed ] && [ "$(field "$r" 5)" = 0 ] && [ "$(field "$r" 4)" -gt 0 ] &&
    [ "$(field "$r" 6)" -gt 0 ] && [ "$(field "$r" 6)" = "$(field "$r" 7)" ]
}
eventually "$REPAIR_BOUND" "the early recording completes with every segment stored and every chapter finalized" repaired "$EARLY_UUID" early
eventually "$REPAIR_BOUND" "the late recording completes with every segment stored and every chapter finalized" repaired "$LATE_UUID" late
# The streams stay: the sweep judges the ledgers both recordings leave.
finish
