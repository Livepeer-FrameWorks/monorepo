#!/usr/bin/env bash
# stack-scenario: default
# tenant: qa
# concurrency: parallel
# services: bosun bridge cli edge foghorn livepeer purser
# staging: unsafe, deletes node placement rows in Foghorn's database and signs in as the stack's own operator
. "$(dirname "$0")/../lib.sh"
need curl ffmpeg ffprobe jq python3 || finish
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

work=$(mktemp -d "$STACK_STATE_DIR/asset-inspect.XXXXXX")
stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" || { fail 'configure CLI context'; finish; }
# The media commands and operations doctor must work without the operator's
# checkout exposing the platform service token or storage credentials.
rm -f "$work/cli-auth.env"
asset_id=''
cleanup() {
  if [ -n "$asset_id" ]; then
    gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename}}' "$(jq -cn --arg id "$asset_id" '{id:$id}')" >/dev/null
  fi
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT

jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the stack operator'; finish; }
operator_token=$(awk '$6=="access_token"{print $7}' "$work/operator.cookies" | tail -1)
[ -n "$operator_token" ] || { fail 'operator session missing'; finish; }

render_mp4 "$work/fixture.mp4" 1280x720 10 24 || { fail 'render the VOD fixture'; finish; }
upload=$(upload_vod "$work/fixture.mp4" 'operator asset inspection') || { fail 'upload VOD fixture'; finish; }
asset_id=$(jq -er '.id' <<<"$upload") || { fail 'VOD id missing'; finish; }
playback_id=$(jq -er '.playbackId' <<<"$upload") || { fail 'playback id missing'; finish; }
artifact_hash=$(jq -er '.artifactHash' <<<"$upload") || { fail 'artifact hash missing'; finish; }

inspect() {
  FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" asset inspect "$1" --output json
}
inspect_ready() {
  inspect "$playback_id" >"$work/report.json" 2>"$work/inspect.err" &&
    jq -e --arg tenant "$STACK_TENANT_ID" --arg artifact "$artifact_hash" --arg playback "$playback_id" '
      .identity.tenant_id == $tenant and .identity.artifact_hash == $artifact and .identity.playback_id == $playback and
      .asset.inventory_status == "listed" and
      (.asset.objects | any(.role == "active")) and (.asset.objects | any(.role == "index"))' "$work/report.json" >/dev/null
}
if eventually 420 'inspect resolves the playback ID and lists the active media and index' inspect_ready; then
  check 'inspect by artifact hash reaches the same asset' json_has "$(inspect "$artifact_hash")" ".asset.artifact_hash == \"$artifact_hash\""
else
  cat "$work/inspect.err" "$work/report.json" >&2
fi

probe_ready() {
  FW_USER_TOKEN="$operator_token" SSL_CERT_FILE="$STACK_EDGE_TRUST_FILE" "$STACK_REPO/bin/cli" \
    asset probe "$playback_id" --output json >"$work/probe.json" 2>"$work/probe.err" &&
    jq -e '(.edge | length > 0) and (.steps | map(.name) | contains(["stream info", "HLS start", "HLS middle", "HLS end", "MP4 range", "MP4 start", "MP4 middle", "MP4 end"])) and
      (.steps | any(.name == "MP4 middle" and .observed_seconds > 8)) and
      (.steps | any(.name == "MP4 end" and .observed_seconds > 17))' "$work/probe.json" >/dev/null
}
if ! eventually 90 'probe reads timestamped HLS and MP4 from the serving edge' probe_ready; then
  cat "$work/probe.err" "$work/probe.json" >&2
fi

if FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" \
  tenant export "$STACK_TENANT_ID" --dest "$work/export" --output json >"$work/export.json" 2>"$work/export.err"; then
  check 'export maps the VOD playback ID to saved files' jq -e --arg playback "$playback_id" \
    '.objects | any(.playback_id == $playback and (.size_bytes > 0) and (.sha256 | length == 64))' "$work/export/manifest.json"
  check 'exported files match their SHA256 manifest' bash -c 'cd "$1" && sha256sum --check --quiet SHA256SUMS' _ "$work/export"
