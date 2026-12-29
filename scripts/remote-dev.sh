#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: scripts/remote-dev.sh <doctor|sync|run|submit|attach|status|cancel|storage|shell|path|ssh-config> [slot] [command...]

Jobs:
  run <slot> [options] [--] <command...>     submit, then attach; exits with the job's exit code
  submit <slot> [options] [--] <command...>  queue a job on the host and print its id
  attach <job>                     stream a job's output (from the start) until it ends
  status [job]                     your recent jobs, or one job's events and last output
  cancel <job>                     stop a job, queued or running; its command's own teardown runs
  queue                            running jobs, slots held outside the queue, waiting jobs and ETAs
  A job runs detached on the host: a dropped SSH connection never stops it.
  A job runs in its own checkout of the slot as submitted, so the slot can be synced again at
  once; use one slot per branch. The checkout goes when the job ends.
  Options:
    --class gate|stack|job|short   what the job needs (default: gate for verify-prepush,
                                   verify-schema-migrations, make test and make verify; stack for
                                   verify-stack and scripts/stack/; job otherwise). gate, stack and
                                   job take a lane; one gate at a time; stacks and gates never
                                   overlap; short jobs share the host beside them.
    --max-wait SECONDS             give up with exit 75 when not admitted in time (default: wait)

Environment:
  FRAMEWORKS_GITOPS_DIR  GitOps checkout (default: sibling ../gitops)
  REMOTE_DEV_HOST        Override the SOPS-managed host address
  REMOTE_DEV_PORT        Override the SSH port
  REMOTE_DEV_USER        Remote Unix account (default: local username)
  REMOTE_DEV_SLOT        Slot used when the positional slot is omitted
  REMOTE_DEV_REPO_URL    Bootstrap clone URL
  REMOTE_DEV_MIN_FREE_GB Free disk budget per occupied heavy-job slot (default: 48)

Storage maintenance:
  storage <slot> [--usage | --apply] [--wait-seconds N] [--keep-workspace NAME]
  Audits by default. Apply reserves all heavy-job slots before bounding caches.
  --usage reports directory and Docker usage without changing storage or locks.
EOF
}

die() {
  printf 'remote-dev: %s\n' "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

repo_root=$(git rev-parse --show-toplevel 2>/dev/null) || die "run this from a monorepo checkout"
# The GitOps checkout sits next to the main checkout; a linked worktree's own
# directory is nested elsewhere, so resolve from the shared .git directory.
main_checkout=$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)")
gitops_dir=${FRAMEWORKS_GITOPS_DIR:-"$(dirname "$main_checkout")/gitops"}
inventory="$gitops_dir/development/hosts.enc.yaml"
remote_user=${REMOTE_DEV_USER:-$(id -un)}

resolve_endpoint() {
  if [[ -z ${REMOTE_DEV_HOST:-} || -z ${REMOTE_DEV_PORT:-} ]]; then
    require_command sops
    [[ -f $inventory ]] || die "encrypted remote-dev inventory not found: $inventory"
  fi
  remote_host=${REMOTE_DEV_HOST:-$(sops --decrypt --extract '["hosts"]["remotedev"]["address"]' "$inventory")}
  remote_port=${REMOTE_DEV_PORT:-$(sops --decrypt --extract '["hosts"]["remotedev"]["port"]' "$inventory")}
  [[ -n $remote_host && $remote_port =~ ^[0-9]+$ ]] || die "invalid remote-dev endpoint"
  remote_target="$remote_user@$remote_host"
  # A pre-existing multiplexed master can retain stale supplementary groups
  # after onboarding. Dedicated sessions also keep concurrent agent slots from
  # sharing connection-level failure state.
  ssh_args=(-o BatchMode=yes -o ConnectTimeout=8 -o ControlMaster=no -o ControlPath=none -p "$remote_port")
}

