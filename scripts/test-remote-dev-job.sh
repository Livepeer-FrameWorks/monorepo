#!/usr/bin/env bash
set -euo pipefail
command -v setsid >/dev/null || { echo 'SKIP: remote job lifecycle requires Linux setsid'; exit 0; }
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d)
# Detached fixture jobs outlive a failed assertion; their supervisors cancel them.
trap 'if pkill -TERM -f -- "$fixture/remote/cache/jobs/" 2>/dev/null; then sleep 0.5; fi; rm -rf "$fixture"' EXIT
runner="$repo/scripts/remote-dev-job.sh"
# The runner inspects these caches; the caller's own must not decide the result.
unset GOCACHE GOMODCACHE

assert_empty() {
  if find "$1" -mindepth 1 -print -quit | grep -q .; then
    echo "FAIL: remote command left temporary files in $1" >&2
    exit 1
  fi
}

mkdir -p "$fixture/success" "$fixture/failure" "$fixture/cancel"
printf 'streamed input\n' | bash "$runner" "$fixture/success" bash -c '
  test "$TMPDIR" = "$GOTMPDIR"
  test -d "$TMPDIR"
  read -r value
  test "$value" = "streamed input"
  touch "$TMPDIR/compiler-output"
'
assert_empty "$fixture/success"
mkdir -p "$fixture/permissions"
(
  umask 0022
  bash "$runner" "$fixture/permissions" bash -c '
    [[ $(umask) = 0022 ]] || { echo "FAIL: remote job changed the command umask" >&2; exit 1; }
  '
)
assert_empty "$fixture/permissions"
set +e
bash "$runner" "$fixture/failure" bash -c 'touch "$TMPDIR/compiler-output"; exit 7'
status=$?
set -e
[[ "$status" = 7 ]] || { echo "FAIL: command exit status became $status" >&2; exit 1; }
assert_empty "$fixture/failure"

bash "$runner" "$fixture/cancel" bash -c '
  trap '\''echo stopped > "$1/stopped"'\'' EXIT
  printf "%s\n" "$TMPDIR" > "$1/ready"
  touch "$TMPDIR/compiler-output"
  sleep 60 &
  wait
' bash "$fixture" &
job=$!
for _ in $(seq 1 100); do
  [[ ! -f "$fixture/ready" ]] || break
  sleep 0.05
done
[[ -f "$fixture/ready" ]] || { kill -TERM "$job"; echo 'FAIL: command did not start' >&2; exit 1; }
kill -TERM "$job"
set +e
wait "$job"
status=$?
set -e
[[ "$status" = 143 && -f "$fixture/stopped" ]] || { echo 'FAIL: cancellation did not run child teardown' >&2; exit 1; }
assert_empty "$fixture/cancel"

# A hangup is a lost connection, not a cancel: the command keeps running.
mkdir -p "$fixture/hangup"
bash "$runner" "$fixture/hangup" bash -c '
  touch "$1/hangup-ready"
  while [[ ! -e "$1/hangup-release" ]]; do sleep 0.05; done
' bash "$fixture" &
job=$!
for _ in $(seq 1 100); do
  [[ ! -f "$fixture/hangup-ready" ]] || break
  sleep 0.05
done
kill -HUP "$job"
sleep 0.3
kill -0 "$job" 2>/dev/null || { echo 'FAIL: a hangup stopped the remote job' >&2; exit 1; }
touch "$fixture/hangup-release"
wait "$job" || { echo 'FAIL: a job that survived a hangup did not finish cleanly' >&2; exit 1; }
assert_empty "$fixture/hangup"

mkdir -p "$fixture/background"
bash "$runner" "$fixture/background" bash -c '
  sleep 60 &
  echo $! > "$1/background-pid"
' bash "$fixture"
background_pid=$(cat "$fixture/background-pid")
if [[ -r "/proc/$background_pid/stat" ]] && [[ $(awk '{print $3}' "/proc/$background_pid/stat") != Z ]]; then
  echo 'FAIL: a background child survived its remote job' >&2
  exit 1
fi
assert_empty "$fixture/background"

# A job under another account (a root SSH login reusing a developer's paths)
# must not start: it would leave cache entries and job directories the
# developer cannot rewrite. A stub id reports a different uid, so every
# fixture entry looks foreign to the job.
mkdir -p "$fixture/foreign-bin" "$fixture/foreign/cache/aa" "$fixture/foreign/jobs"
touch "$fixture/foreign/cache/aa/entry-a"
real_id=$(command -v id)
cat > "$fixture/foreign-bin/id" <<ID
#!/usr/bin/env bash
if [[ \${1:-} == -u ]]; then echo \$(( \$("$real_id" -u) + 1 )); else exec "$real_id" "\$@"; fi
ID
chmod +x "$fixture/foreign-bin/id"
GOCACHE="$fixture/foreign/cache" bash "$runner" "$fixture/foreign/jobs" bash -c 'touch "$1/own-cache-started"' bash "$fixture"
[[ -e "$fixture/own-cache-started" ]] || { echo 'FAIL: a cache owned by the job account blocked the job' >&2; exit 1; }
set +e
PATH="$fixture/foreign-bin:$PATH" GOCACHE="$fixture/foreign/cache" \
  bash "$runner" "$fixture/foreign/jobs" bash -c 'touch "$1/foreign-cache-started"' bash "$fixture" 2>"$fixture/foreign-cache.err"
status=$?
set -e
[[ "$status" = 78 && ! -e "$fixture/foreign-cache-started" ]] || {
  echo "FAIL: a job started over a Go cache holding another account's entries (status $status)" >&2
  exit 1
}
if ! grep -qF "$fixture/foreign/cache holds entries this account" "$fixture/foreign-cache.err" ||
  ! grep -qF "sudo chown -R" "$fixture/foreign-cache.err"; then
  echo 'FAIL: foreign Go cache refusal did not name the cache and its repair' >&2
  cat "$fixture/foreign-cache.err" >&2
  exit 1
fi
set +e
PATH="$fixture/foreign-bin:$PATH" \
  bash "$runner" "$fixture/foreign/jobs" bash -c 'touch "$1/foreign-tmp-started"' bash "$fixture" 2>"$fixture/foreign-tmp.err"
status=$?
set -e
[[ "$status" = 78 && ! -e "$fixture/foreign-tmp-started" ]] || {
  echo "FAIL: a job started in another account's temporary root (status $status)" >&2
  exit 1
}
grep -qF "$fixture/foreign/jobs belongs to another account" "$fixture/foreign-tmp.err" || {
  echo 'FAIL: foreign temporary root refusal did not name the directory' >&2
  cat "$fixture/foreign-tmp.err" >&2
  exit 1
}
assert_empty "$fixture/foreign/jobs"

