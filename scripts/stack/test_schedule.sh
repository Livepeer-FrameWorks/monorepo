#!/usr/bin/env bash
# Unit checks for scripts/stack/schedule.py with fake scenarios that record
# when they start and end, so they need no stack. The trace checker is the
# scheduler's contract; a naive `xargs -P` run must break it.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-schedule-test.XXXXXX")
trap '[ -n "${KEEP_WORK:-}" ] || rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

mkdir -p "$work/scenarios"
scenario() { # scenario <file name> <concurrency header or ->
  { echo '#!/usr/bin/env bash'; [ "$2" = - ] || echo "# concurrency: $2"; } >"$work/scenarios/$1"
}
scenario 01-a.sh 'parallel'
scenario 02-b.sh 'parallel'
scenario 03-c.sh 'parallel lock:s3-proxy'
scenario 04-d.sh 'parallel lock:s3-proxy,mail'
scenario 05-e.sh 'parallel heavy'
scenario 06-f.sh 'parallel heavy lock:mail'
scenario 07-g.sh 'exclusive'
scenario 08-h.sh 'exclusive'
scenario 09-i.sh 'parallel'
scenario 10-j.sh -
scenario 11-k.sh 'parallel lock:BAD_NAME'
scenario 12-l.sh 'parallel'

# The fake runner: "<worker> <label> <path>", one start and one end line.
cat >"$work/run" <<'EOF'
#!/usr/bin/env bash
printf 'start\t%s\t%s\t%s\n' "$2" "$(python3 -c 'import time; print(time.time())')" "$1" >>"$TRACE"
echo "output of $2"
sleep "${SLEEP:-0.3}"
printf 'end\t%s\t%s\t%s\n' "$2" "$(python3 -c 'import time; print(time.time())')" "$1" >>"$TRACE"
EOF
chmod +x "$work/run"

