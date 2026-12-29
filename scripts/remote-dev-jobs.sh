#!/usr/bin/env bash
# Durable remote-dev jobs on the remote-dev host.
#
#   submit <slot> <auto|gate|stack|job|short> <max-wait-seconds> -- <command...>
#                                     (run inside the slot checkout; 0 waits without limit)
#   attach <job> [byte-offset]
#   exitcode <job>
#   status [job]
#   cancel <job>
#   queue
#
# A job is a directory under $REMOTE_DEV_BASE/cache/jobs/<user>/<job>:
#   meta         submission facts (shell-quoted assignments)
#   argv         the command, NUL separated
#   bin/         the remote-dev host scripts as they were at submission
#   events.log   append-only: submitted, admitted, ended rc=N, cancel requests
#   output.log   append-only command output; every attempt starts with a header
#   supervisor   "<pid> <process start time> <boot id>" of the supervising process
#   state        preflight | queued: <position and reason> | running in lane <a|b>
#   memory       "<now> <peak>" kB the running job holds (see Memory admission)
#   tree/        the job's own checkout of the slot as it was at submission; from
#                admission a link to the run path it moved to (see Job trees)
#   tree.next    that link while the tree moves
#   tree.lock    held by the supervisor that works in tree/
#   kept         compose projects still up from tree/, which keep it (STACK_KEEP)
#   stack/       the stack diagnostics of the tree's .stack once the tree is gone
#   stack-left-out what of the tree's .stack was not kept in stack/, and why
#   exit         the exit code, written last
#
# Job trees. A queued job can wait for hours, and a job that ran straight from
# its slot changed under every later sync of that slot. So submission checks out
# the slot's HEAD as a Git worktree in tree/ and copies over the slot's modified
# and untracked files (what sync mirrored there); deletions carry over too. At
# admission the tree moves to run-N beside the slot's checkout, the lowest N no
# tree holds, and the job runs there; the slot can be synced again at once. A job ends by
# moving the diagnostics in the tree's .stack into stack/ and removing the tree,
# whatever its exit code. A tree stays only while a compose project brought up from it runs (its
# containers' working_dir label names the tree): a later stack job of the same
# slot then runs in that tree, brought to its own submitted state first, and the
# tree goes when a job ends with no stack up from it. Every submission releases
# the trees of jobs that ended without doing so (a lost supervisor, a stack
# removed from outside a job).
#
# The supervisor runs in its own session with SIGHUP ignored, so a dropped SSH
# connection ends only the attach that was watching it. Stopping a job is an
# explicit cancel, which reaches the command's own teardown through TERM.
set -uo pipefail
# The queue and job directories are shared by every developer account.
umask 0002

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
    [[ -f $dir/exit && ! -e $dir/tree ]] && rm -rf -- "$dir"
  done < <(find "$jobs_root/$user_name" -mindepth 2 -maxdepth 2 -name events.log -mtime +"$retention_days" 2>/dev/null)
}

# Copies the working-tree changes of checkout $1 against its HEAD (modified and
# untracked files, deletions) into checkout $2, which holds that HEAD.
apply_changes() {
  local from=$1 to=$2
  (
    cd "$from" || exit 1
    { git ls-files -z --others --exclude-standard && git diff -z --name-only --no-renames --diff-filter=d HEAD; } |
      xargs -0r cp -a --parents -t "$to" &&
      git diff -z --name-only --no-renames --diff-filter=D HEAD | (cd "$to" && xargs -0r rm -f --)
  )
}

# Creates $job_dir/tree from the slot checkout in the working directory.
create_tree() {
  local head
  head=$(git rev-parse --verify HEAD 2>/dev/null) || {
    printf 'remote-dev: %s is not a Git checkout with a commit; run scripts/remote-dev.sh sync %s first\n' "$PWD" "$slot" >&2
    return 1
  }
  git worktree add --quiet --detach "$job_dir/tree" "$head" >/dev/null &&
    apply_changes "$PWD" "$job_dir/tree" &&
    head_commit=$head
}