# Fixture paths travel through the environment so fake SSH rewrites only
# paths belonging to the simulated remote filesystem.
mkdir -p "$fixture/bin" "$fixture/legacy" "$fixture/remote/workspaces/fixture/job-test/monorepo/scripts"
cp "$runner" "$repo/scripts/remote-dev-jobs.sh" "$fixture/remote/workspaces/fixture/job-test/monorepo/scripts/"
cat > "$fixture/bin/ssh" <<'SSH'
#!/usr/bin/env bash
command=${!#}
command=${command//\/srv\/frameworks-dev/$REMOTE_DEV_TEST_ROOT}
# Admission reads host memory; the test host's own memory must not decide the result.
command=${command//\/proc\/meminfo/${REMOTE_DEV_TEST_MEMINFO:-$REMOTE_DEV_TEST_ROOT/meminfo}}
# Host login profiles must not replace the simulated remote filesystem's tools.
if [[ $command == "bash -lc "* ]]; then
  command="bash -c ${command#"bash -lc "}"
fi
# A dropped connection: the first attach stream ends after a second as if SSH failed.
if [[ -n ${REMOTE_DEV_TEST_DROP_ONCE:-} && ! -e $REMOTE_DEV_TEST_DROP_ONCE && $command == *"remote-dev-jobs attach "* ]]; then
  touch "$REMOTE_DEV_TEST_DROP_ONCE"
  timeout 1 bash -c "$command"
  exit 255
fi
exec bash -c "$command"
SSH
chmod +x "$fixture/bin/ssh"
# Queued supervisors poll faster than the host's two seconds.
export REMOTE_DEV_QUEUE_POLL_SECONDS=0.2
printf 'MemTotal: 400000000 kB\nMemAvailable: 200000000 kB\n' > "$fixture/remote/meminfo"
cat > "$fixture/bin/df" <<'DF'
#!/usr/bin/env bash
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\nfixture 100000000 1000 %s 1%% /\n' "${REMOTE_DEV_TEST_AVAILABLE_KB:-99000000}"
DF
chmod +x "$fixture/bin/df"
# The toolchain preflight runs before admission; stubs stand in for the host's
# tools so the test host's own versions do not decide the result.
mkdir -p "$fixture/remote/workspaces/fixture/job-test/monorepo/pkg" "$fixture/remote/workspaces/fixture/job-test/monorepo/ansible"
cp "$repo/scripts/remote-dev-preflight.sh" "$fixture/remote/workspaces/fixture/job-test/monorepo/scripts/"
cp "$repo/ansible/requirements-ci-molecule.txt" "$fixture/remote/workspaces/fixture/job-test/monorepo/ansible/"
printf 'module fixture\n\ngo 1.27.0\n' > "$fixture/remote/workspaces/fixture/job-test/monorepo/pkg/go.mod"
# A job runs in its own worktree of the slot's commit (remote-dev-jobs.sh).
git -C "$fixture/remote/workspaces/fixture/job-test/monorepo" init -q
git -C "$fixture/remote/workspaces/fixture/job-test/monorepo" add -A
git -C "$fixture/remote/workspaces/fixture/job-test/monorepo" -c user.name=t -c user.email=t@t commit -qm fixture
cat > "$fixture/bin/go" <<'GO'
#!/usr/bin/env bash
[[ "$*" == "env GOVERSION" ]] && echo "${REMOTE_DEV_TEST_GO_VERSION:-go1.27.4-X:nodwarf5}"
GO
cat > "$fixture/bin/node" <<'NODE'
#!/usr/bin/env bash
echo "${REMOTE_DEV_TEST_NODE_MAJOR:-24}"
NODE
printf '#!/usr/bin/env bash\necho 10.0.0\n' > "$fixture/bin/pnpm"
cat > "$fixture/bin/docker" <<'DOCKER'
#!/usr/bin/env bash
[[ ${1:-} != version ]] || echo 29.0.0
DOCKER
chmod +x "$fixture/bin/go" "$fixture/bin/node" "$fixture/bin/pnpm" "$fixture/bin/docker"

set +e
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_TEST_FIXTURE="$fixture" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture REMOTE_DEV_TEST_NODE_MAJOR=22 REMOTE_DEV_TEST_GO_VERSION=go1.26.9 \
  bash "$repo/scripts/remote-dev.sh" run job-test bash -c 'touch "$REMOTE_DEV_TEST_FIXTURE/stale-toolchain-started"' >"$fixture/preflight.err" 2>&1
status=$?
set -e
[[ "$status" = 78 && ! -e "$fixture/stale-toolchain-started" ]] || {
  echo "FAIL: a job started on a host whose Go and Node do not match the repository (status $status)" >&2
  exit 1
}
if ! grep -qF 'go 1.26.9 is older than the go 1.27.0 directive' "$fixture/preflight.err" ||
  ! grep -qF 'node 22 is not Node 24' "$fixture/preflight.err"; then
  echo 'FAIL: the toolchain preflight did not name every stale tool' >&2
  cat "$fixture/preflight.err" >&2
  exit 1
fi

# The outer job may itself have a working Molecule installation. Give the
# missing-tool case only the tools needed to submit, preflight and attach.
mkdir -p "$fixture/base-bin" "$fixture/home"
for tool in awk bash cat chmod cp date dirname find flock git head id mkdir mktemp mv od readlink rm sed seq setsid sleep sort stat tail tee timeout touch tr wc xargs; do
  ln -s "$(type -P "$tool")" "$fixture/base-bin/$tool"
done
set +e
HOME="$fixture/home" PATH="$fixture/bin:$fixture/base-bin" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_TEST_FIXTURE="$fixture" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  bash "$repo/scripts/remote-dev.sh" run job-test bash -c 'touch "$REMOTE_DEV_TEST_FIXTURE/no-molecule-started"; : molecule' >"$fixture/preflight.err" 2>&1
status=$?
set -e
if [[ "$status" != 78 || -e "$fixture/no-molecule-started" ]] || ! grep -qF 'molecule is not on PATH' "$fixture/preflight.err"; then
  echo "FAIL: a Molecule job started without Molecule on PATH (status $status)" >&2
  cat "$fixture/preflight.err" >&2
  exit 1
fi
venv="$fixture/remote/cache/fixture/molecule-venv/bin"
mkdir -p "$venv"
cat > "$venv/python" <<'PYTHON'
#!/usr/bin/env bash
[[ "$*" != *"print(ansible.__version__)"* ]] || echo "${REMOTE_DEV_TEST_ANSIBLE:-2.17.14}"
PYTHON
cat > "$venv/molecule" <<'MOLECULE'
#!/usr/bin/env bash
touch "$REMOTE_DEV_TEST_FIXTURE/molecule-ran"
MOLECULE
printf '#!/usr/bin/env bash\n' > "$venv/ansible-playbook"
printf '#!/usr/bin/env bash\n' > "$fixture/bin/ansible-playbook"
chmod +x "$venv/python" "$venv/molecule" "$venv/ansible-playbook" "$fixture/bin/ansible-playbook"
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_TEST_FIXTURE="$fixture" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  bash "$repo/scripts/remote-dev.sh" run job-test molecule test
[[ -e "$fixture/molecule-ran" ]] || { echo 'FAIL: the Molecule virtualenv was not on the job PATH' >&2; exit 1; }
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_TEST_FIXTURE="$fixture" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  bash "$repo/scripts/remote-dev.sh" run job-test bash -c 'command -v ansible-playbook > "$REMOTE_DEV_TEST_FIXTURE/contract-playbook"'
if [[ $(cat "$fixture/contract-playbook") != "$fixture/bin/ansible-playbook" ]]; then
  echo 'FAIL: the Yugabyte contracts inherited the Molecule Ansible runtime' >&2
  exit 1
fi
set +e
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_TEST_FIXTURE="$fixture" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture REMOTE_DEV_TEST_ANSIBLE=2.22.0 \
  bash "$repo/scripts/remote-dev.sh" run job-test molecule test >"$fixture/preflight.err" 2>&1
status=$?
set -e
if [[ "$status" != 78 ]] || ! grep -qF 'has ansible-core 2.22.0, CI installs 2.17.*' "$fixture/preflight.err"; then
  echo "FAIL: a Molecule job started with another ansible-core release than CI (status $status)" >&2
  cat "$fixture/preflight.err" >&2
  exit 1
fi
rm -rf "$fixture/remote/cache/fixture/molecule-venv" "$fixture/remote/cache/fixture/molecule-bin" "$fixture/bin/ansible-playbook"

PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
  REMOTE_DEV_TEST_FIXTURE="$fixture" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture TMPDIR="$fixture/legacy" \
  bash "$repo/scripts/remote-dev.sh" run job-test bash -c '
    printf "%s\n" "$TMPDIR" > "$REMOTE_DEV_TEST_FIXTURE/actual-tmp"
    touch "$TMPDIR/compiler-output"
  '
actual_tmp=$(cat "$fixture/actual-tmp")
case "$actual_tmp" in
  "$fixture/remote/cache/fixture/job-tmp/"*) ;;
  *) echo 'FAIL: remote-dev run does not own the command temporary directory' >&2; exit 1 ;;
esac
[[ ! -e "$actual_tmp" ]] || { echo 'FAIL: SSH job temporary directory survived completion' >&2; exit 1; }
assert_empty "$fixture/legacy"

# Durable jobs: SSH drops at 2 h 55 m and 3 h 55 m stopped whole gate runs,
# because the job was the foreground child of its SSH session.
remote_dev() {
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_TEST_FIXTURE="$fixture" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture bash "$repo/scripts/remote-dev.sh" "$@"
}
wait_for() {
  local _
  for _ in $(seq 1 200); do
    [[ ! -e $1 ]] || return 0
    sleep 0.05
  done
  echo "FAIL: $2" >&2
  exit 1
}
jobs_dir="$fixture/remote/cache/jobs/$(id -un)"
# shellcheck disable=SC2016
setsid env PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
  REMOTE_DEV_TEST_FIXTURE="$fixture" REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  bash "$repo/scripts/remote-dev.sh" run job-test bash -c '
    echo before-drop
    touch "$REMOTE_DEV_TEST_FIXTURE/durable-ready"
    while [[ ! -e "$REMOTE_DEV_TEST_FIXTURE/durable-release" ]]; do sleep 0.05; done
    echo after-drop
    exit 7
  ' >"$fixture/durable.out" 2>"$fixture/durable.err" &
session=$!
wait_for "$fixture/durable-ready" 'durable job did not start'
job_id=$(sed -n 's/^remote-dev: job \([^ ]*\) .*/\1/p' "$fixture/durable.err")
[[ -n $job_id ]] || { echo 'FAIL: run did not name its job' >&2; cat "$fixture/durable.err" >&2; exit 1; }
# The SSH session and everything in it dies; the job must not.
kill -KILL -- "-$session" 2>/dev/null || true
wait "$session" 2>/dev/null || true
sleep 0.3
[[ ! -e "$jobs_dir/$job_id/exit" ]] || { echo 'FAIL: a dropped SSH session ended its job' >&2; exit 1; }
[[ $(remote_dev status "$job_id" | sed -n 's/^state: *//p') == running* ]] || {
  echo 'FAIL: status did not report the detached job as running' >&2
  remote_dev status "$job_id" >&2
  exit 1
}
grep -qF "$job_id" <<<"$(remote_dev status)" || { echo 'FAIL: status did not list the job' >&2; exit 1; }
touch "$fixture/durable-release"
set +e
remote_dev attach "$job_id" >"$fixture/attach.out" 2>&1
status=$?
set -e
if [[ $status != 7 ]] || ! grep -qx before-drop "$fixture/attach.out" || ! grep -qx after-drop "$fixture/attach.out" ||
  ! grep -q "^=== attempt 1 .* job $job_id " "$fixture/attach.out"; then
  echo "FAIL: attach did not stream the whole job and return its exit code (status $status)" >&2
  cat "$fixture/attach.out" >&2
  exit 1
fi
[[ $(<"$jobs_dir/$job_id/exit") == 7 ]] || { echo 'FAIL: the job exit file does not hold the exit code' >&2; exit 1; }
for entry in 'submitted slot=job-test' 'admitted class=job lane=a' 'ended rc=7'; do
  grep -qF "$entry" "$jobs_dir/$job_id/events.log" || {
    echo "FAIL: the job event log lacks '$entry'" >&2
    cat "$jobs_dir/$job_id/events.log" >&2
    exit 1
  }
done

# A stream that drops mid-job resumes where it stopped: every line once.
set +e
REMOTE_DEV_TEST_DROP_ONCE="$fixture/dropped" remote_dev run job-test bash -c '
  for line in 1 2 3; do echo "line-$line"; sleep 0.7; done
  exit 3
' >"$fixture/reattach.out" 2>"$fixture/reattach.err"
status=$?
set -e
if [[ $status != 3 || ! -e "$fixture/dropped" ]] || ! grep -q 'reattaching' "$fixture/reattach.err" ||
  [[ $(grep -c '^line-' "$fixture/reattach.out") != 3 || $(grep -c '^=== attempt' "$fixture/reattach.out") != 1 ]]; then
  echo "FAIL: run did not resume a dropped stream exactly once per line (status $status)" >&2
  cat "$fixture/reattach.out" "$fixture/reattach.err" >&2
  exit 1
fi

# A cancel reaches the command's own teardown.
job_id=$(remote_dev submit job-test bash -c '
  trap "touch \"\$REMOTE_DEV_TEST_FIXTURE/cancel-teardown\"" EXIT
  touch "$REMOTE_DEV_TEST_FIXTURE/cancel-ready"
  sleep 60 & wait
')
wait_for "$fixture/cancel-ready" 'cancelled job did not start'
remote_dev cancel "$job_id" >/dev/null
set +e
remote_dev attach "$job_id" >/dev/null 2>&1
status=$?
set -e
[[ $status == 143 && -e "$fixture/cancel-teardown" ]] || {
  echo "FAIL: cancel did not stop the job through its teardown (status $status)" >&2
  exit 1
}

# A supervisor killed outright (host reboot, OOM kill) leaves no exit code; attach says so instead of waiting forever.
# shellcheck disable=SC2016
job_id=$(remote_dev submit job-test bash -c 'echo $$ >"$REMOTE_DEV_TEST_FIXTURE/lost-group"; touch "$REMOTE_DEV_TEST_FIXTURE/lost-ready"; sleep 60')
wait_for "$fixture/lost-ready" 'lost job did not start'
read -r supervisor _ <"$jobs_dir/$job_id/supervisor"
kill -KILL "$supervisor"
# The command's own process group still holds the job's heavy-job slot; end it.
kill -KILL -- "-$(<"$fixture/lost-group")"
set +e
timeout 10 env PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 \
  REMOTE_DEV_USER=fixture bash "$repo/scripts/remote-dev.sh" attach "$job_id" >/dev/null 2>"$fixture/lost.err"
status=$?
set -e
if [[ $status != 70 ]] || ! grep -qF 'supervisor is gone' "$fixture/lost.err"; then
  echo "FAIL: attach to a job whose supervisor died did not report it lost (status $status)" >&2
  cat "$fixture/lost.err" >&2
  exit 1
fi

set +e
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  REMOTE_DEV_TEST_AVAILABLE_KB=1000000 REMOTE_DEV_TEST_FIXTURE="$fixture" \
  bash "$repo/scripts/remote-dev.sh" run job-test --max-wait 2 bash -c 'touch "$REMOTE_DEV_TEST_FIXTURE/should-not-start"'
status=$?
set -e
[[ "$status" = 75 && ! -e "$fixture/should-not-start" ]] || {
  echo 'FAIL: remote job started without disk headroom' >&2
  exit 1
}

for available_kb in 46874999 46875000; do
  set +e
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_AVAILABLE_KB="$available_kb" REMOTE_DEV_TEST_FIXTURE="$fixture" \
    bash "$repo/scripts/remote-dev.sh" run job-test --max-wait 2 bash -c 'touch "$REMOTE_DEV_TEST_FIXTURE/budget-$REMOTE_DEV_TEST_AVAILABLE_KB"'
  status=$?
  set -e
  if [[ "$available_kb" = 46874999 ]]; then
    [[ "$status" = 75 && ! -e "$fixture/budget-$available_kb" ]] || {
      echo 'FAIL: remote disk budget admitted less than 48 decimal GB' >&2
      exit 1
    }
  else
    [[ "$status" = 0 && -e "$fixture/budget-$available_kb" ]] || {
      echo 'FAIL: remote disk budget rejected exactly 48 decimal GB' >&2
      exit 1
    }
  fi
done

for available_kb in 80000000 200000000; do
  capacity="$fixture/capacity-$available_kb"
  mkdir -p "$capacity"
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_AVAILABLE_KB="$available_kb" REMOTE_DEV_TEST_CASE_DIR="$capacity" \
    bash "$repo/scripts/remote-dev.sh" run job-test bash -c '
      touch "$REMOTE_DEV_TEST_CASE_DIR/first-ready"
      while [[ ! -e "$REMOTE_DEV_TEST_CASE_DIR/release" ]]; do sleep 0.05; done
    ' &
  first_job=$!
  for _ in $(seq 1 100); do
    [[ ! -f "$capacity/first-ready" ]] || break
    sleep 0.05
  done
  if [[ ! -f "$capacity/first-ready" ]]; then
    kill -TERM "$first_job" || true
    wait "$first_job" || true
    echo 'FAIL: first capacity fixture did not start' >&2
    exit 1
  fi
  set +e
  # shellcheck disable=SC2016
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_AVAILABLE_KB="$available_kb" REMOTE_DEV_TEST_CASE_DIR="$capacity" \
    bash "$repo/scripts/remote-dev.sh" run job-test --max-wait 5 bash -c 'touch "$REMOTE_DEV_TEST_CASE_DIR/second-started"'
  status=$?
  set -e
  touch "$capacity/release"
  wait "$first_job"
  if [[ "$available_kb" = 80000000 ]]; then
    [[ "$status" = 75 && ! -e "$capacity/second-started" ]] || {
      echo 'FAIL: concurrent remote jobs shared one disk headroom allocation' >&2
      exit 1
    }
  else
    [[ "$status" = 0 && -e "$capacity/second-started" ]] || {
      echo 'FAIL: sufficient headroom did not allow concurrent remote jobs' >&2
      exit 1
    }
  fi
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_AVAILABLE_KB="$available_kb" REMOTE_DEV_TEST_CASE_DIR="$capacity" \
    bash "$repo/scripts/remote-dev.sh" run job-test bash -c 'touch "$REMOTE_DEV_TEST_CASE_DIR/after-release"'
done

# Memory admission: a job needs MemAvailable for its class budget (a lane job
# 12 decimal GB until its class has measured history) plus what running jobs
# may still grow into. Jobs keep growing after admission (database engines on
# tmpfs, compilers), and three jobs that each fit when admitted exhausted the
# 62 GB host together, so the kernel OOM-killed another job's Yugabyte backends.
for available_kb in 11999999 12000000; do
  printf 'MemTotal: 65760456 kB\nMemAvailable: %s kB\n' "$available_kb" > "$fixture/meminfo-$available_kb"
  set +e
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_MEMINFO="$fixture/meminfo-$available_kb" REMOTE_DEV_TEST_MARK="$fixture/memory-$available_kb" \
    bash "$repo/scripts/remote-dev.sh" run job-test --max-wait 2 bash -c 'touch "$REMOTE_DEV_TEST_MARK"' >"$fixture/memory.err" 2>&1
  status=$?
  set -e
  if [[ "$available_kb" = 11999999 ]]; then
    [[ "$status" = 75 && ! -e "$fixture/memory-$available_kb" ]] || {
      echo "FAIL: remote job started with less than its 12 decimal GB memory budget available (status $status)" >&2
      exit 1
    }
    grep -qF 'memory is below 12.0 GB available: this job job' "$fixture/memory.err" || {
      echo 'FAIL: memory refusal did not name the budget' >&2
      cat "$fixture/memory.err" >&2
      exit 1
    }
  else
    [[ "$status" = 0 && -e "$fixture/memory-$available_kb" ]] || {
      echo "FAIL: remote job was refused with exactly its 12 decimal GB memory budget available (status $status)" >&2
      exit 1
    }
  fi
done

# A job short of disk stays in the queue and starts once the job that holds the other budget ends.
capacity="$fixture/disk-wait"
mkdir -p "$capacity"
disk_wait_job() {
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_AVAILABLE_KB=80000000 REMOTE_DEV_TEST_CASE_DIR="$capacity" \
    bash "$repo/scripts/remote-dev.sh" run job-test --max-wait 60 bash -c "$1"
}
# shellcheck disable=SC2016
disk_wait_job 'touch "$REMOTE_DEV_TEST_CASE_DIR/first-ready"; while [[ ! -e "$REMOTE_DEV_TEST_CASE_DIR/release" ]]; do sleep 0.05; done' &
first_job=$!
for _ in $(seq 1 100); do
  [[ ! -f "$capacity/first-ready" ]] || break
  sleep 0.05
done
# shellcheck disable=SC2016
disk_wait_job 'touch "$REMOTE_DEV_TEST_CASE_DIR/second-started"' >"$capacity/second.out" 2>&1 &
second_job=$!
for _ in $(seq 1 200); do
  ! grep -qF 'workspace disk is below 96 GB free' "$capacity/second.out" || break
  sleep 0.05
done
started_early=''
[[ ! -e "$capacity/second-started" ]] || started_early=1
touch "$capacity/release"
wait "$first_job"
set +e
wait "$second_job"
status=$?
set -e
if [[ -n $started_early || $status != 0 || ! -e "$capacity/second-started" ]]; then
  echo "FAIL: a job short of disk did not wait for the running job to end (status $status)" >&2
  cat "$capacity/second.out" >&2
  exit 1
fi

# A running job that has not grown keeps its reserve: a second lane job needs
# its own budget plus the first one's, less the few MB the first one holds.
for available_kb in 23900000 24000000; do
  capacity="$fixture/memory-capacity-$available_kb"
  mkdir -p "$capacity"
  printf 'MemTotal: 65760456 kB\nMemAvailable: %s kB\n' "$available_kb" > "$capacity/meminfo"
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_MEMINFO="$capacity/meminfo" REMOTE_DEV_TEST_CASE_DIR="$capacity" \
    bash "$repo/scripts/remote-dev.sh" run job-test bash -c '
      touch "$REMOTE_DEV_TEST_CASE_DIR/first-ready"
      while [[ ! -e "$REMOTE_DEV_TEST_CASE_DIR/release" ]]; do sleep 0.05; done
    ' &
  first_job=$!
  for _ in $(seq 1 100); do
    [[ ! -f "$capacity/first-ready" ]] || break
    sleep 0.05
  done
  if [[ ! -f "$capacity/first-ready" ]]; then
    kill -TERM "$first_job" || true
    wait "$first_job" || true
    echo 'FAIL: first memory capacity fixture did not start' >&2
    exit 1
  fi
  set +e
  # shellcheck disable=SC2016
  PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
    REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    REMOTE_DEV_TEST_MEMINFO="$capacity/meminfo" REMOTE_DEV_TEST_CASE_DIR="$capacity" \
    bash "$repo/scripts/remote-dev.sh" run job-test --max-wait 2 bash -c 'touch "$REMOTE_DEV_TEST_CASE_DIR/second-started"' >/dev/null 2>&1
  status=$?
  set -e
  touch "$capacity/release"
  wait "$first_job"
  if [[ "$available_kb" = 23900000 ]]; then
    [[ "$status" = 75 && ! -e "$capacity/second-started" ]] || {
      echo "FAIL: concurrent remote jobs shared one memory budget (status $status)" >&2
      exit 1
    }
  else
    [[ "$status" = 0 && -e "$capacity/second-started" ]] || {
      echo "FAIL: memory for two budgets did not admit a second remote job (status $status)" >&2
      exit 1
    }
  fi
done

# One FIFO queue admits every job. Before it, four admission protocols competed
# on the host, a job needing every slot waited 4-10 h behind single-slot jobs
# that kept starting first, and nobody could see who held a slot.
queue_case="$fixture/queue"
mkdir -p "$queue_case"
queued_job() {
  local name=$1 class=$2
  REMOTE_DEV_TEST_AVAILABLE_KB=400000000 remote_dev submit job-test --class "$class" bash -c '
    echo "$(date +%s.%N) $1" >>"$REMOTE_DEV_TEST_FIXTURE/queue/started"
    while [[ ! -e "$REMOTE_DEV_TEST_FIXTURE/queue/release-$1" ]]; do sleep 0.05; done
  ' bash "$name"
}
wait_state() {
  local _
  for _ in $(seq 1 200); do
    [[ $(cat "$jobs_dir/$1/state" 2>/dev/null) == *"$2"* ]] && return 0
    sleep 0.05
  done
  echo "FAIL: job $1 never reached state '$2' ($(cat "$jobs_dir/$1/state" 2>/dev/null))" >&2
  exit 1
}
gate_a=$(queued_job gate-a gate)
wait_state "$gate_a" 'running in lane a'
gate_b=$(queued_job gate-b gate)
wait_state "$gate_b" 'a gate is running'
# A short job passes a head that waits for a rule, and needs no lane.
short_c=$(queued_job short-c short)
wait_state "$short_c" running
touch "$queue_case/release-short-c"
# A lane job passes a gate held back by the one-gate rule: it takes lane B,
# and the waiting gate still gets lane A the moment the running gate ends.
job_d=$(queued_job job-d job)
wait_state "$job_d" 'running in lane b'
job_e=$(queued_job job-e job)
wait_state "$job_e" 'both lanes are busy'
queue_view=$(remote_dev queue)
for expected in "$gate_a.* gate .* a " "$job_d.* job .* b " "^1 .*$gate_b .* gate .*a gate is running" "^2 .*$job_e .* job .*both lanes are busy; lane a: pid [0-9]+"; do
  grep -qE "$expected" <<<"$queue_view" || {
    echo "FAIL: the queue view lacks /$expected/" >&2
    printf '%s\n' "$queue_view" >&2
    exit 1
  }
done
touch "$queue_case/release-gate-a"
wait_state "$gate_b" 'running in lane a'
[[ $(cat "$jobs_dir/$job_e/state") == queued* ]] || { echo 'FAIL: a later job took the lane the head waited for' >&2; exit 1; }
touch "$queue_case/release-job-d"
wait_state "$job_e" 'running in lane b'
touch "$queue_case/release-gate-b" "$queue_case/release-job-e"
for job in "$gate_a" "$gate_b" "$short_c" "$job_d" "$job_e"; do
  remote_dev attach "$job" >/dev/null 2>&1 || { echo "FAIL: queued job $job did not finish cleanly" >&2; exit 1; }
done
[[ $(awk '{print $2}' "$queue_case/started" | tr '\n' ' ') == 'gate-a short-c job-d gate-b job-e ' ]] || {
  echo "FAIL: jobs started out of queue order: $(awk '{print $2}' "$queue_case/started" | tr '\n' ' ')" >&2
  exit 1
}

# Memory admission counts what running jobs may still grow into, not their
# whole budgets again: MemAvailable already leaves out what they hold. With 16 GB
# per running job counted on top of MemAvailable, three light jobs and 47 of
# 62 GB available kept every further job waiting. The fixture jobs' measured
# peaks are tiny, so budgets are the class floors: lane jobs 12 GB, short 6 GB.
mem_case="$fixture/memory-admission"
mkdir -p "$mem_case"
set_available() { printf 'MemTotal: 65760456 kB\nMemAvailable: %s kB\n' "$1" >"$mem_case/meminfo"; }
mem_job() { # mem_job <name> <class>: a job that runs until $mem_case/release-<name> exists
  REMOTE_DEV_TEST_AVAILABLE_KB=400000000 REMOTE_DEV_TEST_MEMINFO="$mem_case/meminfo" remote_dev submit job-test --class "$2" bash -c '
    echo "$1" >>"$REMOTE_DEV_TEST_FIXTURE/memory-admission/started"
    while [[ ! -e "$REMOTE_DEV_TEST_FIXTURE/memory-admission/release-$1" ]]; do sleep 0.05; done
  ' bash "$1"
}
started_mem() { grep -qx "$1" "$mem_case/started" 2>/dev/null; }
set_available 200000000
lane_1=$(mem_job lane-1 job)
lane_2=$(mem_job lane-2 job)
short_1=$(mem_job short-1 short)
wait_state "$lane_1" 'running in lane'
wait_state "$lane_2" 'running in lane'
wait_state "$short_1" 'running in lane'
# Three light jobs run and 47 GB are available: a short job starts.
set_available 47000000
short_2=$(mem_job short-2 short)
wait_state "$short_2" 'running in lane'
# Two short jobs run beside the lanes at most.
short_3=$(mem_job short-3 short)
wait_state "$short_3" 'short jobs run, the most that run beside the lanes'
touch "$mem_case/release-short-1" "$mem_case/release-short-2"
wait_state "$short_3" 'running in lane'
touch "$mem_case/release-short-3"
for job in "$short_1" "$short_2" "$short_3"; do remote_dev attach "$job" >/dev/null 2>&1; done
# Running jobs that have not grown keep their reserve: with two light lane jobs,
# a short job needs 6 + 12 + 12 GB less the few MB they hold.
set_available 29900000
short_4=$(mem_job short-4 short)
wait_state "$short_4" 'host memory is below 29.9 GB available'
set_available 30100000
wait_state "$short_4" 'running in lane'
touch "$mem_case/release-short-4"
remote_dev attach "$short_4" >/dev/null 2>&1
# Really short of memory: a short job waits even with no lane taken.
touch "$mem_case/release-lane-1" "$mem_case/release-lane-2"
remote_dev attach "$lane_1" >/dev/null 2>&1 || true
remote_dev attach "$lane_2" >/dev/null 2>&1 || true
set_available 3000000
short_5=$(mem_job short-5 short)
wait_state "$short_5" 'host memory is below 6.0 GB available'
set_available 200000000
wait_state "$short_5" 'running in lane'
touch "$mem_case/release-short-5"
remote_dev attach "$short_5" >/dev/null 2>&1
# A short job the short-job cap holds at the head of the queue waits for a
# short job, not for a lane: a lane job submitted after it passes it while the
# lanes are free, leaving the waiting short job's budget free (12 + 6 + 6 + 6 GB
# less the few MB the running short jobs hold). Short jobs keep their order.
short_7=$(mem_job short-7 short)
short_8=$(mem_job short-8 short)
wait_state "$short_7" 'running in lane'
wait_state "$short_8" 'running in lane'
short_9=$(mem_job short-9 short)
wait_state "$short_9" 'short jobs run, the most that run beside the lanes'
short_10=$(mem_job short-10 short)
wait_state "$short_10" 'queued: position 2'
set_available 29900000
lane_5=$(mem_job lane-5 job)
wait_state "$lane_5" 'host memory is below 29.9 GB available: this job job'"'"'s budget plus what the running jobs may still grow into, and the budget of the head of the queue'
set_available 30100000
wait_state "$lane_5" 'running in lane'
if started_mem short-9 || started_mem short-10; then
  echo 'FAIL: a short job started beyond the short-job cap' >&2
  exit 1
fi
touch "$mem_case/release-short-7"
wait_state "$short_9" 'running in lane'
started_mem short-10 && { echo 'FAIL: a short job passed the short job ahead of it' >&2; exit 1; }
touch "$mem_case/release-short-8"
wait_state "$short_10" 'running in lane'
touch "$mem_case/release-short-9" "$mem_case/release-short-10" "$mem_case/release-lane-5"
for job in "$short_7" "$short_8" "$short_9" "$short_10" "$lane_5"; do remote_dev attach "$job" >/dev/null 2>&1; done
set_available 200000000
# The head of the queue is not starved by short jobs: a gate (24 GB) waits for a
# lane that two light lane jobs hold. With 40 GB available a short job would fit
# (6 + 12 + 12), and once a lane came free the gate would need 24 + 12 + 6 GB
# and wait for the short job. A short job passes the head only with the head's
# budget left free, so here it waits and the gate starts when the lane is free.
set_available 200000000
lane_3=$(mem_job lane-3 job)
lane_4=$(mem_job lane-4 job)
wait_state "$lane_3" 'running in lane'
wait_state "$lane_4" 'running in lane'
head_job=$(mem_job head gate)
wait_state "$head_job" 'both lanes are busy'
set_available 40000000
short_6=$(mem_job short-6 short)
wait_state "$short_6" 'and the budget of the head of the queue'
touch "$mem_case/release-lane-3"
wait_state "$head_job" 'running in lane'
started_mem short-6 && { echo 'FAIL: a short job took the memory the head of the queue needed' >&2; exit 1; }
touch "$mem_case/release-head"
wait_state "$short_6" 'running in lane'
touch "$mem_case/release-lane-4" "$mem_case/release-short-6"
for job in "$lane_3" "$lane_4" "$head_job" "$short_6"; do remote_dev attach "$job" >/dev/null 2>&1; done
grep -qE "^[0-9]+ job [0-9]+ " "$fixture/remote/cache/queue/memory-history" || {
  echo 'FAIL: finished jobs did not record their measured memory peaks' >&2
  exit 1
}

# Scripts that still take the lock files directly: their slots count as held,
# and an admission lock they keep while waiting never hangs a queued job (it
# blocked every run without a timeout).
setsid flock "$fixture/remote/cache/.heavy-1.lock" flock "$fixture/remote/cache/.heavy-2.lock" \
  flock "$fixture/remote/cache/.admission.lock" sleep 30 &
legacy=$!
sleep 0.3
set +e
REMOTE_DEV_TEST_AVAILABLE_KB=400000000 remote_dev run job-test --max-wait 8 bash -c 'touch "$REMOTE_DEV_TEST_FIXTURE/legacy-started"' \
  >"$fixture/legacy.out" 2>&1
status=$?
set -e
kill -- "-$legacy" 2>/dev/null || true
wait "$legacy" 2>/dev/null || true
if [[ $status != 75 || -e "$fixture/legacy-started" ]] || ! grep -qE 'admission lock is held by pid [0-9]+ \(flock' "$fixture/legacy.out"; then
  echo "FAIL: a queued job did not wait out a held admission lock with its holder named (status $status)" >&2
  cat "$fixture/legacy.out" >&2
  exit 1
fi

# With the lane slices installed, an admitted job gets its lane's slice and CPUs.
cat > "$fixture/bin/systemctl" <<'SYSTEMCTL'
#!/usr/bin/env bash
case "$*" in
  "show -p FragmentPath --value fw-lane-a.slice") echo /etc/systemd/system/fw-lane-a.slice ;;
  "show -p AllowedCPUs --value fw-lane-a.slice") echo 0 ;;
