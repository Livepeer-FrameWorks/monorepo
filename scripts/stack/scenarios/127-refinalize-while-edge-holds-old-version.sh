#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, cuts an edge from Foghorn and the object store and rewrites a chapter file on it
# tenant: qa
# concurrency: exclusive
# services: bridge cli commodore edge foghorn
# A chapter finalized again while the node holding its previous version is
# cut off from Foghorn. A short recording on edge A finalizes its chapter
# there. Edge A loses the object store as soon as the recording's segments
# are stored, so the chapter is neither frozen nor reclaimed. Edge A then
# loses its control connection, the chapter is finalized again, and the job
# runs on edge B, which now holds the current version. The
# delete Foghorn sends to the other nodes cannot reach edge A. When edge A
# returns, its report names the chapter at the previous version's size; within
# a few report cycles Foghorn must have it drop that copy, and the sweep's
# media-index invariant must find no edge copy of the chapter at another size
# than the stored one.
# In production a chapter is finalized again when a segment it was built
# without reaches storage later. The scenario stands that in with two fixture
# writes while edge A is cut off: the chapter's ledger records one of its
# stored segments as omitted, so an operator refinalize requeues it, and, when the
# rebuilt chapter comes out at the previous version's size, bytes appended to
# edge A's copy make it the different-size version that a chapter built
# without a segment is.
# Catches: a node that missed the replacement kept the previous version and
# was still routed viewers for it.
. "$(dirname "$0")/../lib.sh"

need ffmpeg jq curl psql docker || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'cutting an edge from Foghorn needs an isolated stack'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"

CONTROL_PORT=${STACK_FOGHORN_CONTROL_PORT:-18029}
FINALIZE_BOUND=${STACK_REFINALIZE_FINALIZE_SECONDS:-420}
DROP_BOUND=${STACK_REFINALIZE_DROP_SECONDS:-240}
STORAGE=${STACK_EDGE_STORAGE_DIR:-/data/storage}
PUB='' SID='' FAULTED=0
work=$(mktemp -d "$STACK_STATE_DIR/refinalize-old-copy.XXXXXX")
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ "$FAULTED" = 0 ] || netfault_stop "$EDGE"
  rm -f "$work/operator.cookies"
}
trap cleanup EXIT

stack_cli_cluster_context "$work" "$CELL_A_CLUSTER" || { fail 'configure CLI context'; finish; }
rm -f "$work/cli-auth.env"
jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the stack operator'; finish; }
operator_token=$(awk '$6=="access_token"{print $7}' "$work/operator.cookies" | tail -1)
[ -n "$operator_token" ] || { fail 'operator session missing'; finish; }

EDGE=${STACK_EDGE_A_SERVICE:-edge}
NODE=$(stack_exec "$EDGE" printenv NODE_ID 2>/dev/null)
S3_ADDR=$(stack_ipv4 s3-proxy)
[ -n "$NODE" ] && [ -n "$S3_ADDR" ] || { blocked "no node id for $EDGE or no object store address"; finish; }
CONTROL_RULES="-p tcp --dport $CONTROL_PORT -j REJECT --reject-with tcp-reset"
CONTROL_RULES_IN="-p tcp --sport $CONTROL_PORT -j REJECT --reject-with tcp-reset"

log "a short recording on edge A finalizes its chapter there, without the object store"
S=$(create_stream "stack-refinalize-old-copy-$(date +%s)" true)
SID=$(jq -r '.id // empty' <<<"$S")
UUID=$(jq -r '.streamId // empty' <<<"$S")
KEY=$(jq -r '.streamKey // empty' <<<"$S")
[ -n "$SID" ] && [ -n "$UUID" ] && [ -n "$KEY" ] || { fail "createStream: $S"; finish; }
PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 40) || { fail "publisher was not admitted"; finish; }
wait_publisher "$PUB" 120 || { fail "bounded publisher did not stop"; finish; }
PUB=''
# segments: "stored|not yet stored" for the recording
segments() {
  pg "$FOGHORN_A_DB" "SELECT count(*) FILTER (WHERE s.status = 'uploaded' AND s.s3_key <> '') || '|' ||
      count(*) FILTER (WHERE s.status IN ('pending', 'failed_upload'))
    FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
    WHERE a.tenant_id='$STACK_TENANT_ID' AND a.artifact_type='dvr' AND a.stream_id='$UUID'"
}
all_stored() { G=$(segments); [ "$(cut -d'|' -f1 <<<"$G")" -gt 0 ] 2>/dev/null && [ "$(cut -d'|' -f2 <<<"$G")" = 0 ]; }
deadline=$((SECONDS + 180))
until all_stored; do
  [ "$SECONDS" -lt "$deadline" ] || { fail "the recording's segments were not all stored: $G"; finish; }
  sleep 1
done
# Cut off from the object store as soon as the recording's segments are
# stored, edge A finalizes the chapter but cannot freeze it, so no reclaim
# pass removes the stored segments the chapter is built from again.
netfault_start "$EDGE" || finish
FAULTED=1
netfault "$EDGE" iptables -A FW_FAULT_OUT -d "$S3_ADDR" -p tcp -j REJECT --reject-with tcp-reset ||
  { fail "cut $EDGE from the object store"; finish; }
echo "    segments stored|unstored: $G"

