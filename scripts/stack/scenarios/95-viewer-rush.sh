#!/usr/bin/env bash
# stack-scenario: default
# tenant: qa
# concurrency: parallel lock:anon-ip
# services: bridge commodore edge foghorn
# staging: safe
# Many anonymous viewers can start one stream through the same ingress peer.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg || finish
S=$(create_stream "stack-viewer-rush-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "create viewer rush stream"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 180) || {
  fail "viewer rush publisher was not admitted"
  delete_stream "$SID"
  finish
}
trap 'kill "$PUB" 2>/dev/null; delete_stream "$SID"' EXIT
eventually 90 "viewer rush stream is live" media_at "$FOGHORN_A_URL" "$PB"
body=$(jq -cn --arg id "$PB" '{query:"query($id:String!){resolveViewerEndpoint(contentId:$id){primary{url}}}",variables:{id:$id}}')
rejected=0
for viewer in $(seq 1 120); do
  result=$(curl -s -m 15 -w '\n%{http_code}' -H 'Content-Type: application/json' --data "$body" "$BRIDGE_URL/graphql")
  status=${result##*$'\n'}
  payload=${result%$'\n'*}
  if [ "$status" != 200 ] || ! echo "$payload" | jq -e '.data.resolveViewerEndpoint.primary.url != null' >/dev/null 2>&1; then
    rejected=$((rejected + 1))
  fi
done
check "120 anonymous viewers behind one ingress peer resolve playback" [ "$rejected" = 0 ]
finish