esac
SYSTEMCTL
chmod +x "$fixture/bin/systemctl"
REMOTE_DEV_TEST_AVAILABLE_KB=400000000 remote_dev run job-test bash -c '
  [[ $FW_LANE == a && $FW_LANE_SLICE == fw-lane-a.slice && $(nproc) == 1 ]] ||
    { echo "FAIL: an admitted job did not get its installed lane (lane $FW_LANE, slice $FW_LANE_SLICE, $(nproc) CPUs)" >&2; exit 1; }
' >"$fixture/lane.out" 2>&1 || { cat "$fixture/lane.out" >&2; exit 1; }
rm -f "$fixture/bin/systemctl"

# A container outlives the command that started it whenever that command dies
# before its own cleanup (a SIGKILL, an OOM kill, a go test timeout panic), and
# leaked database containers kept half of the remote host's memory. The fake
# Docker keeps one file per container listing its labels.
docker_dir="$fixture/containers"
mkdir -p "$docker_dir" "$fixture/container-jobs"
cat > "$fixture/bin/docker" <<'DOCKER'
#!/usr/bin/env bash
dir=$REMOTE_DEV_TEST_DOCKER_DIR
while [[ ${1:-} == --log-level ]]; do shift 2; done
[[ ${1:-} != container ]] || shift
case ${1:-} in
  run|create)
    shift
    name='' labels=()
    while (( $# )); do
      case $1 in
        --label) labels+=("$2"); shift 2 ;;
        --name) name=$2; shift 2 ;;
        --cgroup-parent) labels+=("cgroup-parent=$2"); shift 2 ;;
        -*) shift ;;
        *) break ;;
      esac
    done
    printf '%s\n' "${labels[@]}" > "$dir/$name"
    printf '%s\n' "$name"
    ;;
  ps)
    shift
    filter='' format=''
    while (( $# )); do
      case $1 in
        --filter) filter=${2#label=}; shift 2 ;;
        --format) format=$2; shift 2 ;;
        *) shift ;;
      esac
    done
    for container in "$dir"/*; do
      [[ -f $container ]] || continue
      while IFS= read -r label; do
        [[ -n $label ]] || continue
        [[ $label == "$filter" || ( $filter != *=* && ${label%%=*} == "$filter" ) ]] || continue
        if [[ -n $format ]]; then printf '%s %s\n' "${container##*/}" "${label#*=}"; else printf '%s\n' "${container##*/}"; fi
      done < "$container"
    done
    ;;
  rm)
    shift
    for argument in "$@"; do [[ $argument == -* ]] || rm -f -- "$dir/$argument"; done
    ;;
  version) echo 29.0.0 ;;
  *) exit 1 ;;