# Stack files that outlive one run and belong to the slot: scheduling durations,
# the scenarios each stack slot's last run failed (STACK_SCENARIOS=failed) and
# the staging edge release journal, which stops the next staging run while an
# earlier one has not put the release targets back. Copies them from checkout $1
# to checkout $2; with $3 = keep, files already in $2 stay. The journal follows
# $1 both ways: a run that put the targets back removed it.
stack_journal=staging-edge-release-open.json
carry_stack_state() {
  local from=$1/.stack to=$2/.stack file
  [[ -d $from ]] || return 0
  [[ ${3:-} == keep || -e $from/$stack_journal ]] || rm -f -- "$to/$stack_journal"
  (
    cd "$from" || exit 0
    for file in scenario-durations.tsv ./*-scenario-durations.tsv "$stack_journal" slot-*/failed-scenarios.txt; do
      file=${file#./}
      [[ -f $file ]] || continue
      [[ ${3:-} == keep && -e $to/$file ]] && continue
      mkdir -p "$to/$(dirname "$file")" && cp -p "$file" "$to/$file"
    done
  )
}

# Stack evidence keeps diagnostics only: logs, result tables, a staging run's
# fault records and the text files of the runner's per-scenario state, each
# file within a bound. Build outputs (bin, the Mist build and its context, the
# release packages and media scenarios fetch into runner-state), caches,
# certificates and generated secrets go with the tree.
stack_evidence_file_bytes=$((16 * 1024 * 1024))
stack_compose_log_bytes=$((512 * 1024 * 1024))

# Moves regular file $1 to $2 when it is at most $4 bytes; otherwise prints
# label $3 with the reason it stays out.
keep_evidence_file() {
  local size
  if [[ -L $1 || ! -f $1 ]]; then
    printf '%s (not a regular file)\n' "$3"
    return
  fi
  size=$(stat -c %s -- "$1")
  if ((size > $4)); then
    printf '%s (%s MB, over the %s MB bound for one file)\n' "$3" "$((size / 1048576))" "$(($4 / 1048576))"
    return
  fi
  mkdir -p -- "${2%/*}" && mv -f -- "$1" "$2"
}

# Moves the text files of directory $1 into $2. Binary files (packages,
# executables, media) stay out and are counted per directory; a text file over
# the bound is named. Secrets are never kept. Prints what it leaves out, each
# line prefixed by $3.
keep_text_files() {
  local from=$1 to=$2 prefix=$3 file rel name size key
  local -A binary_files=() binary_bytes=()
  while IFS= read -r -d '' file; do
    rel=${file#"$from"/}
    name=${rel##*/}
    case $name in
      *.jwt | *.cookies | *.jar | *.env | *.key | *.pem | *.crt | *.p12) continue ;;
    esac
    size=$(stat -c %s -- "$file")
    if ((size > 0)) && ! LC_ALL=C grep -qI . -- "$file" 2>/dev/null; then
      key=${rel%/*}
      [[ $key == "$rel" ]] && key=.
      binary_files[$key]=$((${binary_files[$key]:-0} + 1))
      binary_bytes[$key]=$((${binary_bytes[$key]:-0} + size))
      continue
    fi
    keep_evidence_file "$file" "$to/$rel" "$prefix$rel" "$stack_evidence_file_bytes"
  done < <(find "$from" -type f -print0)
  for key in "${!binary_files[@]}"; do
    name=files
    ((binary_files[$key] > 1)) || name='file'
    printf '%s%s: %s binary %s, %s MB (packages, executables or media, not diagnostics)\n' \
      "$prefix" "${key%.}" "${binary_files[$key]}" "$name" "$((binary_bytes[$key] / 1048576))"
  done
}

# Moves the diagnostics of run state directory $1 (a stack slot's, or a staging
# run's) into $2; prints, one line each and prefixed by $3, the unknown and
# oversized entries left out. A staging run's faults/ is what
# run-disruptive.sh restore reads after a killed run.
keep_run_evidence() {
  local from=$1 to=$2 prefix=$3 entry name
  for entry in "$from"/* "$from"/.[!.]*; do
    [[ -e $entry || -L $entry ]] || continue
    name=${entry##*/}
    case $name in
      bin | certs | mist | mist-context | secrets.env | stack.env | reset.yml | ready | ready-services | \
        sdk-venv | operator.jar | login.*) ;;
      runner-state | scenario-logs | faults)
        if [[ -L $entry || ! -d $entry ]]; then
          printf '%s%s (not a directory)\n' "$prefix" "$name"
        else
          keep_text_files "$entry" "$to/$name" "$prefix$name/"
        fi
        ;;
      compose.log) keep_evidence_file "$entry" "$to/$name" "$prefix$name" "$stack_compose_log_bytes" ;;
      *.log | *.tsv | *.txt | *.json) keep_evidence_file "$entry" "$to/$name" "$prefix$name" "$stack_evidence_file_bytes" ;;
      *) printf '%s%s (not stack evidence)\n' "$prefix" "$name" ;;
    esac
  done
}

# Moves the diagnostics of stack state directory $1 (a checkout's .stack) into
# $2; prints, one line each, the unknown and oversized entries left out.
keep_stack_evidence() {
  local from=$1 to=$2 entry name
  for entry in "$from"/* "$from"/.[!.]*; do
    [[ -e $entry || -L $entry ]] || continue
    name=${entry##*/}
    # slot-N: a stack slot; <cluster>-<UTC time>-<pid>: a staging run (verify-target.sh).
    if [[ $name =~ ^(slot-[0-9]+|[a-z0-9-]+-[0-9]{8}T[0-9]{6}Z-[0-9]+)$ && -d $entry && ! -L $entry ]]; then
      keep_run_evidence "$entry" "$to/$name" "$name/"
      continue
    fi
    case $name in
      last-job | edge-dist.lock) ;;
      *.log | *.tsv | *.txt | *.json) keep_evidence_file "$entry" "$to/$name" "$name" "$stack_evidence_file_bytes" ;;
      *) printf '%s (not stack evidence)\n' "$name" ;;
    esac
  done
}

# Prints the compose projects with containers brought up from directory $1;
# fails when Docker cannot answer.
stack_projects_from() {
  command -v docker >/dev/null 2>&1 || return 0
  local want listing project dir
  want=$(readlink -m "$1")
  listing=$(docker ps -a --filter label=com.docker.compose.project.working_dir \
    --format '{{.Label "com.docker.compose.project"}} {{.Label "com.docker.compose.project.working_dir"}}' 2>/dev/null) ||
    return 1
  while read -r project dir; do
    if [[ -n $dir && $(readlink -m "$dir") == "$want" ]]; then printf '%s\n' "$project"; fi
  done <<<"$listing" | sort -u
}

# Releases the tree of job directory $1, whose tree.lock the caller holds: the
# diagnostics of its .stack move into $2/stack, the slot keeps its lasting stack files, and Git
# forgets the worktree. Returns 1, recording the projects in $1/kept, while a
# stack brought up from the tree still runs; 2 when the tree could not go.
release_tree() {
  local owner=$1 evidence=$2 tree=$1/tree projects slot_repo real
  if [[ ! -d $tree ]]; then
    rm -f -- "$owner/kept" "$owner/tree.next"
    [[ ! -L $tree ]] || rm -f -- "$tree"
    return 0
  fi
  real=$(readlink -f "$tree")
  if ! projects=$(stack_projects_from "$tree"); then
    projects='(unknown: docker ps failed)'
  fi
  if [[ -n $projects ]]; then
    write_atomically "$owner/kept" "$projects"
    return 1
  fi
  slot_repo=$(git -C "$tree" rev-parse --path-format=absolute --git-common-dir 2>/dev/null)
  slot_repo=${slot_repo%/.git}
  [[ -z $slot_repo || ! -d $slot_repo ]] || carry_stack_state "$tree" "$slot_repo"
  if [[ -d $tree/.stack ]]; then
    keep_stack_evidence "$tree/.stack" "$evidence/stack" >>"$evidence/stack-left-out"
    [[ -s $evidence/stack-left-out ]] || rm -f -- "$evidence/stack-left-out"
  fi
  if ! rm -rf -- "$real" 2>/dev/null; then
    chmod -R u+w -- "$real" 2>/dev/null
    rm -rf -- "$real" 2>/dev/null || return 2
  fi
  rm -f -- "$tree"
  [[ -z $slot_repo || ! -d $slot_repo ]] || git -C "$slot_repo" worktree prune 2>/dev/null
  rm -f "$owner/kept"
  return 0
}

