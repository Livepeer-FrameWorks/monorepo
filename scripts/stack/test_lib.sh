#!/usr/bin/env bash
# Unit checks for scripts/stack/lib.sh helpers that run with stubbed
# publishers and databases, so they need no stack.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-lib-test.XXXXXX")
stop_publishers() {
  local pid
  [ -f "$work/pids" ] || return 0
  while read -r pid; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done <"$work/pids"
}
cleanup() {
  stop_publishers
  rm -rf "$work"
}
trap cleanup EXIT

export STACK_ENDPOINTS_FILE=/dev/null STACK_STATE_DIR="$work/state"
# shellcheck source=scripts/stack/lib.sh
. "$here/lib.sh"
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

mist_trigger_query_reads_the_configured_token() (
  stack_exec() {
    shift
    printf '%s' '{"USER_END":[{"handler":"http://localhost:18007/webhooks/mist/user_end?k=other"}],"USER_NEW":[{"handler":"http://localhost:18007/webhooks/mist/user_new?k=aB-_9","sync":true}]}' >"$work/mist.conf"
    "${@//\/etc\/frameworks\/mistserver.conf/$work/mist.conf}"
  }
  [ "$(mist_trigger_query edge)" = '?k=aB-_9' ]
)
expect "mist_trigger_query reads the token of the configured trigger URL" mist_trigger_query_reads_the_configured_token

# A second pausable publisher reuses the clip the first one rendered. Runs
# before the checks below replace publish with stubs.
pausable_publishers_share_one_clip() (
  mkdir -p "$STACK_STATE_DIR"
  rm -f "$STACK_STATE_DIR"/pausable-* "$work/renders"
  ffmpeg() { echo render >>"$work/renders"; printf 'clip' >"${*: -1}"; }
  python3() { :; }
  publish rtmp://edge/live key-one 640x360 15 5 pausable >/dev/null || return 1
  publish rtmp://edge/live key-two 640x360 15 5 pausable >/dev/null || return 1
  [ "$(wc -l <"$work/renders" | tr -d ' ')" = 1 ] && [ -s "$STACK_STATE_DIR/pausable-640x360-15.flv" ]
)
expect "a second pausable publisher reuses the rendered clip" pausable_publishers_share_one_clip

staging_cli_stays_fixed() (
  local repo="$work/checkout"
  mkdir -p "$repo/ansible" "$repo/bin" || return 1
  cd "$repo" || return 1
  printf '%s\n' '#!/bin/sh' 'test ! -e ansible/ansible.cfg && echo original' >bin/cli
  chmod +x bin/cli
  # shellcheck source=scripts/stack/staging-cli.sh
  . "$here/staging-cli.sh" || return 1
  pin_staging_cli "$repo/bin/cli" || return 1
  trap 'release_staging_cli' EXIT
  touch ansible/ansible.cfg
  printf '%s\n' '#!/bin/sh' 'echo rebuilt' >bin/cli
  [ "$(staging_doctor --context staging)" = original ] && [ "$PWD" -ef "$repo" ]
)
expect "staging doctor keeps the run's CLI and embedded roles across a rebuild" staging_cli_stays_fixed

expect 'Mist API commands carry their login and report a refused one' python3 "$here/test_mist_api.py"
expect 'compose runs internal gRPC and Foghorn federation on the internal CA' python3 "$here/test_compose_internal_tls.py"

livepeer_wire_query() (
  local LIVEPEER_QUERY=''
  sed -n '/^OPERATIONS=/,/^livepeer_public()/ { /^livepeer_public()/!p; }' \
    "$here/scenarios/35-network-observations.sh" >"$work/livepeer-query.sh"
  # shellcheck source=/dev/null
  . "$work/livepeer-query.sh" || return 1
  [[ $LIVEPEER_QUERY == *'query GetLivepeerNetwork('* &&
     $LIVEPEER_QUERY == *'...LivepeerNetworkFields'* &&
     $LIVEPEER_QUERY == *'fragment LivepeerNetworkFields on '* &&
     $LIVEPEER_QUERY == *'fragment LivepeerResourceFields on '* &&
     $LIVEPEER_QUERY != *'@mask_disable'* ]]
)
expect 'Livepeer wire query includes nested fragments without Houdini masking directives' livepeer_wire_query

# The extracted scenario and EXIT trap use these variables and stubs.
# shellcheck disable=SC2034,SC2329
restore_after_fault() (
  local scenario=$1 action=$2 flag=$3 status
  local COMMODORES=(commodore commodore-2) FOGHORN_A_SERVICES=(foghorn foghorn-2) GATEWAY=gateway
  local PAUSED=0 STOPPED=0 GATEWAY_STOPPED='' PUB='' SID='' FAIL=0 BLOCKED=0
  printf -v "$flag" 1
  sed -n -e '/^cleanup() {/,/^}/p' -e '/^trap .* EXIT$/p' \
    -e "/^stack_ctl[^ ]* $action /{p;n;p;}" "$scenario" >"$work/restore.sh"
  : >"$work/restore.calls"
  stack_ctl() { echo "$*" >>"$work/restore.calls"; return 1; }
  delete_stream() { :; }
  # shellcheck source=/dev/null
  ( . "$work/restore.sh"; finish ) >"$work/restore.result" 2>&1
  status=$?
  [[ $status == 1 && $(grep -c "^$action " "$work/restore.calls") == 2 ]] &&
    grep -q 'FAIL=1' "$work/restore.result"
)
expect 'failed Commodore start stays failed and cleanup retries it' restore_after_fault "$here/scenarios/97-grant-use-boundaries.sh" start STOPPED
expect 'failed Foghorn unpause stays failed and cleanup retries it' restore_after_fault "$here/scenarios/97-grant-use-boundaries.sh" unpause PAUSED
expect 'failed gateway start stays failed and cleanup retries it' restore_after_fault "$here/scenarios/83-vod-rendition-retention.sh" start GATEWAY_STOPPED

control_result() (
  local result=$1 status FAIL=0 BLOCKED=0
  # shellcheck disable=SC2329
  stack_ctl() {
    case $result in
      blocked) blocked 'no Docker socket'; return 1 ;;
      failed) return 7 ;;
      ok) return 0 ;;
    esac
  }
  ( stack_ctl_or_finish stop commodore; echo continued ) >"$work/ctl.result"
  status=$?
  case $result in
    blocked) [[ $status == 2 ]] && grep -q 'FAIL=0 BLOCKED=1' "$work/ctl.result" ;;
    failed) [[ $status == 1 ]] && grep -q 'stop commodore exited with status 7' "$work/ctl.result" ;;
    ok) [[ $status == 0 && $(<"$work/ctl.result") == continued ]] ;;
  esac
)
expect 'a missing Docker socket blocks the scenario' control_result blocked
expect 'failed fault injection fails the scenario' control_result failed
expect 'successful fault injection lets the scenario continue' control_result ok

srt_publishing_requires_output_support() (
  ffmpeg() { printf '%s\n' 'Input:' '  srt' 'Output:' '  rtmp' '  srtp'; }
  if need_srt_publisher >"$work/no-srt.log"; then return 1; fi
  grep -q '^BLOCKED.*lacks SRT output support' "$work/no-srt.log" || return 1
  ffmpeg() { printf '%s\n' 'Input:' '  udp' 'Output:' '  srt'; }
  need_srt_publisher
)
expect 'SRT publishing requires SRT in the FFmpeg output protocols' srt_publishing_requires_output_support

srt_publishing_uses_capable_binary() (
  local first="$work/basic" second="$work/full build"
  mkdir -p "$first" "$second"
  printf '%s\n' '#!/bin/sh' 'echo "Output:"' 'echo rtmp' >"$first/ffmpeg"
  printf '%s\n' '#!/bin/sh' 'echo "Output:"' 'echo srt' >"$second/ffmpeg"
  chmod +x "$first/ffmpeg" "$second/ffmpeg"
  PATH="$first:$second:$PATH"
  need_srt_publisher && [[ $(command -v ffmpeg) == "$second/ffmpeg" ]] &&
    ffmpeg -hide_banner -protocols | grep -qx srt
)
expect 'SRT scenarios use the first SRT-capable FFmpeg on PATH' srt_publishing_uses_capable_binary

playback_tools() (
  local root="$work/playback" dir
  for dir in basic mixed full; do
    mkdir -p "$root/$dir"
    cat >"$root/$dir/ffmpeg" <<'STUB'
#!/bin/sh
case "$0:$2" in
  */basic/*:*|*/mixed/ffprobe:*) echo ' D hls' ;;
  *:-demuxers) echo ' D dash' ;;
  *:-protocols) printf 'Input:\n  srt\nOutput:\n' ;;
esac
STUB
    cp "$root/$dir/ffmpeg" "$root/$dir/ffprobe"
    chmod +x "$root/$dir/"*
  done
  PATH="$root/basic:$root/mixed:$root/full:$PATH"
  select_playback_tools || return 1
  [[ $(bash -c 'command -v ffprobe') == "$root/full/ffprobe" &&
     $(bash -c 'command -v ffmpeg') == "$root/full/ffmpeg" ]] || return 1
  PATH="$root/basic:$root/mixed:/usr/bin:/bin"
  ! playback_supports_dash "$root/mixed/ffprobe"
)
expect 'playback probes and decodes use a DASH and SRT capable pair in child processes' playback_tools

mist_unlisted_artifact() (
  # The packing under test is the stack's; a staging run also runs this file.
  export STACK_TARGET=stack
  # shellcheck source=scripts/stack/edge_release.sh
  . "$here/edge_release.sh"
  local tree="$work/image" list=share/mistserver/SHA256SUMS
  mkdir -p "$tree/bin" "$tree/share/mistserver" "$RELEASE_DIR"
  echo controller >"$tree/bin/MistController"
  echo checksum >"$tree/$list"
  echo other >"$tree/$list.extra"
  stack_exec() {
    local arg args=()
    shift 2 # service and tar
    for arg in "$@"; do
      # BSD tar has no --hard-dereference. This fixture has no links.
      [[ $arg == --hard-dereference ]] && continue
      args+=("${arg/\/usr\/share\/frameworks\/dist\/mistserver/$tree}")
    done
    tar "${args[@]}"
  }
  release_pack_image_mist listed.tar.gz >/dev/null || return 1
  release_pack_image_mist plain.tar.gz without-list >/dev/null || return 1
  tar -tzf "$RELEASE_DIR/listed.tar.gz" | grep -Fx "./$list" >/dev/null || return 1
  tar -tzf "$RELEASE_DIR/plain.tar.gz" >"$work/contents" || return 1
  grep -Fxq ./bin/MistController "$work/contents" &&
    grep -Fxq "./$list.extra" "$work/contents" &&
    ! grep -Fxq "./$list" "$work/contents"
)
expect 'only the legacy Mist fixture omits the package file list' mist_unlisted_artifact

mist_startup_sources() (
  local file="$work/mist-sources.json" state calls
  eval "$(sed -n '/^mist_sources_ready() {$/,/^}$/p' "$here/scenarios/73-progressive-playback.sh")"
  sleep() { :; }
  curl() {
    calls=$((calls + 1))
    if [ "$calls" -eq 1 ]; then
      printf '{"error":"%s","redirected":["clip","vod+asset"]}\n' "$state" >"$file"
    else
      printf '{"source":[{"type":"html5/video/mp4"}]}\n' >"$file"
    fi
  }
  for state in 'Stream is booting' 'Stream is initializing' 'Stream is waiting for data'; do
    calls=0
    mist_sources_ready fixture "$file" && [ "$calls" -eq 2 ] || return 1
  done
  for state in 'Stream is offline' 'Stream is shutting down' 'Access denied'; do
    calls=0
    if mist_sources_ready fixture "$file" || [ "$calls" -ne 1 ]; then return 1; fi
  done
)
expect 'Mist source discovery retries startup states but fails terminal errors immediately' mist_startup_sources

obsolete_edge_probe_reports_only_existing_files() (
  local obsolete output
  eval "$(sed -n '/^present_obsolete() {$/,/^}$/p' "$here/scenarios/110-edge-host-baseline.sh")"
  stack_exec() { shift; "$@"; }
  obsolete="$work/absent-*"
  output=$(present_obsolete edge) || return 1
  [ -z "$output" ] || return 1
  touch "$work/obsolete-file" || return 1
  obsolete="$work/obsolete-file"$'\n'"$work/absent"
  output=$(present_obsolete edge) || return 1
  [ "$output" = "$work/obsolete-file" ]
)
expect 'the edge baseline probe lists obsolete files and succeeds when they are absent' obsolete_edge_probe_reports_only_existing_files

