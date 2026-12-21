#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, rewrites a recording's status to the state a lost upload report leaves
# tenant: qa
# concurrency: parallel
# services: commodore edge foghorn
# A failed recording whose media reached its chapters is repaired by the
# settled-recording repair even after the reclaim sweep freed every segment.
# In production a recording settled failed with no playable segments while its
# uploads were still outstanding; the uploads then landed without the report
# that repairs a failed recording, the chapter sweeper finalized its chapters
# from them, and the reclaim sweep freed every segment, so its ledger held only
# reclaimed segments. The scenario records a short recording, waits until its
# chapters are reclaimed and every segment with them, and then gives the
# recording that settled state (failed, "no playable segments"). Within one
# repair pass the recording must be completed again, its chapters left
# reclaimed and playable.
# Catches: prod 2026-12-21, failed recordings whose segments were all reclaimed
# into a playable chapter stayed failed, because the settled repair counted only
# uploaded segments as stored.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'rewriting a recording status needs an isolated stack'; finish; }

RECLAIM_BOUND=${STACK_FAILED_RECLAIM_SECONDS:-600}
# The settled repair's first pass runs two minutes after Foghorn starts, then
# every five minutes; finalization then waits out its upload window.
REPAIR_BOUND=${STACK_FAILED_REPAIR_SECONDS:-480}
PUB=''
trap '[ -z "$PUB" ] || kill "$PUB" 2>/dev/null' EXIT

S=$(create_stream "stack-dvr-failed-reclaim-$(date +%s)" true)
KEY=$(jq -r '.streamKey // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
[ -n "$KEY" ] && [ -n "$UUID" ] || { fail "createStream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 45) || { fail "publisher was not admitted"; finish; }

# row: "hash|status|segments|reclaimed segments|chapters|reclaimed chapters with a ready playback|error"
row() {
  pg "$FOGHORN_A_DB" "SELECT a.artifact_hash || '|' || COALESCE(a.status,'') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash) || '|' ||
      (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash AND s.status = 'reclaimed') || '|' ||
      (SELECT count(*) FROM foghorn.dvr_chapters c WHERE c.artifact_hash = a.artifact_hash) || '|' ||
      (SELECT count(*) FROM foghorn.dvr_chapters c JOIN foghorn.artifacts p ON p.artifact_hash = c.playback_artifact_hash
        WHERE c.artifact_hash = a.artifact_hash AND c.state = 'reclaimed' AND p.status = 'ready') || '|' ||
      COALESCE(a.error_message,'')
    FROM foghorn.artifacts a WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$UUID'
    ORDER BY a.created_at DESC LIMIT 1"
}
field() { cut -d'|' -f"$1" <<<"$R"; }
wait_publisher "$PUB" 120 || { fail "bounded publisher did not stop"; finish; }
PUB=''

all_reclaimed() {
  R=$(row)
  echo "    recording|status|segments|reclaimed|chapters|reclaimed playable|error: $R"
  [ "$(field 2)" = completed ] && [ "$(field 3)" -gt 0 ] && [ "$(field 3)" = "$(field 4)" ] &&
    [ "$(field 5)" -gt 0 ] && [ "$(field 5)" = "$(field 6)" ]
}
eventually "$RECLAIM_BOUND" "the completed recording's chapters and every segment are reclaimed" all_reclaimed || finish
HASH=$(field 1)

log "the recording takes the state a failed recording whose media was reclaimed is left in"
# FailDVRFinalization's write: status and error only; the ledger and chapters
# stay as the real pipeline left them.
pg_fixture "$FOGHORN_A_DB" "UPDATE foghorn.artifacts SET status = 'failed', error_message = 'no playable segments', updated_at = NOW()
  WHERE artifact_hash = '$HASH' AND tenant_id = '$STACK_TENANT_ID' AND status = 'completed'" >/dev/null ||
  { fail "set recording $HASH failed"; finish; }
R=$(row)
check "recording $HASH is failed with only reclaimed segments ($R)" [ "$(field 2)" = failed ]

repaired() {
  R=$(row)
  echo "    recording|status|segments|reclaimed|chapters|reclaimed playable|error: $R"
  [ "$(field 2)" = completed ]
}
eventually "$REPAIR_BOUND" "the settled repair completes the failed recording whose segments were reclaimed" repaired
check "its chapters stay reclaimed with a ready playback ($R)" [ "$(field 5)" = "$(field 6)" ]
check "its segments stay reclaimed ($R)" [ "$(field 3)" = "$(field 4)" ]
finish
