#!/usr/bin/env bash
# Unit checks for scripts/stack/logcheck.sh against a stubbed docker CLI, so they
# need no stack. Every `docker compose logs` call advances the stub's clock by
# one step; a service's log shows the lines logged up to the current step.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-logcheck-test.XXXXXX")
slot=200
slot_dir="$repo/.stack/slot-$slot"
slot_existed=0
[ -d "$slot_dir" ] && slot_existed=1
cleanup() {
  rm -rf "$work"
  [ "$slot_existed" = 1 ] || rm -rf "$slot_dir"
}
trap cleanup EXIT

mkdir -p "$work/bin"
cat >"$work/bin/docker" <<'EOF'
#!/usr/bin/env bash
# Stub: `version` and `compose config/ps/logs` from the fixture in $FIXTURE_DIR.
# A fixture line "<step> <service> <text>" is logged at <step>.
case "$1" in
version) echo amd64; exit 0 ;;
esac
args=" $* "
case "$args" in
*" config --services "*) echo edge; echo foghorn; echo quartermaster; echo livepeer-gateway; exit 0 ;;
*" ps --services "*) echo edge; echo foghorn; echo quartermaster; echo livepeer-gateway; exit 0 ;;
*" logs "*)
  step=$(($(cat "$FIXTURE_DIR/clock" 2>/dev/null || echo 0) + 1))
  echo "$step" >"$FIXTURE_DIR/clock"
  svc=${!#}
  awk -v now="$step" -v svc="$svc" '$1 <= now && $2 == svc { $1 = ""; $2 = ""; sub(/^  /, ""); print }' "$FIXTURE_DIR/lines"
  exit 0
  ;;
esac
exit 0
EOF
chmod +x "$work/bin/docker"

failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}
run_logcheck() { # run_logcheck <fixture lines>: logcheck's exit status on a fresh clock
  printf '%s\n' "$1" >"$work/lines"
  rm -f "$work/clock"
  PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STACK_SLOT=$slot STACK_TARGET=stack \
    bash "$here/logcheck.sh" >"$work/out" 2>&1
}
passes() { run_logcheck "$1"; }
fails() { ! run_logcheck "$1"; }

stream='live+abcDEF123'
refusal="{\"msg\":\"livepeer auth: refused a transcode of an ended ingest session\",\"stream\":\"$stream\"}"
mist_403="[2026-10-07 17:07:14] MistInBuffer:$stream (1366) WARN: Process \`Livepeer\` (PID 1416) exited with unrecoverable error (code 2: Livepeer upload fatal HTTP status 403 Forbidden), disabling restart"

# Foghorn logs its refusal, then Mist logs the 403, both while logcheck already
# runs: after its first read and before it reads the edge.
expect "a session_ended 403 whose refusal is logged while the check runs passes" \
  passes "2 foghorn $refusal
2 edge $mist_403"
expect "a session_ended 403 logged before the check passes" \
  passes "0 foghorn $refusal
0 edge $mist_403"
expect "a 403 for a stream Foghorn never refused still fails" \
  fails "0 edge $mist_403"
expect "a 403 for another stream than the refused one still fails" \
  fails "0 foghorn ${refusal//abcDEF123/otherStream9}
0 edge $mist_403"

no_orchs='W1206 08:45:09.414236       1 broadcast.go:1308] manifestID=processing+uhd420-l42s0Aez nonce=2110982209797910717 seqNo=0 clientIP=10.231.77.42 Not retrying current segment because no orchestrator session is available err="ErrNoOrchs"'
budget_exit='[2026-12-06 08:46:13] MistInBuffer:processing+uhd420 (481) WARN: Process `Livepeer` (PID 493) exited with unrecoverable error (code 2: Livepeer gateway had no result for segment 0 within its 32000 ms budget (5 consecutive)), disabling restart'
expect "a segment-budget give-up for a stream the gateway had no orchestrator for passes" \
  passes "0 livepeer-gateway $no_orchs