# Production edges kept systemd-networkd-wait-online failed from their first
# boot onward; the probe asks systemd for failed boot-policy units only and an
# unreachable systemd is an error, not an empty (passing) list.
failed_boot_unit_probe_reports_failed_units() (
  local output
  eval "$(sed -n '/^failed_boot_units() {$/,/^}$/p' "$here/scenarios/110-edge-host-baseline.sh")"
  stack_exec() { shift; "$@"; }
  systemctl() {
    [ "$*" = 'list-units --state=failed --plain --no-legend --no-pager systemd-networkd-wait-online.service cloud-init-hotplugd.service' ] || return 3
    printf '%s' "$FAKE_FAILED"
    return "${FAKE_RC:-0}"
  }
  FAKE_FAILED='' output=$(failed_boot_units edge) || return 1
  [ -z "$output" ] || return 1
  FAKE_FAILED='systemd-networkd-wait-online.service loaded failed failed Wait for Network to be Configured' \
    output=$(failed_boot_units edge) || return 1
  [ "$output" = 'systemd-networkd-wait-online.service loaded failed failed Wait for Network to be Configured' ] || return 1
  ! FAKE_RC=1 failed_boot_units edge >/dev/null
)
expect 'the edge baseline probe lists failed boot-policy units and fails when systemd is unreachable' failed_boot_unit_probe_reports_failed_units

# A null-routed host answers nothing: the blackhole drops both directions off
# loopback and never rejects, which would tell the peers with an RST.
blackhole_drops_silently() (
  local rules
  netfault() { shift; printf '%s\n' "$*" >>"$work/blackhole-rules"; }
  : >"$work/blackhole-rules"
  netfault_blackhole periscope-ingest || return 1
  rules=$(cat "$work/blackhole-rules")
  grep -qF 'iptables -A FW_FAULT_IN ! -i lo -j DROP' <<<"$rules" || return 1
  grep -qF 'iptables -A FW_FAULT_OUT ! -o lo -j DROP' <<<"$rules" || return 1
  ! grep -q 'REJECT' <<<"$rules"
)
expect 'netfault_blackhole drops all non-loopback traffic both ways without a reset' blackhole_drops_silently

# A half-partitioned host keeps its stores: every allowed address is accepted
# both ways before the silent drop of everything else, and an empty address
# list is refused instead of degrading into a full blackhole.
partition_keeps_only_the_stores() (
  local script
  netfault() { shift 3; printf '%s\n' "$1" >"$work/partition-script"; shift 2; printf '%s\n' "$@" >"$work/partition-args"; }
  netfault_partition periscope-ingest 172.20.0.2 172.20.0.3 || return 1
  script=$(cat "$work/partition-script")
  [ "$(cat "$work/partition-args")" = $'172.20.0.2\n172.20.0.3' ] || return 1
  grep -qF 'iptables -A FW_FAULT_IN -s "$a" -j ACCEPT' <<<"$script" || return 1
  grep -qF 'iptables -A FW_FAULT_OUT -d "$a" -j ACCEPT' <<<"$script" || return 1
  [ "$(grep -n 'ACCEPT' <<<"$script" | head -1 | cut -d: -f1)" -lt "$(grep -n 'DROP' <<<"$script" | head -1 | cut -d: -f1)" ] || return 1
  ! grep -q 'REJECT' <<<"$script" || return 1
  ! netfault_partition periscope-ingest
)
expect 'netfault_partition accepts the stores both ways and drops the rest silently' partition_keeps_only_the_stores

# Scenario 116 finds the ledgers a replica holds and reads a ledger's holder,
# timestamps and the scraped replica identities from Prometheus text.
half_partition_reads_the_exported_job() (
  local metrics
  eval "$(sed -n '/^ledgers_held_by() {$/,/^}$/p;/^exported_holder() {$/,/^}$/p;/^exported_value() {$/,/^}$/p;/^replica_ids() {$/,/^}$/p' "$here/scenarios/116-half-partitioned-leader.sh")"
  metrics='# HELP frameworks_elected_job_holder_info x
frameworks_elected_job_holder_info{elected_job="ledger:daily_usage",holder="other"} 1
frameworks_elected_job_holder_info{elected_job="ledger:delivery_usage_5m",holder="abc123"} 1
frameworks_elected_job_holder_info{elected_job="ledger:api_usage_5m",holder="abc123"} 1
frameworks_elected_job_holder_info{elected_job="quartermaster-health-poller",holder="abc123"} 1
frameworks_elected_job_progress_timestamp_seconds{elected_job="ledger:delivery_usage_5m"} 1.7655e+09
frameworks_elected_job_progress_deadline_seconds{elected_job="ledger:delivery_usage_5m"} 900
frameworks_elected_job_replica_info{holder="def456"} 1'
  [ "$(ledgers_held_by abc123 <<<"$metrics")" = $'ledger:delivery_usage_5m\nledger:api_usage_5m' ] || return 1
  [ -z "$(ledgers_held_by abc12 <<<"$metrics")" ] || return 1
  [ "$(exported_holder ledger:delivery_usage_5m <<<"$metrics")" = abc123 ] || return 1
  [ "$(exported_holder ledger:daily_usage <<<"$metrics")" = other ] || return 1
  [ "$(exported_value frameworks_elected_job_progress_timestamp_seconds ledger:delivery_usage_5m <<<"$metrics")" = 1765500000 ] || return 1
  [ "$(exported_value frameworks_elected_job_progress_deadline_seconds ledger:delivery_usage_5m <<<"$metrics")" = 900 ] || return 1
  [ -z "$(exported_value frameworks_elected_job_progress_deadline_seconds ledger:daily_usage <<<"$metrics")" ] || return 1
  [ "$(replica_ids <<<"$metrics")" = def456 ] || return 1
  [ -z "$(exported_holder ledger:delivery_usage_5m <<<'frameworks_elected_job_replica_info{holder="x"} 1')" ]
)
expect 'scenario 116 finds the ledgers a replica holds and reads their holder, progress and replica identities' half_partition_reads_the_exported_job

# Scenario 116 accepts one reading only when it shows the cut replica as the
# tracked ledger's holder, with a heartbeat after the cut, progress recorded
# with it inside the deadline, and no scraped replica identifying as it. The
# survivor taking the ledger back, a heartbeat from before the cut, progress
# lagging the heartbeat, a stale deadline or the cut replica answering scrapes
# each refuse it.
half_partition_judges_one_reading() (
  local job=ledger:delivery_usage_5m reading
  eval "$(sed -n '/^exported_holder() {$/,/^}$/p;/^exported_value() {$/,/^}$/p;/^unobservable_progress_in() {$/,/^}$/p' "$here/scenarios/116-half-partitioned-leader.sh")"
  reading() {
    printf 'frameworks_elected_job_holder_info{elected_job="%s",holder="%s"} 1\n' "$job" "$1"
    printf 'frameworks_elected_job_heartbeat_timestamp_seconds{elected_job="%s"} %s\n' "$job" "$2"
    printf 'frameworks_elected_job_progress_timestamp_seconds{elected_job="%s"} %s\n' "$job" "$3"
    printf 'frameworks_elected_job_progress_deadline_seconds{elected_job="%s"} 900\n' "$job"
  }
  unobservable_progress_in "$(reading cut 1100 1100)" "$job" cut 1000 1200 survivor || return 1
  ! unobservable_progress_in "$(reading survivor 1100 1100)" "$job" cut 1000 1200 survivor || return 1
  ! unobservable_progress_in "$(reading cut 990 990)" "$job" cut 1000 1200 survivor || return 1
  ! unobservable_progress_in "$(reading cut 1100 1050)" "$job" cut 1000 1200 survivor || return 1
  ! unobservable_progress_in "$(reading cut 1100 1100)" "$job" cut 1000 2100 survivor || return 1
  ! unobservable_progress_in "$(reading cut 1100 1100)" "$job" cut 1000 1200 $'survivor\ncut' || return 1
  ! unobservable_progress_in "$(reading cut 1100 1100 | grep -v deadline)" "$job" cut 1000 1200 survivor
)
expect 'scenario 116 accepts only a reading that shows the cut replica unobservable but progressing' half_partition_judges_one_reading

# Scenario 116 cuts whichever replica the other exports as a ledger's holder,
# not a fixed one: the replica that rebuilds a ledger stays its holder, and it
# may be either.
half_partition_cuts_the_exported_holder() (
  local REPLICAS=(periscope-ingest periscope-ingest-2) CUT= SURVIVOR= LEDGER_JOB=
  local -A ID=([periscope-ingest]=aaa111 [periscope-ingest-2]=bbb222)
  eval "$(sed -n '/^ledgers_held_by() {$/,/^}$/p;/^pick_cut() {$/,/^}$/p' "$here/scenarios/116-half-partitioned-leader.sh")"
  metrics_of() {
    printf 'frameworks_elected_job_holder_info{elected_job="ledger:api_usage_5m",holder="%s"} 1\n' "$HOLDER"
    printf 'frameworks_elected_job_replica_info{holder="%s"} 1\n' "${ID[$1]}"
  }
  HOLDER=bbb222
  pick_cut || return 1
  [ "$CUT $SURVIVOR $LEDGER_JOB" = 'periscope-ingest-2 periscope-ingest ledger:api_usage_5m' ] || return 1
  HOLDER=aaa111
  pick_cut || return 1
  [ "$CUT $SURVIVOR" = 'periscope-ingest periscope-ingest-2' ] || return 1
  HOLDER=other
  ! pick_cut
)
expect 'scenario 116 cuts the replica the other exports as a ledger holder' half_partition_cuts_the_exported_holder

# Scenario 120 reads the poller's suppressed-round counter from Prometheus
# text, ignoring its HELP and TYPE lines and other counters with the same
# prefix, and the healthy DNS member count from a ListHealthyNodesForDNS
# answer, where proto3 JSON leaves a zero count out.
health_poller_partition_reads_counter_and_dns() (
  local metrics
  eval "$(sed -n '/^counter_value() {$/,/^}$/p;/^dns_healthy_count() /p' "$here/scenarios/120-half-partitioned-health-poller.sh")"
  metrics='# HELP quartermaster_health_poller_suppressed_rounds_total x
# TYPE quartermaster_health_poller_suppressed_rounds_total counter
quartermaster_health_poller_suppressed_rounds_total_created 1.7e+09
quartermaster_health_poller_suppressed_rounds_total 3
quartermaster_health_poller_held_verdicts_total 12'
  [ "$(counter_value quartermaster_health_poller_suppressed_rounds_total <<<"$metrics")" = 3 ] || return 1
  [ "$(counter_value quartermaster_health_poller_suppressed_rounds_total <<<'# HELP x')" = 0 ] || return 1
  [ "$(dns_healthy_count <<<'{"nodes":[{}],"totalNodes":2,"healthyNodes":2}')" = 2 ] || return 1
  [ "$(dns_healthy_count <<<'{"totalNodes":2}')" = 0 ] || return 1
  [ -z "$(dns_healthy_count <<<'Failed to dial target host')" ]
)
expect 'scenario 120 reads the suppressed-round counter and the healthy DNS member count' health_poller_partition_reads_counter_and_dns

# Scenario 115 cuts off the replica that holds the service's session lock, and
# the first replica when neither holds one.
silent_replica_targets_the_lock_holder() (
  eval "$(sed -n '/^advisory_holder() {$/,/^}$/p' "$here/scenarios/115-silent-replica.sh")"
  eval "$(sed -n '/^foghorn_service_of() {/,/^}$/p' "$here/scenarios/115-silent-replica.sh")"
  stack_ipv4() { case "$1" in quartermaster) echo 172.20.0.5 ;; quartermaster-2) echo 172.20.0.9 ;; esac; }
  pg() { printf '%s\n' "${HOLDERS:-}"; }
  HOLDERS=$'172.20.0.9'
  [ "$(advisory_holder quartermaster quartermaster quartermaster-2)" = quartermaster-2 ] || return 1
  HOLDERS=$'172.20.0.5'
  [ "$(advisory_holder quartermaster quartermaster quartermaster-2)" = quartermaster ] || return 1
  HOLDERS=''
  [ "$(advisory_holder quartermaster quartermaster quartermaster-2)" = quartermaster ] || return 1
  [ "$(foghorn_service_of foghorn-1)" = foghorn ] || return 1
  [ "$(foghorn_service_of foghorn-b-2)" = foghorn-b-2 ] || return 1
  ! foghorn_service_of '' >/dev/null
)
expect 'scenario 115 black-holes the session lock and lease holders' silent_replica_targets_the_lock_holder

# Foghorn scopes its Redis keys by its own CLUSTER_ID, which names the cell's
# control plane (central-primary) and not the media cluster its edges join
# (demo-media), so scenario 115 reads the PeerManager lease under the
# replica's configured cluster.
silent_replica_reads_the_cells_peer_lease() (
  eval "$(sed -n '/^foghorn_cluster() {/,/^}$/p;/^peer_leader() {/,/^}$/p' "$here/scenarios/115-silent-replica.sh")"
  container_of() { echo "cid-$1"; }
  docker() {
    [ "$1" = inspect ] || return 1
    case "${*: -1}" in
      cid-foghorn | cid-foghorn-2) printf 'PATH=/usr/bin\nCLUSTER_ID=central-primary\nNODE_ID=central-node-1\n' ;;
      cid-foghorn-b) printf 'CLUSTER_ID=us-primary\n' ;;
      *) return 1 ;;
    esac
  }
  stack_exec() {
    case "$1 ${*: -1}" in
      'foghorn-redis {central-primary}:leader:peer_manager') printf 'foghorn-2\r\n' ;;
      'foghorn-redis-b {us-primary}:leader:peer_manager') printf 'foghorn-b\r\n' ;;
      *) printf '\n' ;;
    esac
  }
  [ "$(peer_leader foghorn-redis foghorn)" = foghorn-2 ] || return 1
  [ "$(peer_leader foghorn-redis-b foghorn-b)" = foghorn-b ] || return 1
  ! peer_leader foghorn-redis unknown >/dev/null
)
expect 'scenario 115 reads each cell PeerManager lease under the Foghorn cluster ID' silent_replica_reads_the_cells_peer_lease

