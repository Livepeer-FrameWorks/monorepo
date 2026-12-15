#!/usr/bin/env bash
# Durable remote-dev jobs on the remote-dev host.
#
#   submit <slot> <class> <max-wait-seconds> -- <command...>   (run inside the slot checkout)
#   attach <job> [byte-offset]
#   exitcode <job>
#   status [job]
#   cancel <job>
#
# A job is a directory under $REMOTE_DEV_BASE/cache/jobs/<user>/<job>:
#   meta         submission facts (shell-quoted assignments)
#   argv         the command, NUL separated
#   bin/         the remote-dev host scripts as they were at submission
#   events.log   append-only: submitted, admitted, ended rc=N, cancel requests
#   output.log   append-only command output; every attempt starts with a header
#   supervisor   "<pid> <process start time> <boot id>" of the supervising process
#   state        preflight | queued | running
#   exit         the exit code, written last
#
# The supervisor runs in its own session with SIGHUP ignored, so a dropped SSH
# connection ends only the attach that was watching it. Stopping a job is an
# explicit cancel, which reaches the command's own teardown through TERM.
set -uo pipefail

base=${REMOTE_DEV_BASE:-/srv/frameworks-dev}
meminfo=${REMOTE_DEV_MEMINFO:-/proc/meminfo}
user_name=$(id -un)
jobs_root=$base/cache/jobs
retention_days=14

fail() {
  printf 'remote-dev: %s\n' "$1" >&2
  exit "${2:-1}"
}

now_iso() {
  date -u +%Y-%m-%dT%H:%M:%SZ
}

event() {
  printf '%s %s\n' "$(now_iso)" "$*" >>"$job_dir/events.log"
}

write_atomically() {
  printf '%s\n' "$2" >"$1.tmp.$$" && mv -f "$1.tmp.$$" "$1"
}

process_start() {
  local stat fields
  stat=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
  read -ra fields <<<"${stat##*) }"
  printf '%s\n' "${fields[19]}"
}

supervisor_alive() {
  local pid start boot current_boot
  read -r pid start boot <"$1/supervisor" 2>/dev/null || return 1
  read -r current_boot </proc/sys/kernel/random/boot_id || return 1
  [[ $boot == "$current_boot" && $(process_start "$pid") == "$start" ]]
}

job_state() {
  if [[ -f $1/exit ]]; then
    printf 'exit %s\n' "$(<"$1/exit")"
  elif supervisor_alive "$1"; then
    cat "$1/state" 2>/dev/null || echo starting
  elif [[ -f $1/supervisor ]]; then
    echo lost
  else
    echo starting
  fi
}