0 edge $budget_exit"
expect "a segment-budget give-up without the gateway declining the stream still fails" \
  fails "0 edge $budget_exit"
expect "a segment-budget give-up for another stream than the declined one still fails" \
  fails "0 livepeer-gateway ${no_orchs//uhd420/other420}
0 edge $budget_exit"
expect "a 503 for a stream the gateway had no orchestrator for passes" \
  passes "0 livepeer-gateway $no_orchs
0 edge ${budget_exit//Livepeer gateway had no result for segment 0 within its 32000 ms budget (5 consecutive)/Livepeer upload fatal HTTP status 503 Service Unavailable}"

deadline_spent='W1207 09:27:43.994823       1 broadcast.go:1346] manifestID=processing+uhd600-zqfIXjcW nonce=5269066771872460882 seqNo=0 orchSessionID=483636a0 orchestrator=https://livepeer-orch-a:8935 clientIP=10.231.118.41 Not retrying current segment due to context cancellation'
speed_exit='[2026-12-07 09:29:18] MistInBuffer:processing+uhd600 (18602) WARN: Process `Livepeer` (PID 18614) exited with unrecoverable error (code 2: Livepeer gateway had no result for segment 0 within its 43040 ms budget (5 consecutive): the time the job'"'"'s minimum speed of 0.50x allows), disabling restart'
expect "a minimum-speed give-up for a stream whose segment deadline the gateway spent on an orchestrator passes" \
  passes "0 livepeer-gateway $deadline_spent
0 edge $speed_exit"
expect "a minimum-speed give-up without the gateway spending the deadline still fails" \
  fails "0 edge $speed_exit"
expect "a minimum-speed give-up for another stream than the one whose deadline was spent still fails" \
  fails "0 livepeer-gateway ${deadline_spent//uhd600/other600}
0 edge $speed_exit"
expect "a budget give-up that names no minimum speed still fails when the gateway spent the deadline" \
  fails "0 livepeer-gateway $deadline_spent
0 edge ${budget_exit//uhd420/uhd600}"

rotation_routed='{"routing":"source_rotated","stream_name":"processing+portrait1"}'
rotation_exit='WARN|MistInBuffer|12|input.cpp:1|processing+portrait1|Process `Livepeer` (PID 14) exited with unrecoverable error (code 2: Source requires 90 degree display rotation or reflection; local AV must rotate or reflect it), disabling restart'
rotation_fail='FAIL|MistProcLivepeer|14|config.cpp:113|processing+portrait1|Logging unclean exit reason: Source requires 90 degree display rotation or reflection; local AV must rotate or reflect it'
expect "a rotated source routed by Helmsman passes the signature and Mist failure checks" \
  passes "0 edge $rotation_routed
0 edge $rotation_exit
0 edge $rotation_fail"
expect "a mirror-only source routed by Helmsman passes" \
  passes "0 edge $rotation_routed
0 edge ${rotation_exit//90 degree/0 degree}
0 edge ${rotation_fail//90 degree/0 degree}"
expect "a mirror-only source without a Helmsman route still fails" \
  fails "0 edge ${rotation_exit//90 degree/0 degree}"
expect "a processing-job rotation route is correlated by artifact hash" \
  passes '0 edge {"routing":"source_rotated","artifact_hash":"portrait1"}
0 edge '"$rotation_exit"'
0 edge '"$rotation_fail"
expect "a rotated source without a Helmsman route still fails" fails "0 edge $rotation_exit"
expect "a rotation refusal for another stream still fails" \
  fails "0 edge ${rotation_routed//portrait1/other1}
0 edge $rotation_exit"
expect "a failed AV process is not covered by the Livepeer rotation route" \
  fails "0 edge $rotation_routed
0 edge ${rotation_fail//MistProcLivepeer/MistProcAV}"
# The Mist release line words the same ER_SOURCE_ROTATED exit as "rotation[ and a mirror]; local AV must rotate it".
rotation_exit_release=${rotation_exit//rotation or reflection; local AV must rotate or reflect it/rotation; local AV must rotate it}
rotation_fail_release=${rotation_fail//rotation or reflection; local AV must rotate or reflect it/rotation; local AV must rotate it}
mirror_exit_release=${rotation_exit//90 degree display rotation or reflection; local AV must rotate or reflect it/0 degree display rotation and a mirror; local AV must rotate it}
mirror_fail_release=${rotation_fail//90 degree display rotation or reflection; local AV must rotate or reflect it/0 degree display rotation and a mirror; local AV must rotate it}
expect "a rotated source routed by Helmsman passes in the release line's wording" \
  passes "0 edge $rotation_routed
0 edge $rotation_exit_release
0 edge $rotation_fail_release"
expect "a rotated and mirrored source routed by Helmsman passes in the release line's wording" \
  passes "0 edge $rotation_routed
0 edge ${rotation_exit_release//display rotation;/display rotation and a mirror;}
0 edge ${rotation_fail_release//display rotation;/display rotation and a mirror;}"
expect "a mirror-only source routed by Helmsman passes in the release line's wording" \
  passes "0 edge $rotation_routed
0 edge $mirror_exit_release
0 edge $mirror_fail_release"
expect "a release-line rotation exit without a Helmsman route still fails" fails "0 edge $rotation_exit_release"
expect "a release-line mirror exit without a Helmsman route still fails" fails "0 edge $mirror_exit_release"
expect "a rotation exit with another reason clause still fails" \
  fails "0 edge $rotation_routed
0 edge ${rotation_exit_release//local AV must rotate it/the source is broken}"

codec_routed='{"msg":"PROCESS_REPLACE: local MistProcAV decodes the source codec","routing":"source_codec_unsupported","stream":"processing+part2","reason":"SOURCE_CODEC_UNSUPPORTED: Livepeer transport cannot carry MPEG4; local AV must decode this source","replacement_count":2}'
codec_exit='WARN|MistInBuffer|12|input.cpp:1|processing+part2|Process `Livepeer` (PID 14) exited with unrecoverable error (code 2: SOURCE_CODEC_UNSUPPORTED: Livepeer transport cannot carry MPEG4; local AV must decode this source), disabling restart'
codec_fail='FAIL|MistProcLivepeer|14|config.cpp:113|processing+part2|Logging unclean exit reason: SOURCE_CODEC_UNSUPPORTED: Livepeer transport cannot carry MPEG4; local AV must decode this source'
expect "an unsupported transport codec with a confirmed local replacement passes" \
  passes "0 edge $codec_routed
0 edge $codec_exit
0 edge $codec_fail"
codec_vod_routed=${codec_routed//PROCESS_REPLACE: local MistProcAV decodes the source codec/Source codec routed to local MistProcAV for decoding}
expect "a structured VOD codec refusal routed through job admission passes" \
  passes "0 edge $codec_vod_routed
0 edge $codec_exit
0 edge $codec_fail"
expect "an unsupported transport codec without replacement still fails" fails "0 edge $codec_exit"
expect "a codec replacement for a different source does not cover the failure" \
  fails "0 edge ${codec_routed//part2/other2}
0 edge $codec_exit"
expect "a refusal with no available replacement still fails" \
  fails "0 edge ${codec_routed//PROCESS_REPLACE: local MistProcAV decodes the source codec/PROCESS_REPLACE: no replacement for failed process; it stays disabled}
0 edge $codec_exit"

rejected_reason='Livepeer rejected segment 0 (422); stopping so the local fallback transcodes the whole source'
rejected_routed=${codec_routed//SOURCE_CODEC_UNSUPPORTED: Livepeer transport cannot carry MPEG4; local AV must decode this source/$rejected_reason}
rejected_routed=${rejected_routed//PROCESS_REPLACE: local MistProcAV decodes the source codec/PROCESS_REPLACE: replacing failed Livepeer transcode with local MistProcAV renditions}
rejected_routed=${rejected_routed//\"routing\":\"source_codec_unsupported\",/}
rejected_exit=${codec_exit//SOURCE_CODEC_UNSUPPORTED: Livepeer transport cannot carry MPEG4; local AV must decode this source/$rejected_reason}
expect "a decoder refusal with a confirmed local replacement passes" \
  passes "0 edge $rejected_routed
0 edge $rejected_exit"
expect "a decoder refusal without replacement still fails" fails "0 edge $rejected_exit"
expect "a decoder refusal on another source still fails" \
  fails "0 edge ${rejected_routed//part2/other2}
0 edge $rejected_exit"

expect "a failed replacement remains a defect after a decoder refusal" \
  fails "0 edge $rejected_routed
0 edge $rejected_exit
0 edge WARN|MistInBuffer|12|input.cpp:1|processing+part2|Process AV exited with unrecoverable error"

inconsistent='{"level":"warning","msg":"Ingest front door: resolution failed","code":"INGEST_RESOLUTION_FAILED","error":"placement authority is inconsistent"}'
expect "a resolution refused on an inconsistent placement pair fails the check" \
  fails "0 foghorn $inconsistent"

undispatchable_dtsh='{"asset_hash":"20261127164234e49f5db1b95d9331","asset_type":"vod","level":"error","msg":"Cannot dispatch vod .dtsh sync: no persisted sync_object_key descriptor","node_id":"edge-1"}'
expect "an incremental .dtsh sync triggered for an artifact without a descriptor fails the check" \
  fails "0 foghorn $undispatchable_dtsh"
expect "the same refusal for a clip fails the check" \
  fails "0 foghorn ${undispatchable_dtsh//dispatch vod/dispatch clip}"

# The staging line of the gateway auth-cell defect: Quartermaster answered, every
# gateway was healthy, and discovery still left the cell without an authorizing gateway.
no_gateway='{"discovery_unreachable":false,"job_cell_id":"staging-media-eu","msg":"No gateway can authorize this cell'"'"'s transcode job; falling back to local MistProcAV"}'
gateway_down='{"instance_id":"stack-livepeer-gateway-a","level":"warning","msg":"Service instance became unhealthy","probe":"http://livepeer-proxy-a:80/healthz","service":"livepeer-gateway"}'
gateway_back='{"instance_id":"stack-livepeer-gateway-a","level":"info","msg":"Service instance recovered","probe":"http://livepeer-proxy-a:80/healthz","service":"livepeer-gateway"}'
expect "a local-AV fallback while every gateway stayed healthy fails" fails "0 foghorn $no_gateway"
expect "a local-AV fallback while a gateway was down passes" \
  passes "0 quartermaster $gateway_down
0 foghorn $no_gateway"
expect "a local-AV fallback while a gateway was recovering passes" \
  passes "0 quartermaster $gateway_back
0 foghorn $no_gateway"
expect "another service going down does not excuse a local-AV fallback" \
  fails "0 quartermaster ${gateway_down//\"service\":\"livepeer-gateway\"/\"service\":\"periscope\"}
0 foghorn $no_gateway"
expect "a local-AV fallback with Quartermaster unreachable is left to the discovery outage checks" \
  passes "0 foghorn ${no_gateway//\"discovery_unreachable\":false/\"discovery_unreachable\":true}"

# Scenario 92's blocked sources make their own streams' HLS input log refusals.
boundary_start="INFO|MistInHLS|12|input_hls.cpp:1361|pull+bound1|Downloading main playlist file from 'http://10.231.1.9:4000/stack-pull-boundary/blocked/key/index.m3u8'"
boundary_fail="FAIL|MistInHLS|12|input_hls.cpp:306|pull+bound1|Could not retrieve decryption key from 'http://127.0.0.1:4001/key/key.bin'"
expect "a blocked boundary source's refusal passes" passes "0 edge $boundary_start
0 edge $boundary_fail"
expect "the same failure of another stream still fails" fails "0 edge $boundary_start
0 edge ${boundary_fail//bound1/other1}"
expect "the same failure of an allowed boundary source still fails" fails "0 edge ${boundary_start//blocked/allowed}
0 edge $boundary_fail"
expect "a blocked boundary source's output failure still fails" fails "0 edge $boundary_start
0 edge ${boundary_fail//MistInHLS/MistOutHLS}"
expect "a blocked boundary source's crash still fails" fails "0 edge $boundary_start
0 edge ERROR|MistInHLS|12|util.cpp:1|pull+bound1|core dumped"

# A clip scenario fails on a refused freeze of the node's own fresh clip, from
# either side of the control stream.
run_scenario_logcheck() { # run_scenario_logcheck <fixture lines> <scenario>
  printf '%s\n' "$1" >"$work/lines"
  rm -f "$work/clock"
  PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STACK_SLOT=$slot STACK_TARGET=stack \
    bash "$here/logcheck.sh" '' "$2" >"$work/out" 2>&1
}
scenario_fails() { ! run_scenario_logcheck "$@"; }
scenario_passes() { run_scenario_logcheck "$@"; }
helmsman_refused='{"clip_hash":"202611281642231448d3f07920ff16","error":"freeze not approved: node_copy_absent","level":"error","msg":"Failed to sync clip to S3"}'
foghorn_refused='{"asset_hash":"202611281642231448d3f07920ff16","level":"warning","msg":"Denying freeze permission: requesting node holds no complete, non-orphaned copy of the live artifact"}'
expect "a clip scenario fails on Helmsman's refused freeze of a fresh clip" scenario_fails "0 edge $helmsman_refused" 05-clip
expect "a clip scenario fails on Foghorn's refusal of a fresh clip's freeze" scenario_fails "0 foghorn $foghorn_refused" 24-clip-burst
expect "a refused freeze is left to other scenarios' own checks" scenario_passes "0 foghorn $foghorn_refused" 25-delete-races

# A deployed target runs only scenarios that inject no faults, so a service
# logging at error level during the run is a finding there; on the stack the
# fault scenarios cause error lines on purpose and only signatures count.
cat >"$work/adapter.sh" <<'EOF'
stack_services() { echo foghorn-eu; }
stack_logs() { cat "$FIXTURE_DIR/staging.log"; }
EOF
run_staging_logcheck() { # run_staging_logcheck <log lines> [scenario]
  printf '%s\n' "$1" >"$work/staging.log"
  FIXTURE_DIR="$work" STACK_TARGET=staging STACK_ADAPTER_FILE="$work/adapter.sh" STACK_STATE_DIR="$work/state" \
    bash "$here/logcheck.sh" '' "${2:-}" >"$work/out" 2>&1
}
error_line='{"level":"error","msg":"Failed to publish artifact report","node":"edge-1"}'
info_line='{"level":"info","msg":"artifact report published"}'
staging_fails_naming_error() { ! run_staging_logcheck "$1" && grep -qF 'Failed to publish artifact report' "$work/out"; }
staging_passes() { run_staging_logcheck "$@"; }
expect "an error-level line during a staging run fails the run's check" staging_fails_naming_error "$info_line
$error_line"
expect "info-level lines pass the staging run's check" staging_passes "$info_line"
expect "a staging scenario's own check leaves error levels to the run's check" staging_passes "$error_line" 05-clip
faults_window_passes() { STACK_LOGCHECK_FAULTS=1 run_staging_logcheck "$error_line"; }
expect "error levels pass the check of a staging run's disruptive scenarios" faults_window_passes
faults_window_keeps_signatures() { ! STACK_LOGCHECK_FAULTS=1 run_staging_logcheck "$no_gateway"; }
expect "defect signatures still fail the check of a staging run's disruptive scenarios" faults_window_keeps_signatures
expect "an error-level line passes on the stack" passes "0 foghorn $error_line"
staging_fails_naming_no_gateway() { ! run_staging_logcheck "$@" && grep -qF 'No gateway can authorize' "$work/out"; }
expect "the staging line of a cell left without an authorizing gateway fails the run's check" \
  staging_fails_naming_no_gateway "$no_gateway"
expect "the staging line of a cell left without an authorizing gateway fails a scenario's check" \
  staging_fails_naming_no_gateway "$no_gateway" 78-vod-upload-formats

# Scenarios that run side by side: a scenario's check counts a line against it
# only when it names one of its own ids (STACK_LOGCHECK_OWNERS, owners.py map).
printf '%s\t%s\n' abcDEF123 05-clip otherStream9 24-clip-burst >"$work/owners.tsv"
run_owned_logcheck() { # run_owned_logcheck <fixture lines> <scenario>
  printf '%s\n' "$1" >"$work/lines"
  rm -f "$work/clock"
  PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STACK_SLOT=$slot STACK_TARGET=stack STACK_LOGCHECK_OWNERS="$work/owners.tsv" \
    bash "$here/logcheck.sh" '' "$2" >"$work/out" 2>&1
}
owned_fails() { ! run_owned_logcheck "$@"; }
owned_passes_naming() { run_owned_logcheck "$1" "$2" && grep -qF "$3" "$work/out"; }
expect "a defect line naming the scenario's own stream fails its check" owned_fails "0 edge $mist_403" 05-clip
expect "a defect line naming another scenario's stream is that scenario's" \
  owned_passes_naming "0 edge $mist_403" 24-clip-burst 'line of 05-clip, not 24-clip-burst'
expect "a run-wide defect line naming no owned id is left to the run's check" \
  owned_passes_naming "0 edge ${mist_403//abcDEF123/unownedName}" 24-clip-burst 'left to the run log check'
expect "a scenario signature line naming no owned id still fails the scenario" \
  owned_fails '0 foghorn {"level":"warn","msg":"freeze failed"}' 05-clip
expect "a scenario signature line naming another scenario's id is not this scenario's" \
  owned_passes_naming '0 foghorn {"level":"warn","msg":"freeze failed","stream":"live+otherStream9"}' 05-clip 'line of 24-clip-burst'

# A process that cannot start at all: the stack's MistProcAV without the RPATH
# to its bundled libraries exited 127 at every start, and the run's logs held
# nothing else that named it.
unloadable='{"boot_count":2,"exit_code":127,"level":"warning","msg":"Stream process exited; Mist is restarting it","process":"AV","reason":"","short_reason":"","status":"retrying","stream_name":"live+abcDEF123_fw1p_641b7f9b","time":"2026-12-22T21:41:10Z"}'
expect "a Mist process that exits 127 at start fails the check" fails "0 edge $unloadable"
expect "a loader failure of a Mist binary fails the check" \
  fails '0 edge ./bin/MistProcAV: error while loading shared libraries: libSvtAv1Enc.so.1: cannot open shared object file: No such file or directory'
expect "a process exit with another status than 127 is no start failure" passes "0 edge ${unloadable//\"exit_code\":127/\"exit_code\":1270}"

expect "a pull prepared with another stream name than the publisher's fails the check" \
  fails '0 foghorn {"level":"warning","msg":"Placement preparation failed; trying the next candidate","error":"rpc error: code = FailedPrecondition desc = source preparation returned an invalid path"}'
expect "a source that answers with another stream name fails the check" \
  fails '0 foghorn {"level":"warning","error":"origin-pull source binding is inconsistent: the source answered with the address of another stream name"}'

if [ "$failures" -gt 0 ]; then
  echo "logcheck checks: $failures failed"
  exit 1
fi
echo "logcheck checks: ok"
