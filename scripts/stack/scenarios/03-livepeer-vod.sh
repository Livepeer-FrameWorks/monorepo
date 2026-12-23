#!/usr/bin/env bash
# stack-scenario: default
# tenant: qa
# concurrency: exclusive
# services: bosun bridge edge foghorn livepeer network-observer periscope purser quartermaster
# staging: unsafe, asserts discovery rows of the fixture orchestrator and gateway; staging's gateways use real orchestrators, and 02, 12 and 83 cover the fallback there
# VOD processing through Livepeer, the CPU fallback with its config persisted,
# and a fail-fast import of a missing source.
# Catches: N2/F4 (processing+ manifest rejected by Livepeer auth), N12 (fallback
# config never persisted: job_id "cache_update:<hash>"), N5 (fallback upscales),
# WS4 (404 import stuck PROCESSING, no upload.failed), N25 (a source longer
# than the processing buffer window READY with renditions missing its start), a
# gateway discovery failure reported under a URL key after the gateway had
# identified the orchestrator, a loaded orchestrator refusing the gateway's
# replacement session on the realtime ratio of work it had already finished
# (a VOD segment past its 30 s budget, so the job fell back).
. "$(dirname "$0")/../lib.sh"

GATEWAY=${STACK_LIVEPEER_GATEWAY_A:-livepeer-gateway-a}
MISSING_URL=${STACK_MISSING_VOD_URL:-https://test-videos.co.uk/vids/does-not-exist-404.mp4}
need ffmpeg jq curl python3 || finish
SINCE=$(date +%s)
LOG_SINCE=$(utc_now)
webhook_endpoint >/dev/null || fail "webhook endpoint at $RECEIVER_HOOK_URL"
trap 'stack_ctl start "$GATEWAY" >/dev/null 2>&1' EXIT

LONG=${STACK_LONG_VOD_SECONDS:-150}
render_mp4 "$STACK_STATE_DIR/vod480.mp4" 854x480 15 30 || { fail "render VOD source"; finish; }
render_mp4 "$STACK_STATE_DIR/vod480-long.mp4" 854x480 15 "$LONG" || { fail "render long VOD source"; finish; }

job_processes() { # job_processes <artifact hash>: newest job's processes_json
  pg "$FOGHORN_A_DB" "SELECT COALESCE(processes_json,'') FROM foghorn.processing_jobs WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1' ORDER BY created_at DESC LIMIT 1"
}
ready_or_failed() { # ready_or_failed <vod id>: 0 ready, 2 failed, 1 pending
  local s
  s=$(vod_status "$1")
  echo "    status: $s"
  [ "$s" = READY ] && return 0
  [ "$s" = FAILED ] && return 2
  return 1
}

processing_billed_to_owner() {
  local matching foreign raw_foreign node node_owner
  matching=$(ch "SELECT count() FROM periscope.processing_segments_final_v p
    INNER JOIN periscope.raw_mist_triggers r ON r.node_id=p.node_id AND r.source_request_id=p.source_event_id
    WHERE p.tenant_id='$STACK_TENANT_ID' AND r.tenant_id='$STACK_TENANT_ID'
      AND position(p.stream_name,'$1')>0 AND p.media_seconds>0 AND p.billable_at_ms >= $((SINCE * 1000))") || return 1
  [ "${matching:-0}" -gt 0 ] 2>/dev/null || return 1
  foreign=$(ch "SELECT count() FROM periscope.processing_segments_final_v
    WHERE tenant_id!='$STACK_TENANT_ID' AND position(stream_name,'$1')>0
      AND media_seconds>0 AND billable_at_ms >= $((SINCE * 1000))") || return 1
  [ "${foreign:-0}" = 0 ] || return 1
  raw_foreign=$(ch "SELECT count() FROM periscope.processing_segments_final_v p
    INNER JOIN periscope.raw_mist_triggers r ON r.node_id=p.node_id AND r.source_request_id=p.source_event_id
    WHERE p.tenant_id='$STACK_TENANT_ID' AND r.tenant_id!='$STACK_TENANT_ID'
      AND position(p.stream_name,'$1')>0 AND p.media_seconds>0 AND p.billable_at_ms >= $((SINCE * 1000))") || return 1
  [ "${raw_foreign:-0}" = 0 ] || return 1
  node=$(ch "SELECT node_id FROM periscope.processing_segments_final_v
    WHERE tenant_id='$STACK_TENANT_ID' AND position(stream_name,'$1')>0
      AND media_seconds>0 AND billable_at_ms >= $((SINCE * 1000)) LIMIT 1") || return 1
  [[ "$node" =~ ^[A-Za-z0-9._:-]+$ ]] || return 1
  node_owner=$(pg quartermaster "SELECT c.owner_tenant_id::text FROM quartermaster.infrastructure_nodes n
    JOIN quartermaster.infrastructure_clusters c ON c.cluster_id=n.cluster_id WHERE n.node_id='$node'") || return 1
  [ -n "$node_owner" ] && [ "$node_owner" != "$STACK_TENANT_ID" ]
}

log "VOD through Livepeer"
eventually 90 "cell A Livepeer gateway discoverable" gateway_discoverable a
V=$(upload_vod "$STACK_STATE_DIR/vod480.mp4" "stack livepeer vod")
VID=$(echo "$V" | jq -r '.id // empty')
VHASH=$(echo "$V" | jq -r '.artifactHash // empty')
VPB=$(echo "$V" | jq -r '.playbackId // empty')
if [ -n "$VID" ]; then
  # Playback checks only mean something for a READY asset: a FAILED one can
  # still serve its unprocessed source.
  if eventually 300 "Livepeer VOD reaches READY" ready_or_failed "$VID"; then
    P=$(job_processes "$VHASH")
    check "processing used Livepeer (no local fallback)" json_has "$P" 'map(.process) | index("Livepeer") != null'
    lags=$(processing_commit_lags "$LOG_SINCE" "$VHASH")
    check "Foghorn committed the edge's Livepeer processing result within 8 s (job seconds: ${lags:-none})" \
      processing_commits_within 8 "$lags"
    every_replica "Livepeer VOD plays" "$VPB" media_at
    # An uploaded VOD has no stream: its viewers are recorded under its
    # artifact, which is what live analytics and prepaid holds read.
    vod_viewers_recorded() {
      local n
      n=$(ch "SELECT count() FROM periscope.viewer_connection_events WHERE tenant_id = '$STACK_TENANT_ID'
        AND artifact_hash = '$VHASH' AND stream_id = toUUID('00000000-0000-0000-0000-000000000000') FORMAT TabSeparated")
      [ "${n:-0}" -gt 0 ] 2>/dev/null
    }
    eventually 90 "uploaded-VOD viewer connections are recorded under the artifact" vod_viewers_recorded
    vod_sessions_current() {
      local n
      n=$(ch "SELECT count() FROM periscope.viewer_sessions_current FINAL WHERE tenant_id = '$STACK_TENANT_ID'
        AND artifact_hash = '$VHASH' FORMAT TabSeparated")
      [ "${n:-0}" -gt 0 ] 2>/dev/null
    }
    eventually 30 "uploaded-VOD viewer sessions carry the artifact" vod_sessions_current
    full_30() { full_length "$1" "$2" 30; }
    every_replica "Livepeer VOD renditions span the whole 30s source" "$VPB" full_30
    eventually 90 "shared-edge processing is billed to the VOD owner" processing_billed_to_owner "$VHASH"
  fi
else
  fail "upload: $V"
fi

log "VOD longer than the processing buffer window (${LONG}s)"
L=$(upload_vod "$STACK_STATE_DIR/vod480-long.mp4" "stack long vod")
LID=$(echo "$L" | jq -r '.id // empty')
LHASH=$(echo "$L" | jq -r '.artifactHash // empty')
LPB=$(echo "$L" | jq -r '.playbackId // empty')
if [ -n "$LID" ]; then
  if eventually 600 "long VOD reaches READY" ready_or_failed "$LID"; then
    # On a loaded host the gateway replaces its orchestrator session during
    # a job this long; the replacement must not hold a segment past its budget.
    check "long VOD processing used Livepeer (no local fallback)" json_has "$(job_processes "$LHASH")" 'map(.process) | index("Livepeer") != null'
    full_long() { full_length "$1" "$2" "$LONG"; }
    every_replica "long VOD renditions span the whole ${LONG}s source" "$LPB" full_long
  fi
else
  fail "upload: $L"
fi

# The VODs reach the gateway faster than real time, so its per-segment
# discovery calls can find the orchestrator at capacity. Once the gateway has
# identified the orchestrator, such a failure belongs to that identity: a
# URL-keyed resource is invisible to the orchestrator's public history and
# endpoint availability.
# Discovery describes the gateway's infrastructure, not the VOD's workload tenant.
GW_OWNER_TENANT=$(pg quartermaster "SELECT c.owner_tenant_id::text
  FROM quartermaster.service_instances i
  JOIN quartermaster.infrastructure_clusters c ON c.cluster_id=i.cluster_id
  WHERE i.instance_id='stack-livepeer-gateway-a'") || { fail "read the gateway's infrastructure owner"; finish; }
[[ "$GW_OWNER_TENANT" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]] || {
  fail "the registered gateway has a valid infrastructure owner"
  finish
}
GW_DISCOVERY="tenant_id='$GW_OWNER_TENANT' AND producer_kind='gateway' AND gateway_id='stack-lp-a'
  AND kind='discovery' AND endpoint_uri='https://livepeer-orch-a:8935' AND timestamp >= toDateTime($SINCE)"
# The gateway delivers from its local spool; its rows stop growing once it is idle.
gateway_discovery_settled() {
  local before
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_DISCOVERY AND NOT startsWith(resource_id, 'url:')")" -ge 1 ] 2>/dev/null || return 1
  before=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_DISCOVERY")
  sleep 10
  [ "$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_DISCOVERY")" = "$before" ]
}
if eventually 120 "the gateway's discovery of the orchestrator reached ClickHouse and settled" gateway_discovery_settled; then
  url_keyed=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_DISCOVERY AND startsWith(resource_id, 'url:')
    AND timestamp > (SELECT min(timestamp) FROM periscope.network_observations FINAL WHERE $GW_DISCOVERY AND NOT startsWith(resource_id, 'url:'))")
  failed=$(ch "SELECT count() FROM periscope.network_observations FINAL WHERE $GW_DISCOVERY AND success=0")
  check "every discovery failure after the gateway identified the orchestrator names it ($url_keyed of $failed failures URL-keyed)" [ "$url_keyed" = 0 ]
fi

log "VOD with the gateway down -> CPU fallback"
if stack_ctl stop "$GATEWAY"; then
  F=$(upload_vod "$STACK_STATE_DIR/vod480.mp4" "stack fallback vod")
  FID=$(echo "$F" | jq -r '.id // empty')
  FHASH=$(echo "$F" | jq -r '.artifactHash // empty')
  FPB=$(echo "$F" | jq -r '.playbackId // empty')
  if [ -n "$FID" ]; then
    if eventually 420 "fallback VOD reaches READY" ready_or_failed "$FID"; then
      P=$(job_processes "$FHASH")
      echo "    persisted processes: $(echo "$P" | jq -c 'map({process, resolution, track_inhibit})' 2>/dev/null)"
      check "fallback config persisted on the job (local AV, no Livepeer)" json_has "$P" 'map(.process) | (index("AV") != null and index("Livepeer") == null)'
      check "every persisted AV rendition carries an inhibit (never upscales)" json_has "$P" \
        '[.[] | select(.process=="AV" and ((.resolution // "") != ""))] | length > 0 and all(.track_inhibit // "" | length > 0)'
      every_replica "fallback VOD plays" "$FPB" media_at
      full_30() { full_length "$1" "$2" 30; }
      every_replica "fallback VOD renditions span the whole 30s source" "$FPB" full_30
      eventually 90 "CPU fallback processing is billed to the VOD owner" processing_billed_to_owner "$FHASH"
    fi
  else
    fail "upload: $F"
  fi
  stack_ctl start "$GATEWAY" || true
fi

log "import of a missing source fails fast"
R=$(gql 'mutation($i:ImportVodAssetInput!){importVodAsset(input:$i){__typename ... on VodAsset{id artifactHash status} ... on ValidationError{message}}}' \
  "$(jq -cn --arg u "$MISSING_URL" '{i:{url:$u,filename:"missing.mp4",title:"stack missing"}}')")
MID=$(echo "$R" | jq -r '.data.importVodAsset.id // empty')
MHASH=$(echo "$R" | jq -r '.data.importVodAsset.artifactHash // empty')
sweep_allow artifacts "vod $MHASH" '^status failed' \
  'the import of a missing source must fail'
if [ -n "$MID" ]; then
  failed_fast() { local s; s=$(vod_status "$MID"); [ "$s" = FAILED ] && return 0; [ "$s" = READY ] && return 2; return 1; }
  eventually 60 "missing-source import reaches FAILED within 60 s" failed_fast
  eventually 60 "upload.failed webhook with SOURCE_UNAVAILABLE" saw_event "$SINCE" upload.failed \
    ".artifact.artifactId == \"$MHASH\" and .reason == \"MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE\""
elif echo "$R" | grep -qiE "private|resolve|dns|network"; then
  blocked "the stack cannot reach $MISSING_URL (set STACK_MISSING_VOD_URL): $(echo "$R" | jq -c '.data.importVodAsset // .errors')"
else
  fail "importVodAsset: $R"
fi
eventually 60 "upload.ready webhook for the Livepeer VOD" saw_event "$SINCE" upload.ready \
  ".artifact.artifactId == \"$VHASH\""
check "node ownership does not conflict with processing media ownership" log_absent "$LOG_SINCE" \
  'Trigger tenant assertion conflicts with server-resolved resource owner; using resolved owner' foghorn foghorn-2 foghorn-b foghorn-b-2
finish