# Whether a process works in directory $1: a job command that outlived its
# supervisor (killed outright) still runs in its tree.
tree_in_use() {
  local cwd target
  for cwd in /proc/[0-9]*/cwd; do
    target=$(readlink "$cwd" 2>/dev/null) || continue
    [[ $target == "$1" || $target == "$1"/* ]] && return 0
  done
  return 1
}

# Releases the trees of this account's jobs that ended without releasing them:
# a supervisor killed outright, or a kept stack removed from outside a job.
reap_trees() {
  local dir fd
  for dir in "$jobs_root/$user_name"/*/; do
    dir=${dir%/}
    # A supervisor lost while it moved the tree to its run path.
    if [[ -L $dir/tree.next ]]; then
      if [[ -e $dir/tree || -L $dir/tree ]]; then rm -f -- "$dir/tree.next"; else mv -- "$dir/tree.next" "$dir/tree"; fi
    fi
    [[ -d $dir/tree && -f $dir/supervisor ]] || continue
    supervisor_alive "$dir" && continue
    tree_in_use "$(readlink -m "$dir/tree")" && continue
    exec {fd}>"$dir/tree.lock"
    if flock -n "$fd" && release_tree "$dir" "$dir"; then
      printf '%s tree released after the job ended\n' "$(now_iso)" >>"$dir/events.log"
    fi
    exec {fd}>&-
  done
}

# Whether a command brings up, uses or removes a stack slot.
uses_stack() {
  case " $* " in
    *verify-stack* | *scripts/stack/* | *stack-up* | *stack-down* | *STACK_REUSE=1*) return 0 ;;
  esac
  return 1
}

meta_value() {
  sed -n "s/^$2=//p" "$1/meta"
}

# A stack job runs in the tree a finished job of its slot kept for a stack that
# is still up, as it ran in the slot itself before job trees: compose's working
# directory, the bind mounts and the stack slot's ownership all name that tree.
# The kept tree is first brought to this job's own tree. Sets run_tree and
# tree_owner when it does.
adopt_kept_tree() {
  local kept owner fd
  # The most recently kept tree first.
  while read -r _ kept; do
    owner=${kept%/kept}
    [[ $owner != "$job_dir" && -d $owner/tree && $(meta_value "$owner" slot) == "$slot" ]] || continue
    exec {fd}>"$owner/tree.lock"
    flock -n "$fd" || { exec {fd}>&-; continue; }
    if ! (cd "$owner/tree" && git checkout --quiet --detach --force "$head_commit" && git clean -fdq) ||
      ! apply_changes "$tree" "$owner/tree"; then
      event "could not bring the stack tree kept by ${owner##*/} to this job's tree; running in its own tree"
      exec {fd}>&-
      continue
    fi
    carry_stack_state "$tree" "$owner/tree" keep
    rm -rf -- "$tree"
    git -C "$repo" worktree prune 2>/dev/null
    run_tree=$(readlink -f "$owner/tree")
    tree_owner=$owner
    adopted_fd=$fd
    event "running in the stack tree kept by ${owner##*/}"
    printf 'remote-dev: running in the stack tree that job %s kept (%s)\n' "${owner##*/}" "$run_tree"
    return 0
  done < <(stat -c '%Y %n' "$jobs_root/$user_name"/*/kept 2>/dev/null | sort -rn)
}

# A job runs at a path its slot reuses: run-N beside the slot's checkout, N the
# lowest free. Go keys compiled packages and test results by package directory,
# so a new path per job rebuilt and retested every package the job touched.
# The tree moves there at admission and tree/ in the job directory links to
# it; a job whose tree cannot move runs where it is. A tree kept for a stack
# keeps its run path, so a job of the slot beside it takes the next one.
move_to_run_path() {
  local slot_dir=${repo%/*} lock_fd n
  [[ ! -L $job_dir/tree ]] || { run_tree=$(readlink -f "$job_dir/tree"); return 0; }
  exec {lock_fd}>"$slot_dir/.run-paths.lock" || return 0
  if flock -w 60 "$lock_fd"; then
    n=0
    while [[ -e $slot_dir/run-$n || -L $slot_dir/run-$n ]]; do n=$((n + 1)); done
    if ln -s "$slot_dir/run-$n" "$job_dir/tree.next" &&
      git -C "$repo" worktree move "$job_dir/tree" "$slot_dir/run-$n" 2>/dev/null; then
      mv -- "$job_dir/tree.next" "$job_dir/tree"
      run_tree=$slot_dir/run-$n
      event "running at $run_tree"
    else
      rm -f -- "$job_dir/tree.next"
      event "could not move the tree to $slot_dir/run-$n; running in $run_tree"
    fi
  fi
  exec {lock_fd}>&-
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
  [[ $class =~ ^(auto|gate|stack|job|short)$ ]] || fail "unknown job class: $class (gate, stack, job or short)" 2
  [[ $max_wait =~ ^[0-9]{1,7}$ ]] || fail "invalid maximum wait: $max_wait" 2
  [[ ${1:-} == -- ]] && shift
  (($#)) || fail "submit requires a command"
  mkdir -p "$jobs_root/$user_name" || fail "cannot create $jobs_root/$user_name"
  prune_jobs
  reap_trees
  id="$(date -u +%Y%m%dT%H%M%SZ)-$slot-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
  job_dir=$jobs_root/$user_name/$id
  mkdir -p "$job_dir/bin" || fail "cannot create $job_dir"
  local script_dir head_commit=''
  script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
  cp "$script_dir"/remote-dev-jobs.sh "$script_dir"/remote-dev-job.sh "$script_dir"/remote-dev-preflight.sh "$job_dir/bin/" ||
    fail "cannot copy the job scripts into $job_dir"
  if ! create_tree; then
    rm -rf -- "$job_dir"
    git worktree prune 2>/dev/null
    fail "cannot check out the job's own tree of $PWD"
  fi
  printf '%s\0' "$@" >"$job_dir/argv"
  commit=$head_commit
  [[ -z $(git status --porcelain --untracked-files=no 2>/dev/null | head -1) ]] || commit="$commit+changes"
  {
    printf 'id=%q\nuser=%q\nslot=%q\nrepo=%q\ntree=%q\nhead_commit=%q\ncommit=%q\nclass=%q\nmax_wait=%q\nsubmitted=%q\n' \
      "$id" "$user_name" "$slot" "$PWD" "$job_dir/tree" "$head_commit" "$commit" "$class" "$max_wait" "$(date +%s)"
    printf 'command=%q\n' "$*"
  } >"$job_dir/meta"
  : >"$job_dir/output.log"
  event "submitted slot=$slot class=$class commit=$commit"
  if ! (launch_supervisor); then
    rm -rf -- "$job_dir"
    git worktree prune 2>/dev/null
    fail "job supervisor for $id did not start"
  fi
  printf '%s\n' "$id"
}

# ---------------------------------------------------------------------------
# Admission queue
#
# One FIFO queue admits every job. A ticket waits in $queue_dir/tickets, named
# by its sequence number; its supervisor polls every two seconds on the host,
# so no SSH session waits and nothing waits on a lock without a timeout.
#
# Classes say what a job needs:
#   gate   a whole lane; one gate at a time (prepush, full make test, schema
#          migrations: their database fixtures exhausted host memory together)
#   stack  a whole lane; never beside a gate (stack edges sized their capacity
#          from host-wide CPU, so a gate's load refused their placements)
#   job    a whole lane (the default for anything not recognized below)
#   short  no lane of its own (one package's tests, a single scenario, a build)
# The head ticket is admitted first. A short ticket may pass a head that waits
# for a lane or an exclusion rule, never one that waits for memory or disk.
#
# Lane A holds .heavy-1.lock and lane B .heavy-2.lock exclusively; short jobs
# share .heavy-3.lock. Scripts that still take those locks directly see the
# queue's jobs as occupied slots, and the queue sees theirs.
# ---------------------------------------------------------------------------
queue_dir=$base/cache/queue
queue_poll_seconds=${REMOTE_DEV_QUEUE_POLL_SECONDS:-2}

queue_lock() {
  mkdir -p "$queue_dir/tickets" "$queue_dir/running"
  exec {queue_fd}>"$queue_dir/.lock"
  flock -w 10 "$queue_fd"
}

queue_unlock() {
  exec {queue_fd}>&-
}

record_alive() {
  local pid start boot current_boot
  read -r pid start boot || return 1
  read -r current_boot </proc/sys/kernel/random/boot_id || return 1
  [[ $boot == "$current_boot" && $(process_start "$pid") == "$start" ]]
}

# Tickets and running records hold "<pid> <start> <boot>" on their first line;
# one whose supervisor no longer exists is dropped.
prune_queue() {
  local file
  for file in "$queue_dir"/tickets/* "$queue_dir"/running/*; do
    [[ -f $file ]] || continue
    record_alive <"$file" || rm -f -- "$file"
  done
}

# Field <n> (1-based) of the second line of a record: "<job dir> <class> <lane> <since>".
record_field() {
  sed -n 2p "$1" | awk -v n="$2" '{print $n}'
}

classify() {
  local command=" $* "
  case $command in
    *verify-stack* | *scripts/stack/*) echo stack ;;
    *verify-prepush* | *verify-schema-migrations* | *" make test "* | *" make verify "*) echo gate ;;
    *) echo job ;;
  esac
}

# Prints the pid and command of whoever holds a lock file, from /proc/locks.
# Prints the oldest process that has a lock file open: a lock taken through
# bash's flock on a file descriptor outlives the flock process /proc/locks
# names. Other accounts' descriptors are not visible; /proc/locks names those.
lock_holder() {
  local path inode pid='' candidate
  path=$(readlink -f "$1")
  pid=$(for candidate in $(find /proc/[0-9]*/fd -maxdepth 1 -lname "$path" 2>/dev/null | cut -d/ -f3 | sort -u); do
    printf '%s %s\n' "$(process_start "$candidate")" "$candidate"
  done | sort -n | awk 'NF == 2 {print $2; exit}')
  if [[ -z $pid ]]; then
    inode=$(stat -c %i "$1" 2>/dev/null) || return 0
    pid=$(awk -v inode="$inode" '$2 != "->" {split($6, id, ":"); if (id[3] == inode) {print $5; exit}}' /proc/locks 2>/dev/null)
  fi
  if [[ -z $pid ]]; then
    printf 'an unknown process'
    return 0
  fi
  printf 'pid %s (%s)' "$pid" "$( (tr '\0' ' ' <"/proc/$pid/cmdline") 2>/dev/null | cut -c1-80)"
}