# Every internal gRPC listener serves an internal-CA leaf, so a plaintext
# grpcurl call fails against the stack.
grpcurl_verifies_the_internal_ca() (
  local plaintext
  plaintext=$(grep -rlnE --include='*.sh' -- 'grpcurl -plaintext|allow_insecure: true' "$here" "$here/../verify-two-cell-media.sh" | grep -v "^$here/test_lib.sh$")
  [ -z "$plaintext" ] || { echo "    plaintext gRPC clients:"; printf '      %s\n' $plaintext; return 1; }
)
expect 'stack grpcurl calls and CLI contexts verify the internal CA' grpcurl_verifies_the_internal_ca

# The Go drivers the stack runs (stack_verify builds such as
# stack-billing-runner, and the Go tools under scripts/stack) dial the same
# TLS listeners, so plaintext credentials fail there with "error reading
# server preface".
go_stack_drivers_verify_the_internal_ca() (
  local repo drivers plaintext
  repo=$(cd "$here/../.." && pwd)
  # Tracked files only: untracked agent and workspace checkouts inside the
  # repo carry their own, possibly older, copies of the same drivers.
  drivers=$({
    git -C "$repo" grep -lE '^//go:build .*stack_verify' -- '*.go'
    git -C "$repo" ls-files -- 'scripts/stack/*.go'
  } | sed "s|^|$repo/|" | sort -u)
  [ -n "$drivers" ] || { echo "    no stack Go drivers found"; return 1; }
  # shellcheck disable=SC2086
  plaintext=$(grep -lE 'credentials/insecure|insecure\.NewCredentials|grpc\.WithInsecure' $drivers)
  [ -z "$plaintext" ] || { echo "    plaintext gRPC dials in stack Go drivers:"; printf '      %s\n' $plaintext; return 1; }
)
expect 'stack Go drivers dial gRPC with the internal CA' go_stack_drivers_verify_the_internal_ca

# A quoted expansion glued to the next flag ("$CA"-max-time) reaches the tool
# as one argument, so grpcurl sees no address and exits before the RPC.
quoted_arguments_are_separated() (
  local glued
  glued=$(grep -rnE --include='*.sh' -- '"\$\{?[A-Za-z_][A-Za-z0-9_]*\}?"-[a-z]' "$here" "$here/../verify-two-cell-media.sh" | grep -v "^$here/test_lib.sh:")
  [ -z "$glued" ] || { echo "    expansion glued to the next flag:"; printf '      %s\n' "$glued"; return 1; }
)
expect 'stack scripts separate every quoted expansion from the following flag' quoted_arguments_are_separated

# Scenario numbers order the suite and name each scenario in reports and
# SCENARIOS filters, so two files may not share one.
scenario_numbers_are_unique() (
  local dup
  dup=$(find "$here/scenarios" -maxdepth 1 -name '[0-9]*-*.sh' -exec basename {} \; | cut -d- -f1 | sort | uniq -d)
  [ -z "$dup" ] || { echo "    scenario numbers used twice: $dup"; return 1; }
)
expect 'every stack scenario has its own number' scenario_numbers_are_unique

# Values are read by the extracted production loop and ingress_specs.
# shellcheck disable=SC2034
session_ingress_loop_preserves_input() (
  local source="$here/scenarios/56-session-validator-revocation.sh"
  local WORK="$work/session-ingresses" descriptor tenant=fixture-tenant
  local STACK_QUARTERMASTER_GRPC_ADDR=quartermaster STACK_PURSER_GRPC_ADDR=purser
  local STACK_PERISCOPE_GRPC_ADDR=periscope STACK_SIGNALMAN_GRPC_ADDR=signalman
  local STACK_BOSUN_GRPC_ADDR=bosun STACK_LOOKOUT_GRPC_ADDR=lookout
  mkdir -p "$WORK"
  descriptor="$WORK/descriptor"
  printf 'fixture-token\n' >"$WORK/revoked.jwt"
  eval "$(sed -n '/^ingress_specs() {$/,/^}$/p' "$source")"
  python3 - "$source" "$WORK/loop.sh" <<'INGRESS'
import pathlib,sys
source=pathlib.Path(sys.argv[1]).read_text()
start=source.index("while IFS='|' read -r service address method body; do")
end=source.index('done < <(ingress_specs)',start)+len('done < <(ingress_specs)')
pathlib.Path(sys.argv[2]).write_text(source[start:end])
INGRESS
  stack_exec() {
    if [ "$2" = test ]; then
      printf '%s\n' "$4" >>"$WORK/retained"
      # docker compose exec forwards stdin even for a command that ignores it.
      cat >/dev/null
    fi
  }
  must_check() { shift; "$@"; }
  ingress_rpc() { return 0; }
  rpc_error() { return 1; }
  . "$WORK/loop.sh"
  [ "$(wc -l <"$WORK/retained" | tr -d ' ')" = 6 ] || {
    printf 'expected six retained ingress descriptors, got:\n' >&2
    cat "$WORK/retained" >&2
    return 1
  }
)
expect 'all six ingress descriptors survive interactive exec stdin forwarding' session_ingress_loop_preserves_input

revocation_log_failure_is_red() (
  FAIL=0 PASS=0
  SINCE=now REFUSED_AT=later
  foghorn_calls() { printf '0\n'; return 2; }
  sed -n '/^  .*calls=$(foghorn_calls/,/^  gone()/p' "$here/scenarios/18-playback-grant-revocation.sh" |
    sed '$d' >"$work/revocation-log-check.sh"
  [ -s "$work/revocation-log-check.sh" ] || return 1
  # The fixture's own FAIL line goes to a file: on the runner's output it
  # reads as a failed check although this one passed.
  . "$work/revocation-log-check.sh" >"$work/revocation-log-check.out"
  [ "$FAIL" = 1 ] && [ "$PASS" = 0 ] &&
    grep -q 'could not read per-viewer trigger calls before the refusal' "$work/revocation-log-check.out"
)
expect "an unreadable revocation log never passes as zero Foghorn calls" revocation_log_failure_is_red

absence_requires_readable_logs() (
  LOG_SINCE=now EDGE_A_HOST=edge
  logs_since() { return 1; }
  sed -n '/^no_self_sidecar_fetch()/p' "$here/scenarios/04-recording.sh" >"$work/recording-log-check.sh"
  . "$work/recording-log-check.sh"
  ! no_self_sidecar_fetch
)
expect "a failed journal read cannot prove an event absent" absence_requires_readable_logs
absence_checks_log_content() (
  logs_since() { printf 'ordinary event\n'; }
  log_absent now 'must not happen' edge || return 1
  logs_since() { printf 'must not happen\n'; }
  ! log_absent now 'must not happen' edge || return 1
  ! log_absent now '[' edge 2>/dev/null
)
expect "log absence accepts readable logs only when the event is absent" absence_checks_log_content

ended_requires_readable_session() (
  cell=cell-a internal=internal
  sed -n '/^  ended()/p' "$here/scenarios/26-fresh-ingests.sh" >"$work/ended-check.sh"
  . "$work/ended-check.sh"
  open_generation() { return 1; }
  ! ended || return 1
  open_generation() { printf 'generation\n'; }
  ! ended || return 1
  open_generation() { :; }
  ended
)
expect "a failed session read cannot prove a fresh publisher ended" ended_requires_readable_session

# Stubs. The scenario's clock is the number of admission polls: each poll of
# the ingest sessions is one second of the stubbed publish.
sleep() { :; }
publish() {
  printf 'Sending publish command\n' >"$STACK_STATE_DIR/publish-${2:-key}.log"
  # Like ffmpeg flushing its output, the publisher takes a moment to exit on SIGTERM.
  bash -c 'trap "command sleep 0.3; exit 0" TERM; command sleep 300 & wait' >/dev/null 2>&1 &
  echo $! >>"$work/pids"
  echo $!
}
pg() {
  local db=$1 sql=$2 n pid
  case "$sql" in
  *commodore.streams*) echo "internal-1" ;;
  *foghorn.ingest_sessions*)
    printf '%s\n' "$db $sql" >>"$work/session-queries"
    n=$(($(cat "$work/polls" 2>/dev/null || echo 0) + 1))
    echo "$n" >"$work/polls"
    pid=$(tail -n 1 "$work/pids")
    # The first publisher is held while Mist retries a slow PUSH_REWRITE and
    # refused after ten seconds; the second one is admitted.
    if [ "$(wc -l <"$work/pids" | tr -d ' ')" = 1 ]; then
      [ "$n" -ge 10 ] && { kill "$pid"; wait "$pid" 2>/dev/null; }
      return 0
    fi
    echo "generation-2"
    ;;
  esac
}

# A publisher that stays connected while its push is still being decided is not
# admitted: the helper waits for the platform's admitted session, and restarts a
# publisher that is refused after its liveness window.
got=$(publish_until_admitted "$EDGE_A_RTMP" sk_test 640x360 15 60 2>/dev/null)
first=$(sed -n 1p "$work/pids")
second=$(sed -n 2p "$work/pids")
returned_second() { [ -n "$second" ] && [ "$got" = "$second" ]; }
expect "a publisher refused after 8 s is restarted and the admitted one is returned (got '$got', publishers: $first $second)" returned_second
asked_cell_a() { grep -qs "^$FOGHORN_A_DB " "$work/session-queries"; }
expect "admission is read from the publishing edge's cell" asked_cell_a
asked_active_since_start() { grep -qs "projection_state='active'" "$work/session-queries" && grep -qs "started_at >= to_timestamp(" "$work/session-queries"; }
expect "only an active session opened by this publish counts" asked_active_since_start

# A publisher that never gets admitted within the timeout is reported as such.
stop_publishers
rm -f "$work/pids" "$work/polls" "$work/session-queries"
previous_case_publisher_stopped() {
  local _attempt
  for _attempt in {1..100}; do
    kill -0 "$second" 2>/dev/null || return 0
    command sleep 0.01
  done
  kill "$second" 2>/dev/null || true
  return 1
}
expect 'resetting a fixture releases its admitted publisher and inherited admission lock' previous_case_publisher_stopped
pg() {
  case "$2" in
  *commodore.streams*) echo "internal-1" ;;
  esac
}
never_admitted() { ! publish_until_admitted "$EDGE_B_RTMP" sk_test 640x360 15 60 2 >/dev/null 2>&1; }
expect "a publisher never admitted is a failure, not a live PID" never_admitted
publishers_stopped() {
  local pid
  while read -r pid; do kill -0 "$pid" 2>/dev/null && return 1; done <"$work/pids"
  return 0
}
expect "unadmitted publishers are stopped" publishers_stopped

placement_retries_refused_setup() (
  trap - EXIT
  stop_publishers
rm -f "$work/pids" "$work/polls" "$work/session-queries"
  PASS=0 FAIL=0 BLOCKED=0
  export STACK_PLACEMENT_SECONDS=2
  need() { return 0; }
  log() { :; }
  create_stream() { printf '%s\n' '{"id":"stream-1","playbackId":"playback-1","streamKey":"sk_fixture"}'; }
  delete_stream() { :; }
  pg() {
    case "$2" in
    *commodore.streams*) echo "internal-1" ;;
    *foghorn.ingest_sessions*)
      [ -e "$work/pids" ] || return 0
      if [ "$(wc -l <"$work/pids" | tr -d ' ')" = 1 ]; then
        kill "$(tail -n 1 "$work/pids")" 2>/dev/null || true
      else
        echo "generation-2"
      fi
      ;;
    esac
  }
  media_at() { [ "$(wc -l <"$work/pids" | tr -d ' ')" -gt 1 ]; }
  play_status() { if media_at; then echo 307; else echo 404; fi; }
  curl() { printf '%s\n' '{"primary":{"rtmpUrl":"rtmp://edge/live"}} 200'; }
  eventually() {
    local what=$2
    shift 2
    "$@" || fail "$what"
  }
  # Keep the real scenario body and admission helper; stub only its network
  # dependencies and omit the library bootstrap that would replace the stubs.
  sed '\|^\. .*../lib\.sh"$|d' "$here/scenarios/01-placement.sh" >"$work/placement-scenario.sh"
  . "$work/placement-scenario.sh"
) >"$work/placement.log" 2>&1
placement_setup_is_measured() {
  if placement_retries_refused_setup && grep -qs '^PASS .*viewer resolve via' "$work/placement.log"; then
    return 0
  fi
  tail -15 "$work/placement.log" >&2
  return 1
}
expect "placement measures a live session after its first setup publisher is refused" placement_setup_is_measured