resolve_slot() {
  slot=${1:-${REMOTE_DEV_SLOT:-}}
  [[ -n $slot ]] || die "a slot name is required"
  [[ $slot =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] || die "slot must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}"
  remote_repo="/srv/frameworks-dev/workspaces/$remote_user/$slot/monorepo"
}

remote_environment() {
  cat <<EOF
export GOCACHE=/srv/frameworks-dev/cache/$remote_user/go-build
export GOMODCACHE=/srv/frameworks-dev/cache/$remote_user/go-mod
export PNPM_HOME=/srv/frameworks-dev/cache/$remote_user/pnpm-home
export PNPM_STORE_DIR=/srv/frameworks-dev/cache/$remote_user/pnpm-store
export CARGO_HOME=/srv/frameworks-dev/cache/$remote_user/cargo
export ANSIBLE_GALAXY_CACHE=/srv/frameworks-dev/cache/$remote_user/ansible-galaxy
export PATH="\$PNPM_HOME/bin:\$PNPM_HOME:\$HOME/go/bin:\$CARGO_HOME/bin:\$PATH"
mkdir -p "\$GOCACHE" "\$GOMODCACHE" "\$PNPM_HOME/bin" "\$PNPM_STORE_DIR" "\$CARGO_HOME"
EOF
  # Match remote-dev-preflight.sh. Molecule and the Yugabyte role contracts
  # use different ansible-core series, even in the same slot.
  [[ "$*" == *molecule* ]] || return 0
  cat <<EOF
molecule_venv=/srv/frameworks-dev/cache/$remote_user/molecule-venv
if [[ -x \$molecule_venv/bin/molecule ]]; then
  mkdir -p "\$molecule_venv/../molecule-bin"
  for tool in "\$molecule_venv/bin/molecule" "\$molecule_venv"/bin/ansible*; do
    ln -sfn "\$tool" "\$molecule_venv/../molecule-bin/\${tool##*/}"
  done
  export PATH="\$molecule_venv/../molecule-bin:\$PATH"
fi
EOF
}

# A workspace follows origin's tags as they are now: a release candidate tagged again on origin replaces the
# workspace's earlier copy of that tag instead of failing every later sync.
workspace_fetch='git fetch --force --tags origin'

initialize_slot() {
  local base bundle head init_script remote_bundle repo_url upstream
  head=$(git -C "$repo_root" rev-parse HEAD)
  repo_url=${REMOTE_DEV_REPO_URL:-https://github.com/Livepeer-FrameWorks/monorepo.git}
  init_script="set -e; mkdir -p $(printf '%q' "$(dirname "$remote_repo")"); if [[ ! -d $(printf '%q' "$remote_repo/.git") ]]; then if [[ -d $(printf '%q' "$remote_repo") ]]; then rm -f $(printf '%q' "$remote_repo/.git"); git -C $(printf '%q' "$remote_repo") init -q; git -C $(printf '%q' "$remote_repo") remote add origin $(printf '%q' "$repo_url"); else git clone --filter=blob:none --no-checkout $(printf '%q' "$repo_url") $(printf '%q' "$remote_repo"); fi; fi; cd $(printf '%q' "$remote_repo"); if [[ -f .git/shallow ]]; then $workspace_fetch --unshallow; else $workspace_fetch; fi; if git cat-file -e $(printf '%q' "$head^{commit}") 2>/dev/null; then git checkout --detach --force $(printf '%q' "$head"); else git fetch origin HEAD; git checkout --detach --force FETCH_HEAD; fi"
  # The command is deliberately assembled locally and shell-quoted before SSH.
  # A slot keeps full history and tags: release gates (validate-migrations)
  # need the last shipped release tag reachable from the synced head.
  # shellcheck disable=SC2029
  ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$init_script")"

  # shellcheck disable=SC2029
  if ssh "${ssh_args[@]}" "$remote_target" \
    "git -C $(printf '%q' "$remote_repo") cat-file -e $(printf '%q' "$head^{commit}")" 2>/dev/null; then
    return
  fi

  upstream=$(git -C "$repo_root" rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null || true)
  base=
  if [[ -n $upstream ]]; then
    base=$(git -C "$repo_root" merge-base "$head" "$upstream" 2>/dev/null || true)
  fi
  bundle=$(mktemp "${TMPDIR:-/tmp}/frameworks-remote-dev-head.XXXXXX")
  trap 'rm -f "$bundle"' RETURN
  if [[ -n $base && $base != "$head" ]]; then
    git -C "$repo_root" bundle create "$bundle" HEAD "^$base"
  else
    git -C "$repo_root" bundle create "$bundle" HEAD
  fi
  remote_bundle="$remote_repo/.git/frameworks-local-head.bundle"
  rsync --archive --compress \
    -e "ssh -o BatchMode=yes -o ConnectTimeout=8 -o ControlMaster=no -o ControlPath=none -p $remote_port" \
    "$bundle" "$remote_target:$remote_bundle"
  init_script="set -e; cd $(printf '%q' "$remote_repo"); git fetch $(printf '%q' "$remote_bundle") HEAD; git checkout --detach --force $(printf '%q' "$head"); rm -f $(printf '%q' "$remote_bundle")"
  # shellcheck disable=SC2029
  ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$init_script")"
}

# Job queries run the caller's copy of the host script, so they work from any
# checkout and need no slot.
host_jobs() {
  local quoted
  printf -v quoted '%q ' "$@"
  # shellcheck disable=SC2029
  ssh "${ssh_args[@]}" -o ServerAliveInterval=30 -o ServerAliveCountMax=4 "$remote_target" \
    "REMOTE_DEV_BASE=/srv/frameworks-dev bash -c $(printf '%q' "$(cat "$repo_root/scripts/remote-dev-jobs.sh")") remote-dev-jobs $quoted"
}

# Streams a job's output until it ends and exits with its exit code. A dropped
# connection only ends the stream: the job keeps running on the host, and the
# stream resumes at the byte where it stopped.
attach_job() {
  local id=$1 capture offset=0 previous status state failures=0
  capture=$(mktemp "${TMPDIR:-/tmp}/frameworks-remote-dev-attach.XXXXXX")
  trap 'rm -f "$capture"' EXIT
  while true; do
    previous=$offset
    set +e
    host_jobs attach "$id" "$offset" | tee -a "$capture"
    status=${PIPESTATUS[0]}
    set -e
    offset=$(wc -c <"$capture")
    # BSD wc pads its output. The host accepts decimal digits only.
    offset=${offset//[[:space:]]/}
    state=$(host_jobs exitcode "$id" 2>/dev/null) || state=unreachable
    case $state in
      "exit "*) exit "${state#exit }" ;;
      lost)
        printf 'remote-dev: job %s has no exit code and its supervisor is gone (host reboot or kill); see scripts/remote-dev.sh status %s\n' "$id" "$id" >&2
        exit 70
        ;;
    esac
    if (( offset > previous )); then failures=0; else failures=$((failures + 1)); fi
    if (( failures >= 60 )); then
      printf 'remote-dev: lost contact with job %s; it keeps running on the host: scripts/remote-dev.sh attach %s\n' "$id" "$id" >&2
      exit 255
    fi
    printf 'remote-dev: the stream of job %s ended (status %s, job %s); reattaching\n' "$id" "$status" "$state" >&2
    sleep $(( failures < 6 ? failures * 5 + 1 : 30 ))
  done
}

action=${1:-}
[[ -n $action ]] || {
  usage
  exit 2
}
shift
if [[ $action == -h || $action == --help || $action == help ]]; then
  usage
  exit 0
fi
resolve_endpoint

case "$action" in
  doctor)
    require_command ssh
    require_command rsync
    doctor_script="set -e; $(remote_environment); test -d /srv/frameworks-dev/workspaces; test -w /srv/frameworks-dev/workspaces/$remote_user; test -w /srv/frameworks-dev/cache; command -v git docker flock rsync setsid go node pnpm >/dev/null; docker info >/dev/null; node_major=\$(node -p 'process.versions.node.split(\".\")[0]'); if [[ \$node_major != 24 ]]; then printf '%s\\n' 'remote-dev: Node 24 is required; initialize it with: scripts/remote-dev.sh run <slot> pnpm runtime set node 24 -g' >&2; exit 1; fi; printf 'host=%s\\nuser=%s\\ncpus=%s\\nnode=%s\\nworkspace=%s\\n' \"\$(hostnamectl --static)\" \"\$(id -un)\" \"\$(nproc)\" \"\$(node --version)\" /srv/frameworks-dev/workspaces/$remote_user"
    # shellcheck disable=SC2029
    ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$doctor_script")"
    ;;
  sync)
    require_command rsync
    resolve_slot "${1:-}"
    initialize_slot
    exclude_file=$(mktemp "${TMPDIR:-/tmp}/frameworks-remote-dev-excludes.XXXXXX")
    trap 'rm -f "$exclude_file"' EXIT
    git -C "$repo_root" ls-files --others --ignored --exclude-standard --directory >"$exclude_file"
    rsync --archive --compress --delete \
      --exclude-from="$exclude_file" \
      --exclude='/.git' \
      --exclude='/.stack' \
      --exclude='config/env/secrets.env' \
      --exclude='*.agekey' \
      -e "ssh -o BatchMode=yes -o ConnectTimeout=8 -o ControlMaster=no -o ControlPath=none -p $remote_port" \
      "$repo_root/" "$remote_target:$remote_repo/"
    # STACK_SCENARIOS=affected and make test-affected compare the workspace with
    # this checkout's master, which may hold commits origin lacks.
    # shellcheck disable=SC2029
    if synced_base=$(git -C "$repo_root" merge-base HEAD master 2>/dev/null); then
      ssh "${ssh_args[@]}" "$remote_target" "git -C $(printf '%q' "$remote_repo") update-ref refs/frameworks/synced-base $synced_base"
    else
      ssh "${ssh_args[@]}" "$remote_target" "git -C $(printf '%q' "$remote_repo") update-ref -d refs/frameworks/synced-base"
    fi
    printf 'Synced %s to %s:%s\n' "$repo_root" "$remote_target" "$remote_repo"
    ;;
  run|submit)
    resolve_slot "${1:-}"
    shift || true
    job_class=auto
    max_wait=0
    while (( $# )); do
      case $1 in
        --class) job_class=${2:-}; shift 2 || die "--class needs a value" ;;
        --max-wait) max_wait=${2:-}; shift 2 || die "--max-wait needs a value" ;;
        --) shift; break ;;
        *) break ;;
      esac
    done
    [[ $job_class =~ ^(auto|gate|stack|job|short)$ ]] || die "--class must be gate, stack, job or short"
    [[ $max_wait =~ ^[0-9]{1,7}$ ]] || die "--max-wait must be a number of seconds"
    [[ $# -gt 0 ]] || die "$action requires a command"
    minimum_free_gb=${REMOTE_DEV_MIN_FREE_GB:-48}
    [[ $minimum_free_gb =~ ^[1-9][0-9]{0,3}$ ]] || die "REMOTE_DEV_MIN_FREE_GB must be a positive integer below 10000"
    printf -v quoted_command '%q ' "$@"
    remote_script=$(cat <<EOF
set -e
umask 0002
cd $(printf '%q' "$remote_repo")
$(remote_environment "$@")
[[ -f scripts/remote-dev-jobs.sh ]] || { printf '%s\\n' 'remote-dev: this slot predates durable jobs; run scripts/remote-dev.sh sync $slot first' >&2; exit 2; }
export REMOTE_DEV_BASE=/srv/frameworks-dev REMOTE_DEV_MEMINFO=/proc/meminfo REMOTE_DEV_MIN_FREE_GB=$minimum_free_gb
export REMOTE_DEV_JOB_TMP=$(printf '%q' "/srv/frameworks-dev/cache/$remote_user/job-tmp")
exec bash scripts/remote-dev-jobs.sh submit $(printf '%q' "$slot") $job_class $max_wait -- $quoted_command
EOF
)
    # shellcheck disable=SC2029
    job_id=$(ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$remote_script")") || exit $?
    [[ -n $job_id ]] || die "the host returned no job id"
    if [[ $action == submit ]]; then
      printf '%s\n' "$job_id"
      exit 0
    fi
    printf 'remote-dev: job %s (scripts/remote-dev.sh attach %s reconnects; cancel %s stops it)\n' "$job_id" "$job_id" "$job_id" >&2
    attach_job "$job_id"
    ;;
  attach)
    [[ $# == 1 ]] || die "attach requires a job id"
    attach_job "$1"
    ;;
  status)
    (( $# <= 1 )) || die "status takes at most one job id"
    host_jobs status "$@"
    ;;
  cancel)
    [[ $# == 1 ]] || die "cancel requires a job id"
    host_jobs cancel "$1"
    ;;
  queue)
    host_jobs queue
    ;;
  storage)
    resolve_slot "${1:-}"
    shift || true
    if [[ ${1:-} == --usage ]]; then
      [[ $# == 1 ]] || die '--usage is read-only and cannot be combined with maintenance options'
      usage_script=$(cat "$repo_root/scripts/remote-dev-usage.py")
      remote_script="set -e; cd $(printf '%q' "$remote_repo"); exec python3 -c $(printf '%q' "$usage_script")"
      # Use the caller's audit so diagnostics also work against an older slot.
      # shellcheck disable=SC2029
      ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$remote_script")"
      exit
    fi
    quoted_command=''
    if (( $# )); then printf -v quoted_command '%q ' "$@"; fi
    remote_script="set -e; cd $(printf '%q' "$remote_repo"); exec python3 scripts/remote-dev-storage.py $quoted_command"
    # shellcheck disable=SC2029
    ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$remote_script")"
    ;;
  shell)
    resolve_slot "${1:-}"
    remote_script="cd $(printf '%q' "$remote_repo"); $(remote_environment); exec \"\$SHELL\" -l"
    ssh -t "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$remote_script")"
    ;;
  path)
    resolve_slot "${1:-}"
    printf '%s:%s\n' "$remote_target" "$remote_repo"
    ;;
  ssh-config)
    cat <<EOF
Host frameworks-remotedev
  HostName $remote_host
  Port $remote_port
  User $remote_user
  IdentitiesOnly yes
EOF
    ;;
  -h|--help|help)
    usage
    ;;
  *)
    usage >&2
    die "unknown action: $action"
    ;;
esac
