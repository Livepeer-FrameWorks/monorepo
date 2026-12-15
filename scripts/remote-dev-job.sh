#!/usr/bin/env bash
# Own a remote command's temporary files and process group together.
set -uo pipefail

if (( $# < 2 )); then
  echo 'usage: remote-dev-job.sh <temporary-root> <command> [args...]' >&2
  exit 2
fi
temporary_root=$1
shift
command -v setsid >/dev/null || { echo 'remote-dev-job: setsid is required' >&2; exit 2; }

# A job started under another account (a root SSH login reusing a developer's
# paths) leaves cache entries and job directories the developer can no longer
# rewrite, and Go then fails later with misleading errors. Refuse to start
# instead, and name the foreign entry and the repair.
job_uid=$(id -u)
job_user=$(id -un)
for cache in "${GOCACHE:-}" "${GOMODCACHE:-}"; do
  [[ -n $cache && -e $cache ]] || continue
  foreign=$(find "$cache" ! -user "$job_uid" -print -quit 2>/dev/null)
  if [[ -n $foreign ]]; then
    printf 'remote-dev-job: %s holds entries this account (%s, uid %s) does not own, e.g. %s\n' "$cache" "$job_user" "$job_uid" "$foreign" >&2
    printf 'remote-dev-job: another account (usually a root SSH login) wrote into this cache; run jobs only through scripts/remote-dev.sh run, and have an administrator run: sudo chown -R %s %q\n' "$job_user" "$cache" >&2
    exit 78
  fi
done
for owner_path in "$temporary_root" "$(dirname -- "$temporary_root")"; do
  [[ -e $owner_path ]] || continue
  if [[ -z $(find "$owner_path" -maxdepth 0 -user "$job_uid" -print 2>/dev/null) ]]; then
    printf 'remote-dev-job: %s belongs to another account; this job runs as %s (uid %s). Run jobs as the workspace owner through scripts/remote-dev.sh run, never over a root SSH login\n' "$owner_path" "$job_user" "$job_uid" >&2
    exit 78
  fi
  break
done

command_umask=$(umask)
umask 0077
mkdir -p "$temporary_root" || exit 1
job_tmp=$(mktemp -d "$temporary_root/job.XXXXXXXX") || exit 1
mkdir "$job_tmp/tmp" "$job_tmp/bin" || exit 1
umask "$command_umask"
export TMPDIR="$job_tmp/tmp" GOTMPDIR="$job_tmp/tmp"
runner_pid=''
signal_status=0

# A command killed before its own teardown (SIGKILL, a kernel OOM kill, a go
# test timeout panic) leaves its database containers running with their tmpfs
# data, holding host memory no admission accounts for. Every container the
# command creates through docker run/create therefore carries this runner's
# identity (boot, pid, process start time): the runner removes its containers
# when it exits, and scripts/remote-dev.sh run removes those of a runner that
# no longer exists before it measures free memory.
docker_bin=$(command -v docker || true)
container_owner=''
if [[ -n $docker_bin && -r /proc/sys/kernel/random/boot_id ]]; then
  read -r boot_id </proc/sys/kernel/random/boot_id
  runner_stat=$(<"/proc/$$/stat")
  read -ra runner_fields <<<"${runner_stat##*) }"
  container_owner="$boot_id/$$/${runner_fields[19]}"
  {
    printf '#!/usr/bin/env bash\ndocker=%q\nowner_label=%q\nlane_slice=%q\n' "$docker_bin" \
      "frameworks.remote-dev.runner=$container_owner" "${FW_LANE_SLICE:-}"
    cat <<'SHIM'
arguments=("$@")
index=0
while (( index < ${#arguments[@]} )); do
  case ${arguments[index]} in
    --config|--context|-c|--host|-H|--log-level|-l|--tlscacert|--tlscert|--tlskey) index=$((index + 2)) ;;
    -*) index=$((index + 1)) ;;
    *) break ;;
  esac
done
[[ ${arguments[index]:-} != container ]] || index=$((index + 1))
case ${arguments[index]:-} in
  run|create)
    injected=(--label "$owner_label")
    # A container joins the job's lane slice unless the command chose a parent.
    if [[ -n $lane_slice && " ${arguments[*]} " != *" --cgroup-parent"* ]]; then
      injected+=(--cgroup-parent "$lane_slice")
    fi
    arguments=("${arguments[@]:0:index+1}" "${injected[@]}" "${arguments[@]:index+1}")
    ;;
esac
exec "$docker" "${arguments[@]}"
SHIM
  } >"$job_tmp/bin/docker"
  chmod +x "$job_tmp/bin/docker"
  export PATH="$job_tmp/bin:$PATH"
fi

remove_job_containers() {
  [[ -n $container_owner ]] || return 0
  local containers
  mapfile -t containers < <("$docker_bin" ps -aq --filter "label=frameworks.remote-dev.runner=$container_owner" 2>/dev/null)
  (( ${#containers[@]} == 0 )) || "$docker_bin" rm -fv "${containers[@]}" >/dev/null 2>&1 || true
}

stop_group() {
  [[ -n "$runner_pid" ]] || return 0
  kill -0 -- "-$runner_pid" 2>/dev/null || return 0
  kill -TERM -- "-$runner_pid" 2>/dev/null || true
  local deadline=$((SECONDS + 10))
  while kill -0 -- "-$runner_pid" 2>/dev/null; do
    if (( SECONDS >= deadline )); then
      kill -KILL -- "-$runner_pid" 2>/dev/null || true
      break
    fi
    sleep 0.1
  done
}

cleanup() {
  local status=$?
  trap - EXIT
  # A background compiler must stop before its temporary objects disappear.
  stop_group
  [[ -z "$runner_pid" ]] || wait "$runner_pid" 2>/dev/null || true
  remove_job_containers
  rm -rf -- "$job_tmp"
  exit "$status"
}
trap cleanup EXIT

forward() {
  if [[ -z "$runner_pid" ]]; then
    signal_status=$1
    return
  fi
  trap '' INT TERM
  # TERM reaches the existing test/stack teardown handlers on a cancel.
  stop_group
  exit "$1"
}
# A hangup is a lost SSH connection, never a request to stop: jobs outlive their
# connection (scripts/remote-dev-jobs.sh) and stop only through a cancel.
trap '' HUP
trap 'forward 130' INT
trap 'forward 143' TERM

# Explicit stdin preserves streamed input when the command runs asynchronously.
(( signal_status == 0 )) || exit "$signal_status"
# A queued job in an installed lane runs on that lane's CPUs (FW_LANE_CPUS).
if [[ -n ${FW_LANE_CPUS:-} ]]; then
  set -- taskset -c "$FW_LANE_CPUS" "$@"
fi
setsid -- "$@" <&0 &
runner_pid=$!
(( signal_status == 0 )) || forward "$signal_status"
wait "$runner_pid"
exit "$?"