recording_setup_case() (
  local mode=$1 outer_pids="$work/pids"
  work="$work/recording-$mode"
  mkdir -p "$work"
  trap - EXIT
  PUB=""
  log() { :; }
  # Advance only the fixture's admission clock; no live publishers or real
  # network calls are needed to exercise the scenario's readiness boundary.
  date() {
    local now=$(($(cat "$work/clock" 2>/dev/null || echo 0) + 10))
    echo "$now" >"$work/clock"
    echo "$now"
  }
  create_stream() {
    local n=$(($(cat "$work/streams" 2>/dev/null || echo 0) + 1))
    echo "$n" >"$work/streams"
    printf '{"streamKey":"key-%s"}\n' "$n"
  }
  internal_name_of_key() { echo "$1"; }
  publish() {
    local key=$2 n=$(($(cat "$work/attempts-$2" 2>/dev/null || echo 0) + 1))
    echo "$n" >"$work/attempts-$key"
    echo "$key" >"$work/current-key"
    command sleep 300 >/dev/null 2>&1 &
    echo $! >>"$work/pids"
    echo $! >>"$outer_pids"
    echo $!
  }
  admitted_generation() {
    local key=$(cat "$work/current-key") pid=$(tail -1 "$work/pids")
    if [ "$(cat "$work/attempts-$key")" = 1 ] || { [ "$mode" = persistent ] && [ "$key" = key-2 ]; }; then
      kill "$pid" 2>/dev/null || true
    else
      echo "generation-$key"
    fi
  }
  sed -n '/^STALLS=4$/,/^stall_dvrs()/p' "$here/scenarios/04-recording.sh" |
    sed '$d' >"$work/setup.sh"
  . "$work/setup.sh"
  echo setup-completed
) >"$work/recording-$1.log" 2>&1
recording_setup_recovers_transient_refusal() {
  recording_setup_case transient || return 1
  grep -qs setup-completed "$work/recording-transient.log" &&
    [ "$(cat "$work/recording-transient/attempts-key-1")" -gt 1 ] &&
    [ "$(cat "$work/recording-transient/streams")" = 4 ]
}
recording_setup_refusal_cleans_prior_publishers() {
  recording_setup_case persistent && return 1
  ! grep -qs setup-completed "$work/recording-persistent.log" || return 1
  local pid state attempt
  while read -r pid; do
    for attempt in {1..100}; do
      state=$(ps -o stat= -p "$pid" 2>/dev/null || true)
      [ -z "$state" ] || [[ "$state" = Z* ]] && break
      command sleep 0.01
    done
    [ -z "$state" ] || [[ "$state" = Z* ]] || return 1
  done <"$work/recording-persistent/pids"
}
expect 'recording setup waits for admitted publishers after transient refusal' recording_setup_recovers_transient_refusal
expect 'recording setup fails persistent refusal and releases earlier publishers' recording_setup_refusal_cleans_prior_publishers

# A deployed target keeps what a run leaves behind, so the run deletes its own
# objects at exit: every stream its ledger created, and every stream, VOD and
# clip of the tenant named as a scenario's ("stack-" streams, "stack " assets),
# which also recovers what a killed earlier run left. Nothing else is touched.
(
  export STACK_STATE_DIR="$work/cleanup"
  mkdir -p "$STACK_STATE_DIR"
  printf '%s\n' '{"t":1,"scenario":"04-recording","kind":"created","id":"ledger-stream","stream_uuid":"u1"}' \
    '{"t":2,"scenario":"05-clip","kind":"created","id":"gone-stream","stream_uuid":"u2"}' \
    '{"t":3,"scenario":"05-clip","kind":"deleted","id":"gone-stream"}' >"$STACK_STATE_DIR/sweep-ledger.jsonl"
  gql() {
    case "$1" in
    *streamsConnection*)
      echo '{"data":{"streamsConnection":{"nodes":[{"id":"stale-stream","name":"stack-recording-1"},{"id":"user-stream","name":"my show"}],"pageInfo":{"hasNextPage":false}}}}'
      ;;
    *storageArtifactsConnection*)
      # A storage artifact's id is not the asset's relay id; deletes take VodAsset:/Clip:<hash>.
      echo '{"data":{"storageArtifactsConnection":{"nodes":[{"kind":"VOD","id":"a1","hash":"vodhash","title":"stack cross-cell vod"},{"kind":"CLIP","id":"a2","hash":"cliphash","title":"stack clip a"},{"kind":"VOD","id":"a3","hash":"userhash","title":"stacking chairs"},{"kind":"DVR","id":"a4","hash":"dvrhash","title":"stack-recording-1"}],"hasNextPage":false}}}'
      ;;
    *deleteStream*) echo "deleteStream $(jq -r .id <<<"$2")" >>"$work/cleanup-calls"; echo '{"data":{"deleteStream":{"__typename":"DeleteSuccess"}}}' ;;
    *deleteVodAsset*) echo "deleteVodAsset $(jq -r .id <<<"$2")" >>"$work/cleanup-calls"; echo '{"data":{"deleteVodAsset":{"__typename":"DeleteSuccess"}}}' ;;
    *deleteClip*) echo "deleteClip $(jq -r .id <<<"$2")" >>"$work/cleanup-calls"; echo '{"data":{"deleteClip":{"__typename":"DeleteSuccess"}}}' ;;
    esac
  }
  cleanup_run_objects >"$work/cleanup.log" 2>&1
) || true
deleted_exactly_the_runs_objects() {
  [ "$(sort "$work/cleanup-calls" 2>/dev/null | tr '\n' ' ')" = "deleteClip $(printf 'Clip:cliphash' | base64) deleteStream ledger-stream deleteStream stale-stream deleteVodAsset $(printf 'VodAsset:vodhash' | base64) " ] ||
    { cat "$work/cleanup-calls" "$work/cleanup.log" >&2 2>/dev/null; return 1; }
}
expect "run cleanup deletes the ledger's and stack-named streams, VODs and clips, and nothing else" deleted_exactly_the_runs_objects

refusal_history_probe() (
  local admitted=$1 after_poll=${2:-8}
  echo 0 >"$work/refusal-polls"
  pg() {
    local n=$(($(cat "$work/refusal-polls") + 1))
    echo "$n" >"$work/refusal-polls"
    # Once admitted, its history remains after the 60-second publisher ends.
    if [ "$admitted" = yes ] && [ "$n" -ge "$after_poll" ]; then echo 1; else echo 0; fi
  }
  publish_refused "$FOGHORN_A_DB" internal-1 "$EDGE_A_RTMP" key
)
refusal_rejects_admitted() { ! refusal_history_probe yes; }
expect 'historically admitted publisher is never called refused' refusal_rejects_admitted
refusal_rejects_late_admission() { ! refusal_history_probe yes 31; }
expect 'refusal probe observes admissions at the end of the 35-second admission budget' refusal_rejects_late_admission
expect 'refusal probe accepts a negotiated publisher that creates no admission history' refusal_history_probe no
refusal_rejects_unreachable_edge() (
  publish() { command sleep 300 >/dev/null 2>&1 & echo $! >>"$work/pids"; echo $!; printf 'Connection refused\n' >"$STACK_STATE_DIR/publish-key.log"; }
  ! refusal_history_probe no
)
expect 'refusal probe rejects an attempt that never negotiated with the edge' refusal_rejects_unreachable_edge

refusal_backend_probe() (
  local evidence=$1
  publish() {
    printf '%s\n' "$evidence" >"$STACK_STATE_DIR/publish-key.log"
    command sleep 300 >/dev/null 2>&1 &
    echo $! >>"$work/pids"
    echo $!
  }
  refusal_history_probe no
)
expect 'refusal probe recognizes the librtmp outbound publish command' refusal_backend_probe 'Invoking publish'
refusal_rejects_fc_publish_only() { ! refusal_backend_probe 'Invoking FCPublish'; }
expect 'FCPublish negotiation alone does not prove the publish command was sent' refusal_rejects_fc_publish_only
refusal_rejects_publish_response_only() { ! refusal_backend_probe 'NetStream.Publish.Start'; }
expect 'a publish status response alone does not prove the publish command was sent' refusal_rejects_publish_response_only

# The refused probe was admitted after all: its session stays open a while
# after its publisher exits, and the next publish must not meet either.
refusal_leaves_nothing_open() (
  local mode=$1 n
  echo 0 >"$work/closing-polls"
  rm -f "$work/pids"
  pg() {
    case "$2" in
    *"COUNT(*)"*) [ "$mode" = unreadable ] && [ -s "$work/pids" ] && return 1
      [ -s "$work/pids" ] && echo 1 || echo 0 ;;
    *"ended_at IS NULL"*)
      n=$(($(cat "$work/closing-polls") + 1))
      echo "$n" >"$work/closing-polls"
      if [ "$n" -lt 3 ]; then echo open-session; fi
      ;;
    esac
  }
  ! publish_refused "$FOGHORN_A_DB" internal-1 "$EDGE_A_RTMP" key || return 1
  kill -0 "$(tail -n 1 "$work/pids")" 2>/dev/null && return 1
  [ "$mode" = unreadable ] || [ "$(cat "$work/closing-polls")" -ge 3 ]
)
expect 'an admitted refusal probe is gone, and its session closed, before the check returns' refusal_leaves_nothing_open admitted
expect 'an unreadable session history also stops the refusal probe' refusal_leaves_nothing_open unreadable

# A session opened just before this publish is not its admission.
older_session_is_not_the_admission() (
  rm -f "$work/pids" "$work/polls"
  pg() {
    case "$2" in
    *commodore.streams*) echo internal-1 ;;
    *foghorn.ingest_sessions*)
      echo older-session
      [ ! -s "$work/pids" ] || [ "$(wc -l <"$work/pids" | tr -d ' ')" -lt 2 ] || echo new-session
      ;;
    esac
  }
  got=$(publish_until_admitted "$EDGE_A_RTMP" sk_test 640x360 15 60 20 2>/dev/null) || return 1
  [ "$got" = "$(sed -n 2p "$work/pids")" ]
)
expect 'a session that was open before the publish is never taken for its admission' older_session_is_not_the_admission
# An earlier publisher's session can also turn active only after this publish.
pending_session_is_not_the_admission() (
  rm -f "$work/pids"
  pg() {
    case "$2" in
    *commodore.streams*) echo internal-1 ;;
    *"projection_state='active'"*)
      [ -s "$work/pids" ] || return 0
      echo pending-session
      [ "$(wc -l <"$work/pids" | tr -d ' ')" -lt 2 ] || echo new-session
      ;;
    *foghorn.ingest_sessions*) echo pending-session ;;
    esac
  }
  got=$(publish_until_admitted "$EDGE_A_RTMP" sk_test 640x360 15 60 20 2>/dev/null) || return 1
  [ "$got" = "$(sed -n 2p "$work/pids")" ]
)
expect 'an earlier session admitted after the publish is never taken for its admission' pending_session_is_not_the_admission
unreadable_sessions_fail_before_publishing() (
  rm -f "$work/pids"
  pg() { case "$2" in *commodore.streams*) echo internal-1 ;; *) return 1 ;; esac; }
  ! publish_until_admitted "$EDGE_A_RTMP" sk_test 640x360 15 60 5 >/dev/null 2>&1 && [ ! -e "$work/pids" ]
)
expect 'unreadable sessions fail before anything is published' unreadable_sessions_fail_before_publishing

operator_calls_refresh_auth() (
  # Read by the scenario function loaded through eval below.
  # shellcheck disable=SC2034
  local logins=0 operator_jwt="" CLI="$work/operator-cli"
  printf '#!/bin/sh\nprintf "%%s\\n" "$FW_USER_TOKEN"\n' >"$CLI"
  chmod +x "$CLI"
  # The evaluated cli_json reads operator_jwt.
  # shellcheck disable=SC2034
  operator_login() { logins=$((logins+1)); operator_jwt="fresh-$logins"; }
  eval "$(sed -n '/^cli_json() {$/,/^}$/p' "$here/scenarios/46-operator-grant-trial.sh")"
  cli_json admin >"$work/operator-call-1"
  cli_json admin >"$work/operator-call-2"
  [ "$(cat "$work/operator-call-1")" = fresh-1 ] && [ "$(cat "$work/operator-call-2")" = fresh-2 ]
)
expect 'every operator CLI invocation refreshes its JWT' operator_calls_refresh_auth
cleanup_failure_is_red() (
  cleanup() { return 1; }
  eval "$(sed -n '/^on_exit() {$/,/^}$/p' "$here/scenarios/46-operator-grant-trial.sh")"
  trap on_exit EXIT
  exit 0
)
if cleanup_failure_is_red; then printf 'FAIL cleanup failure exited green\n'; failures=$((failures+1)); else printf 'ok cleanup failure is red\n'; fi