# chapter: "chapter id|state|last finalize node|playback hash|size bytes"
chapter() {
  pg "$FOGHORN_A_DB" "SELECT c.chapter_id || '|' || c.state || '|' || COALESCE(c.last_finalize_node_id,'') || '|' ||
      COALESCE(c.playback_artifact_hash,'') || '|' || COALESCE(p.size_bytes,0)
    FROM foghorn.dvr_chapters c JOIN foghorn.artifacts d ON d.artifact_hash = c.artifact_hash
    LEFT JOIN foghorn.artifacts p ON p.artifact_hash = c.playback_artifact_hash
    WHERE d.tenant_id='$STACK_TENANT_ID' AND d.artifact_type='dvr' AND d.stream_id='$UUID'
    ORDER BY c.start_ms LIMIT 1"
}
field() { cut -d'|' -f"$1" <<<"$C"; }
finalized_on() { # finalized_on <node> on|elsewhere: the chapter's current version was built on or away from the node
  C=$(chapter)
  echo "    chapter|state|node|playback|size: $C"
  case "$(field 2)" in finalized | frozen) ;; *) return 1 ;; esac
  [ "$(field 5)" -gt 0 ] 2>/dev/null || return 1
  if [ "$2" = on ]; then [ "$(field 3)" = "$1" ]; else [ -n "$(field 3)" ] && [ "$(field 3)" != "$1" ]; fi
}
eventually "$FINALIZE_BOUND" "the chapter is finalized on edge A" finalized_on "$NODE" on || finish
CHAPTER=$(field 1) HASH=$(field 4)
FROZEN=$(pg "$FOGHORN_A_DB" "SELECT COALESCE(sync_status,'') FROM foghorn.artifacts WHERE artifact_hash='$HASH'")
[ "$FROZEN" != synced ] || { blocked "edge A froze the chapter before it lost the object store"; finish; }
copy_of() { stack_exec "$EDGE" find "$STORAGE" -type f -name "$HASH.mkv" -printf '%p\t%s\n' 2>/dev/null | head -1; }
COPY=$(copy_of)
[ -n "$COPY" ] || { fail "$EDGE holds no copy of chapter $HASH"; finish; }
echo "    chapter $CHAPTER ($HASH) finalized on $EDGE ($NODE): $COPY"

log "edge A loses its control connection; the chapter is finalized again elsewhere"
netfault "$EDGE" sh -c "iptables -A FW_FAULT_OUT $CONTROL_RULES && iptables -A FW_FAULT_IN $CONTROL_RULES_IN &&
  { ss -K '( dport = :$CONTROL_PORT )' >/dev/null 2>&1 || true; }" || { fail "cut $EDGE from Foghorn"; finish; }
node_gone() {
  [ "$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.artifact_nodes WHERE artifact_hash='$HASH' AND node_id='$NODE'
    AND last_seen_at > NOW() - INTERVAL '90 seconds'")" = 0 ]
}
eventually 180 "Foghorn no longer sees $NODE's copy as fresh" node_gone || finish
pg_fixture "$FOGHORN_A_DB" "UPDATE foghorn.dvr_chapters c SET source_omitted_sequences = c.source_omitted_sequences || (SELECT max(s.sequence)
    FROM foghorn.dvr_segments s WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
    AND s.status = 'uploaded' AND s.s3_key <> '')
  WHERE c.chapter_id = '$CHAPTER'" >/dev/null || { fail "record a stored segment of the chapter as omitted"; finish; }
FW_USER_TOKEN="$operator_token" "$STACK_REPO/bin/cli" asset refinalize "$CHAPTER" >"$work/refinalize.out" 2>&1 ||
  { fail "asset refinalize: $(cat "$work/refinalize.out")"; finish; }
sed 's/^/    /' "$work/refinalize.out"
eventually "$FINALIZE_BOUND" "the chapter is finalized again on another node" finalized_on "$NODE" elsewhere || finish
CURRENT=$(field 5)
echo "    current version on $(field 3): $CURRENT bytes"

OLD_SIZE=$(cut -f2 <<<"$(copy_of)")
if [ "$OLD_SIZE" = "$CURRENT" ]; then
  echo "    the rebuilt chapter has the previous version's size; making edge A's copy a different version"
  stack_exec "$EDGE" sh -c "head -c 4096 /dev/zero >>'$(cut -f1 <<<"$COPY")'" || { fail "change the previous version"; finish; }
fi
echo "    $EDGE holds $(copy_of)"

log "edge A returns and reports the previous version"
# The object store stays cut: once edge A uploads the recording's last
# segments, the chapter is finalized again on edge A itself, which would
# replace the previous version without the fix under test.
netfault "$EDGE" sh -c "iptables -D FW_FAULT_OUT $CONTROL_RULES && iptables -D FW_FAULT_IN $CONTROL_RULES_IN" ||
  { fail "restore $EDGE's control connection"; finish; }
old_copy_gone() {
  local c
  c=$(copy_of)
  echo "    $EDGE: ${c:-no copy}"
  [ -z "$c" ] || [ "$(cut -f2 <<<"$c")" = "$CURRENT" ]
}
eventually "$DROP_BOUND" "$EDGE drops the chapter's previous version" old_copy_gone
# The stream stays: the sweep's media-index invariant judges the edge copies.
finish