find_job() {
  local id=$1 candidate
  [[ $id =~ ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ ]] || fail "invalid job id: $id"
  if [[ -d $jobs_root/$user_name/$id ]]; then
    job_dir=$jobs_root/$user_name/$id
    return
  fi
  for candidate in "$jobs_root"/*/"$id"; do
    [[ -d $candidate ]] || continue
    job_dir=$candidate
    return
  done
  fail "no job $id under $jobs_root"
}

prune_jobs() {
  local events dir
  # Finished jobs keep their logs for two weeks after their last event.
  while IFS= read -r events; do
    dir=$(dirname "$events")
    [[ -f $dir/exit ]] && rm -rf -- "$dir"
  done < <(find "$jobs_root/$user_name" -mindepth 2 -maxdepth 2 -name events.log -mtime +"$retention_days" 2>/dev/null)
}

launch_supervisor() {
  rm -f "$job_dir/supervisor"
  setsid bash "$job_dir/bin/remote-dev-jobs.sh" supervise "$job_dir" </dev/null >>"$job_dir/output.log" 2>&1 &
  local _
  for _ in $(seq 1 200); do
    [[ -s $job_dir/supervisor ]] && return 0
    sleep 0.05
  done
  fail "job supervisor for $job_dir did not start"
}

cmd_submit() {
  local slot=$1 class=$2 max_wait=$3 id commit
  shift 3
  [[ ${1:-} == -- ]] && shift
  (($#)) || fail "submit requires a command"
  mkdir -p "$jobs_root/$user_name" || fail "cannot create $jobs_root/$user_name"
  prune_jobs
  id="$(date -u +%Y%m%dT%H%M%SZ)-$slot-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
  job_dir=$jobs_root/$user_name/$id
  mkdir -p "$job_dir/bin" || fail "cannot create $job_dir"
  local script_dir
  script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
  cp "$script_dir"/remote-dev-jobs.sh "$script_dir"/remote-dev-job.sh "$script_dir"/remote-dev-preflight.sh "$job_dir/bin/" ||
    fail "cannot copy the job scripts into $job_dir"
  printf '%s\0' "$@" >"$job_dir/argv"
  commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
  [[ -z $(git status --porcelain --untracked-files=no 2>/dev/null | head -1) ]] || commit="$commit+changes"
  {
    printf 'id=%q\nuser=%q\nslot=%q\nrepo=%q\ncommit=%q\nclass=%q\nmax_wait=%q\nsubmitted=%q\n' \
      "$id" "$user_name" "$slot" "$PWD" "$commit" "$class" "$max_wait" "$(date +%s)"
    printf 'command=%q\n' "$*"
  } >"$job_dir/meta"
  : >"$job_dir/output.log"
  event "submitted slot=$slot class=$class commit=$commit"
  launch_supervisor
  printf '%s\n' "$id"
}

# Admits the job into one of the three heavy-job slots or exits 75. The
# admission lock serializes the disk and memory checks of concurrent starts.
admit() {
  exec {admission_fd}>"$base/cache/.admission.lock"
  flock "$admission_fd"
  # Containers of a job runner that no longer exists keep their memory until
  # removed (scripts/remote-dev-job.sh labels them with boot, pid and start time).
  if command -v docker >/dev/null 2>&1 && read -r boot_id </proc/sys/kernel/random/boot_id; then
    while read -r container owner; do
      IFS=/ read -r owner_boot owner_pid owner_start <<<"$owner"
      if [[ $owner_boot == "$boot_id" && $owner_pid =~ ^[0-9]+$ && $(process_start "$owner_pid") == "$owner_start" ]]; then
        continue
      fi
      docker rm -fv "$container" >/dev/null 2>&1 || true
    done < <(docker ps -a --filter label=frameworks.remote-dev.runner --format '{{.ID}} {{.Label "frameworks.remote-dev.runner"}}' 2>/dev/null || true)
  fi
  local lock probe occupied_slots required_gb available_kb required_memory_gb available_memory_kb
  for lock in "$base"/cache/.heavy-{1,2,3}.lock; do
    exec {lock_fd}>"$lock"
    if flock -n "$lock_fd"; then
      occupied_slots=1
      for probe in "$base"/cache/.heavy-{1,2,3}.lock; do
        [[ $probe != "$lock" ]] || continue
        exec {probe_fd}>"$probe"
        flock -n "$probe_fd" || occupied_slots=$((occupied_slots + 1))
        exec {probe_fd}>&-
      done
      required_gb=$((minimum_free_gb * occupied_slots))
      available_kb=$(df -Pk . | awk 'NR == 2 {print $4}')
      if [[ ! $available_kb =~ ^[0-9]+$ ]] || ((available_kb * 1024 < required_gb * 1000000000)); then
        printf 'remote-dev: workspace disk is below %s GB free for %s occupied heavy-job slots; run scripts/remote-dev.sh storage %s --apply before retrying\n' "$required_gb" "$occupied_slots" "$slot" >&2
        return 75
      fi
      # A job's database engines (tmpfs data) and compilers keep growing after
      # admission, so every occupied slot keeps its own memory budget available.
      required_memory_gb=$((minimum_free_memory_gb * occupied_slots))
      available_memory_kb=$(awk '$1 == "MemAvailable:" {print $2}' "$meminfo")
      if [[ ! $available_memory_kb =~ ^[0-9]+$ ]] || ((available_memory_kb * 1024 < required_memory_gb * 1000000000)); then
        printf 'remote-dev: host memory is below %s GB available for %s occupied heavy-job slots; retry after a heavy job finishes\n' "$required_memory_gb" "$occupied_slots" >&2
        return 75
      fi
      flock -u "$admission_fd"
      exec {admission_fd}>&-
      event "admitted slot=${lock##*/}"
      return 0
    fi
    exec {lock_fd}>&-
  done
  printf '%s\n' 'remote-dev: all heavy-job slots are occupied; retry after one finishes' >&2
  return 75
}

finish() {
  local status=$1
  trap '' TERM INT
  write_atomically "$job_dir/exit" "$status"
  event "ended rc=$status after $((SECONDS - started_seconds))s"
  rm -f "$job_dir/state"
  exit "$status"
}

on_signal() {
  event "cancel requested (signal $(($1 - 128)))"
  if [[ -n $child ]] && kill -0 "$child" 2>/dev/null; then
    kill -TERM "$child" 2>/dev/null
    wait "$child"
  fi
  finish "$1"
}

