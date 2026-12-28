#!/usr/bin/env bash
# Unit checks for scenario selection (scripts/stack/scenarios/list.sh): on
# STACK_TARGET=staging the "staging: safe" scenarios are selected first and the
# "staging: disruptive" ones after them, and naming an unsafe or undeclared one
# is refused; the stack target is unaffected.
set -uo pipefail
# The selection under test adds the edge scenarios for a run that builds Mist
# from source; the expectations below are for a run that does not.
unset MIST_SOURCE_DIR
# A run started with these set also runs this file; the checks set their own.
unset STACK_DISRUPTIVE STACK_HAS_MAILBOX

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-list-test.XXXXXX")" && pwd)
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

mkdir -p "$work/scenarios"
cp "$here/scenarios/list.sh" "$work/scenarios/list.sh"
fixture() { # fixture <file> <stack-scenario tag> [staging declaration]
  {
    echo '#!/usr/bin/env bash'
    echo "# stack-scenario: $2"
    [ -n "${3:-}" ] && echo "# staging: $3"
  } >"$work/scenarios/$1"
}
fixture 01-safe.sh default safe
fixture 02-restarts.sh default 'unsafe, restarts a replica'
fixture 03-undeclared.sh default
fixture 04-manual-safe.sh manual safe
fixture 100-three-digit.sh manual safe

list() { # list <target> <selection>: names on stdout, refusals in $work/err
  STACK_TARGET=$1 STACK_SCENARIOS=$2 bash "$work/scenarios/list.sh" 2>"$work/err" | xargs -n1 basename 2>/dev/null | tr '\n' ' '
  return "${PIPESTATUS[0]}"
}
selects() { [ "$(list "$1" "$2")" = "$3" ]; }
refuses() { # refuses <selection> <file named in the refusal>
  ! list staging "$1" >/dev/null && grep -qF "refused on staging: $2" "$work/err"
}

expect "stack default selects every default scenario" selects stack default "01-safe.sh 02-restarts.sh 03-undeclared.sh "
expect "staging default selects only safe scenarios" selects staging default "01-safe.sh "
expect "staging manual selects only safe scenarios" selects staging manual "04-manual-safe.sh 100-three-digit.sh "
expect "staging all selects only safe scenarios" selects staging all "01-safe.sh 04-manual-safe.sh 100-three-digit.sh "
expect "a three-digit scenario is selected by its number" selects stack 100 "100-three-digit.sh "
expect "a two-digit number does not select a three-digit scenario" selects stack 10 ""
expect "staging refuses a named unsafe scenario" refuses 01,02 02-restarts.sh
expect "staging refuses a named undeclared scenario" refuses 03 03-undeclared.sh
expect "stack runs a named unsafe scenario" selects stack 02 "02-restarts.sh "

counts_unsafe() { list staging "$1" >/dev/null && grep -qx "left out on staging: $2 scenarios not safe to run there" "$work/err"; }
expect "a staging selection counts the scenarios it leaves out as unsafe" counts_unsafe default 2
says_nothing_left_out() { list "$1" "$2" >/dev/null && ! grep -q 'left out on staging' "$work/err"; }
expect "a named staging selection leaves nothing out" says_nothing_left_out staging 01
expect "the stack leaves nothing out" says_nothing_left_out stack default

fixture 00-disruptive.sh default 'disruptive, stops a service and starts it again'
fixture 05-no-reason.sh default disruptive
expect "staging runs the safe scenarios first, then the disruptive ones" selects staging default "01-safe.sh 00-disruptive.sh "
expect "staging runs a named disruptive scenario after the safe ones" selects staging 00,01 "01-safe.sh 00-disruptive.sh "
expect "a disruptive marker without its reason is no marker" refuses 05 05-no-reason.sh
export STACK_DISRUPTIVE=0
expect "STACK_DISRUPTIVE=0 selects only the safe ones on staging" selects staging default "01-safe.sh "
expect "STACK_DISRUPTIVE=0 refuses a named disruptive scenario" refuses 00,01 00-disruptive.sh
expect "STACK_DISRUPTIVE=0 changes nothing on the stack" selects stack 00,01 "00-disruptive.sh 01-safe.sh "
unset STACK_DISRUPTIVE
rm "$work/scenarios/00-disruptive.sh" "$work/scenarios/05-no-reason.sh"

