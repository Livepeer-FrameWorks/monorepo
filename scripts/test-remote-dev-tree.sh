#!/usr/bin/env bash
# Job trees (scripts/remote-dev-jobs.sh): a job runs in its own checkout of the
# slot as it was at submission, a later sync of the slot never reaches it, and
# no checkout outlives the job, whatever its end, unless a stack is still up
# from it. A job of the scripts before job trees, queued or running when they
# arrive, still finishes.
set -euo pipefail
command -v setsid >/dev/null || { echo 'SKIP: remote job trees require Linux setsid'; exit 0; }
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d)
trap 'if pkill -TERM -f -- "$fixture/remote/cache/jobs/" 2>/dev/null; then sleep 0.5; fi; rm -rf "$fixture"' EXIT
unset GOCACHE GOMODCACHE
export REMOTE_DEV_QUEUE_POLL_SECONDS=0.2 F=$fixture

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# The simulated host: SSH runs the remote command locally with the host's
# paths moved into the fixture, and stubs stand in for the host's tools.
mkdir -p "$fixture/bin" "$fixture/remote"
cat >"$fixture/bin/ssh" <<'SSH'
#!/usr/bin/env bash
command=${!#}
command=${command//\/srv\/frameworks-dev/$F/remote}
command=${command//\/proc\/meminfo/$F/remote/meminfo}
[[ $command != "bash -lc "* ]] || command="bash -c ${command#"bash -lc "}"
exec bash -c "$command"
SSH
printf 'MemTotal: 400000000 kB\nMemAvailable: 200000000 kB\n' >"$fixture/remote/meminfo"
cat >"$fixture/bin/df" <<'DF'
#!/usr/bin/env bash
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\nfixture 900000000 1000 800000000 1%% /\n'
DF
cat >"$fixture/bin/go" <<'GO'
#!/usr/bin/env bash
[[ "$*" != "env GOVERSION" ]] || echo "${TREE_TEST_GO:-go1.27.4}"
GO
printf '#!/usr/bin/env bash\necho 24\n' >"$fixture/bin/node"
printf '#!/usr/bin/env bash\necho 10.0.0\n' >"$fixture/bin/pnpm"
# `ps` lists "<project> <working_dir>" of the compose containers in $F/compose.
cat >"$fixture/bin/docker" <<'DOCKER'
#!/usr/bin/env bash
case ${1:-} in
  version) echo 29.0.0 ;;
  ps) [[ " $* " != *com.docker.compose.project.working_dir* ]] || cat "$F/compose" 2>/dev/null ;;
esac
exit 0
DOCKER
chmod +x "$fixture/bin/"*

# make_slot <name> [scripts-dir]: a synced slot checkout at one commit with an
# untracked file, as sync leaves it.
make_slot() {
  local slot=$fixture/remote/workspaces/fixture/$1/monorepo scripts=${2:-$repo/scripts}
  mkdir -p "$slot/scripts" "$slot/pkg" "$slot/ansible"
  cp "$scripts/remote-dev-jobs.sh" "$scripts/remote-dev-job.sh" "$scripts/remote-dev-preflight.sh" "$slot/scripts/"
  cp "$repo/ansible/requirements-ci-molecule.txt" "$slot/ansible/"
  printf 'module fixture\n\ngo 1.27.0\n' >"$slot/pkg/go.mod"
  echo v1 >"$slot/marker.txt"
  echo doomed >"$slot/deleted-later.txt"
  echo .stack/ >"$slot/.gitignore"
  git -C "$slot" init -q
  git -C "$slot" add -A
  git -C "$slot" -c user.name=t -c user.email=t@t commit -qm first
  echo dirty-v1 >"$slot/dirty.txt"
  rm "$slot/deleted-later.txt"
  printf '%s\n' "$slot"
}
slot=$(make_slot tree-test)
first_commit=$(git -C "$slot" rev-parse HEAD)
jobs_dir=$fixture/remote/cache/jobs/$(id -un)

remote_dev() {
  PATH="$fixture/bin:$PATH" REMOTE_DEV_HOST=fixture REMOTE_DEV_PORT=22 REMOTE_DEV_USER=fixture \
    bash "$repo/scripts/remote-dev.sh" "$@"
}
wait_for() {
  local _
  for _ in $(seq 1 300); do
    [[ ! -e $1 ]] || return 0
    sleep 0.05
  done
  fail "$2"
}
wait_state() {
  local _
  for _ in $(seq 1 300); do
    [[ $(cat "$jobs_dir/$1/state" 2>/dev/null) == *"$2"* ]] && return 0
    sleep 0.05
  done
  fail "job $1 never reached state '$2' ($(cat "$jobs_dir/$1/state" 2>/dev/null))"
}
finished() { # finished <job> <expected exit>
  local status=0
  remote_dev attach "$1" >"$fixture/attach.out" 2>&1 || status=$?
  [[ $status == "$2" ]] || { cat "$fixture/attach.out" >&2; fail "job $1 exited $status, expected $2"; }
}
no_tree_left() { # no_tree_left <job> <case>
  [[ ! -e $jobs_dir/$1/tree ]] || fail "the $2 job left its tree $jobs_dir/$1/tree behind"
  [[ $(git -C "$slot" worktree list | wc -l) == 1 ]] ||
    fail "the slot still lists a worktree of the $2 job: $(git -C "$slot" worktree list)"
}
# A job's tree moves at admission to a run path its slot reuses, run-N beside
# the slot's checkout (Go keys its caches by package directory).
ran_in_own_tree() { # ran_in_own_tree <job> <recorded pwd file> <case>
  [[ $(<"$2") =~ ^${slot%/*}/run-[0-9]+$ ]] || fail "the $3 job ran in $(<"$2"), not in its own tree at a run path of its slot"
  grep -qE "running at ${slot%/*}/run-[0-9]+$" "$jobs_dir/$1/events.log" || fail "the $3 job's events do not name its run path"
}

# Other workspaces' stacks run on the host throughout.
printf 'fw-stack-3 %s\n' "$fixture/remote/workspaces/fixture/other/monorepo" >"$fixture/compose"

# 1. Every end of a job removes its tree: success, failure, cancel while
# running, cancel while queued, a preflight refusal and a lost supervisor.
# shellcheck disable=SC2016
job=$(remote_dev submit tree-test bash -c 'pwd >"$F/ok.pwd"; test -f dirty.txt && test ! -e deleted-later.txt')
finished "$job" 0
ran_in_own_tree "$job" "$fixture/ok.pwd" successful
no_tree_left "$job" successful

# shellcheck disable=SC2016
job=$(remote_dev submit tree-test bash -c 'pwd >"$F/failed.pwd"; mkdir -p .stack/slot-7/runner-state;
  echo compose-evidence >.stack/slot-7/compose.log; echo scenario >.stack/slot-7/runner-state/upload.log;
  echo 01 >.stack/slot-7/failed-scenarios.txt; printf "01\t60\n" >.stack/scenario-durations.tsv; exit 7')
finished "$job" 7
ran_in_own_tree "$job" "$fixture/failed.pwd" failed
# Consecutive jobs of a slot run at the same path, so Go's build and test
# caches carry over: a new path per job rebuilt and retested every package.
[[ $(<"$fixture/failed.pwd") == "$(<"$fixture/ok.pwd")" ]] ||
  fail "consecutive jobs of a slot ran at different paths: $(<"$fixture/ok.pwd"), then $(<"$fixture/failed.pwd")"
no_tree_left "$job" failed
[[ $(cat "$jobs_dir/$job/stack/slot-7/compose.log" 2>/dev/null) == compose-evidence &&
  $(cat "$jobs_dir/$job/stack/slot-7/runner-state/upload.log" 2>/dev/null) == scenario ]] ||
  fail "the failed job's stack evidence is not in $jobs_dir/$job/stack"
[[ $(cat "$slot/.stack/slot-7/failed-scenarios.txt" 2>/dev/null) == 01 && -s $slot/.stack/scenario-durations.tsv ]] ||
  fail "the slot did not keep the failed scenarios and durations of its last stack run"
grep -qF "stack evidence: $jobs_dir/$job/stack" <<<"$(remote_dev status "$job")" || fail "status does not name the stack evidence"
# shellcheck disable=SC2016
job=$(remote_dev submit tree-test bash -c 'cat .stack/slot-7/failed-scenarios.txt >"$F/seeded"')
finished "$job" 0
[[ $(cat "$fixture/seeded" 2>/dev/null) == 01 ]] || fail "a new tree did not get the slot's failed scenarios (STACK_SCENARIOS=failed)"

# Stack evidence is diagnostics only. A passed stack run left 62 MB per job
# (the bootstrapdecl binary), older ones up to 750 MB (the Mist build and its
# context, release packages in runner-state), and some .stack directories held
# a Go cache or native builds. Build outputs, certificates and generated
# secrets go with the tree; an oversized file or an unknown directory is left
# out and named in the job output.
# shellcheck disable=SC2016
job=$(remote_dev submit tree-test bash -c 'd=.stack/slot-8; mkdir -p $d/bin $d/certs $d/mist $d/mist-context/source $d/runner-state/edge-release .stack/go-cache
  echo bin >$d/bin/bootstrapdecl; echo key >$d/certs/stack-ca.key; echo pw >$d/secrets.env; echo env >$d/stack.env
  echo tar >$d/mist/mist.tar.gz; echo src >$d/mist-context/source/main.c; echo cache >.stack/go-cache/entry
  echo compose >$d/compose.log; printf "01\tPASS\n" >$d/scenario-results.tsv; echo note >$d/runner-state/edge-release/steps.log
  head -c 17000000 /dev/zero >$d/runner-state/edge-release/mist.tar.gz; head -c 17000000 /dev/zero | tr "\\0" a >$d/runner-state/huge.log
  echo token >$d/runner-state/qa.jwt; echo x >$d/unknown.bin; echo ok >.stack/galaxy.log
  r=.stack/staging-20261229T120000Z-42; mkdir -p $r/faults $r/sdk-venv/bin; echo fault >$r/faults/edge-a; echo py >$r/sdk-venv/bin/python
  echo cookie >$r/operator.jar; printf "01\tPASS\n" >$r/scenario-results.tsv')
finished "$job" 0
no_tree_left "$job" 'passed stack'
evidence=$jobs_dir/$job/stack
for left in slot-8/bin slot-8/certs slot-8/secrets.env slot-8/stack.env slot-8/mist slot-8/mist-context go-cache \
  slot-8/runner-state/edge-release/mist.tar.gz slot-8/runner-state/huge.log slot-8/runner-state/qa.jwt slot-8/unknown.bin staging-20261229T120000Z-42/sdk-venv \
  staging-20261229T120000Z-42/operator.jar; do
  [[ ! -e $evidence/$left ]] || fail "a passed job kept $left as stack evidence"
done
[[ $(cat "$evidence/slot-8/compose.log" 2>/dev/null) == compose && -s $evidence/slot-8/scenario-results.tsv &&
  $(cat "$evidence/slot-8/runner-state/edge-release/steps.log" 2>/dev/null) == note && -s $evidence/galaxy.log &&
  $(cat "$evidence/staging-20261229T120000Z-42/faults/edge-a" 2>/dev/null) == fault &&
  -s $evidence/staging-20261229T120000Z-42/scenario-results.tsv ]] ||
  fail "a passed job did not keep its stack diagnostics: $(cd "$evidence" 2>/dev/null && find . -type f | sort | tr '\n' ' ')"
for named in 'go-cache (not stack evidence)' 'slot-8/unknown.bin (not stack evidence)' \
  'slot-8/runner-state/edge-release: 1 binary file, 16 MB (packages, executables or media, not diagnostics)' \
  'slot-8/runner-state/huge.log (16 MB, over the 16 MB bound for one file)'; do
  grep -qF "remote-dev:   $named" "$fixture/attach.out" || { cat "$fixture/attach.out" >&2; fail "the job output does not name what was left out: $named"; }
done
grep -qE '^(slot-8/(bin|certs|secrets\.env|stack\.env|mist|mist-context|runner-state/qa\.jwt)|staging-20261229T120000Z-42/(sdk-venv|operator\.jar)) ' "$jobs_dir/$job/stack-left-out" &&
  fail 'build outputs, certificates and secrets, which stack evidence never holds, are named as left out'
# The staging edge release journal stops the next staging run while an earlier
# one has not put the release targets back; it lives in the slot between jobs.
job=$(remote_dev submit tree-test bash -c 'echo open >.stack/staging-edge-release-open.json')
finished "$job" 0
[[ -s $slot/.stack/staging-edge-release-open.json ]] || fail 'the slot did not keep the staging edge release journal'
# shellcheck disable=SC2016
job=$(remote_dev submit tree-test bash -c 'test -s .stack/staging-edge-release-open.json && touch "$F/journal-seen"; rm .stack/staging-edge-release-open.json')
finished "$job" 0
[[ -e $fixture/journal-seen && ! -e $slot/.stack/staging-edge-release-open.json ]] ||
  fail 'the staging edge release journal did not follow the jobs that opened and closed it'

# shellcheck disable=SC2016
job=$(remote_dev submit tree-test bash -c 'touch "$F/cancel-ready"; sleep 60 & wait')
wait_for "$fixture/cancel-ready" 'the job to cancel did not start'
remote_dev cancel "$job" >/dev/null
finished "$job" 143
no_tree_left "$job" 'cancelled running'

# shellcheck disable=SC2016
blocker=$(remote_dev submit tree-test --class gate bash -c 'touch "$F/blocker-ready"; while [[ ! -e $F/blocker-release ]]; do sleep 0.05; done')
wait_for "$fixture/blocker-ready" 'the blocking gate did not start'
queued=$(remote_dev submit tree-test --class gate true)
wait_state "$queued" 'a gate is running'
[[ -d $jobs_dir/$queued/tree ]] || fail 'a queued job has no tree of its own'
remote_dev cancel "$queued" >/dev/null
finished "$queued" 143
[[ ! -e $jobs_dir/$queued/tree ]] || fail 'the cancelled queued job left its tree behind'
[[ -d $jobs_dir/$blocker/tree ]] || fail "removing a queued job's tree removed the running job's tree"
touch "$fixture/blocker-release"
finished "$blocker" 0
no_tree_left "$blocker" 'blocking gate'

job=$(TREE_TEST_GO=go1.20.1 remote_dev submit tree-test true)
finished "$job" 78
no_tree_left "$job" 'refused by the preflight'

# Its command leaves two processes behind in their own sessions: one outside
# the tree, which must not hold the tree, and one still working in it, which
# keeps it until that process ends.
# shellcheck disable=SC2016
lost=$(remote_dev submit tree-test bash -c 'echo $$ >"$F/lost-group"
  setsid bash -c "cd /; exec sleep 120" </dev/null >/dev/null 2>&1 & echo $! >"$F/lost-outside"
  setsid sleep 120 </dev/null >/dev/null 2>&1 & echo $! >"$F/lost-inside"
  touch "$F/lost-ready"; sleep 60')
wait_for "$fixture/lost-ready" 'the lost job did not start'
read -r supervisor _ <"$jobs_dir/$lost/supervisor"
kill -KILL "$supervisor"
kill -KILL -- "-$(<"$fixture/lost-group")"
sleep 0.3
[[ -d $jobs_dir/$lost/tree ]] || fail 'the killed supervisor fixture already lost its tree'
finished "$(remote_dev submit tree-test true)" 0
[[ -d $jobs_dir/$lost/tree ]] || fail 'a submission removed the tree a process of a lost job still works in'
kill "$(<"$fixture/lost-inside")"
sleep 0.2
job=$(remote_dev submit tree-test true)
finished "$job" 0
alive_outside=''
kill "$(<"$fixture/lost-outside")" 2>/dev/null && alive_outside=1
[[ ! -e $jobs_dir/$lost/tree ]] || fail 'the next submission did not release the tree of a job whose supervisor was killed'
[[ -n $alive_outside ]] || fail 'the process left outside the tree ended before the check'
grep -qF 'tree released after the job ended' "$jobs_dir/$lost/events.log" || fail 'the released lost tree has no event'
no_tree_left "$job" 'after a lost one'

# 2. Syncing the slot while its jobs wait or run changes neither: each runs the
# commit, files and deletions of its submission.
# shellcheck disable=SC2016
running=$(remote_dev submit tree-test --class gate bash -c 'touch "$F/running-ready"
  while [[ ! -e $F/running-release ]]; do sleep 0.05; done
  echo "$(git rev-parse HEAD) $(<marker.txt) $(<dirty.txt)" >"$F/running.seen"')
wait_for "$fixture/running-ready" 'the running job did not start'
# shellcheck disable=SC2016
queued=$(remote_dev submit tree-test --class gate bash -c '
  echo "$(git rev-parse HEAD) $(<marker.txt) $(<dirty.txt) $(test -e new.txt && echo new) $(test -e deleted-later.txt && echo undeleted)" >"$F/queued.seen"')
wait_state "$queued" 'a gate is running'
# What sync does to the slot: a new commit, other untracked files, a new file.
echo v2 >"$slot/marker.txt"
git -C "$slot" -c user.name=t -c user.email=t@t commit -qam second
echo dirty-v2 >"$slot/dirty.txt"
echo new >"$slot/new.txt"
echo restored >"$slot/deleted-later.txt"
touch "$fixture/running-release"
finished "$running" 0
finished "$queued" 0
want="$first_commit v1 dirty-v1"
[[ $(<"$fixture/running.seen") == "$want" ]] || fail "a sync changed a running job: saw '$(<"$fixture/running.seen")', submitted '$want'"
[[ $(<"$fixture/queued.seen") == "$want  " ]] || fail "a sync changed a queued job: saw '$(<"$fixture/queued.seen")', submitted '$want'"
grep -q "^=== attempt 1 .* commit $first_commit+changes: " "$fixture/attach.out" || fail 'the queued job output does not name its submitted commit'
no_tree_left "$queued" 'queued across a sync'

# 3. A stack still up when its job ends keeps the tree (STACK_KEEP=1). The next
# stack job of the slot runs there at its own submitted state (STACK_REUSE=1),
# and the job that takes the stack down removes the tree.
# shellcheck disable=SC2016
keeper=$(remote_dev submit tree-test bash -c 'pwd >"$F/keeper.pwd"; mkdir -p .stack/slot-9
  echo kept-run >.stack/slot-9/scenario-results.tsv; printf "fw-stack-9 %s\n" "$PWD" >>"$F/compose"' STACK_KEEP=1 scripts/stack/verify.sh)
finished "$keeper" 0
[[ -d $jobs_dir/$keeper/tree && $(cat "$jobs_dir/$keeper/kept" 2>/dev/null) == fw-stack-9 ]] ||
  fail 'a job whose stack is still up did not keep its tree'
grep -qF "kept $(<"$fixture/keeper.pwd") for the stack still up from it (fw-stack-9)" "$fixture/attach.out" ||
  fail 'the kept tree is not reported in the job output'
# A submission meanwhile keeps the tree too.
finished "$(remote_dev submit tree-test true)" 0
[[ -d $jobs_dir/$keeper/tree ]] || fail 'a submission removed a tree a stack is still up from'
echo v3 >"$slot/marker.txt"
git -C "$slot" -c user.name=t -c user.email=t@t commit -qam third
third_commit=$(git -C "$slot" rev-parse HEAD)
# shellcheck disable=SC2016
reuser=$(remote_dev submit tree-test bash -c 'pwd >"$F/reuser.pwd"
  echo "$(git rev-parse HEAD) $(<marker.txt) $(<.stack/slot-9/scenario-results.tsv)" >"$F/reuser.seen"; sed -i "/^fw-stack-9 /d" "$F/compose"' STACK_REUSE=1 scripts/stack/verify.sh)
finished "$reuser" 0
[[ $(<"$fixture/reuser.pwd") == "$(<"$fixture/keeper.pwd")" ]] || fail "the STACK_REUSE job ran in $(<"$fixture/reuser.pwd"), not in the kept tree"
[[ $(<"$fixture/reuser.seen") == "$third_commit v3 kept-run" ]] ||
  fail "the STACK_REUSE job did not see its own submission over the kept stack state: $(<"$fixture/reuser.seen")"
[[ ! -e $jobs_dir/$keeper/tree && ! -e $jobs_dir/$keeper/kept && ! -e $jobs_dir/$reuser/tree ]] ||
  fail 'the job that took the stack down left a tree behind'
[[ $(cat "$jobs_dir/$reuser/stack/slot-9/scenario-results.tsv" 2>/dev/null) == kept-run ]] || fail 'the kept stack evidence did not reach the last job'
no_tree_left "$reuser" 'stack reuse'

# A kept stack removed outside any job releases its tree at the next submission.
# shellcheck disable=SC2016
keeper=$(remote_dev submit tree-test bash -c 'printf "fw-stack-9 %s\n" "$PWD" >>"$F/compose"' STACK_KEEP=1 scripts/stack/verify.sh)
finished "$keeper" 0
[[ -d $jobs_dir/$keeper/tree ]] || fail 'the second kept tree is missing'
sed -i '/^fw-stack-9 /d' "$fixture/compose"
finished "$(remote_dev submit tree-test true)" 0
[[ ! -e $jobs_dir/$keeper/tree ]] || fail 'the tree of a stack removed outside a job outlived the next submission'

# 4. Jobs of the scripts before job trees, queued or running when a slot gets
# the new scripts, finish normally beside the new jobs.
pre_tree_commit=797152d2dc0aea9a6353eac0caeb1bdd0d4fbec7
if git -C "$repo" cat-file -e "$pre_tree_commit^{commit}" 2>/dev/null; then
  mkdir -p "$fixture/old-scripts"
  for script in remote-dev-jobs.sh remote-dev-job.sh remote-dev-preflight.sh; do
    git -C "$repo" show "$pre_tree_commit:scripts/$script" >"$fixture/old-scripts/$script"
  done
  old_slot=$(make_slot old-test "$fixture/old-scripts")
  # shellcheck disable=SC2016
  old_running=$(remote_dev submit old-test --class gate bash -c 'touch "$F/old-ready"
    while [[ ! -e $F/old-release ]]; do sleep 0.05; done; pwd >"$F/old.pwd"; exit 4')
  wait_for "$fixture/old-ready" 'the job of the earlier scripts did not start'
  new_queued=$(remote_dev submit tree-test --class gate bash -c 'pwd >"$F/new.pwd"')
  wait_state "$new_queued" 'a gate is running'
  old_queued=$(remote_dev submit old-test --class gate bash -c 'pwd >"$F/old-queued.pwd"')
  wait_state "$old_queued" 'queued'
  touch "$fixture/old-release"
  finished "$old_running" 4
  finished "$new_queued" 0
  finished "$old_queued" 0
  [[ $(<"$fixture/old.pwd") == "$old_slot" && $(<"$fixture/old-queued.pwd") == "$old_slot" ]] ||
    fail 'a job of the earlier scripts did not run in its slot'
  ran_in_own_tree "$new_queued" "$fixture/new.pwd" 'new job queued behind an earlier one'
  no_tree_left "$new_queued" 'new job queued behind an earlier one'
else
  echo "SKIP: commit $pre_tree_commit (the scripts before job trees) is not in this clone"
fi

echo 'PASS: remote job trees'