esac
DOCKER
chmod +x "$fixture/bin/docker"

PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_DOCKER_DIR="$docker_dir" \
  bash "$runner" "$fixture/container-jobs" bash -c '
    docker --log-level error run -d --name finished-job image >/dev/null
    grep -q "^frameworks.remote-dev.runner=" "$REMOTE_DEV_TEST_DOCKER_DIR/finished-job"
  ' || { echo 'FAIL: a container started by a remote job did not carry the job runner label' >&2; exit 1; }
[[ ! -e "$docker_dir/finished-job" ]] || { echo 'FAIL: a container started by a remote job outlived the job' >&2; exit 1; }

# Lanes: a job admitted into an installed lane slice runs on the lane's CPUs,
# and its containers join the slice, so its database fixtures cannot exhaust
# the other lane's memory. A parent the command chose itself is kept.
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_DOCKER_DIR="$docker_dir" FW_LANE_SLICE=fw-lane-b.slice FW_LANE_CPUS=0 \
  bash "$runner" "$fixture/container-jobs" bash -c '
    [[ $(nproc) == 1 ]] || { echo "FAIL: a lane job was not pinned to its lane CPUs ($(nproc) CPUs)" >&2; exit 1; }
    docker run -d --name lane-job image >/dev/null
    docker create --cgroup-parent custom.slice --name own-parent image >/dev/null
    grep -qx "cgroup-parent=fw-lane-b.slice" "$REMOTE_DEV_TEST_DOCKER_DIR/lane-job" ||
      { echo "FAIL: a lane job container did not join the lane slice" >&2; exit 1; }
    [[ $(grep -c "^cgroup-parent=" "$REMOTE_DEV_TEST_DOCKER_DIR/own-parent") == 1 ]] &&
      grep -qx "cgroup-parent=custom.slice" "$REMOTE_DEV_TEST_DOCKER_DIR/own-parent" ||
      { echo "FAIL: the lane slice replaced a cgroup parent the command chose" >&2; exit 1; }
  '

PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_DOCKER_DIR="$docker_dir" \
  bash "$runner" "$fixture/container-jobs" bash -c '
    docker container create --name cancelled-job image >/dev/null
    touch "$1/container-ready"
    sleep 60 &
    wait
  ' bash "$fixture" &
job=$!
for _ in $(seq 1 100); do
  [[ ! -f "$fixture/container-ready" ]] || break
  sleep 0.05
done
[[ -f "$fixture/container-ready" ]] || { kill -TERM "$job"; echo 'FAIL: container job did not start' >&2; exit 1; }
kill -TERM "$job"
wait "$job" || true
[[ ! -e "$docker_dir/cancelled-job" ]] || { echo 'FAIL: a container started by a cancelled remote job outlived the job' >&2; exit 1; }
assert_empty "$fixture/container-jobs"

# Admission removes the containers of a runner that no longer exists (a runner
# killed outright never reaches its own cleanup) and keeps those of a live
# runner and every container no remote job started.
read -r boot_id < /proc/sys/kernel/random/boot_id
own_start=$(awk '{print $22}' "/proc/$$/stat")
printf 'frameworks.remote-dev.runner=%s/%s/%s\n' "$boot_id" 999999999 1 > "$docker_dir/dead-runner"
printf 'frameworks.remote-dev.runner=%s/%s/%s\n' "$boot_id" "$$" "$((own_start + 1))" > "$docker_dir/reused-pid"
printf 'frameworks.remote-dev.runner=%s/%s/%s\n' previous-boot "$$" "$own_start" > "$docker_dir/previous-boot"
printf 'frameworks.remote-dev.runner=%s/%s/%s\n' "$boot_id" "$$" "$own_start" > "$docker_dir/live-runner"
printf 'com.docker.compose.project=fw-stack-1\n' > "$docker_dir/unowned"
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture REMOTE_DEV_TEST_DOCKER_DIR="$docker_dir" \
  bash "$repo/scripts/remote-dev.sh" run job-test true