lock_free() {
  local fd
  exec {fd}>"$1"
  if flock -n "$fd"; then
    exec {fd}>&-
    return 0
  fi
  exec {fd}>&-
  return 1
}

remove_orphan_containers() {
  # Containers of a job runner that no longer exists keep their memory until
  # removed (scripts/remote-dev-job.sh labels them with boot, pid and start time).
  command -v docker >/dev/null 2>&1 || return 0
  local boot_id container owner owner_boot owner_pid owner_start
  read -r boot_id </proc/sys/kernel/random/boot_id || return 0
  while read -r container owner; do
    IFS=/ read -r owner_boot owner_pid owner_start <<<"$owner"
    if [[ $owner_boot == "$boot_id" && $owner_pid =~ ^[0-9]+$ && $(process_start "$owner_pid") == "$owner_start" ]]; then
      continue
    fi
    docker rm -fv "$container" >/dev/null 2>&1 || true
  done < <(docker ps -a --filter label=frameworks.remote-dev.runner --format '{{.ID}} {{.Label "frameworks.remote-dev.runner"}}' 2>/dev/null || true)
}

# ---------------------------------------------------------------------------
# Memory admission
#
# Every class has a memory budget: the largest peak measured over its last 20
# finished jobs (memory-history) plus a quarter, never below the class floor
# below and never above a lane slice's 28 GiB MemoryMax. The floors come from
# peaks measured on the host (a stack held 4.0 GB, a short go test with its
# database 4.5 GB) with room for what is not attributed to a job, such as
# docker build inside dockerd; a run of trivial jobs cannot lower a class's
# budget under its floor. A job is admitted when MemAvailable
# covers its own budget plus what each running job may still grow into: its
# budget less what it holds now. MemAvailable already leaves out what running
# jobs hold, so that part is not counted again. A running job that has not
# measured itself yet (one started by the scripts before this rule) keeps its
# whole budget.
# ---------------------------------------------------------------------------
memory_sample_seconds=${REMOTE_DEV_MEMORY_SAMPLE_SECONDS:-15}
lane_memory_max_kb=$((28 * 1024 * 1024))
# Short jobs beside the lanes; more would take CPU from the stacks and gates.
short_job_cap=2

