#!/usr/bin/env bash
# stack-scenario: default
# staging: unsafe, runs the CLI against a fake SSH and a stack-only context, so nothing of staging would be tested
# concurrency: parallel
# services: bridge cli commodore edge foghorn purser quartermaster
# The read-only operator diagnostics an operator uses instead of SSH and log
# reading, run with the real CLI against the real stack.
#   A. `cluster diagnose node edge-node-1` prints the edge's host-facts block
#      (kernel, Landlock ABI, edge-domain state), which Helmsman reports in its
#      node report, and `cluster doctor` runs the "Edge host facts" check.
#   B. One viewer denial (an expired viewer token on a JWT stream) and one
#      refusal (the same stream after it went offline) are created; then
#      `cluster diagnose playback --stream <playback id>` shows both with their
#      reasons and the token's key ID, and no unavailable answer: a denied or
#      offline viewer is never answered with a retryable 503. Cell A runs two
#      Foghorn replicas
#      (foghorn, foghorn-2): the answer must name both as read, with no
#      replica it could not read. Both answers come from edge A's triggers, so
#      both counts sit on the replica holding edge A's control stream.
# Catches: host facts that never reach node health; a diagnosis that misses a
# replica, a reason or the key ID.
. "$(dirname "$0")/../lib.sh"

