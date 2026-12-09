# shellcheck shell=bash
# Sourced by verify.sh and test_scenario_knobs.sh.

# stack_scenario_knobs <scenario> <runner-env-names>: one NAME=value line for
# each knob the scenario reads as ${NAME:-default} (upper case) that this shell
# sets, so a knob given to make verify-stack reaches the scenario in
# stack-runner. Names the runner defines itself (one per line in the second
# file) and names that mean a host path or the run's own selection keep the
# runner's value.
stack_scenario_knobs() {
  local name
  while IFS= read -r name; do
    case "$name" in
    STACK_REPO | STACK_TARGET | STACK_SCENARIOS | STACK_SLOT | STACK_STATE_DIR | TMPDIR | HOME | PATH) continue ;;
    esac
    grep -qxF "$name" "$2" && continue
    [ -n "${!name+x}" ] && printf '%s=%s\n' "$name" "${!name}"
  done < <(grep -oE '\$\{[A-Z][A-Z0-9_]*:-' "$1" | sed 's/^\${//; s/:-$//' | sort -u)
  return 0
}