floor_memory_budget_kb() {
  case $1 in
    gate) echo $((24 * 1000000)) ;;
    job) echo $((12 * 1000000)) ;;
    stack) echo $((8 * 1000000)) ;;
    *) echo $((6 * 1000000)) ;;
  esac
}

memory_budget_kb() {
  local budget floor
  floor=$(floor_memory_budget_kb "$1")
  budget=$(awk -v class="$1" '$2 == class {print $3}' "$queue_dir/memory-history" 2>/dev/null | tail -n 20 |
    awk '{if ($1 > max) max = $1} END {print int(max * 1.25)}')
  ((budget > floor)) || budget=$floor
  ((budget > lane_memory_max_kb)) && budget=$lane_memory_max_kb
  echo "$budget"
}

# The memory running record $1 may still take: its class budget less what its
# job measured it holds now.
memory_reserve_kb() {
  local job_dir class budget current=0
  job_dir=$(record_field "$1" 1)
  class=$(record_field "$1" 2)
  budget=$(memory_budget_kb "$class")
  [[ -f $job_dir/memory ]] && read -r current _ <"$job_dir/memory"
  [[ $current =~ ^[0-9]+$ ]] || current=0
  ((current >= budget)) && echo 0 || echo $((budget - current))
}

# Memory anonymous or in tmpfs (kB) of the processes under the runner $1 and of
# the containers the job started: through the runner's docker shim, or as a
# compose project from its tree. Page cache is left out: MemAvailable counts it
# as available.
job_memory_kb() {
  local runner=$1 total=0 pid id dir owner boot stat
  local -A children=()
  while read -r pid parent; do children[$parent]+=" $pid"; done < <(
    awk '{pid = $1; sub(/^.*\) /, ""); print pid, $2}' /proc/[0-9]*/stat 2>/dev/null)
  local pending=$runner descendants=''
  while [[ -n ${pending// /} ]]; do
    read -r pid pending <<<"$pending"
    descendants+=" $pid"
    pending+=" ${children[$pid]:-}"
  done
  for pid in $descendants; do
    total=$((total + $(awk '/^Pss_(Anon|Shmem):/ {s += $2} END {print s + 0}' "/proc/$pid/smaps_rollup" 2>/dev/null || echo 0)))
  done
  if command -v docker >/dev/null 2>&1; then
    read -r boot </proc/sys/kernel/random/boot_id
    owner="$boot/$runner/$(process_start "$runner")"
    while read -r id dir; do
      [[ $dir == "$owner" || ( -n ${run_tree:-} && $(readlink -m "$dir") == "$(readlink -m "$run_tree")" ) ]] || continue
      for stat in /sys/fs/cgroup/*/docker-"$id".scope/memory.stat /sys/fs/cgroup/*/*/docker-"$id".scope/memory.stat; do
        [[ -r $stat ]] || continue
        total=$((total + $(awk '$1 == "anon" || $1 == "shmem" {s += $2} END {print int(s / 1024)}' "$stat")))
        break
      done
    done < <(docker ps --no-trunc --format '{{.ID}} {{.Label "frameworks.remote-dev.runner"}}' \
      --filter label=frameworks.remote-dev.runner 2>/dev/null
    docker ps --no-trunc --format '{{.ID}} {{.Label "com.docker.compose.project.working_dir"}}' \
      --filter label=com.docker.compose.project.working_dir 2>/dev/null)
  fi
  echo "$total"
}

# Writes "<now kB> <peak kB>" to $job_dir/memory while the runner $1 lives.
# Runs in a subshell of the supervisor that holds none of its locks and works
# outside the tree: it may outlive the supervisor by one sleep.
sample_memory() {
  local now peak=0
  cd / || return
  exec {slot_fd}>&- {tree_fd}>&-
  [[ -z ${adopted_fd:-} ]] || exec {adopted_fd}>&-
  while kill -0 "$1" 2>/dev/null; do
    now=$(job_memory_kb "$1")
    ((now > peak)) && peak=$now
    write_atomically "$job_dir/memory" "$now $peak"
    sleep "$memory_sample_seconds"
  done
}

# Tries to admit this job now. Returns 0 holding its slot lock, 1 with
# $wait_reason and $wait_kind (exclusion | short-cap | lane | disk | memory) set.
# Succeeds, with $wait_reason set, when a running job's class rules out
# starting a job of class $1 now.
excluded() {
  local record running_class
  for record in "$queue_dir"/running/*; do
    [[ -f $record ]] || continue
    running_class=$(record_field "$record" 2)
    if [[ $1 == gate && $running_class == gate ]]; then
      wait_reason="a gate is running ($(basename "$record")); gates run one at a time"
      return 0
    fi
    if [[ $1 == gate && $running_class == stack ]] || [[ $1 == stack && $running_class == gate ]]; then
      wait_reason="a $running_class is running ($(basename "$record")); stacks and gates do not overlap"
      return 0
    fi
  done
  return 1
}

try_admit() {
  local lane_lock admission_fd occupied foreign required_gb available_kb
  local required_memory_kb available_memory_kb running_short lane_holder='' record
  wait_kind=exclusion
  excluded "$class" && return 1
  running_short=$(grep -ls "^[^ ]* short " "$queue_dir"/running/* | wc -l)
  if [[ $class == short ]] && ((running_short >= short_job_cap)); then
    wait_kind=short-cap
    wait_reason="$running_short short jobs run, the most that run beside the lanes"
    return 1
  fi

  wait_kind=lane
  # Older scripts take this lock and may hold it while they wait for slots;
  # the queue never waits on it for more than a few seconds per poll.
  exec {admission_fd}>"$base/cache/.admission.lock"
  if ! flock -w 5 "$admission_fd"; then
    exec {admission_fd}>&-
    wait_reason="the admission lock is held by $(lock_holder "$base/cache/.admission.lock")"
    return 1
  fi
  remove_orphan_containers

  slot_fd=''
  if [[ $class == short ]]; then
    exec {slot_fd}>"$base/cache/.heavy-3.lock"
    if ! flock -s -n "$slot_fd"; then
      exec {slot_fd}>&- {admission_fd}>&-
      slot_fd=''
      wait_reason="the short-job slot is held exclusively by $(lock_holder "$base/cache/.heavy-3.lock")"
      return 1
    fi
    lane=''
  else
    for lane_lock in "$base/cache/.heavy-1.lock:a" "$base/cache/.heavy-2.lock:b"; do
      exec {slot_fd}>"${lane_lock%:*}"
      if flock -n "$slot_fd"; then
        lane=${lane_lock##*:}
        break
      fi
      exec {slot_fd}>&-
      slot_fd=''
      lane_holder+=" lane ${lane_lock##*:}: $(lock_holder "${lane_lock%:*}");"
    done
    if [[ -z $slot_fd ]]; then
      wait_reason="both lanes are busy;${lane_holder%;}"
      exec {admission_fd}>&-
      return 1
    fi
  fi

  # Every running job keeps a disk and memory budget: database engines on tmpfs
  # and compilers keep growing after admission. Locks held outside the queue
  # count as jobs too.
  occupied=$(($(find "$queue_dir/running" -type f | wc -l) + 1))
  foreign=0
  for lane_lock in "$base/cache/.heavy-1.lock:a" "$base/cache/.heavy-2.lock:b"; do
    [[ ${lane_lock##*:} == "$lane" ]] && continue
    grep -qsE "^[^ ]+ (gate|stack|job) ${lane_lock##*:} " "$queue_dir"/running/* && continue
    lock_free "${lane_lock%:*}" || foreign=$((foreign + 1))
  done
  if [[ $class != short ]] && ((running_short == 0)) && ! lock_free "$base/cache/.heavy-3.lock"; then
    foreign=$((foreign + 1))
  fi
  occupied=$((occupied + foreign))
  required_gb=$((minimum_free_gb * occupied))
  available_kb=$(df -Pk . | awk 'NR == 2 {print $4}')
  if [[ ! $available_kb =~ ^[0-9]+$ ]] || ((available_kb * 1024 < required_gb * 1000000000)); then
    wait_kind=disk
    wait_reason="workspace disk is below $required_gb GB free for $occupied occupied heavy-job slots; finished workspaces and scripts/remote-dev.sh storage $slot --apply free it"
    exec {slot_fd}>&- {admission_fd}>&-
    slot_fd=''
    return 1
  fi
  required_memory_kb=$(memory_budget_kb "$class")
  for record in "$queue_dir"/running/*; do
    [[ -f $record ]] || continue
    required_memory_kb=$((required_memory_kb + $(memory_reserve_kb "$record")))
  done
  # A slot held outside the queue may grow as far as a lane job.
  required_memory_kb=$((required_memory_kb + foreign * $(memory_budget_kb job)))
  # A job passing the head of the queue leaves the head's budget free, so a
  # stream of short jobs cannot hold the head back once its lane comes free.
  [[ -z ${passing_head_class:-} ]] || required_memory_kb=$((required_memory_kb + $(memory_budget_kb "$passing_head_class")))
  available_memory_kb=$(awk '$1 == "MemAvailable:" {print $2}' "$meminfo")
  if [[ ! $available_memory_kb =~ ^[0-9]+$ ]] || ((available_memory_kb < required_memory_kb)); then
    wait_kind=memory
    wait_reason="host memory is below $((required_memory_kb / 1000000)).$((required_memory_kb % 1000000 / 100000)) GB available: this $class job's budget plus what the running jobs may still grow into${passing_head_class:+, and the budget of the head of the queue}"
    exec {slot_fd}>&- {admission_fd}>&-
    slot_fd=''
    return 1
  fi
  if [[ $class == short ]]; then
    # A short job runs in the lane with fewer jobs; lane B when they are even.
    local in_a in_b
    in_a=$(grep -l "^[^ ]* [^ ]* a " "$queue_dir"/running/* 2>/dev/null | wc -l)
    in_b=$(grep -l "^[^ ]* [^ ]* b " "$queue_dir"/running/* 2>/dev/null | wc -l)
    lane=b
    ((in_a < in_b)) && lane=a
  fi
  exec {admission_fd}>&-
  return 0
}

ticket_file=''

dequeue() {
  [[ -n $ticket_file ]] && rm -f -- "$ticket_file"
  ticket_file=''
}

# Waits in the queue until admitted (0) or until max_wait seconds passed (75).
admit() {
  local seq tickets head head_kind waited=0 last_reason='' position status
  until queue_lock; do sleep "$queue_poll_seconds"; done
  seq=$(($(cat "$queue_dir/seq" 2>/dev/null || echo 0) + 1))
  write_atomically "$queue_dir/seq" "$seq"
  ticket_file=$queue_dir/tickets/$(printf '%012d' "$seq")
  printf '%s\n%s %s - %s\n' "$(cat "$job_dir/supervisor")" "$job_dir" "$class" "$(date +%s)" >"$ticket_file"
  queue_unlock
  event "queued ticket=$seq class=$class"
  local started=$SECONDS
  while true; do
    if queue_lock; then
      prune_queue
      mapfile -t tickets < <(find "$queue_dir/tickets" -type f | sort)
      head=${tickets[0]:-}
      position=1
      for position in $(seq 1 "${#tickets[@]}"); do
        [[ ${tickets[position - 1]} == "$ticket_file" ]] && break
      done
      head_kind=$(sed -n 3p "$head" 2>/dev/null)
      status=1
      wait_reason="waiting behind $(basename "$(record_field "$head" 1)") (head of the queue)"
      # A job may pass the head only where it cannot delay it: a short job takes
      # no lane, a head held back by a gate or stack rule gets that job's lane
      # when it ends, whatever runs in the other lane, and a short job held back
      # by the short-job cap waits for a short job, never for a lane. Short jobs
      # behind a capped short job keep their order.
      local passable=''
      if [[ $head != "$ticket_file" ]]; then
        if [[ $class == short && $head_kind != memory && $head_kind != disk && $head_kind != short-cap ]]; then
          passable=1
        elif [[ $class != short && $head_kind == short-cap ]]; then
          passable=1
        elif [[ $head_kind == exclusion ]] && (excluded "$(record_field "$head" 2)"); then
          passable=1
        fi
      fi
      passing_head_class=''
      [[ -z $passable ]] || passing_head_class=$(record_field "$head" 2)
      if [[ $head == "$ticket_file" || -n $passable ]]; then
        try_admit
        status=$?
      fi
      if ((status == 0)); then
        dequeue
        printf '%s\n%s %s %s %s\n' "$(cat "$job_dir/supervisor")" "$job_dir" "$class" "$lane" "$(date +%s)" \
          >"$queue_dir/running/${job_dir##*/}"
        queue_unlock
        event "admitted class=$class lane=$lane after $((SECONDS - started))s"
        printf 'remote-dev: admitted as %s in lane %s after %ss in the queue\n' "$class" "$lane" "$((SECONDS - started))"
        return 0
      fi
      if [[ $head == "$ticket_file" ]]; then
        printf '%s\n%s %s - %s\n%s\n' "$(cat "$job_dir/supervisor")" "$job_dir" "$class" "$(record_field "$ticket_file" 4)" \
          "$wait_kind" >"$ticket_file.tmp" && mv -f "$ticket_file.tmp" "$ticket_file"
      fi
      queue_unlock
    else
      wait_reason='the queue lock did not come free within 10 s'
      position='?'
    fi
    if [[ "$position $wait_reason" != "$last_reason" ]]; then
      printf 'remote-dev: queued at position %s: %s (scripts/remote-dev.sh queue shows holders and ETAs)\n' "$position" "$wait_reason"
      write_atomically "$job_dir/state" "queued: position $position: $wait_reason"
      last_reason="$position $wait_reason"
    fi
    waited=$((SECONDS - started))
    if ((max_wait > 0 && waited >= max_wait)); then
      printf 'remote-dev: not admitted within %ss: %s\n' "$max_wait" "$wait_reason" >&2
      dequeue
      return 75
    fi
    sleep "$queue_poll_seconds"
  done
}

finish() {
  local status=$1 elapsed peak
  trap '' TERM INT
  [[ -z ${sampler:-} ]] || kill "$sampler" 2>/dev/null
  dequeue
  elapsed=$((SECONDS - started_seconds))
  if [[ -f $queue_dir/running/${job_dir##*/} ]]; then
    rm -f -- "$queue_dir/running/${job_dir##*/}"
    printf '%s %s %s %s\n' "$(date +%s)" "$class" "$((SECONDS - admitted_seconds))" "$status" >>"$queue_dir/history"
    [[ -f $job_dir/memory ]] && read -r _ peak <"$job_dir/memory" &&
      printf '%s %s %s %s\n' "$(date +%s)" "$class" "$peak" "${job_dir##*/}" >>"$queue_dir/memory-history"
  fi
  release_job_tree
  write_atomically "$job_dir/exit" "$status"
  event "ended rc=$status after ${elapsed}s"
  rm -f "$job_dir/state"
  exit "$status"
}

# Ends the job's use of its tree: removed, or kept for a stack still up from it.
release_job_tree() {
  [[ -n ${run_tree:-} ]] || return 0
  cd / || return 0
  release_tree "$tree_owner" "$job_dir"
  case $? in
    0)
      [[ ! -d $job_dir/stack ]] || printf 'remote-dev: stack evidence of this job: %s (paths above under %s/.stack now live there)\n' "$job_dir/stack" "$run_tree"
      if [[ -s $job_dir/stack-left-out ]]; then
        printf 'remote-dev: not kept as stack evidence (listed in %s):\n' "$job_dir/stack-left-out"
        sed 's/^/remote-dev:   /' "$job_dir/stack-left-out"
      fi
      ;;
    1)
      event "tree kept: compose projects $(tr '\n' ' ' <"$tree_owner/kept")are up from $run_tree"
      printf 'remote-dev: kept %s for the stack still up from it (%s); the next stack job of slot %s runs there, and the job that takes the stack down removes the tree\n' \
        "$run_tree" "$(tr '\n' ' ' <"$tree_owner/kept" | sed 's/ $//')" "$slot"
      ;;
    *) event "tree $run_tree could not be removed; the next submission retries" ;;
  esac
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
  sampler=''
  started_seconds=$SECONDS
  local repo='' tree='' head_commit=''
  run_tree=''
  tree_owner=$job_dir
  # shellcheck disable=SC1091
  source "$job_dir/meta" || exit 1
  # Held while this supervisor works in its tree. The command does not inherit
  # it: a process the command leaves behind must not keep the tree forever.
  adopted_fd=''
  exec {tree_fd}>"$job_dir/tree.lock"
  flock -n "$tree_fd" || exit 1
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
  # A job submitted before job trees has none and runs in the slot.
  run_tree=${tree:-}
  cd "${run_tree:-$repo}" || finish 1
  mapfile -d '' -t argv <"$job_dir/argv"

  write_atomically "$job_dir/state" preflight
  bash "$job_dir/bin/remote-dev-preflight.sh" "${argv[@]}" || finish $?
  write_atomically "$job_dir/state" queued
  [[ $class != auto ]] || class=$(classify "${argv[@]}")
  minimum_free_gb=${REMOTE_DEV_MIN_FREE_GB:-48}
  [[ $minimum_free_gb =~ ^[1-9][0-9]{0,3}$ ]] || {
    printf '%s\n' 'remote-dev: REMOTE_DEV_MIN_FREE_GB must be a positive integer below 10000' >&2
    finish 2
  }
  admit || finish $?
  admitted_seconds=$SECONDS
  export FW_LANE=$lane FW_LANE_SLICE='' FW_LANE_CPUS=''
  # With the lane slices installed (scripts/remote-dev-install-lanes.sh), the
  # job's commands run on its lane's CPUs and its containers join the lane's
  # slice (scripts/remote-dev-job.sh).
  if command -v systemctl >/dev/null 2>&1 &&
    [[ -n $(systemctl show -p FragmentPath --value "fw-lane-$lane.slice" 2>/dev/null) ]]; then
    FW_LANE_SLICE=fw-lane-$lane.slice
    FW_LANE_CPUS=$(systemctl show -p AllowedCPUs --value "$FW_LANE_SLICE" 2>/dev/null)
    printf 'remote-dev: lane %s is %s on CPUs %s\n' "$lane" "$FW_LANE_SLICE" "${FW_LANE_CPUS:-all}"
  fi

  if [[ -n $run_tree ]]; then
    uses_stack "${argv[@]}" && adopt_kept_tree
    [[ $tree_owner != "$job_dir" ]] || move_to_run_path
    cd "$run_tree" || finish 1
    carry_stack_state "$repo" "$run_tree" keep
  fi
  write_atomically "$job_dir/state" "running in lane $lane"
  # The slot's last use, for storage maintenance's idle check.
  mkdir -p "$repo/.stack" && touch "$repo/.stack/last-job"
  (
    exec {tree_fd}>&-
    [[ -z $adopted_fd ]] || exec {adopted_fd}>&-
    exec bash "$job_dir/bin/remote-dev-job.sh" "${REMOTE_DEV_JOB_TMP:-$base/cache/$user_name/job-tmp}" "${argv[@]}" </dev/null
  ) &
  child=$!
  sample_memory "$child" &
  sampler=$!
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
    [[ ! -f $job_dir/memory ]] || printf 'memory:  %s\n' "$(awk '{printf "%.1f GB now, %.1f GB peak", $1 / 1e6, $2 / 1e6}' "$job_dir/memory")"
    [[ ! -d $job_dir/tree ]] || printf 'tree:    %s\n' "$(readlink -f "$job_dir/tree")"
    [[ ! -f $job_dir/kept ]] || printf 'kept for: %s\n' "$(tr '\n' ' ' <"$job_dir/kept")"
    [[ ! -d $job_dir/stack ]] || printf 'stack evidence: %s\n' "$job_dir/stack"
    [[ ! -s $job_dir/stack-left-out ]] || printf 'not kept as stack evidence: %s\n' "$(paste -sd, "$job_dir/stack-left-out" | sed 's/,/, /g')"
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
    printf '%-48s %-10s %-6s %9s  %s\n' "$id" "$(job_state "$dir" | sed 's/^exit /exit=/; s/[ :].*//')" "$class" \
      "$(format_duration $(($(date +%s) - submitted)))" "${command:0:80}"
  done
}

# Median duration in seconds of the last 20 finished jobs of a class, or a
# class default before there is history. ETAs are estimates, never promises.
class_median() {
  local median
  median=$(awk -v class="$1" '$2 == class {print $3}' "$queue_dir/history" 2>/dev/null | tail -n 20 | sort -n |
    awk '{v[NR] = $1} END {if (NR) print v[int((NR + 1) / 2)]}')
  if [[ -n $median ]]; then
    echo "$median"
    return
  fi
  case $1 in
    gate) echo 9000 ;;
    stack) echo 14400 ;;
    short) echo 600 ;;
    *) echo 1800 ;;
  esac
}

