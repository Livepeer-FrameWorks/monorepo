#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, needs the S3 fault proxy between the edges and the object store
# concurrency: parallel lock:s3-proxy
# services: bridge foghorn edge livepeer
# Storage stops delivering an uploaded original in the middle of its
# processing, for longer than one attempt lasts.
#
# The recording made from it ends early in whatever way Mist ends it (a lost
# buffer, a short but clean end). The attempt says nothing about the upload, so
# it spends none of the job's retries, the next one waits, the Livepeer
# transcode is kept, and the upload is processed once storage delivers again.
# Catches: a six-minute storage outage that failed a safely stored upload for
# good, because four attempts followed each other within a second and each was
# counted as the upload's own failure.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl python3 || finish
[ -n "${STACK_THUMBNAIL_FAULT_URL:-}" ] && [ -n "${SERVICE_TOKEN:-}" ] || {
  blocked 'the S3 fault proxy and its control credential are required'
  finish
}
fault() {
  curl -fsS -m 10 -H "Authorization: Bearer $SERVICE_TOKEN" \
    -H 'Content-Type: application/json' "$@" "$STACK_THUMBNAIL_FAULT_URL"
}
fault -d '{"outage_artifact":""}' >/dev/null || { blocked 'S3 fault proxy is unreachable'; finish; }
trap 'fault -d '\''{"outage_artifact":""}'\'' >/dev/null 2>&1' EXIT

SRC=$STACK_STATE_DIR/vod-storage-outage.mp4
render_mp4 "$SRC" 1280x720 30 60 || { fail 'render VOD source'; finish; }
SIZE=$(wc -c <"$SRC" | tr -d ' ')
start_outage() { fault -d "$(jq -cn --arg h "$1" --argjson at "$((SIZE * 2 / 5))" '{outage_artifact:$h,outage_at:$at}')" >/dev/null; }
V=$(UPLOAD_VOD_CREATED=start_outage upload_vod "$SRC" 'stack storage outage')
VID=$(echo "$V" | jq -r '.id // empty')
VHASH=$(echo "$V" | jq -r '.artifactHash // empty')
[ -n "$VID" ] && [ -n "$VHASH" ] || { fail "upload: $V"; finish; }

job() {
  pg "$FOGHORN_A_DB" "SELECT status, retry_count, source_stalled_since IS NOT NULL, COALESCE(next_attempt_at > NOW(), false),
      md5(COALESCE(processes_json, '')), COALESCE(processes_json, '') LIKE '%Livepeer%', COALESCE(error_message, '')
    FROM foghorn.processing_jobs WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$VHASH' AND job_type NOT IN ('thumbnail', 'index')"
}
waiting_for_storage() {
  local row
  row=$(job)
  echo "    job: $row"
  case $row in
    failed*) return 2 ;;
    'queued|0|t|t|'*'source read failed'*) return 0 ;;
    'queued|'[1-9]* | 'dispatched|'[1-9]* | 'processing|'[1-9]*) return 2 ;;
  esac
  return 1
}
running_again() { case $(job) in 'dispatched|0|'* | 'processing|0|'*) return 0 ;; failed*) return 2 ;; esac; return 1; }

eventually 300 'the attempt cut short by storage waits without spending a retry' waiting_for_storage
FIRST=$(job)
check 'the media read was held by the outage' json_has "$(fault)" '.outage.held >= 1'
eventually 300 'the next attempt starts by itself' running_again
eventually 300 'the second attempt waits too, still without spending a retry' waiting_for_storage
SECOND=$(job)
check 'the upload is not failed while storage is out' test "$(vod_status "$VID")" != FAILED
check 'the transcode configuration survives the outage' \
  test "$(echo "$FIRST" | cut -d'|' -f5,6)" = "$(echo "$SECOND" | cut -d'|' -f5,6)"
check 'the transcode still runs on Livepeer' test "$(echo "$SECOND" | cut -d'|' -f6)" = t

check 'storage delivers again' fault -d '{"outage_artifact":""}'
ready() {
  local s
  s=$(vod_status "$VID")
  echo "    status=$s job=$(job)"
  [ "$s" = FAILED ] && return 2
  [ "$s" = READY ]
}
eventually 900 'the upload is processed after the outage' ready
check 'the outage cost the upload no retry' test "$(job | cut -d'|' -f2)" = 0
finish