jobs_file() { # jobs_file <file>: every fake scenario once, and 01 a second time
  for f in "$work"/scenarios/*.sh; do printf '%s\t%s\n' "$(basename "$f" .sh)" "$f"; done >"$1"
  printf '%s\t%s\n' '01-a (2/2)' "$work/scenarios/01-a.sh" >>"$1"
}

# check_trace <trace> <workers>: the scheduler's contract over a trace.
check_trace() {
  python3 - "$1" "$2" "$work/scenarios" <<'PY'
import os, sys
sys.path.insert(0, os.environ["HERE"])
import schedule
trace, workers, sdir = sys.argv[1], int(sys.argv[2]), sys.argv[3]
spans = {}
for line in open(trace):
    kind, label, t, worker = line.rstrip("\n").split("\t")
    spans.setdefault(label, {})[kind] = float(t)
problems = []
def decl(label):
    name = label.split(" ")[0]
    return name, schedule.scenario_concurrency(os.path.join(sdir, name + ".sh"))
items = [(label, s["start"], s["end"]) + decl(label) for label, s in spans.items()]
if len(items) != 13:
    problems.append(f"{len(items)} jobs ran, not 13")
def overlap(a, b):
    return a[1] < b[2] and b[1] < a[2]
for i, a in enumerate(items):
    for b in items[i + 1:]:
        if not overlap(a, b):
            continue
        (ea, la, ha), (eb, lb, hb) = a[4], b[4]
        if ea or eb:
            problems.append(f"exclusive overlap: {a[0]} / {b[0]}")
        if set(la) & set(lb):
            problems.append(f"lock overlap: {a[0]} / {b[0]}")
        if ha and hb:
            problems.append(f"heavy overlap: {a[0]} / {b[0]}")
        if a[3] == b[3]:
            problems.append(f"one scenario twice at once: {a[0]} / {b[0]}")
events = sorted([(s, 1) for _, s, *_ in items] + [(e, -1) for _, _, e, *_ in items], key=lambda x: (x[0], x[1]))
running = peak = 0
for _, d in events:
    running += d
    peak = max(peak, running)
if peak > workers:
    problems.append(f"{peak} jobs at once with {workers} workers")
last_parallel_end = max((e for _, _, e, _, c in items if not c[0]), default=0)
first_exclusive = min((s for _, s, _, _, c in items if c[0]), default=1e18)
if first_exclusive < last_parallel_end:
    problems.append("an exclusive scenario started before the parallel phase ended")
if workers > 1 and peak < 2:
    problems.append("nothing ran side by side")
for p in problems:
    print("    " + p)
sys.exit(1 if problems else 0)
PY
}
export HERE=$here

schedule_holds_contract() { # schedule_holds_contract <workers>
  local trace="$work/trace-$1"
  : >"$trace"
  jobs_file "$work/jobs"
  TRACE=$trace python3 "$here/schedule.py" --jobs "$work/jobs" --workers "$1" --logs "$work/logs-$1" \
    --phases "$work/phases-$1" --durations "$work/durations-$1" -- "$work/run" >"$work/out-$1" 2>&1 || return 1
  check_trace "$trace" "$1"
}
expect "four workers: exclusive alone and last, locks and heavy never overlap, at most four at once" schedule_holds_contract 4
expect "one worker runs everything one at a time" schedule_holds_contract 1

naive_xargs_breaks_contract() {
  local trace="$work/trace-xargs"
  : >"$trace"
  jobs_file "$work/jobs"
  # Labels without the space of "01-a (2/2)", which xargs would split.
  sed 's/ (2\/2)/~2/' "$work/jobs" | tr '\t' '\n' | TRACE=$trace xargs -n 2 -P 4 "$work/run" 1 >/dev/null 2>&1
  sed -i.bak 's/~2/ (2\/2)/' "$trace"
  ! check_trace "$trace" 4 >"$work/xargs-problems" && ! grep -q 'jobs ran' "$work/xargs-problems" &&
    grep -q 'exclusive overlap' "$work/xargs-problems"
}
expect "the contract check fails a naive xargs -P run" naive_xargs_breaks_contract

output_whole_per_job() {
  # Each job's output is printed whole, never interleaved with another's.
  python3 - "$work/out-4" <<'PY'
import sys
lines = [l for l in open(sys.argv[1]) if l.startswith("output of ")]
assert len(lines) == 13, lines
PY
}
expect "a parallel job's output is printed whole" output_whole_per_job

phases_recorded() {
  grep -qE '^A	[0-9]+	[0-9]+	4$' "$work/phases-4" && grep -qE '^B	[0-9]+	[0-9]+	1$' "$work/phases-4" &&
    grep -q '^peak_cpu	' "$work/phases-4" && grep -qE '^01-a	[0-9]+$' "$work/durations-4"
}
expect "the phases file records both phases and the durations file each scenario" phases_recorded

longest_first() {
  local trace="$work/trace-order"
  : >"$trace"
  printf '%s\t%s\n' 01-a "$work/scenarios/01-a.sh" 02-b "$work/scenarios/02-b.sh" 09-i "$work/scenarios/09-i.sh" >"$work/jobs-order"
  printf '01-a\t10\n02-b\t500\n09-i\t50\n' >"$work/durations-order"
  TRACE=$trace SLEEP=0 python3 "$here/schedule.py" --jobs "$work/jobs-order" --workers 1 --durations "$work/durations-order" \
    -- "$work/run" >/dev/null 2>&1
  [ "$(awk -F'\t' '$1 == "start" { printf "%s ", $2 }' "$trace")" = '02-b 09-i 01-a ' ]
}
expect "Phase A starts the longest scenario first, by the previous run's durations" longest_first

declarations() {
  python3 - <<'PY'
import os, sys
sys.path.insert(0, os.environ["HERE"])
from schedule import parse_concurrency as p
assert p("exclusive") == (True, (), False)
assert p("parallel") == (False, (), False)
assert p("parallel heavy lock:b,a") == (False, ("a", "b"), True)
for bad in ("", "parallel exclusive", "parallel lock:", "parallel heavy heavy", "exclusive heavy", "sometimes"):
    assert p(bad) is None, bad
PY
}
expect "concurrency declarations parse, and malformed ones are refused" declarations

# A deployed target (verify-target.sh): run-one.sh runs each scheduled
# scenario here as its declared tenant, the workers sharing the one QA
# customer, and records its result, window and log check.
staging_workers_share_the_qa_customer() {
  local st="$work/staging" f
  rm -rf "$st" && mkdir -p "$st/scenarios" "$st/state/qa-tenant"
  for f in 01-qa-a 02-qa-b 03-alone; do
    cat >"$st/scenarios/$f.sh" <<EOF
#!/usr/bin/env bash
# tenant: qa
# concurrency: $([ "$f" = 03-alone ] && echo exclusive || echo parallel)
printf '%s %s %s\n' "\$STACK_TENANT_ID" "\$STACK_STATE_DIR" "\${STACK_WORKER:-}" >"$st/\$(basename "\$0" .sh).env"
sleep 0.3
[ "$f" != 02-qa-b ]
EOF
  done
  printf 'stack_services() { echo foghorn-eu; }\nstack_logs() { :; }\n' >"$st/adapter.sh"
  for f in 01-qa-a 02-qa-b 03-alone; do printf '%s (1/1)\t%s\n' "$f" "$st/scenarios/$f.sh"; done >"$st/jobs"
  STACK_TARGET=staging STACK_ADAPTER_FILE="$st/adapter.sh" STACK_STATE_DIR="$st/state" STACK_RUN_SINCE=0 \
    QA_TENANT_ID=qa-tenant QA_API_TOKEN=qa-token QA_EMAIL=qa@example.test QA_PASSWORD=pw \
    python3 "$here/schedule.py" --jobs "$st/jobs" --workers 2 --logs "$st/logs" -- bash "$here/run-one.sh" >"$st/out" 2>&1 &&
    [ "$(cut -d' ' -f1,2 "$st/01-qa-a.env" "$st/02-qa-b.env" | sort -u)" = "qa-tenant $st/state/qa-tenant" ] &&
    [ "$(awk -F'\t' '{ print $1, $3, $4 }' "$st/state/scenario-results.tsv" | sort | tr '\n' ',')" = '01-qa-a (1/1) 0 1,02-qa-b (1/1) 1 1,03-alone (1/1) 0 1,' ] &&
    [ "$(cut -f1 "$st/state/sweep-scenarios.tsv" | sort | tr '\n' ' ')" = '01-qa-a 02-qa-b 03-alone ' ] &&
    [ "$(cat "$st/state/sweep-scenarios-w1.tsv" "$st/state/sweep-scenarios-w2.tsv" | wc -l | tr -d ' ')" = 3 ]
}
expect "on a deployed target the workers run tenant: qa scenarios as the one QA customer and record each result" staging_workers_share_the_qa_customer

if [ "$failures" -gt 0 ]; then
  echo "schedule checks: $failures failed"
  exit 1
fi
echo "schedule checks: ok"