# Use scenario 46's actual predicate: a route 404 must never count as revocation,
# while the signed inactive-object response intentionally hides the view key.
trial_playback_probe() (
  local probe_code=$1 probe_body=$2
  # Read by playback_denied loaded through eval below.
  # shellcheck disable=SC2034
  tenant=tenant-fixture id=stream-fixture pb=playback-fixture internal=internal-fixture
  curl() { printf '%s\n%s' "$probe_body" "$probe_code"; }
  pg() { echo 1; }
  eval "$(sed -n '/^playback_denied() {$/,/^}$/p' "$here/scenarios/46-operator-grant-trial.sh")"
  playback_denied
)
trial_rejects_route_404() { ! trial_playback_probe 404 '404 page not found'; }
trial_rejects_offline() { ! trial_playback_probe 404 '{"code":"STREAM_OFFLINE"}'; }
trial_accepts_signed_denial() { trial_playback_probe 404 '{"code":"VIEW_KEY_NOT_FOUND"}'; }
expect 'trial playback refusal rejects an unknown-route 404' trial_rejects_route_404
expect 'trial playback refusal rejects an offline publisher' trial_rejects_offline
expect 'trial playback refusal accepts a signed inactive-object response for an existing stream' trial_accepts_signed_denial

# The billing refusal after the trial expires is only told apart from an
# offline stream while the trial's publisher is still live.
trial_publisher_outlasts_its_refusal_check() (
  scenario="$here/scenarios/46-operator-grant-trial.sh"
  eval "$(grep -E '^[A-Z_]+_S=' "$scenario")"
  lifetime=$(sed -n 's/^pid=$(publish_until_admitted "$EDGE_A_RTMP" "$key" 320x240 10 \([^ ]*\) 60) .*/\1/p' "$scenario")
  eval "lifetime=$lifetime"
  # Playback, expiry and refusal each wait up to their bound after admission,
  # which publish_until_admitted reports within 30 s of starting the publisher.
  [ "$lifetime" -gt $((30 + MEDIA_BOUND_S + EXPIRY_BOUND_S + BILLING_REFUSAL_BOUND_S)) ] ||
    { echo "    the trial publisher lives ${lifetime}s" >&2; return 1; }
)
expect 'the trial publisher outlasts expiry and the billing refusal check' trial_publisher_outlasts_its_refusal_check
revocation_clock_precedes_auxiliary_calls() {
  python3 - "$here/scenarios/46-operator-grant-trial.sh" <<'CLOCK'
import sys
source=open(sys.argv[1]).read()
mutation=source.index('cli_json admin users deactivate')
capture=source.find('revocation_started_ms=$(monotonic_ms)',mutation)
login=source.index('code=$(user_login)',mutation)
assert mutation < capture < login, 'revocation clock must be captured before auxiliary login/token checks'
CLOCK
}
expect 'session deadline begins immediately after the revocation response' revocation_clock_precedes_auxiliary_calls
late_success() { command sleep 1.2; return 0; }
late_success_is_refused() { ! (within_bound_since "$(monotonic_ms)" 1 'late success' late_success) >"$work/late-success.log"; }
expect 'bounded wait refuses a late successful response' late_success_is_refused
expired_start_is_refused() (
  started=$(monotonic_ms) || return 1
  command sleep 1.1
  ! within_bound_since "$started" 1 'already late at helper entry' true >"$work/late-start.log"
)
expect 'deadline includes work before the polling helper starts' expired_start_is_refused
immediate_success_is_accepted() { within_bound_since "$(monotonic_ms)" 1 'immediate success' true >"$work/immediate-success.log"; }
expect 'bounded wait accepts an immediate success' immediate_success_is_accepted

revocation_publishers_outlive_observation() {
  python3 - "$here/scenarios/46-operator-grant-trial.sh" <<'PUBLISH'
import re,sys
source=open(sys.argv[1]).read()
constants={key:int(value) for key,value in re.findall(r'^(\w+)=(\d+)$',source,re.M)}
required=sum(constants[key] for key in ['MEDIA_BOUND_S','INGEST_STOP_BOUND_S','READMISSION_BOUND_S'])
calls=re.findall(r'publish_until_admitted[^\n]+?320x240 10 ([^ ]+) ',source[source.index('api_admitted()'):])
assert len(calls)==2, 'must exercise both live revocations'
for value in calls:
    duration=constants[value.strip('"${}') ] if '$' in value else int(value)
    assert duration>required, f'publisher ends naturally inside revocation observation: {duration}s <= {required}s'
PUBLISH
}
expect 'revocation publishers cannot finish naturally during the assertion window' revocation_publishers_outlive_observation

expired_publisher_does_not_prove_termination() {
  publisher_stopped_before_deadline 0 true
  [ "$?" = 2 ]
}
expect 'a naturally expired publisher cannot prove termination' expired_publisher_does_not_prove_termination

managed_access_cleanup_restores_the_snapshot() (
  trap - EXIT
  export FIXTURES=0 BILLING_FIXTURE=0 ACCESS_FIXTURES=1 SOURCE_PID=""
  export TENANT=fixture-tenant CELL_A_CLUSTER=cell-a CELL_B_CLUSTER=cell-b WORK="$work/access-cleanup"
  mkdir -p "$WORK"
  printf 'original-source-and-expiry\n' >"$WORK/access-cell-a.before"
  : >"$WORK/access-cell-b.before"
  printf 'changed-by-fixture\n' >"$WORK/current-cell-a"
  printf 'new-fixture-row\n' >"$WORK/current-cell-b"
  restore_cluster_access_fixture() {
    local cluster=$2 snapshot=$3
    if [ -s "$snapshot" ]; then cp "$snapshot" "$WORK/current-$cluster"; else rm "$WORK/current-$cluster"; fi
  }
  eval "$(sed -n '/^cleanup() {$/,/^}$/p' "$here/scenarios/48-direct-replica-reopen.sh")"
  cleanup
  [ "$(cat "$WORK/current-cell-a")" = original-source-and-expiry ] && [ ! -e "$WORK/current-cell-b" ]
)
expect 'managed playback cleanup restores the prior access row and removes only its new fixture' managed_access_cleanup_restores_the_snapshot

# A failed command leaves its captured output empty. jq 1.6, which the runner
# image installs, exits 0 under -e on empty input, so an empty capture must
# never satisfy a filter, however permissive.
json_has_refuses_empty_input() { ! json_has '' '(.items // []) | length == 0' && ! json_has $'\n ' 'true'; }
expect 'json_has never matches empty output' json_has_refuses_empty_input
json_has_matches_json() { json_has '{"items":[]}' '(.items // []) | length == 0' && ! json_has '{"items":[1]}' '.items | length == 0'; }
expect 'json_has still decides real JSON' json_has_matches_json

bound_playback_grant_evidence() (
  IN=fixture START=now SERVING=edge
  logs_since() {
    printf '%s\n' '{"msg":"Playback grant applied","internal_name":"live+fixture_fw1p_10000000000040008000000000000002","time":"now"}'
  }
  eval "$(sed -n '/^grant_applied() {/p' "$here/scenarios/17-playback-grants.sh")"
  grant_applied
)
expect 'playback grant evidence accepts the served publisher generation' bound_playback_grant_evidence

runtime_log_evidence_is_exact() (
  local runtime rows
  logs_since() {
    printf '{"msg":"Playback grant applied","internal_name":"%s","tenant_authority_version":2,"object_authority_version":7}\n' "$runtime"
  }
  for runtime in fixture live+fixture pull+fixture \
    live+fixture_fw1p_10000000000040008000000000000002 \
    live+fixture_fw1r_10000000000040008000000000000003; do
    rows=$(log_runtime_json now fixture '.internal_name' edge) || return 1
    [ "$rows" = "$runtime" ] || return 1
    rows=$(log_runtime_json now fixture '"\(.tenant_authority_version)/\(.object_authority_version)"' edge) || return 1
    [ "$rows" = 2/7 ] || return 1
  done
  for runtime in live+fixture-other \
    live+other_fw1p_10000000000040008000000000000002 \
    live+fixture_fw1p_10000000000040008000000000000002_extra \
    live+fixture_fw1p_00000000000000000000000000000000 \
    live+fixture_fw1p_10000000-0000-4000-8000-000000000002 \
    live+fixture_fw1p_A0000000000040008000000000000002 \
    live+fixture_fw1z_10000000000040008000000000000002; do
    rows=$(log_runtime_json now fixture '.internal_name' edge) || return 1
    [ -z "$rows" ] || return 1
  done
)
expect 'runtime log evidence accepts canonical bindings and rejects other streams or malformed names' runtime_log_evidence_is_exact

runtime_log_failure_discards_partial_evidence() (
  local rows
  logs_since() {
    printf '%s\n' '{"msg":"Playback grant applied","internal_name":"live+fixture"}'
    return 1
  }
  if rows=$(log_runtime_json now fixture '.internal_name' edge); then return 1; fi
  [ -z "$rows" ]
)
expect 'a failed runtime-log read cannot prove a grant even after partial output' runtime_log_failure_discards_partial_evidence

restart_counts_requests_not_applications() (
  INS=(fixture) RESTART_TS=now STACK_EDGE_A_SERVICE=edge
  local fixture_requests=${1:-1} unreadable=${2:-0}
  logs_since() {
    local i
    for i in 1 2; do
      printf '%s\n' '{"msg":"Playback grant applied","internal_name":"live+fixture","tenant_authority_version":2,"object_authority_version":7}'
    done
    for ((i=1; i<=fixture_requests; i++)); do
      printf '{"msg":"Playback grant requested","internal_name":"live+fixture","request_id":"request-%s"}\n' "$i"
    done
    [ "$unreadable" = 0 ]
  }
  eval "$(sed -n '/^grant_fetches() {$/,/^}$/p' "$here/scenarios/19-helmsman-restart-grants.sh")"
  python3 - "$here/scenarios/19-helmsman-restart-grants.sh" "$work/restart-fetch-check.sh" <<'RESTART'
import pathlib,sys
source=pathlib.Path(sys.argv[1]).read_text()
start=source.rindex('for in in "${INS[@]}"; do')
end=source.index('\nforwarded=',start)
pathlib.Path(sys.argv[2]).write_text(source[start:end])
RESTART
  PASS=0 FAIL=0
  . "$work/restart-fetch-check.sh" >/dev/null
  if [ "$fixture_requests" = 1 ] && [ "$unreadable" = 0 ]; then
    [ "$PASS" = 1 ] && [ "$FAIL" = 0 ]
  else
    [ "$PASS" = 0 ] && [ "$FAIL" = 1 ]
  fi
)
expect 'restart measures one request even when its grant is applied twice' restart_counts_requests_not_applications
expect 'restart rejects two requests for one stream' restart_counts_requests_not_applications 2
expect 'restart refuses unreadable request evidence' restart_counts_requests_not_applications 1 1

tenant_refusal_requires_unclaimed_unchanged_lease() (
  . "$here/tenant-lifecycle.sh"
  local tenant=fixture uuid=stream internal=logical
  local FOGHORN_A_DB=cell-a FOGHORN_B_DB=cell-b
  local fixture_lease="|7" history=0 unavailable=0
  pg() {
    [ "$unavailable" = 0 ] || return 1
    if [ "$1" = commodore ]; then printf '%s\n' "$fixture_lease"; else printf '%s\n' "$history"; fi
  }
  tenant_refusal_clean 7 || return 1
  fixture_lease='held|7'
  ! tenant_refusal_clean 7 || return 1
  fixture_lease='|8'
  ! tenant_refusal_clean 7 || return 1
  fixture_lease='|7' history=1
  ! tenant_refusal_clean 7 || return 1
  history=0 unavailable=1
  ! tenant_refusal_clean 7
)
expect 'wrong private-ingest target cannot claim ownership, advance epoch or create a session' tenant_refusal_requires_unclaimed_unchanged_lease

tenant_admission_counter_requires_readable_evidence() (
  . "$here/tenant-lifecycle.sh"
  local unavailable=0 empty=0
  docker() {
    [ "$unavailable" = 0 ] || return 1
    [ "$empty" = 0 ] || return 0
    printf '%s\n' 'helmsman_control_stream_connected 1'
    printf '%s\n' 'helmsman_mist_webhook_requests_total{status="received",trigger_type="PUSH_REWRITE"} 2'
    printf '%s\n' 'helmsman_mist_webhook_requests_total{status="success",trigger_type="PUSH_REWRITE"} 2'
    printf '%s\n' 'helmsman_mist_webhook_requests_total{status="received",trigger_type="STREAM_END"} 9'
  }
  [ "$(tenant_admission_count edge)" = 2 ] || return 1
  empty=1
  ! tenant_admission_count edge || return 1
  empty=0
  unavailable=1
  ! tenant_admission_count edge
)
expect 'first private publish counts received admissions and rejects unreadable metrics' tenant_admission_counter_requires_readable_evidence