need jq curl ffmpeg python3 || finish
[ "${STACK_TARGET:-stack}" != staging ] || { blocked 'the CLI context here is the stack-local one'; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
CLI="$STACK_REPO/bin/cli"
WORK="$STACK_STATE_DIR/operator-playback-diagnostics-$(date +%s)"
mkdir -p "$WORK"
EDGE_NODE=${STACK_EDGE_A_NODE:-edge-node-1}
SID='' KEY_ID='' PUB=''
cleanup() {
  [ -z "$PUB" ] || kill "$PUB" 2>/dev/null
  [ -z "$SID" ] || delete_stream "$SID"
  if [ -n "$KEY_ID" ]; then
    gql 'mutation($id:ID!){revokeSigningKey(id:$id){__typename}}' "$(jq -cn --arg id "$KEY_ID" '{id:$id}')" >/dev/null
  fi
}
trap cleanup EXIT

# Diagnostics need a platform-operator session; the fixture operator has one.
jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$WORK/cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'log in as the fixture operator'; finish; }
OPERATOR_TOKEN=$(awk '$6=="access_token"{print $7}' "$WORK/cookies" | tail -1)
[ -n "$OPERATOR_TOKEN" ] || { fail 'operator login returned no access token'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"
# The stack context is local access: Foghorn is cell A's first replica on its
# internal gRPC port, which serves the operator diagnostics. Every endpoint is
# verified with the internal CA.
cat >"$XDG_CONFIG_HOME/frameworks/config.yaml" <<EOF
current: stack
contexts:
  stack:
    name: stack
    persona: platform
    access_mode: local
    endpoints:
      bridge_url: http://bridge:18000
      quartermaster_grpc_addr: quartermaster:19002
      purser_grpc_addr: purser:19003
      commodore_grpc_addr: commodore:19001
      foghorn_grpc_addr: foghorn:${FOGHORN_INTERNAL_GRPC_PORT:-18019}
      use_tls: true
      tls_ca_cert: $GRPC_TLS_CA_PATH
    gitops:
      source: manifest
      manifest_path: "$manifest_path"
EOF
operator_cli() { FW_USER_TOKEN="$OPERATOR_TOKEN" "$CLI" "$@"; }

log "A. host facts of $EDGE_NODE"
facts_out=''
facts_reported() {
  facts_out=$(operator_cli cluster diagnose node "$EDGE_NODE" 2>&1) || true
  grep -q 'Host facts (collected' <<<"$facts_out"
}
if eventually 360 "diagnose node prints $EDGE_NODE's host facts (reported every 5 minutes)" facts_reported; then
  check "the host facts name the kernel" grep -Eq 'kernel=[^ -]' <<<"$facts_out"
  check "the host facts name the Landlock ABI" grep -Eq 'landlock_abi=[0-9]+' <<<"$facts_out"
  check "the host facts name the edge-domain state" grep -Eq 'edge_domain=(yes|no|unknown)' <<<"$facts_out"
  check "the host facts name the Mist controller package state" grep -q 'mist_controller=' <<<"$facts_out"
  printf '%s\n' "$facts_out" | sed -n '/Host facts/,$p'
else
  printf '%s\n' "$facts_out"
fi

# cluster doctor resolves cell A from a manifest; its SSH probes go through a
# stack adapter, as in scenario 28. A manifest selected with --manifest and
# profile dev dials the control plane at the CLI's localhost defaults, which
# nothing serves in the stack runner, so the doctor runs on a stack context
# whose gitops manifest is this one: its edge checks then dial the stack's
# Quartermaster and Foghorn.
doctor_manifest="$WORK/cli-doctor.yaml"
# The doctor reads the service token from the manifest's env files, as an
# operator's does; cli-context.sh wrote it beside the stack manifest.
cp "$STACK_STATE_DIR/cli-auth.env" "$WORK/cli-auth.env" || { fail 'copy the stack CLI service token'; finish; }
cat >"$doctor_manifest" <<YAML
version: v1
type: cluster
profile: dev
root_domain: frameworks.test
env_files:
  - cli-auth.env
hosts:
  stack-a:
    external_ip: 127.0.0.1
    cluster: $CELL_A_CLUSTER
clusters:
  $CELL_A_CLUSTER:
    name: Stack Media A
    type: edge
    cell: cell-a
    control_cell: cell-a
services:
  foghorn-a:
    enabled: true
    mode: native
    deploy: foghorn
    host: stack-a
    cluster: $CELL_A_CLUSTER
YAML
fake_bin="$WORK/bin"
mkdir -p "$fake_bin"
cat >"$fake_bin/ssh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = -G ]; then
  printf 'hostname 127.0.0.1\n'
  exit 0
fi
base=${FOGHORN_A_URLS%% *}
internal=${FOGHORN_A_INTERNAL_URLS%% *}
if [[ "$*" == *'/metrics'* ]]; then
  curl -sS -m 5 -w '\n%{http_code}' "$internal/metrics"
elif [[ "$*" == *'/ready'* ]]; then
  curl -sS -m 5 -o /dev/null -w '%{http_code}' "$base/ready"
elif [[ "$*" == *'/health'* ]]; then
  curl -sS -m 5 -o /dev/null -w '%{http_code}' "$base/health"
else
  echo 'stack SSH adapter: unexpected doctor probe' >&2
  exit 1
fi
SH
chmod +x "$fake_bin/ssh"
cat >>"$XDG_CONFIG_HOME/frameworks/config.yaml" <<EOF
  stack-doctor:
    name: stack-doctor
    persona: platform
    access_mode: local
    endpoints:
      bridge_url: http://bridge:18000
      quartermaster_grpc_addr: quartermaster:19002
      purser_grpc_addr: purser:19003
      commodore_grpc_addr: commodore:19001
      foghorn_grpc_addr: foghorn:${FOGHORN_INTERNAL_GRPC_PORT:-18019}
      use_tls: true
      tls_ca_cert: $GRPC_TLS_CA_PATH
    gitops:
      source: manifest
      manifest_path: "$doctor_manifest"
EOF
doctor_out=$(PATH="$fake_bin:$PATH" operator_cli --context stack-doctor cluster doctor 2>&1) || true
check "cluster doctor runs the Edge host facts check" grep -q 'Edge host facts' <<<"$doctor_out"
host_facts_checked() {
  local block
  block=$(grep -A3 'Edge host facts' <<<"$doctor_out")
  ! grep -q 'not checked' <<<"$block"
}
check "cluster doctor read the edges' host facts" host_facts_checked
grep -A3 'Edge host facts' <<<"$doctor_out" || true

log "B. one denial and one refusal, then diagnose playback"
S=$(create_stream "stack-playback-diagnosis-$(date +%s)" false)
SID=$(echo "$S" | jq -r '.id // empty')
PB=$(echo "$S" | jq -r '.playbackId // empty')
KEY=$(echo "$S" | jq -r '.streamKey // empty')
[ -n "$SID" ] && [ -n "$PB" ] && [ -n "$KEY" ] || { fail "create diagnosis stream: $S"; finish; }
SIGNING=$(gql 'mutation($i:CreateSigningKeyInput!){createSigningKey(input:$i){__typename ... on CreateSigningKeySuccess{privateKeyPem signingKey{id kid}}}}' \
  "$(jq -cn --arg n "stack-playback-diagnosis-$(date +%s)" '{i:{name:$n}}')" |
  jq -c '.data.createSigningKey | {id:.signingKey.id,kid:.signingKey.kid,pem:.privateKeyPem}')
KEY_ID=$(jq -r '.id // empty' <<<"$SIGNING")
KID=$(jq -r '.kid // empty' <<<"$SIGNING")
[ -n "$KEY_ID" ] && [ -n "$KID" ] || { fail "create viewer signing key: $SIGNING"; finish; }
POLICY=$(gql 'mutation($i:SetPlaybackPolicyInput!){setPlaybackPolicy(input:$i){__typename}}' \
  "$(jq -cn --arg s "$SID" '{i:{streamId:$s,policy:{type:"JWT",jwt:{}}}}')")
gql_ok "$POLICY" '.data.setPlaybackPolicy.__typename' Stream || { fail "set the stream's JWT policy: $POLICY"; finish; }

PUB=$(publish_until_admitted "$EDGE_A_RTMP" "$KEY" 640x360 15 600) || { fail 'diagnosis stream publisher was not admitted'; finish; }
EXPIRED=$(python3 - "$SIGNING" <<'PY'
import base64, json, sys, time
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.asymmetric.utils import decode_dss_signature
key = json.loads(sys.argv[1])
b64 = lambda raw: base64.urlsafe_b64encode(raw).rstrip(b"=").decode()
head = b64(json.dumps({"alg": "ES256", "typ": "JWT", "kid": key["kid"]}).encode())
body = b64(json.dumps({"sub": "stack-expired-viewer", "exp": int(time.time()) - 600}).encode())
private = serialization.load_pem_private_key(key["pem"].encode(), password=None)
r, s = decode_dss_signature(private.sign(f"{head}.{body}".encode(), ec.ECDSA(hashes.SHA256())))
print(f"{head}.{body}.{b64(r.to_bytes(32, 'big') + s.to_bytes(32, 'big'))}")
PY
) || { fail 'mint the expired viewer token'; finish; }
DENY_TS=$(utc_now)
denied_expired() {
  hls_session_url "$EDGE_A_URL/hls/$PB/index.m3u8?jwt=$EXPIRED" >/dev/null
  [ -n "$(log_json "$DENY_TS" "select(.msg == \"Playback access denied\" and .reason == \"jwt-expired\" and .kid == \"$KID\") | .time" "${FOGHORN_A_SERVICES[@]}")" ]
}
eventually 90 "an expired viewer token is denied as jwt-expired" denied_expired || finish

kill "$PUB" 2>/dev/null
PUB=''
REFUSE_TS=$(utc_now)
# Until Foghorn withdraws the stopped publisher's source, the stream is
# starting, and a viewer the JWT policy refuses is denied as policy_denied
# (handlePlayRewrite). The probe repeats until the source is gone and the
# refusal names the offline stream.
OFFLINE_REFUSAL='select(.msg == "MistServer trigger refused" and .trigger_type == "PLAY_REWRITE" and
  ((.error // "") | tostring | test("live source is offline"))) | .time'
refused_offline() {
  curl -s -m 10 -o /dev/null "$EDGE_A_URL/hls/$PB/index.m3u8"
  [ -n "$(log_json "$REFUSE_TS" "$OFFLINE_REFUSAL" "${FOGHORN_A_SERVICES[@]}")" ]
}
eventually 120 "a new viewer of the stopped stream is refused" refused_offline || finish

diagnosis='' diagnosis_err="$WORK/diagnose-playback.err"
# The runner's jq 1.6 exits 0 under -e on empty input, so every check first
# requires a diagnosis that is a JSON object.
diagnosis_is() { # diagnosis_is <jq filter> [jq args...]
  local filter=$1
  shift
  json_has "$diagnosis" 'type == "object"' && jq -e "$@" "$filter" <<<"$diagnosis" >/dev/null 2>&1
}
diagnosis_shows() { # diagnosis_shows <kind> <reason>
  diagnosis=$(operator_cli cluster diagnose playback --stream "$PB" --since 30m --output json 2>"$diagnosis_err") || true
  diagnosis_is '[.cells[].diagnosis.counts[]? | select(.kind == $k and .reason == $r and (.count | tonumber) >= 1)] | length > 0' --arg k "$1" --arg r "$2"
}
if ! eventually 30 "diagnose playback shows the expired-token denial" diagnosis_shows denial jwt-expired; then
  printf 'diagnose playback output:\n%s\n%s\n' "$diagnosis" "$(cat "$diagnosis_err" 2>/dev/null)"
fi
check "diagnose playback shows the offline refusal" diagnosis_shows refusal offline
check "no request for the stream was answered as unavailable (a denial or an offline stream is never a 503)" \
  diagnosis_is '[.cells[].diagnosis.counts[]? | select(.kind == "unavailable")] | length == 0'
check "the denial names the token's key ID" \
  diagnosis_is '[.cells[].diagnosis.counts[]? | select(.kind == "denial" and .reason == "jwt-expired" and .kid == $kid)] | length > 0' --arg kid "$KID"
check "both counts name edge $EDGE_NODE" \
  diagnosis_is '[.cells[].diagnosis.counts[]? | select(.node_id == $n)] | length >= 2' --arg n "$EDGE_NODE"
check "both replicas of cell A were read" \
  diagnosis_is '[.cells[].diagnosis.replicas[]?] | unique | length >= 2'
check "no replica was left unread" \
  diagnosis_is '[.cells[] | (.error // empty), (.diagnosis.replica_errors[]?)] | length == 0'
json_has "$diagnosis" 'type == "object"' && jq -c '[.cells[] | {service, error, replicas: .diagnosis.replicas, replica_errors: .diagnosis.replica_errors}]' <<<"$diagnosis"
text=$(operator_cli cluster diagnose playback --stream "$PB" --since 30m 2>&1) || true
printf '%s\n' "$text"
finish