else
  fail 'export tenant media'
  cat "$work/export.err" >&2
fi

check 'operator retention is applied to the saved VOD' json_has \
  "$(FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" asset retain "$playback_id" --until 2099-01-01 --output json)" \
  '.changed == true and .operator_retain_until == "2099-01-01T00:00:00Z"'
check 'inspect shows the operator retention deadline' json_has "$(inspect "$playback_id")" \
  '.asset.operator_retain_until == "2099-01-01T00:00:00Z"'
if FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" asset share "$playback_id" --output json >"$work/grant.json"; then
  grant_url=$(jq -er '.download_url' "$work/grant.json")
  check 'share grants a download of the active VOD' curl -sf --max-time 60 -o "$work/shared.mkv" "$grant_url"
  check 'shared VOD has the reported size' test "$(wc -c <"$work/shared.mkv")" -eq "$(jq -er '.size_bytes' "$work/grant.json")"
  rm -f "$work/grant.json" "$work/shared.mkv"
else
  fail 'share the stored VOD'
fi
check 'storage audit lists the tenant bucket without changing it' json_has \
  "$(FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" storage audit --tenant "$STACK_TENANT_ID" --output json)" \
  '.scanned_objects > 0 and .enqueued == 0'
operations_doctor_ready() {
  local result=0
  FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" cluster doctor --operations --output json >"$work/doctor.json" 2>"$work/doctor.err" || result=$?
  jq -e --argjson exit_status "$result" '.signals | any(.scope == "artifact_events" and .signal == "outbox_oldest_pending_seconds" and .status == "green")
    and any(.signal == "edge_trigger_wal_pending" and (.value | type) == "number")
    and any(.service == "bosun" and .signal == "webhook_pending_retries" and (.value | type) == "number")
    and any(.service == "purser" and .signal == "x402_authorization_conflicts_total" and .status == "green")
    and (any(.status == "red") == ($exit_status != 0))' "$work/doctor.json" >/dev/null
}
if ! eventually 60 'operations doctor reads Foghorn, Helmsman, Bosun, and Purser without host access' operations_doctor_ready; then
  cat "$work/doctor.err" >&2
fi

restore_exported_vod() {
  local active backup edge
  active=$(jq -er '.asset.active_object_key' "$work/report.json") || return 1
  backup=$(jq -er --arg key "$active" '.objects[] | select(.key == $key) | .path' "$work/export/manifest.json") || return 1
  [[ "$artifact_hash" =~ ^[a-zA-Z0-9]+$ ]] || return 1
  for edge in "$STACK_EDGE_A_SERVICE" "$STACK_EDGE_B_SERVICE"; do
    stack_exec "$edge" sh -c 'test ! -d /data/storage/vod || find /data/storage/vod -maxdepth 1 -type f -name "$1.*" -delete' _ "$artifact_hash" || return 1
  done
  pg_fixture_diagnostic "$FOGHORN_A_DB" "DELETE FROM foghorn.artifact_nodes WHERE artifact_hash='$artifact_hash'" >/dev/null || return 1
  FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" asset restore "$playback_id" --from "$work/export/$backup" --output json >"$work/restore.json" || return 1
  jq -e --arg old "$active" '.status == "published" and .active_object_key != $old' "$work/restore.json" >/dev/null || return 1
  inspect "$playback_id" | jq -e --arg new "$(jq -er '.active_object_key' "$work/restore.json")" '.asset.active_object_key == $new' >/dev/null
}
if restore_exported_vod; then
  pass 'restore publishes the exported VOD under a new immutable key'
  if ! eventually 90 'the restored VOD plays and seeks through its serving edge' probe_ready; then
    cat "$work/probe.err" "$work/probe.json" >&2
  fi
else
  fail 'restore publishes the exported VOD under a new immutable key'
fi

if FW_USER_TOKEN="$(session_token)" "$STACK_REPO/bin/cli" asset inspect "$playback_id" >"$work/tenant.out" 2>&1; then
  fail 'tenant session read the operator inventory'
else
  check 'tenant session is refused' grep -qi 'platform.operator\|PermissionDenied' "$work/tenant.out"
fi
finish