tenant_flow_rejects_a_second_admission() (
  . "$here/tenant-lifecycle.sh"
  local fixture_extra=${1:-0} tenant=fixture run=fixture since=now streams=() publisher=""
  local FOGHORN_A_URLS=http://cell-a FOGHORN_B_URLS=http://cell-b
  local calls="$work/private-admission-calls" starts="$work/private-publish-starts"
  printf '0\n' >"$calls"
  : >"$starts"
  refresh_tenant_session() { return 0; }
  create_stream() { printf '%s\n' '{"id":"stream","streamId":"uuid","playbackId":"playback","streamKey":"fixture-key"}'; }
  internal_name_of() { printf 'logical\n'; }
  set_placement() { return 0; }
  policy_effective() { return 0; }
  preview_ready() { return 0; }
  pg() { printf '7\n'; }
  tenant_start_publisher() { printf '%s\n' "$2" >>"$starts"; publisher=fixture; }
  tenant_policy_refused() { return 0; }
  tenant_refusal_clean() { return 0; }
  tenant_admission_count() {
    local read_count
    read_count=$(cat "$calls")
    printf '%s\n' "$((read_count + 1))" >"$calls"
    printf '%s\n' "$((read_count * (1 + fixture_extra)))"
  }
  kill() { return 0; }
  eventually() { shift 2; "$@"; }
  stream_active() { return 0; }
  private_media_at() { return 0; }
  stream_ended() { return 0; }
  PASS=0 FAIL=0
  stream_flow TENANT_PRIVATE private-edge cell-a private-node private-cluster rtmp http://cell-a admission public-edge >/dev/null || return 1
  [ "$FAIL" = "$fixture_extra" ] && [ "$(cat "$starts")" = $'public-edge\nprivate-edge' ]
)
expect 'the private flow makes one denied and one correct connection' tenant_flow_rejects_a_second_admission
expect 'a second admission on the correct connection fails the private flow' tenant_flow_rejects_a_second_admission 1

capacity_health_uses_service_auth() (
  local STACK_API_TOKEN=tenant-credential SERVICE_TOKEN=service-for-health
  local node_body='{"nodeId":"edge-capacity"}' FOGHORN_INTERNAL_GRPC_PORT=18019
  local fixture_bin="$work/capacity-rpc-bin"
  mkdir -p "$fixture_bin"
  cat >"$fixture_bin/grpcurl" <<'GRPC'
#!/usr/bin/env bash
for arg in "$@"; do
  if [ "$arg" = 'authorization: Bearer service-for-health' ]; then
    printf '{"isHealthy":true}\n'
    exit 0
  fi
done
echo 'Unauthenticated: internal listener requires service credentials' >&2
exit 16
GRPC
  chmod +x "$fixture_bin/grpcurl"
  export PATH="$fixture_bin:$PATH"
  stack_exec() { shift; "$@"; }
  eval "$(sed -n '/^rpc() {$/,/^}$/p' "$here/scenarios/70-node-capacity.sh")"
  eval "$(sed -n '/^node_health()/p' "$here/scenarios/70-node-capacity.sh")"
  node_health | jq -e '.isHealthy' >/dev/null
)
expect 'capacity health probe authenticates to the internal Foghorn listener' capacity_health_uses_service_auth

rotation_degradation_is_scoped() (
  eval "$(sed -n '/^no_upload_degradation() {$/,/^}$/p' "$here/scenarios/79-rotated-upload.sh")"
  logs_since() { printf '%s\n' '{"msg":"Processing work admitted by memory","artifact_hash":"this-upload"}' '{"msg":"Stream transcode degraded to local processing","stream":"processing+another-upload"}'; }
  no_upload_degradation this-upload now || return 1
  logs_since() { printf '%s\n' '{"msg":"Processing work admitted by memory","artifact_hash":"this-upload"}' '{"msg":"Stream transcode degraded to local processing","stream":"processing+this-upload"}'; }
  ! no_upload_degradation this-upload now || return 1
  logs_since() { return 1; }
  ! no_upload_degradation this-upload now
)
expect 'rotation checks ignore other uploads and fail on unreadable degradation logs' rotation_degradation_is_scoped

ladder_downgrade_uses_tier_model() (
  local STACK_REPO="$work/tier-model" tenant=fixture-tenant
  mkdir -p "$STACK_REPO/bin"
  cat >"$STACK_REPO/bin/cli" <<'TIERCLI'
#!/usr/bin/env bash
case "$*" in
*'--billing-model'*) exit 1 ;;
*'--tier free '*'--review '*'--quoted-at quoted'*) touch "$0.confirmed" ;;
*) printf '{"fingerprint":"%064d","quoted_at":"quoted"}\n' 0 ;;
esac
TIERCLI
  chmod +x "$STACK_REPO/bin/cli"
  [ ! -f "$here/billing.sh" ] || . "$here/billing.sh"
  operator_cli() { "$STACK_REPO/bin/cli" "$@"; }
  eval "$(sed -n '/^set_tier() /p' "$here/scenarios/67-transcode-ladder-downgrade.sh")"
  set_tier free && [ -e "$STACK_REPO/bin/cli.confirmed" ]
)
expect 'ladder downgrade confirms its plan change and leaves the billing model to the tier' ladder_downgrade_uses_tier_model

original_attachment_uses_runner_tools() (
  local STACK_STATE_DIR="$work/attachment"
  mkdir -p "$STACK_STATE_DIR"
  printf 'Content-Disposition: attachment; filename="phone.mov"\r\n' >"$STACK_STATE_DIR/original-headers"
  rg() { return 127; }
  check() { shift; "$@"; }
  eval "$(sed -n '/check .*original is an attachment/p' "$here/scenarios/68-vod-original-retention.sh")"
)
expect 'original attachment check works with the runner toolchain' original_attachment_uses_runner_tools

# Scenario 02 after its CPU fallback: the publisher's buffer on edge-node-1 lists
# the masked 480 source and both renditions; a cell-B replica, whose list reached
# Periscope last, lists only the renditions viewers see.
ladder_heights_read_the_origin() (
  local FOGHORN_A_DB=foghorn FOGHORN_B_DB=foghorn_b STACK_TENANT_ID=tenant
  pg() {
    case "$1|$2" in
      commodore\|*"FROM commodore.streams"*) echo internal ;;
      foghorn\|*"FROM foghorn.ingest_sessions"*"ended_at IS NULL"*) echo edge-node-1 ;;
    esac
  }
  ch() {
    local renditions='"r360":{"type":"video","codec":"H264","width":640,"height":360},"r480":{"type":"video","codec":"H264","width":854,"height":480}'
    case "$1" in
      *"node_id = 'edge-node-1'"*) echo "{$renditions,\"src\":{\"type\":\"video\",\"codec\":\"H264\",\"width\":854,\"height\":480}}" ;;
      *) echo "{$renditions}" ;;
    esac
  }
  [ "$(video_heights 60000000-0000-4000-8000-0000000000a1 | tr '\n' ' ')" = "360 480 480 " ]
)
expect 'ladder heights read the publisher buffer, not a newer cell-B replica list' ladder_heights_read_the_origin

# Scenario 39 (scenario 04 at an 1800 s window) on 2026-11-25: the reclaim sweep
# had moved the second chapter on to RECLAIMED, a playable chapter, when the hole
# check read the chapters.
chapter_hole_check_accepts_reclaimed() (
  local PUSH=1890
  local C='[{"chapterId":"9c4c06cf","state":"FROZEN","startMs":0,"endMs":1801666},{"chapterId":"d44668ce","state":"RECLAIMED","startMs":1801666,"endMs":1890010}]'
  check() { shift; "$@"; }
  eval "$(sed -n '/^check "the chapters hold the whole/,/fabs <= 1000/p' "$here/scenarios/04-recording.sh")"
)
expect 'the long recording hole check takes a reclaimed chapter as playable' chapter_hole_check_accepts_reclaimed

chapter_playback_checks() (
  local row state check_fn=$1
  eval "$(sed -n '/^tenant_dvr_finalized() {$/,/^}$/p' "$here/tenant-lifecycle.sh")"
  eval "$(sed -n '/^ended_and_playable() {$/,/^}$/p' "$here/scenarios/93-recording-policy-snapshot.sh")"
  eval "$(sed -n '/^gap_chapter_settled() {$/,/^}$/p' "$here/scenarios/111-dvr-reconnect-gap.sh")"
  eval "$(sed -n '/^chapter_finalized() {$/,/^}$/p' "$here/scenarios/114-chapter-clip.sh")"
  tenant_chapters() { printf '[%s]\n' "$row"; }
  chapters() { printf '{"data":{"dvrRecording":{"endedAt":123,"chapters":{"nodes":[%s]}}}}\n' "$row"; }
  gap_chapter() { echo "$row"; }
  stopped_chapter() { echo "$row"; }
  for state in FINALIZED FROZEN RECLAIMED FINALIZING FAILED_SOURCE_MISSING OPEN; do
    row=$(jq -cn --arg s "$state" '{state:$s, playbackId:"pb", segmentCount:1}')
    case "$state" in
      FINALIZED|FROZEN|RECLAIMED) "$check_fn" >/dev/null || { echo "$check_fn rejected $state"; return 1; } ;;
      *) if "$check_fn" >/dev/null; then echo "$check_fn accepted $state"; return 1; fi ;;
    esac
  done
  if [ "$check_fn" = tenant_dvr_finalized ] || [ "$check_fn" = ended_and_playable ]; then
    row='{"state":"RECLAIMED","segmentCount":1}'
    if "$check_fn" >/dev/null; then return 1; fi
    row=''
    if "$check_fn" >/dev/null; then return 1; fi
  fi
  if [ "$check_fn" = tenant_dvr_finalized ]; then
    row='{"state":"RECLAIMED","playbackId":"pb","segmentCount":0}'
    if "$check_fn" >/dev/null; then return 1; fi
  fi
  return 0
)
for predicate in tenant_dvr_finalized ended_and_playable gap_chapter_settled chapter_finalized; do
  expect "$predicate agrees with the DVR playback states" chapter_playback_checks "$predicate"
done

# partSize is a GraphQL Float, which the gateway writes as %g, and jq 1.7+ prints a
# number literal as it was read.
vod_part_size_is_an_integer() {
  local got
  got=$(echo '{"data":{"createVodUpload":{"partSize":2.097152e+07}}}' | vod_part_size) || return 1
  [ "$got" = 20971520 ] || { echo "    vod_part_size printed $got"; return 1; }
}
expect 'a createVodUpload part size in exponent form reads as an integer byte count' vod_part_size_is_an_integer

