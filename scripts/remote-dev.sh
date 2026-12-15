#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: scripts/remote-dev.sh <doctor|sync|run|storage|shell|path|ssh-config> [slot] [command...]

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
export PATH="\$PNPM_HOME/bin:\$PNPM_HOME:\$HOME/go/bin:\$CARGO_HOME/bin:\$PATH"
mkdir -p "\$GOCACHE" "\$GOMODCACHE" "\$PNPM_HOME/bin" "\$PNPM_STORE_DIR" "\$CARGO_HOME"
# Molecule and the ansible-core release CI pins live in a virtualenv. Only its
# Molecule and Ansible commands go first on PATH: its python3 must not replace
# the host's for every other job.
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
    printf 'Synced %s to %s:%s\n' "$repo_root" "$remote_target" "$remote_repo"
    ;;
  run)
    resolve_slot "${1:-}"
    shift || true
    [[ $# -gt 0 ]] || die "run requires a command"
    minimum_free_gb=${REMOTE_DEV_MIN_FREE_GB:-48}
    [[ $minimum_free_gb =~ ^[1-9][0-9]{0,3}$ ]] || die "REMOTE_DEV_MIN_FREE_GB must be a positive integer below 10000"
    # Memory each occupied heavy-job slot keeps available on the 62 GB host.
    minimum_free_memory_gb=16
    printf -v quoted_command '%q ' "$@"
    remote_script=$(cat <<EOF
set -e
umask 0002
cd $(printf '%q' "$remote_repo")
$(remote_environment)
bash scripts/remote-dev-preflight.sh $quoted_command || exit \$?
exec {admission_fd}>/srv/frameworks-dev/cache/.admission.lock
flock "\$admission_fd"
# Containers of a job runner that no longer exists keep their memory until
# removed (scripts/remote-dev-job.sh labels them with boot, pid and start time).
if command -v docker >/dev/null 2>&1 && read -r boot_id </proc/sys/kernel/random/boot_id; then
  while read -r container owner; do
    IFS=/ read -r owner_boot owner_pid owner_start <<<"\$owner"
    if [[ \$owner_boot == "\$boot_id" && \$owner_pid =~ ^[0-9]+$ && -r /proc/\$owner_pid/stat ]] &&
      [[ \$(awk '{print \$22}' "/proc/\$owner_pid/stat" 2>/dev/null) == "\$owner_start" ]]; then
      continue
    fi
    docker rm -fv "\$container" >/dev/null 2>&1 || true
  done < <(docker ps -a --filter label=frameworks.remote-dev.runner --format '{{.ID}} {{.Label "frameworks.remote-dev.runner"}}' 2>/dev/null || true)
fi
for lock in /srv/frameworks-dev/cache/.heavy-1.lock /srv/frameworks-dev/cache/.heavy-2.lock /srv/frameworks-dev/cache/.heavy-3.lock; do
  exec {lock_fd}>"\$lock"
  if flock -n "\$lock_fd"; then
    occupied_slots=1
    for probe in /srv/frameworks-dev/cache/.heavy-1.lock /srv/frameworks-dev/cache/.heavy-2.lock /srv/frameworks-dev/cache/.heavy-3.lock; do
      [[ \$probe != "\$lock" ]] || continue
      exec {probe_fd}>"\$probe"
      if ! flock -n "\$probe_fd"; then occupied_slots=\$((occupied_slots + 1)); fi
      exec {probe_fd}>&-
    done
    required_gb=\$(( $minimum_free_gb * occupied_slots ))
    available_kb=\$(df -Pk . | awk 'NR == 2 {print \$4}')
    if [[ ! \$available_kb =~ ^[0-9]+$ ]] || (( available_kb * 1024 < required_gb * 1000000000 )); then
      printf 'remote-dev: workspace disk is below %s GB free for %s occupied heavy-job slots; run scripts/remote-dev.sh storage %s --apply before retrying\\n' "\$required_gb" "\$occupied_slots" $(printf '%q' "$slot") >&2
      exit 75
    fi
    # A job's database engines (tmpfs data) and compilers keep growing after
    # admission, so every occupied slot keeps its own memory budget available.
    required_memory_gb=\$(( $minimum_free_memory_gb * occupied_slots ))
    available_memory_kb=\$(awk '\$1 == "MemAvailable:" {print \$2}' /proc/meminfo)
    if [[ ! \$available_memory_kb =~ ^[0-9]+$ ]] || (( available_memory_kb * 1024 < required_memory_gb * 1000000000 )); then
      printf 'remote-dev: host memory is below %s GB available for %s occupied heavy-job slots; retry after a heavy job finishes\\n' "\$required_memory_gb" "\$occupied_slots" >&2
      exit 75
    fi
    flock -u "\$admission_fd"
    exec {admission_fd}>&-
    mkdir -p .stack
    touch .stack/last-job
    exec bash scripts/remote-dev-job.sh $(printf '%q' "/srv/frameworks-dev/cache/$remote_user/job-tmp") $quoted_command
  fi
  exec {lock_fd}>&-
done
printf '%s\\n' 'remote-dev: all heavy-job slots are occupied; retry after one finishes' >&2
exit 75
EOF
)
    # shellcheck disable=SC2029
    ssh "${ssh_args[@]}" "$remote_target" "bash -lc $(printf '%q' "$remote_script")"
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