for container in dead-runner reused-pid previous-boot; do
  [[ ! -e "$docker_dir/$container" ]] || { echo "FAIL: admission kept the container of a runner that no longer exists ($container)" >&2; exit 1; }
done
for container in live-runner unowned; do
  [[ -e "$docker_dir/$container" ]] || { echo "FAIL: admission removed a container whose owner still exists ($container)" >&2; exit 1; }
done
rm -f "$fixture/bin/docker"

cat > "$fixture/bin/python3" <<'PYTHON'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$REMOTE_DEV_TEST_STORAGE_ARGS"
PYTHON
chmod +x "$fixture/bin/python3"
PATH="$fixture/bin:$PATH" REMOTE_DEV_TEST_ROOT="$fixture/remote" \
  REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
  REMOTE_DEV_TEST_AVAILABLE_KB=1 REMOTE_DEV_TEST_STORAGE_ARGS="$fixture/storage-args" \
  bash "$repo/scripts/remote-dev.sh" storage job-test
[[ $(cat "$fixture/storage-args") = scripts/remote-dev-storage.py ]] || {
  echo 'FAIL: storage audit gained an empty argument or required build disk headroom' >&2
  exit 1
}

# The real env targets must honor the shared cache rather than compiling a
# second standard library in every checkout. The stub records the child env.
mkdir -p "$fixture/env-targets/scripts/env"
cat > "$fixture/bin/go" <<'GO'
#!/usr/bin/env bash
printf '%s\n' "$GOCACHE" >> "$REMOTE_DEV_TEST_CACHE_LOG"
[[ -z "${REMOTE_DEV_TEST_GO_TEST_NAME:-}" ]] || printf '%s\n' "$REMOTE_DEV_TEST_GO_TEST_NAME"
exit "${REMOTE_DEV_TEST_GO_EXIT:-0}"
GO
chmod +x "$fixture/bin/go"
PATH="$fixture/bin:$PATH" GOCACHE="$fixture/shared-cache" REMOTE_DEV_TEST_CACHE_LOG="$fixture/cache-log" \
  make --no-print-directory -f "$repo/Makefile" -C "$fixture/env-targets" env frontend-env >/dev/null
