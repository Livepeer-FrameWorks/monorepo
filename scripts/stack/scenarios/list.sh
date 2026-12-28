#!/usr/bin/env bash
# Prints the scenario scripts selected by STACK_SCENARIOS, in order:
#   (unset) | default  every "stack-scenario: default" scenario
#   manual             every "stack-scenario: manual" scenario
#   all                both
#   01,04,100,…        those numbers, whatever their tag
#   failed             the scenarios the slot's last run recorded as failed
#                      (STACK_FAILED_FILE, written by verify.sh); exits 1 when
#                      there is no record or it names none
#   smoke              01, 05, 06, 07, 47 and 112: every core service once
#   smoke,04,25        the smoke set and those numbers
#   affected[:<base>]  the smoke set, every scenario file the change touches,
#                      and every default scenario the change reaches (tags.py,
#                      affected.tsv); the change is the diff from the merge
#                      base with <base> (default master), and without one every
#                      default scenario runs. make verify-stack on the stack
#                      takes this when STACK_SCENARIOS is unset (verify.sh)
#
# Every scenario declares one of
#   staging: safe
#   staging: disruptive, <what it disrupts and what restores it>
#   staging: unsafe, <what is missing there, or the lasting harm it would do>
# With STACK_TARGET=staging the safe scenarios are printed first and then the
# disruptive ones, which verify-target.sh runs one at a time and only on the
# staging cluster itself. STACK_DISRUPTIVE=0 leaves the disruptive ones out.
# Unsafe and undeclared ones never run there, and the selection says how many
# it left out; naming one, or a disruptive one
# with STACK_DISRUPTIVE=0, exits 1.
#
# A scenario that reads sign-up mail declares "staging-needs: mailbox". With
# STACK_HAS_MAILBOX=0 a staging selection leaves those out and says so, unless
# they are named: a named one runs and reports BLOCKED.
set -euo pipefail
dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
want=${STACK_SCENARIOS:-default}
if [ "$want" = failed ]; then
  record=${STACK_FAILED_FILE:-}
  if [ -z "$record" ] || [ ! -f "$record" ]; then
    echo "STACK_SCENARIOS=failed: no failed-scenario record (${record:-STACK_FAILED_FILE unset}); run the suite first" >&2
    exit 1
  fi
  want=$(grep -E '^[0-9]+$' "$record" | paste -sd, - || true)
  if [ -z "$want" ]; then
    echo "STACK_SCENARIOS=failed: the last run recorded no failed scenario ($record)" >&2
    exit 1
  fi
fi
case "$want" in
  affected | affected:*)
    base=${want#affected}
    want=$(python3 "$dir/../tags.py" affected "$dir" ${base:+"${base#:}"}) || exit 1
    echo "STACK_SCENARIOS=${STACK_SCENARIOS}: $want" >&2
    ;;
esac
case ",$want," in
  *,smoke,*)
    smoke=$(python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import tags; print(",".join(tags.SMOKE))' "$dir/..")
    want=",$want,"
    want=${want//,smoke,/,$smoke,}
    ;;
esac
staging=0
[ "${STACK_TARGET:-stack}" = staging ] && staging=1
refused=0
unsafe=0
disruptive=()
# Two-digit scenarios first, then three-digit ones (100 and up).
for f in "$dir"/[0-9][0-9]-*.sh "$dir"/[0-9][0-9][0-9]-*.sh; do
  [ -e "$f" ] || continue
  tag=$(sed -n 's/^# stack-scenario: //p' "$f" | head -1)
  safety=$(sed -n 's/^# staging: //p' "$f" | head -1)
  num=$(basename "$f")
  num=${num%%-*}
  selected=0
  named=0
  case "$want" in
    default | manual) [ "$tag" = "$want" ] && selected=1 ;;
    all) selected=1 ;;
    *) case ",$want," in *",$num,"*) selected=1 named=1 ;; esac ;;
  esac
  [ "$selected" = 1 ] || continue
  if [ "$staging" = 1 ] && [ "$named" = 0 ] && [ "${STACK_HAS_MAILBOX:-1}" = 0 ] &&
    [[ "$safety" = safe || "$safety" = 'disruptive, '* ]] && grep -q '^# staging-needs: mailbox$' "$f"; then
    echo "skipped on staging: $(basename "$f" .sh) (no mailbox for sign-up mail)" >&2
    continue
  fi
  if [ "$staging" = 1 ] && [ "$safety" != safe ]; then
    case "$safety" in
      'disruptive, '*)
        if [ "${STACK_DISRUPTIVE:-1}" != 0 ]; then
          disruptive+=("$f")
          continue
        fi
        ;;
    esac
    if [ "$named" = 1 ]; then
      echo "refused on staging: $(basename "$f") (${safety:-no staging declaration})" >&2
      refused=1
    else
      case "$safety" in 'disruptive, '*) ;; *) unsafe=$((unsafe + 1)) ;; esac
    fi
    continue
  fi
  echo "$f"
done
[ "$unsafe" = 0 ] || echo "left out on staging: $unsafe scenarios not safe to run there" >&2
[ "${#disruptive[@]}" -eq 0 ] || printf '%s\n' "${disruptive[@]}"
exit "$refused"