# BSD mktemp (the macOS host that drives staging runs) replaces only trailing Xs, so a
# template with a suffix names one literal file and every later call fails.
mktemp_templates_end_in_x() {
  local bad
  bad=$(grep -nE 'mktemp( -d)? "[^"]*X{3,}[^X"]+"' "$here"/*.sh "$here"/scenarios/*.sh) || return 0
  echo "$bad" | sed 's/^/    /'
  return 1
}
expect 'every stack mktemp template ends in its Xs' mktemp_templates_end_in_x

# Staging edges serve Mist's HTTP output under a path prefix (/view/hls/...), the stack
# at the root; the WebVTT and stream-info URLs keep that prefix.
subtitle_urls_keep_the_playback_prefix() {
  local got
  got=$(python3 - "$here/scenarios/78-vod-upload-formats.sh" <<'PY'
import pathlib, sys, urllib.parse
source = pathlib.Path(sys.argv[1]).read_text()
start = source.index("url = urllib.parse.urlsplit(sys.argv[1])")
end = source.index("\n", source.index("vtt = urllib.parse.urlunsplit"))
for path in ("/view/hls/abc/index.m3u8", "/hls/abc/index.m3u8"):
    scope = {"urllib": urllib, "sys": type("S", (), {"argv": ["", "https://edge.example" + path + "?tkn=t"]})}
    exec(source[start:end], scope)
    print(scope["vtt"])
PY
  ) || return 1
  [ "$got" = "https://edge.example/view/abc.vtt?tkn=t
https://edge.example/abc.vtt?tkn=t" ] || { echo "    got: $got" | head -3; return 1; }
}
expect 'stored subtitle URLs keep the edge playback path prefix' subtitle_urls_keep_the_playback_prefix

# A deployed target names its Foghorn replicas in STACK_FOGHORN_{A,B}_SERVICES; only the
# compose stack calls them foghorn, foghorn-2, foghorn-b and foghorn-b-2.
scenarios_read_foghorn_replicas_from_the_target() {
  local bad
  bad=$(grep -nE '((log_json|log_has|logs_since|stack_logs)[^#]* foghorn( |$|")|for [a-z_]+ in foghorn )' "$here"/scenarios/*.sh | grep -v 'STACK_FOGHORN_') || return 0
  echo "$bad" | sed 's/^/    /'
  return 1
}
expect 'scenarios read Foghorn logs from the target replica names' scenarios_read_foghorn_replicas_from_the_target

# Staging 2026-11-27: the edge finished job 3ef1f80e at 16:42:43 and Foghorn
# committed it at 16:43:01, after Mist dropped the stopped processing stream's
# session statistics. Lines are the services' own JSON as journald carries it.
processing_commit_fixture() { # processing_commit_fixture <foghorn commit time>
  local commit=$1
  logs_since() {
    shift
    case " $* " in
    *" edge "*)
      printf '%s\n' '{"artifact_hash":"20261127164234e49f5db1b95d9331","job_id":"3ef1f80e","level":"info","msg":"Processing completed","time":"2026-11-27T16:42:43Z"}' \
        '{"artifact_hash":"other","job_id":"other-job","level":"info","msg":"Processing completed","time":"2026-11-27T16:42:40Z"}' \
        'not json' ;;
    *)
      printf '%s\n' '{"job_id":"other-job","level":"info","msg":"Processing job completed","time":"2026-11-27T16:42:41Z"}'
      if [ -n "$commit" ]; then
        printf '{"job_id":"3ef1f80e","level":"info","msg":"Processing job completed","time":"%s"}\n' "$commit"
      fi ;;
    esac
  }
  STACK_EDGE_A_SERVICE=edge STACK_EDGE_B_SERVICE=edge-b FOGHORN_SERVICES=(foghorn foghorn-2)
  processing_commit_lags 2026-11-27T16:40:00Z 20261127164234e49f5db1b95d9331
}
processing_commit_lag_is_measured() (
  local rows
  rows=$(processing_commit_fixture 2026-11-27T16:43:01Z)
  [ "$rows" = "3ef1f80e 18" ] || { echo "    got: $rows"; return 1; }
  ! processing_commits_within 8 "$rows" || { echo "    an 18 s commit passed the 8 s bound"; return 1; }
  rows=$(processing_commit_fixture 2026-11-27T16:42:44Z)
  processing_commits_within 8 "$rows" || { echo "    a 1 s commit failed the bound: $rows"; return 1; }
  rows=$(processing_commit_fixture '')
  [ "$rows" = "3ef1f80e -" ] || { echo "    uncommitted job: $rows"; return 1; }
  ! processing_commits_within 8 "$rows" || { echo "    an uncommitted job passed"; return 1; }
  ! processing_commits_within 8 '' || { echo "    no finished job passed"; return 1; }
)
expect 'Foghorn commit lag of an edge processing result is measured and bounded' processing_commit_lag_is_measured

# registration_fixture <status...>: serves one /auth/register response per
# status (a 429 carries its Retry-After after a colon), then prints the final
# code register_account reported, the request count and the waits it slept.
registration_fixture() (
  local port_file="$work/register-port" log="$work/register-requests" pid code
  rm -f "$port_file" "$log"
  python3 - "$port_file" "$log" "$@" <<'PY' &
import http.server,json,sys
port_file,log,*plan=sys.argv[1:]
class H(http.server.BaseHTTPRequestHandler):
  def do_POST(self):
    body=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
    with open(log,'a') as f:f.write(self.path+' '+body['email']+' '+body['human_check']+' '+body.get('terms_version','')+'\n')
    status,_,retry=(plan.pop(0) if plan else '500').partition(':')
    reply=('{"status":%s}'%status).encode()
    self.send_response(int(status))
    if retry:self.send_header('Retry-After',retry)
    self.send_header('Content-Length',str(len(reply)));self.end_headers();self.wfile.write(reply)
  def log_message(self,*a):pass
s=http.server.HTTPServer(('127.0.0.1',0),H)
with open(port_file,'w') as f:f.write(str(s.server_address[1]))
s.serve_forever()
PY
  pid=$!
  echo "$pid" >>"$work/pids"
  for _ in $(seq 50); do [ -s "$port_file" ] && break; command sleep 0.1; done
  : >"$work/register-slept"
  sleep() { printf '%s ' "$1" >>"$work/register-slept"; }
  rm -f "$work/register-body"
  code=$(BRIDGE_URL="http://127.0.0.1:$(cat "$port_file")" register_account fixture@stack.test secret Stack Fixture "$work/register-body")
  kill "$pid" 2>/dev/null
  wait "$pid" 2>/dev/null
  printf '%s %s slept:%s body:%s\n' "$code" "$(grep -c "^/auth/register fixture@stack.test human $(terms_version)\$" "$log")" "$(cat "$work/register-slept")" "$(cat "$work/register-body" 2>/dev/null)"
)
registration_waits_out_rate_limit() (
  local got
  [ -n "$(terms_version)" ] || { echo "    no TERMS_VERSION in packages/site-config"; return 1; }
  got=$(registration_fixture 429:1 201)
  [ "$got" = '201 2 slept:1  body:{"status":201}' ] || { echo "    rate-limited then admitted: $got"; return 1; }
  got=$(registration_fixture 409)
  [ "$got" = '409 1 slept: body:{"status":409}' ] || { echo "    refused registration retried: $got"; return 1; }
  got=$(registration_fixture 429:3600)
  [ "$got" = '429 1 slept: body:{"status":429}' ] || { echo "    an hour-long Retry-After was waited: $got"; return 1; }
)
expect 'a rate-limited registration waits its Retry-After and is admitted once' registration_waits_out_rate_limit

gql_transport_failure() (
  local got rc http_status
  BRIDGE_URL=https://bridge.test STACK_API_TOKEN=fixture
  curl() {
    echo called >>"$work/gql-calls"
    printf 'private-partial-response\n%s' "$http_status"
    return 28
  }
  sleep() { :; }
  for http_status in 000 200 429; do
    : >"$work/gql-calls"
    rc=0
    got=$(gql 'mutation{completeVodUpload(input:{uploadId:"fixture",parts:[{partNumber:1,etag:"part-1"}]}){__typename}}' '{}' 2>"$work/gql-error") || rc=$?
    [ "$rc" = 28 ] && [ -z "$got" ] || { echo "    HTTP $http_status returned exit $rc or a partial response"; return 1; }
    grep -q "curl exit 28.*HTTP $http_status" "$work/gql-error" || return 1
    ! grep -q 'private-partial-response' "$work/gql-error" || return 1
    [ "$(cat "$work/gql-calls")" = called ] || return 1
  done
)
expect 'gql reports the transport failure and discards a partial mutation response without replaying it' gql_transport_failure

# gql_fixture <query> <answer...>: Bridge answers each POST /graphql with the
# next "<status>[:<Retry-After>][:<retry_after in the body>]"; prints what gql
# returned, the request count and the waits it slept.
gql_fixture() (
  local port_file="$work/gql-port" log="$work/gql-requests" pid got query=$1
  shift
  rm -f "$port_file" "$log"
  python3 - "$port_file" "$log" "$@" <<'PY' &
import http.server,json,sys
port_file,log,*plan=sys.argv[1:]
class H(http.server.BaseHTTPRequestHandler):
  def do_POST(self):
    body=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
    with open(log,'a') as f:f.write(self.path+' '+body['query'].split('{')[0].strip()+'\n')
    status,_,rest=(plan.pop(0) if plan else '500').partition(':')
    retry,_,in_body=rest.partition(':')
    if status=='429':
      reply={"error":"rate_limit_exceeded","message":"Too many requests."}
      if in_body:reply["retry_after"]=int(in_body)
    else:
      reply={"data":{"ok":int(status)}}
    data=json.dumps(reply,separators=(',',':')).encode()
    self.send_response(int(status))
    if retry:self.send_header('Retry-After',retry)
    self.send_header('Content-Length',str(len(data)));self.end_headers();self.wfile.write(data)
  def log_message(self,*a):pass
s=http.server.HTTPServer(('127.0.0.1',0),H)
with open(port_file,'w') as f:f.write(str(s.server_address[1]))
s.serve_forever()
PY
  pid=$!
  echo "$pid" >>"$work/pids"
  for _ in $(seq 50); do [ -s "$port_file" ] && break; command sleep 0.1; done
  : >"$work/gql-slept"
  sleep() { printf '%s ' "$1" >>"$work/gql-slept"; }
  got=$(BRIDGE_URL="http://127.0.0.1:$(cat "$port_file")" gql "$query" '{}' 2>/dev/null)
  kill "$pid" 2>/dev/null
  wait "$pid" 2>/dev/null
  printf '%s %s slept:%s\n' "$got" "$(grep -c '^/graphql ' "$log")" "$(cat "$work/gql-slept")"
)
gql_waits_out_rate_limit() (
  local got
  got=$(gql_fixture '{streamsConnection{totalCount}}' 429:2 200)
  [ "$got" = '{"data":{"ok":200}} 2 slept:2 ' ] || { echo "    rate-limited read: $got"; return 1; }
  got=$(gql_fixture 'mutation{createStream{id}}' 429:1 429::3 200)
  [ "$got" = '{"data":{"ok":200}} 3 slept:1 3 ' ] || { echo "    rate-limited mutation (header, then body): $got"; return 1; }
  got=$(gql_fixture '{x}' 429 200)
  [ "$got" = '{"data":{"ok":200}} 2 slept:5 ' ] || { echo "    rate-limited without a wait: $got"; return 1; }
  got=$(gql_fixture '{x}' 503 200)
  [ "$got" = '{"data":{"ok":503}} 1 slept:' ] || { echo "    another error was sent again: $got"; return 1; }
  got=$(gql_fixture '{x}' 429:3600)
  [ "$got" = '{"error":"rate_limit_exceeded","message":"Too many requests."} 1 slept:' ] || { echo "    an hour-long Retry-After was waited: $got"; return 1; }
  got=$(STACK_GQL_RATE_WAIT=100 gql_fixture '{x}' 429:60 429:60 200)
  [ "$got" = '{"error":"rate_limit_exceeded","message":"Too many requests."} 2 slept:60 ' ] || { echo "    waits beyond the total: $got"; return 1; }
)
expect 'a rate-limited API call, mutation or read, waits the answer it was given and is sent again within the bound' gql_waits_out_rate_limit

# What a scenario creates is recorded as its own for owner attribution
# (owners.py); a fixture it only changes, a node it acts on, and the tenant it
# runs as are not, and a call outside a scenario records nothing.
ledger_records_created_ids() (
  export STACK_STATE_DIR="$work/own-ledger" STACK_TENANT_ID=tenant-1
  rm -rf "$STACK_STATE_DIR" && mkdir -p "$STACK_STATE_DIR"
  local led="$STACK_STATE_DIR/sweep-ledger.jsonl" got
  gql_answer='{"data":{"createClip":{"clipHash":"c1","playbackId":"p1","stream":{"streamId":"s1","tenantId":"tenant-1"}}}}'
  STACK_SCENARIO=05-clip ledger_own_response "$gql_answer"
  STACK_SCENARIO=05-clip ledger_own node edge-private-1
  STACK_SCENARIO=_ ledger_own node helper-node
  got=$(jq -r '"\(.scenario) \(.type) \(.id)"' "$led" | sort | tr '\n' ',')
  [ "$got" = '05-clip clipHash c1,05-clip node edge-private-1,05-clip playbackId p1,05-clip streamId s1,' ] ||
    { echo "    recorded: $got"; return 1; }
  : >"$led"
  got=$(STACK_SCENARIO=05-clip gql_fixture 'mutation($i:X!){updateStream(input:$i){id}}' 200)
  [ ! -s "$led" ] || { echo "    a changing mutation recorded: $(cat "$led")"; return 1; }
)
expect 'a scenario records the ids of what it created, never a fixture it changed or the tenant it runs as' ledger_records_created_ids

# Scenarios of one tenant running side by side ask for the run's webhook
# endpoint at once; only one may be created, or the other's secret is lost and
# its deliveries read INVALID.
webhook_endpoint_created_once() (
  local a b
  STACK_STATE_DIR="$work/webhook-state"
  rm -rf "$STACK_STATE_DIR"
  mkdir -p "$STACK_STATE_DIR"
  gql_session() {
    local n
    echo created >>"$STACK_STATE_DIR/creations"
    n=$(wc -l <"$STACK_STATE_DIR/creations" | tr -d ' ')
    command sleep 1
    printf '{"data":{"createWebhookEndpoint":{"__typename":"WebhookEndpointSecret","secret":"whsec_%s","endpoint":{"id":"ep%s"}}}}' "$n" "$n"
  }
  webhook_endpoint >"$work/ep-a" &
  a=$!
  webhook_endpoint >"$work/ep-b" &
  b=$!
  wait "$a" "$b"
  [ "$(wc -l <"$STACK_STATE_DIR/creations" | tr -d ' ')" = 1 ] || { echo "    created $(wc -l <"$STACK_STATE_DIR/creations") endpoints"; return 1; }
  [ -s "$work/ep-a" ] && cmp -s "$work/ep-a" "$work/ep-b" || { echo "    callers got '$(cat "$work/ep-a")' and '$(cat "$work/ep-b")'"; return 1; }
)
expect 'two scenarios asking for the webhook endpoint at once create one and share its secret' webhook_endpoint_created_once
held_lock_of_a_dead_holder_is_taken_over() (
  STACK_STATE_DIR="$work/lock-state"
  rm -rf "$STACK_STATE_DIR"
  mkdir -p "$STACK_STATE_DIR/locks/x.lock"
  bash -c 'exit 0' &
  wait $!
  echo $! >"$STACK_STATE_DIR/locks/x.lock/pid"
  state_lock x && state_unlock x
)
expect 'a lock left by a holder that died is taken over' held_lock_of_a_dead_holder_is_taken_over

# Every tenant's endpoint posts to its own receiver path: a scenario reads only
# its own deliveries, never another tenant's (whose signature reads INVALID).
webhook_events_read_only_their_endpoint() (
  local got
  STACK_STATE_DIR="$work/events-state"
  mkdir -p "$STACK_STATE_DIR"
  echo "ep1 whsec_$(printf 'own-secret' | base64) http://webhook-receiver:18777/hooks/own" >"$STACK_STATE_DIR/webhook-endpoint"
  webhook_requests() {
    python3 - <<'PY'
import base64, hashlib, hmac, json
def row(path, secret, body):
    sig = base64.b64encode(hmac.new(secret, f"m1.1.{body}".encode(), hashlib.sha256).digest()).decode()
    return {"t": 100, "path": path, "headers": {"webhook-id": "m1", "webhook-timestamp": "1", "webhook-signature": "v1," + sig}, "body": body}
own = json.dumps({"type": "recording.started", "data": {"artifact": {"streamId": "own-stream"}}})
other = json.dumps({"type": "recording.started", "data": {"artifact": {"streamId": "other-stream"}}})
print(json.dumps([row("/hooks/own", b"own-secret", own), row("/hooks/other", b"other-secret", other)]))
PY
  }
  got=$(webhook_events 50)
  [ "$(wc -l <<<"$got" | tr -d ' ')" = 1 ] && grep -q '^recording.started m1 valid .*own-stream' <<<"$got" ||
    { echo "    events read: $got"; return 1; }
  saw_event 50 recording.started 'tostring | contains("own-stream")' || { echo '    own event not seen'; return 1; }
  ! saw_event 50 recording.started 'tostring | contains("other-stream")' || { echo "    another endpoint's event seen"; return 1; }
)
expect "webhook_events reads only its endpoint's deliveries" webhook_events_read_only_their_endpoint

# A delivery assertion names the scenario's own stream, clip or recording:
# scenarios run side by side, and any tenant's matching event would pass a
# bare type check.
every_webhook_assertion_is_scoped() {
  python3 - "$here"/scenarios/[0-9]*.sh <<'PY'
import re, shlex, sys
bad = []
for path in sys.argv[1:]:
    for n, line in enumerate(open(path), 1):
        if line.lstrip().startswith("#") or "saw_event " not in line:
            continue
        call = re.split(r"\|\||&&|;|\)\s*$", line.split("saw_event ", 1)[1])[0]
        try:
            args = shlex.split(call)
        except ValueError:
            continue
        if len(args) < 3:
            bad.append(f"{path.rsplit('/', 1)[1]}:{n}: {line.strip()}")
for b in bad:
    print("      " + b)
sys.exit(1 if bad else 0)
PY
}
expect 'every saw_event in a scenario filters the payload to its own object' every_webhook_assertion_is_scoped

# Bridge limits registrations per client address, so a stack script that posts
# its own registration instead of using register_account fails once the limit
# is reached.
registrations_use_register_account() (
  local inline
  inline=$(grep -rln --include='*.sh' --include='*.py' '/auth/register' "$here" | grep -v -e "^$here/lib.sh$" -e "^$here/test_lib.sh$")
  [ -z "$inline" ] || { echo "    scripts registering without register_account:"; printf '      %s\n' $inline; return 1; }
)
expect 'every stack registration goes through register_account' registrations_use_register_account

# Access tokens live 15 minutes and scenario 54's deployed renewal step alone
# runs longer, so its operator CLI calls must refresh the operator session
# instead of reusing the token from the scenario's first login.
# Values are read by the extracted operator_cli.
# shellcheck disable=SC2034
operator_cli_refreshes_expired_session() (
  local jar="$work/finance-operator.cookies" STACK_STATE_DIR="$work" CLI="$work/fake-cli" refreshes="$work/refreshes"
  fake_jwt() { printf 'h.%s.s' "$(printf '{"exp":%s}' "$1" | base64 | tr -d '=\n' | tr '/+' '_-')"; }
  local expired fresh
  expired=$(fake_jwt $(($(date +%s) - 120)))
  fresh=$(fake_jwt $(($(date +%s) + 900)))
  printf '#HttpOnly_bridge\tFALSE\t/\tFALSE\t0\taccess_token\t%s\n' "$expired" >"$jar"
  opjwt=$expired
  printf '#!/bin/sh\nprintf "%%s" "$FW_USER_TOKEN"\n' >"$CLI"
  chmod +x "$CLI"
  # Bridge's /auth/refresh rotates the jar's cookies.
  curl() {
    local out=''
    while [ $# -gt 0 ]; do
      case $1 in -c) out=$2; shift ;; esac
      shift
    done
    printf '#HttpOnly_bridge\tFALSE\t/\tFALSE\t0\taccess_token\t%s\n' "$fresh" >"$out"
    echo refresh >>"$refreshes"
    printf 200
  }
  eval "$(grep -E '^operator_cli\(\)' "$here/scenarios/54-billing-financials.sh")"
  [ "$(operator_cli admin)" = "$fresh" ] || { echo '    operator_cli passed the expired token'; return 1; }
  [ "$(operator_cli admin)" = "$fresh" ] || return 1
  [ "$(wc -l <"$refreshes" | tr -d ' ')" = 1 ] || { echo '    a fresh operator token was refreshed again'; return 1; }
)
expect 'scenario 54 refreshes an expired operator session for its CLI calls' operator_cli_refreshes_expired_session

# The verified flag is a GraphQL Boolean, so false must print as false rather
# than vanish; an error response prints nothing.
account_verified_prints_both_flags() (
  eval "$(sed -n '/^account_verified() {$/,/^}$/p' "$here/verification.sh")"
  gql() { printf '%s' '{"data":{"accountVerification":{"verified":false}}}'; }
  [ "$(account_verified)" = false ] || { echo "    unverified read as '$(account_verified)'"; return 1; }
  gql() { printf '%s' '{"data":{"accountVerification":{"verified":true}}}'; }
  [ "$(account_verified)" = true ] || return 1
  gql() { printf '%s' '{"errors":[{"message":"tenant verification unavailable"}],"data":null}'; }
  [ -z "$(account_verified)" ]
)
expect 'account_verified prints an unverified tenant as false' account_verified_prints_both_flags

# A fresh signup is unverified and Commodore refuses its pull sources and
# restream targets, so a stack script that registers an account and creates
# either has an operator verify it first or asserts the refusal.
fresh_signup_pulls_are_verified_first() (
  local script missing=0
  for script in "$here"/*.sh "$here"/scenarios/*.sh; do
    grep -q 'register_account "' "$script" || continue
    grep -qE 'ingestMode:\$?"?PULL|ingestMode:"PULL"|create_cap_stream PULL|createPushTarget' "$script" || continue
    grep -qE 'operator_verify_tenant|ACCOUNT_VERIFICATION_REQUIRED' "$script" && continue
    echo "    ${script#"$here"/} creates a pull or restream for a fresh signup without verifying it"
    missing=1
  done
  [ "$missing" = 0 ]
)
expect 'stack scripts verify a fresh signup before its pulls and restreams' fresh_signup_pulls_are_verified_first

# A Relay stream ID (createStream's .id) resolves no internal name. The helper
# refuses it instead of returning an empty name that turns every later
# "no open session" or "publish refused" check into a pass.
internal_name_refuses_relay_id() (
  local queried="$work/internal-name-queried" name
  pg() { touch "$queried"; echo live-name; }
  if name=$(internal_name_of "$(printf 'Stream:%s' 60000000-0000-4000-8000-0000000000c1 | base64)" 2>/dev/null); then
    echo "    internal_name_of accepted a Relay ID: '$name'"
    return 1
  fi
  [ ! -e "$queried" ] || { echo '    internal_name_of queried Commodore with a Relay ID'; return 1; }
  [ "$(internal_name_of 60000000-0000-4000-8000-0000000000c1)" = live-name ] || return 1
  pg() { :; }
  ! internal_name_of 60000000-0000-4000-8000-0000000000c1 >/dev/null 2>&1
)
expect 'internal_name_of refuses a Relay stream ID and an unknown stream' internal_name_refuses_relay_id

# The poller rewrites an unchanged verdict only near discovery's own bound, so a
# healthy gateway's row is minutes old while discovery still offers it.
healthy_gateways_uses_the_discovery_bound() (
  local query="$work/healthy-gateways-query" bound CELL_A_CLUSTER=cell-a CELL_B_CLUSTER=cell-b
  pg() { printf '%s' "$2" >"$query"; echo 1; }
  service_env() { [ "$1 $2" = 'quartermaster NAVIGATOR_DNS_HEALTH_STALE_SECONDS' ] && printf '%s' "${STALE:-}"; }
  window() { sed -n "s/.*INTERVAL '\([0-9]*\) seconds'.*/\1/p" "$query"; }
  gateway_discoverable a || return 1
  bound=$(window)
  [ "$bound" = 300 ] || { echo "    default window ${bound:-none} seconds, discovery uses 300"; return 1; }
  STALE=420
  gateway_discoverable b || return 1
  [ "$(window)" = 420 ] || { echo "    window $(window) seconds ignores the configured 420"; return 1; }
  grep -q "si.status IN ('running','starting','active')" "$query"
)
expect 'healthy_gateways counts what gateway discovery offers' healthy_gateways_uses_the_discovery_bound

# upload_vod sends a part again when storage answers 5xx, as an uploading
# client does, and still fails when storage keeps answering 5xx.
upload_vod_retries_a_part() (
  local dir="$work/upload-retry" port pid rc=0 failing=$1
  unset -f sleep
  mkdir -p "$dir" && printf 'part body' >"$dir/source.mp4"
  python3 - "$dir" "$failing" "${2:-answer}" <<'PY' &
import http.server, sys
where, failing, drop = sys.argv[1], int(sys.argv[2]), sys.argv[3] == 'drop'
seen = 0
class Handler(http.server.BaseHTTPRequestHandler):
    def do_PUT(self):
        global seen
        seen += 1
        body = self.rfile.read(int(self.headers['Content-Length']))
        if drop and seen <= failing:
            self.close_connection = True
            return
        self.send_response(504 if seen <= failing or body != b'part body' else 200)
        if seen > failing:
            self.send_header('ETag', '"etag-%d"' % seen)
        self.send_header('Content-Length', '0')
        self.end_headers()
    def log_message(self, *_):
        pass
server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
open(where + '/port.tmp', 'w').write(str(server.server_port))
import os
os.rename(where + '/port.tmp', where + '/port')
server.serve_forever()
PY
  pid=$!
  trap 'kill "$pid" 2>/dev/null; rm -rf "$dir"' EXIT
  for _ in $(seq 50); do [ -s "$dir/port" ] && break; sleep 0.1; done
  port=$(cat "$dir/port") || return 1
  STORAGE_CONNECT_TO='' UPLOAD_PART_RETRIES=2
  gql() {
    case "$1" in
      *createVodUpload*) jq -cn --arg u "http://127.0.0.1:$port/part" '{data:{createVodUpload:{id:"up",partSize:1024,parts:[{partNumber:1,presignedUrl:$u}]}}}' ;;
      *) jq -cn --argjson v "$2" '{data:{completeVodUpload:$v.i}}' ;;
    esac
  }
  out=$(upload_vod "$dir/source.mp4" retry 2>"$dir/err") || rc=$?
  if [ "$failing" = 1 ]; then
    [ "$rc" = 0 ] && [ "$(echo "$out" | jq -r '.parts[0].etag')" = etag-2 ]
  else
    [ "$rc" != 0 ] && grep -q 'part 1 upload failed' "$dir/err"
  fi
)
expect 'upload_vod sends a part again after a 5xx from storage' upload_vod_retries_a_part 1
expect 'upload_vod sends a part again when storage drops the connection' upload_vod_retries_a_part 1 drop
expect 'upload_vod fails when storage keeps answering 5xx' upload_vod_retries_a_part 9

