#!/usr/bin/env bash
# stack-scenario: manual
# tenant: qa
# staging: unsafe, stops the Livepeer gateway
# High-bitrate UHD uploads must reach READY with the full ladder through
# Livepeer and through pure local MistProcAV: odd-width 2380x2160 HEVC (8-bit
# 4:2:0, 10-bit 4:2:0, 10-bit 4:2:2) and 208 s DCI 4K H.264 at 29.97 fps with
# 2 s and 20 s keyframe intervals. The pure-local pass caps both edges at
# HEVC_EDGE_CPUS (default 1) so the ProcAV rungs run well below real time and
# fall behind the buffer window, as on a small CPU edge.
# On the Livepeer pass each ladder comes from Livepeer, unless Mist gave the job
# to local renditions because the orchestrator ran below the job's minimum speed:
# the stack's two-CPU orchestrator does about 0.3x on a 20 s DCI 4K segment.
. "$(dirname "$0")/../lib.sh"

need ffmpeg ffprobe jq curl python3 docker || finish
GATEWAY=${STACK_LIVEPEER_GATEWAY_A:-livepeer-gateway-a}
EDGES=${HEVC_EDGES:-edge edge-b}
VARIANTS=${HEVC_VARIANTS:-hevc-yuv420p hevc-yuv420p10le hevc-yuv422p10le h264-g60 h264-g600}
PATHS=${HEVC_PATHS:-livepeer local}
SECONDS_LONG=${HEVC_SECONDS:-60}
SIZE=${HEVC_SIZE:-2380x2160}
BITRATE=${HEVC_BITRATE:-40M}
WAIT=${HEVC_WAIT:-2400}
OUT="$STACK_STATE_DIR/hevc4k"
mkdir -p "$OUT"
EDGE_CPUS=${HEVC_EDGE_CPUS:-1}
GATEWAY_STOPPED=''
EDGES_CAPPED=''
STATS_PID=''
cap_edges() { # cap_edges <cpus>: 0 removes the cap
  local edge
  for edge in $EDGES; do docker update --cpus "$1" "$(container_of "$edge")" >/dev/null || return 1; done
}
cleanup() {
  [ -z "$STATS_PID" ] || kill "$STATS_PID" 2>/dev/null
  [ -z "$EDGES_CAPPED" ] || cap_edges 0
  [ -z "$GATEWAY_STOPPED" ] || stack_ctl start "$GATEWAY" >/dev/null 2>&1
}
trap cleanup EXIT

gateway_state() {
  pg quartermaster "SELECT COALESCE(health_status,'') FROM quartermaster.service_instances WHERE instance_id='stack-livepeer-gateway-a'"
}
gateway_absent() { [ "$(gateway_state)" != healthy ] && [ "$(date +%s)" -ge "$DISCOVERY_DRAIN_AT" ]; }
gateway_present() {
  [ "$(gateway_state)" = healthy ] || return 1
  curl -fsS --connect-timeout 2 --max-time 5 "http://$GATEWAY:8935/healthz" |
    jq -e -s 'length==1 and .[0].orchestrators>0' >/dev/null
}
ready_or_failed() {
  local status
  status=$(vod_status "$1")
  [ "$status" = READY ] && return 0
  [ "$status" = FAILED ] && return 2
  return 1
}
error_message() {
  gql 'query($id:ID!){node(id:$id){... on VodAsset{status errorMessage}}}' "$(jq -cn --arg id "$1" '{id:$id}')" | jq -c '.data.node'
}
job_processes() {
  pg "$FOGHORN_A_DB" "SELECT COALESCE(processes_json,'') FROM foghorn.processing_jobs WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1' ORDER BY created_at DESC LIMIT 1"
}
# The standard ladder over a 2380x2160 source: four H.264 rungs at 1080/720/480/360 lines.
recorded_rungs() {
  local tracks
  tracks=$(pg "$FOGHORN_A_DB" "SELECT tracks::text FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1'") || return 1
  [ -n "$tracks" ] || tracks=$(pg "$FOGHORN_B_DB" "SELECT tracks::text FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1'") || return 1
  echo "$tracks" | jq -e '
    [.[] | select((.track_type // .trackType // .type) == "video" and (.codec | ascii_downcase) == "h264") | .height] as $h |
    all([360,480,720,1080][]; . as $r | any($h[]; (. - $r | fabs) <= 32))' >/dev/null
}
# render_source <out> <variant>: hevc-<pix_fmt> is a 60 s 2380x2160 30 fps HEVC
# source; h264-g<N> is a 208 s 4096x2160 29.97 fps H.264 High source with an
# N-frame keyframe interval.
render_source() {
  [ -s "$1" ] && return 0
  local video size rate seconds
  case "$2" in
    hevc-*)
      size=$SIZE rate=30 seconds=$SECONDS_LONG
      video=(-vf "noise=alls=24:allf=t,format=${2#hevc-}" -c:v libx265 -preset ultrafast -tag:v hvc1
        -b:v "$BITRATE" -maxrate "$BITRATE" -bufsize 80M -x265-params "keyint=60:min-keyint=60:log-level=error") ;;
    h264-g*)
      size=4096x2160 rate=30000/1001 seconds=${H264_SECONDS:-208}
      video=(-vf "noise=alls=24:allf=t,format=yuv420p" -c:v libx264 -preset veryfast -profile:v high
        -b:v 30M -maxrate 40M -bufsize 60M -g "${2#h264-g}" -keyint_min "${2#h264-g}" -sc_threshold 0) ;;
    *) return 1 ;;
  esac
  ffmpeg -hide_banner -loglevel error -y -f lavfi -i "testsrc2=size=$size:rate=$rate" \
    -f lavfi -i 'sine=frequency=440:sample_rate=48000' -t "$seconds" "${video[@]}" \
    -c:a aac -b:a 128k -movflags +faststart "$1.tmp.mp4" && mv "$1.tmp.mp4" "$1"
}
# livepeer_gave_up <since> <hash>: the Livepeer process of the upload's job exited with a give-up.
livepeer_gave_up() {
  log_has "$1" "processing\\+$2[^ ]* .*Process .Livepeer. [(]PID [0-9]+[)] exited with unrecoverable error" $EDGES
}
# gave_up_below_min_speed <since> <hash>: that give-up named the job's minimum speed.
gave_up_below_min_speed() {
  log_has "$1" "processing\\+$2[^ ]* .*Livepeer gateway had no result for segment [0-9]+ within its [0-9]+ ms budget [(][0-9]+ consecutive[)]: the time the job.s minimum speed of [0-9.]+x allows" $EDGES
}
LIVEPEER_LADDERS=0
sample_stats() { # one line per 5 s: time, container, CPU %, memory
  while true; do
    docker stats --no-stream --format '{{.Name}} {{.CPUPerc}} {{.MemUsage}}' 2>/dev/null |
      grep -E "^$COMPOSE_PROJECT_NAME-(edge|edge-b|livepeer-orch-a|livepeer-gateway-a)-1 " |
      sed "s/^/$(date -u +%H:%M:%S) /"
    sleep 5
  done
}