cmd_supervise() {
  job_dir=$1
  child=''
  started_seconds=$SECONDS
  local repo=''
  # shellcheck disable=SC1091
  source "$job_dir/meta" || exit 1
  trap '' HUP
  trap 'on_signal 143' TERM
  trap 'on_signal 130' INT
  local boot attempt argv
  read -r boot </proc/sys/kernel/random/boot_id
  write_atomically "$job_dir/supervisor" "$$ $(process_start $$) $boot"
  attempt=$(($(cat "$job_dir/attempt" 2>/dev/null || echo 0) + 1))
  write_atomically "$job_dir/attempt" "$attempt"
  rm -f "$job_dir/exit"
  printf '=== attempt %s %s job %s commit %s: %s ===\n' "$attempt" "$(now_iso)" "$id" "$commit" "$command"
  event "attempt $attempt started"
  cd "$repo" || finish 1
  mapfile -d '' -t argv <"$job_dir/argv"

  write_atomically "$job_dir/state" preflight
  bash "$job_dir/bin/remote-dev-preflight.sh" "${argv[@]}" || finish $?
  write_atomically "$job_dir/state" queued
  minimum_free_gb=${REMOTE_DEV_MIN_FREE_GB:-48}
  [[ $minimum_free_gb =~ ^[1-9][0-9]{0,3}$ ]] || {
    printf '%s\n' 'remote-dev: REMOTE_DEV_MIN_FREE_GB must be a positive integer below 10000' >&2
    finish 2
  }
  # Memory each occupied heavy-job slot keeps available on the 62 GB host.
  minimum_free_memory_gb=16
  admit || finish $?

  write_atomically "$job_dir/state" running
  mkdir -p .stack && touch .stack/last-job
  bash "$job_dir/bin/remote-dev-job.sh" "${REMOTE_DEV_JOB_TMP:-$base/cache/$user_name/job-tmp}" "${argv[@]}" </dev/null &
  child=$!
  wait "$child"
  finish $?
}

cmd_attach() {
  local offset=${2:-0} size
  find_job "$1"
  [[ $offset =~ ^[0-9]+$ ]] || fail "invalid byte offset: $offset"
  local log=$job_dir/output.log
  while true; do
    size=$(wc -c <"$log")
    if ((size > offset)); then
      tail -c +"$((offset + 1))" "$log" | head -c "$((size - offset))"
      offset=$size
      continue
    fi
    if [[ -f $job_dir/exit ]]; then
      # The exit code is written after the last output; read once more.
      size=$(wc -c <"$log")
      ((size > offset)) && tail -c +"$((offset + 1))" "$log"
      exit "$(<"$job_dir/exit")"
    fi
    if ! supervisor_alive "$job_dir" && [[ -f $job_dir/supervisor ]]; then
      fail "job ${job_dir##*/} has no exit code and its supervisor is gone (host reboot or kill)" 70
    fi
    sleep 1
  done
}

cmd_exitcode() {
  find_job "$1"
  job_state "$job_dir"
}

cmd_cancel() {
  local pid start boot
  find_job "$1"
  [[ $job_dir == "$jobs_root/$user_name/"* ]] || fail "job $1 belongs to another account"
  if ! supervisor_alive "$job_dir"; then
    printf 'remote-dev: job %s is not running (%s)\n' "$1" "$(job_state "$job_dir")"
    return 0
  fi
  read -r pid start boot <"$job_dir/supervisor"
  kill -TERM "$pid" && printf 'remote-dev: cancel sent to job %s\n' "$1"
}

format_duration() {
  local seconds=$1
  if ((seconds >= 3600)); then
    printf '%dh%02dm' $((seconds / 3600)) $((seconds % 3600 / 60))
  else
    printf '%dm%02ds' $((seconds / 60)) $((seconds % 60))
  fi
}

cmd_status() {
  if (($#)); then
    find_job "$1"
    printf 'job:     %s\nstate:   %s\n' "${job_dir##*/}" "$(job_state "$job_dir")"
    sed -n 's/^\(user\|slot\|commit\|class\|command\)=/\1: /p' "$job_dir/meta"
    printf '%s\n' '--- events' && cat "$job_dir/events.log"
    printf '%s\n' '--- last output' && tail -n 20 "$job_dir/output.log"
    return 0
  fi
  local dir id class submitted command
  printf '%-48s %-10s %-6s %9s  %s\n' JOB STATE CLASS AGE COMMAND
  for dir in $(find "$jobs_root/$user_name" -mindepth 1 -maxdepth 1 -type d 2>/dev/null | sort | tail -n 20); do
    id='' class='' submitted=0 command=''
    # shellcheck disable=SC1091
    source "$dir/meta" 2>/dev/null || continue
    printf '%-48s %-10s %-6s %9s  %s\n' "$id" "$(job_state "$dir" | tr ' ' '=')" "$class" \
      "$(format_duration $(($(date +%s) - submitted)))" "${command:0:80}"
  done
}

action=${1:-}
shift || true
case $action in
  submit) cmd_submit "$@" ;;
  supervise) cmd_supervise "$@" ;;
  attach) cmd_attach "$@" ;;
  exitcode) cmd_exitcode "$@" ;;
  status) cmd_status "$@" ;;
  cancel) cmd_cancel "$@" ;;
  *) fail "usage: remote-dev-jobs.sh <submit|attach|exitcode|status|cancel> ..." 2 ;;
esac