# Scenario 117 names the stream by its UUID wherever it reads databases.
abuse_blocklist_reads_internal_name_by_uuid() {
  grep -q 'INTERNAL=$(internal_name_of "$UUID")' "$here/scenarios/117-abuse-blocklist.sh" &&
    grep -q '\[ -n "$INTERNAL" \] ||' "$here/scenarios/117-abuse-blocklist.sh"
}
expect 'scenario 117 resolves its internal name from the stream UUID and refuses an empty one' abuse_blocklist_reads_internal_name_by_uuid

# ffprobe ends each packet line of TS over HLS with a comma. Read as text,
# 9.96 > 10.0 + 1 and 99.96 > 100.0 + 1 would be jumps, so a gapless list
# crossing 10 s and 100 s at 25 fps must count none.
media_timeline_reads_packet_lines_as_numbers() {
  local gapless gap
  gapless=$(awk 'BEGIN { for (i = 0; i < 2600; i++) printf "%.6f,\n", i * 0.04 }' | media_timeline)
  gap=$({
    awk 'BEGIN { for (i = 0; i < 300; i++) printf "%.6f,\n", i * 0.04 }'
    awk 'BEGIN { for (i = 0; i < 300; i++) printf "%.6f,\n", 15 + i * 0.04 }'
    echo 'N/A,'
  } | media_timeline)
  [ "${gapless%% *}" = 0 ] && [ "$(cut -d' ' -f2 <<<"$gapless")" = 103960 ] && [ "${gap%% *}" = 1 ] &&
    [ "$(printf '0.000000,0.040000\n2.000000,0.040000\n' | media_timeline)" = '1 2040 2040' ]
}
expect 'media_timeline counts no jump in a gapless comma-ended list and one per real gap' media_timeline_reads_packet_lines_as_numbers

if [ "$failures" -gt 0 ]; then
  echo "lib.sh checks: $failures failed"
  exit 1
fi
echo "lib.sh checks: ok"