{ printf '#!/usr/bin/env bash\n# stack-scenario: default\n# staging: safe\n# staging-needs: mailbox\n'; } >"$work/scenarios/06-mail.sh"
export STACK_HAS_MAILBOX=0
mail_left_out() { selects staging default "01-safe.sh " && list staging default >/dev/null && grep -qx 'skipped on staging: 06-mail (no mailbox for sign-up mail)' "$work/err"; }
expect "without a mailbox a staging selection leaves out sign-up scenarios and says so" mail_left_out
expect "a named sign-up scenario stays, to report BLOCKED" selects staging 06 "06-mail.sh "
expect "the stack always has a mailbox" selects stack 01,06 "01-safe.sh 06-mail.sh "
STACK_HAS_MAILBOX=1
expect "with a mailbox sign-up scenarios run on staging" selects staging default "01-safe.sh 06-mail.sh "
unset STACK_HAS_MAILBOX
rm "$work/scenarios/06-mail.sh"

# STACK_SCENARIOS=failed reads the slot's failed-scenario record (verify.sh).
export STACK_FAILED_FILE="$work/failed-scenarios.txt"
printf '02\n100\n# FAIL     logcheck\n# FAIL     02-restarts (1/1) (exit 1)\n' >"$STACK_FAILED_FILE"
expect "failed selects exactly the recorded numbers, comment lines aside" selects stack failed "02-restarts.sh 100-three-digit.sh "
expect "failed on staging refuses a recorded unsafe scenario" refuses failed 02-restarts.sh
printf '# FAIL     sweep\n' >"$STACK_FAILED_FILE"
no_failed_recorded() { ! list stack failed >/dev/null && grep -q 'recorded no failed scenario' "$work/err"; }
expect "failed with a record naming no scenario exits 1 and says so" no_failed_recorded
rm -f "$STACK_FAILED_FILE"
no_record() { ! list stack failed >/dev/null && grep -q 'no failed-scenario record' "$work/err"; }
expect "failed without a record exits 1 and says so" no_record
unset STACK_FAILED_FILE

every_declared() {
  local f ok=0
  for f in "$here"/scenarios/[0-9][0-9]-*.sh "$here"/scenarios/[0-9][0-9][0-9]-*.sh; do
    [ -e "$f" ] || continue
    if ! grep -Eq '^# staging: (safe|disruptive, .+|unsafe, .+)$' "$f"; then
      echo "      $(basename "$f") has no staging declaration"
      ok=1
    fi
  done
  return "$ok"
}
expect "every scenario declares whether it may run on staging" every_declared

# schedule.py runs "parallel" scenarios beside each other; one that stops,
# restarts, pauses or fault-injects a shared service must be "exclusive".
every_concurrency_declared() {
  python3 - "$here" <<'PY'
import glob, os, re, sys
sys.path.insert(0, sys.argv[1])
from schedule import HEADER, parse_concurrency
disruptive = re.compile(r"stack_ctl |helmsman_ctl |s6-svc -[a-zA-Z]*d|netfault_(start|blackhole)|mail_fault_start|docker (stop|restart|kill|pause)|stack_compose (stop|restart|kill|pause|up)")
bad = []
for f in sorted(glob.glob(os.path.join(sys.argv[1], "scenarios", "[0-9]*-*.sh"))):
    text = open(f).read()
    decl = [m.group(1) for m in map(HEADER.match, text.split("\n")) if m]
    name = os.path.basename(f)
    if len(decl) != 1 or parse_concurrency(decl[0]) is None:
        bad.append(f"{name}: needs one '# concurrency: parallel [lock:<name>] [heavy] | exclusive' line, has {decl}")
        continue
    exclusive = parse_concurrency(decl[0])[0]
    hit = disruptive.search(text)
    if not exclusive and re.search(r"^# staging: disruptive, ", text, re.M):
        bad.append(f"{name}: declared parallel but disruptive on staging")
    if not exclusive and hit:
        bad.append(f"{name}: declared parallel but disrupts a shared service ({hit.group(0).strip()})")
    if not exclusive and name == "18-playback-grant-revocation.sh":
        bad.append(f"{name}: other viewers can enter the edge-wide Foghorn trigger count")
for b in bad:
    print("      " + b)
sys.exit(1 if bad else 0)
PY
}
expect "scenarios that disrupt shared services or count edge-wide viewer triggers run exclusively" every_concurrency_declared

