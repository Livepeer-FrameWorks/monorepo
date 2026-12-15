#!/usr/bin/env bash
# Prints the scenario scripts selected by STACK_SCENARIOS, in order:
#   (unset) | default  every "stack-scenario: default" scenario
#   manual             every "stack-scenario: manual" scenario
#   all                both
#   01,04,100,…        those numbers, whatever their tag
#   failed             the scenarios the slot's last run recorded as failed
#                      (STACK_FAILED_FILE, written by verify.sh); exits 1 when
#                      there is no record or it names none
#
# Every scenario declares "staging: safe" or "staging: unsafe, <what it does>".
# With STACK_TARGET=staging only safe scenarios are selected: a scenario that
# restarts, stops, pauses, fault-injects or reconfigures anything never runs on
# a shared deployment. Naming an unsafe or undeclared one exits 1.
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
staging=0
[ "${STACK_TARGET:-stack}" = staging ] && staging=1
refused=0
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
  if [ "$staging" = 1 ] && [ "$safety" != safe ]; then
    if [ "$named" = 1 ]; then
      echo "refused on staging: $(basename "$f") (${safety:-no staging declaration})" >&2
      refused=1
    fi
    continue
  fi
  echo "$f"
done
exit "$refused"