cmd_queue() {
  local now record pid start boot job_dir rclass rlane since remaining lane_lock holder label
  local -A lane_free=([a]=0 [b]=0)
  now=$(date +%s)
  if queue_lock; then
    prune_queue
    queue_unlock
  fi
  printf 'RUNNING\n%-44s %-8s %-6s %-4s %-26s %9s %9s\n' JOB USER CLASS LANE COMMIT ELAPSED REMAINING
  for record in "$queue_dir"/running/*; do
    [[ -f $record ]] || continue
    { read -r pid start boot && read -r job_dir rclass rlane since; } <"$record"
    local commit='' user=''
    # shellcheck disable=SC1091
    source "$job_dir/meta" 2>/dev/null
    remaining=$(($(class_median "$rclass") - (now - since)))
    ((remaining > 0)) || remaining=0
    if [[ $rclass != short ]] && ((now + remaining > lane_free[$rlane])); then
      lane_free[$rlane]=$((now + remaining))
    fi
    printf '%-44s %-8s %-6s %-4s %-26s %9s %9s\n' "${job_dir##*/}" "$user" "$rclass" "$rlane" "${commit:0:26}" \
      "$(format_duration $((now - since)))" "~$(format_duration "$remaining")"
  done
  # Slots held outside the queue (scripts that take the lock files directly).
  for lane_lock in "$base/cache/.heavy-1.lock:a" "$base/cache/.heavy-2.lock:b" "$base/cache/.heavy-3.lock:short"; do
    label=${lane_lock##*:}
    if [[ $label == short ]]; then
      grep -qs "^[^ ]* short " "$queue_dir"/running/* && continue
    else
      grep -qsE "^[^ ]+ (gate|stack|job) $label " "$queue_dir"/running/* && continue
    fi
    lock_free "${lane_lock%:*}" && continue
    holder=$(lock_holder "${lane_lock%:*}")
    printf '%-44s held outside the queue by %s\n' "${lane_lock%:*}" "${holder:-an unknown process}"
    [[ $label == short ]] || lane_free[$label]=$((now + $(class_median gate)))
  done
  if ! lock_free "$base/cache/.admission.lock"; then
    printf '%-44s held by %s\n' "$base/cache/.admission.lock" "$(lock_holder "$base/cache/.admission.lock")"
  fi

  printf '\nQUEUED\n%-4s %-44s %-8s %-6s %9s %10s  %s\n' POS JOB USER CLASS WAITED ETA WAITING-FOR
  local position=0 eta lane_pick
  for record in $(find "$queue_dir/tickets" -type f -name '[0-9]*' 2>/dev/null | sort); do
    position=$((position + 1))
    { read -r pid start boot && read -r job_dir rclass _ since; } <"$record"
    local user='' state=''
    # shellcheck disable=SC1091
    source "$job_dir/meta" 2>/dev/null
    state=$(cat "$job_dir/state" 2>/dev/null)
    if [[ $rclass == short ]]; then
      eta=$now
    else
      lane_pick=a
      ((lane_free[b] < lane_free[a])) && lane_pick=b
      eta=${lane_free[$lane_pick]}
      ((eta > now)) || eta=$now
      lane_free[$lane_pick]=$((eta + $(class_median "$rclass")))
    fi
    printf '%-4s %-44s %-8s %-6s %9s %10s  %s\n' "$position" "${job_dir##*/}" "$user" "$rclass" \
      "$(format_duration $((now - since)))" "~$(format_duration $((eta - now)))" "${state#queued: position * }"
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
  queue) cmd_queue "$@" ;;
  *) fail "usage: remote-dev-jobs.sh <submit|attach|exitcode|status|cancel|queue> ..." 2 ;;
esac