# STACK_SCENARIOS=affected selects by the services a scenario declares, so a
# scenario must declare every service its text exercises (tags.py).
services_honest() { # services_honest <scenarios dir>
  python3 - "$here" "$1" <<'PY'
import glob, os, sys
sys.path.insert(0, sys.argv[1])
import tags
bad = []
for f in sorted(glob.glob(os.path.join(sys.argv[2], "[0-9]*-*.sh"))):
    text = open(f).read()
    have = tags.declared(text)
    name = os.path.basename(f)
    if have is None:
        bad.append(f"{name}: needs one '# services: <service> ...' line")
        continue
    if have - set(tags.SERVICES):
        bad.append(f"{name}: unknown services {sorted(have - set(tags.SERVICES))}")
    if tags.references(text) - have:
        bad.append(f"{name}: exercises {sorted(tags.references(text) - have)} without declaring them")
for b in bad:
    print("      " + b)
sys.exit(1 if bad else 0)
PY
}
expect "every scenario declares each service it exercises" services_honest "$here/scenarios"
mkdir -p "$work/tags"
printf '#!/usr/bin/env bash\n# services: edge\nstack_ctl restart foghorn\n' >"$work/tags/01-undeclared.sh"
untagged_service_refused() { ! services_honest "$work/tags" >/dev/null; }
expect "a scenario restarting Foghorn while declaring only edge fails the check" untagged_service_refused

# The selection on this tree; test_affected.py covers its rules on a fixture.
affected() { # affected <changed path...>: the numbers the change selects, comma-separated
  python3 - "$here" "$@" <<'PY'
import os, sys
sys.path.insert(0, sys.argv[1])
import tags
repo = os.path.dirname(os.path.dirname(sys.argv[1]))
print(",".join(tags.Selector(repo, tags.load_map()).select(sys.argv[2:])[0]))
PY
}
affected_selects() { [ "$(affected "${@:2}")" = "$1" ]; } # affected_selects <want> <changed path...>
affected_has() { # affected_has <numbers it selects> <numbers it does not> <changed path...>
  local got n
  got=$(affected "${@:3}")
  for n in $1; do case ",$got," in *",$n,"*) ;; *) echo "      $n not selected: $got"; return 1 ;; esac; done
  for n in $2; do case ",$got," in *",$n,"*) echo "      $n selected: $got"; return 1 ;; esac; done
}
smoke=01,05,06,07,47,112
expect "an api_billing change selects the billing scenarios and the smoke set, not 69" \
  affected_has "27 54 ${smoke//,/ }" 69 api_billing/internal/handlers/x.go
smoke_and_named() {
  local got
  got=$(STACK_TARGET=stack STACK_SCENARIOS=smoke,04,25 bash "$here/scenarios/list.sh" | xargs -n1 basename | cut -d- -f1 | paste -sd, -)
  [ "$got" = 01,04,05,06,07,25,47,112 ] || { echo "      selected: $got"; return 1; }
}
expect "smoke beside scenario numbers adds the smoke set to them" smoke_and_named
expect "a docs-only change selects the smoke set" affected_selects "$smoke" docs/architecture/x.md README.md
expect "services the stack does not run select the smoke set" \
  affected_selects "$smoke" api_dns/internal/x.go api_ticketing/internal/x.go
expect "Privateer selects the ingress scenario that runs it" affected_selects 01,05,06,07,47,63,112 api_mesh/internal/x.go
expect "a changed scenario file selects itself, even a manual one" affected_selects 01,05,06,07,09,47,112 scripts/stack/scenarios/09-node-lifecycle.sh
expect "a helper selects the scenarios that use it" \
  affected_selects 01,05,06,07,43,47,112 scripts/stack/storage-pressure-fixture.sh
expect "the Purser schema selects the billing scenarios, not 69" affected_has "27 54" 69 pkg/database/sql/schema/purser.sql
every_default=$(grep -l '^# stack-scenario: default$' "$here"/scenarios/[0-9]*-*.sh | sed 's|.*/||; s/-.*//' | sort -n | paste -sd, -)
expect "a path nothing maps selects every default scenario" affected_selects "$every_default" brand_new/x.go
expect "no change selects every default scenario" affected_selects "$every_default"

if [ "$failures" -gt 0 ]; then
  echo "scenario list checks: $failures failed"
  exit 1
fi
echo "scenario list checks: ok"