[[ $(wc -l < "$fixture/cache-log") = 3 ]] || { echo 'FAIL: env targets did not run all three Go commands' >&2; exit 1; }
if grep -vxF "$fixture/shared-cache" "$fixture/cache-log"; then
  echo 'FAIL: env targets replaced the explicitly configured shared Go cache' >&2
  exit 1
fi
mkdir -p "$fixture/env-targets/config/env"
cp "$repo/scripts/verify-compose-profiles.sh" "$fixture/env-targets/scripts/"
set +e
PATH="$fixture/bin:$PATH" GOCACHE="$fixture/shared-cache" REMOTE_DEV_TEST_CACHE_LOG="$fixture/compose-cache-log" REMOTE_DEV_TEST_GO_EXIT=42 \
  bash "$fixture/env-targets/scripts/verify-compose-profiles.sh"
status=$?
set -e
[[ "$status" = 42 ]] || { echo 'FAIL: compose verifier lost the Go command failure' >&2; exit 1; }
[[ $(cat "$fixture/compose-cache-log") = "$fixture/shared-cache" ]] || { echo 'FAIL: compose verifier replaced the shared Go cache' >&2; exit 1; }
PATH="$fixture/bin:$PATH" GOCACHE="$fixture/shared-cache" REMOTE_DEV_TEST_CACHE_LOG="$fixture/selection-cache-log" REMOTE_DEV_TEST_GO_TEST_NAME=TestFixture \
  bash "$repo/scripts/check-go-test-selection.sh" "$fixture/env-targets" ./fixture TestFixture '^TestFixture$' >/dev/null
[[ $(cat "$fixture/selection-cache-log") = "$fixture/shared-cache" ]] || { echo 'FAIL: test selection replaced the shared Go cache' >&2; exit 1; }
PATH="$fixture/bin:$PATH" GOCACHE="$fixture/shared-cache" FRAMEWORKS_TEST_SELECTION_GOCACHE="$fixture/explicit-selection-cache" \
  REMOTE_DEV_TEST_CACHE_LOG="$fixture/explicit-cache-log" REMOTE_DEV_TEST_GO_TEST_NAME=TestFixture \
  bash "$repo/scripts/check-go-test-selection.sh" "$fixture/env-targets" ./fixture TestFixture '^TestFixture$' >/dev/null
[[ $(cat "$fixture/explicit-cache-log") = "$fixture/explicit-selection-cache" ]] || { echo 'FAIL: explicit selection cache override was ignored' >&2; exit 1; }
echo 'PASS: remote job lifecycle and shared build-cache configuration'