for pix in $VARIANTS; do
  src="$OUT/$pix.mp4"
  log "render $pix"
  started=$(date +%s)
  if render_source "$src" "$pix"; then
    pass "render $pix in $(($(date +%s) - started)) s"
    ffprobe -v error -show_entries format=size,bit_rate,duration:stream=codec_name,profile,pix_fmt,width,height,r_frame_rate,bit_rate,sample_rate,channels \
      -of json "$src" >"$OUT/$pix.ffprobe.json"
  else
    fail "render $pix"
  fi
done

for path in $PATHS; do
  case "$path" in
    livepeer)
      if [ -n "$EDGES_CAPPED" ]; then cap_edges 0; EDGES_CAPPED=''; fi
      if [ -n "$GATEWAY_STOPPED" ]; then stack_ctl start "$GATEWAY"; GATEWAY_STOPPED=''; fi
      eventually 120 "Livepeer gateway available" gateway_present || finish
      ;;
    local)
      stack_ctl stop "$GATEWAY" || { fail "stop gateway"; finish; }
      GATEWAY_STOPPED=1
      # Positive discovery is cached for 60 seconds; health and cache must both drain.
      DISCOVERY_DRAIN_AT=$(($(date +%s) + 65))
      eventually 180 "gateway undiscoverable before pure-local uploads" gateway_absent || finish
      cap_edges "$EDGE_CPUS" || { fail "cap edges at $EDGE_CPUS CPUs"; finish; }
      EDGES_CAPPED=1
      ;;
  esac
  for pix in $VARIANTS; do
    src="$OUT/$pix.mp4"
    [ -s "$src" ] || continue
    tag="$path-$pix"
    since=$(utc_now)
    sample_stats >"$OUT/$tag.stats" &
    STATS_PID=$!
    log "$tag: upload $(stat -c %s "$src") bytes"
    started=$(date +%s)
    result=$(upload_vod "$src" "stack hevc4k $tag")
    id=$(echo "$result" | jq -r '.id // empty')
    hash=$(echo "$result" | jq -r '.artifactHash // empty')
    if [ -z "$id" ]; then
      fail "upload $tag: $result"
    else
      uploaded=$(date +%s)
      if eventually "$WAIT" "$tag reaches READY" ready_or_failed "$id"; then
        check "$tag has the four H.264 rungs" recorded_rungs "$hash"
        if [ "$path" = livepeer ]; then
          if ! livepeer_gave_up "$since" "$hash"; then
            LIVEPEER_LADDERS=$((LIVEPEER_LADDERS + 1))
            pass "$tag ladder came from Livepeer"
          else
            check "$tag left Livepeer only because its orchestrator ran below the job's minimum speed" \
              gave_up_below_min_speed "$since" "$hash"
          fi
        fi
      fi
      done_at=$(date +%s)
      echo "RESULT $tag hash=$hash upload_s=$((uploaded - started)) processing_s=$((done_at - uploaded)) node=$(error_message "$id") processes=$(job_processes "$hash")" |
        tee -a "$OUT/results.txt"
    fi
    kill "$STATS_PID" 2>/dev/null
    STATS_PID=''
    # shellcheck disable=SC2086
    logs_since "$since" $EDGES "$GATEWAY" livepeer-orch-a >"$OUT/$tag.log" 2>&1
  done
  if [ "$path" = livepeer ]; then
    check "Livepeer produced at least one ladder ($LIVEPEER_LADDERS)" [ "$LIVEPEER_LADDERS" -ge 1 ]
  fi
done
finish
