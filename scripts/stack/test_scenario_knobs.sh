#!/usr/bin/env bash
# Unit checks for the scenario knobs verify.sh hands to stack-runner
# (scripts/stack/scenario-knobs.sh): a ${NAME:-default} knob set on the
# make verify-stack command line reaches the scenario; the runner's own
# variables, host paths and the run's selection do not.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-knobs-test.XXXXXX")" && pwd)
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}
# shellcheck source=scripts/stack/scenario-knobs.sh
. "$here/scenario-knobs.sh"

cat >"$work/scenario.sh" <<'EOF'
PATHS=${HEVC_PATHS:-livepeer local}
VARIANTS=${HEVC_VARIANTS:-a b}
WAIT=${HEVC_WAIT:-2400}
GATEWAY=${STACK_LIVEPEER_GATEWAY_A:-livepeer-gateway-a}
OUT=${STACK_STATE_DIR:-/tmp}/x
REPO=${STACK_REPO:-/repo}
n=${n:-0}
EOF
printf '%s\n' PATH HOME STACK_LIVEPEER_GATEWAY_A >"$work/runner-env"

knobs=$(HEVC_PATHS=livepeer HEVC_VARIANTS='h264-g60 h264-g600' STACK_LIVEPEER_GATEWAY_A=host-gw \
  STACK_STATE_DIR=/host/state STACK_REPO=/host/repo n=5 stack_scenario_knobs "$work/scenario.sh" "$work/runner-env")
expect "a knob set for the run reaches the scenario" grep -qxF 'HEVC_PATHS=livepeer' <<<"$knobs"
expect "a knob value with spaces stays one value" grep -qxF 'HEVC_VARIANTS=h264-g60 h264-g600' <<<"$knobs"
expect "an unset knob keeps the scenario's default" bash -c '! grep -q "^HEVC_WAIT=" <<<"$1"' _ "$knobs"
expect "the runner's own variable keeps the runner's value" bash -c '! grep -q "^STACK_LIVEPEER_GATEWAY_A=" <<<"$1"' _ "$knobs"
expect "host paths are not handed to the runner" bash -c '! grep -qE "^(STACK_STATE_DIR|STACK_REPO)=" <<<"$1"' _ "$knobs"
expect "lower-case scenario locals are not knobs" bash -c '! grep -q "^n=" <<<"$1"' _ "$knobs"
# shellcheck disable=SC2016 # the literal line of run-one.sh
expect "run-one.sh hands the knobs to the scenario's exec" \
  grep -qF '< <(stack_scenario_knobs "$scenario_file" "$STACK_RUNNER_ENV_FILE")' "$here/run-one.sh"
expect "verify.sh hands run-one.sh the runner's environment" \
  grep -qF 'STACK_RUNNER_ENV_FILE=$runner_env' "$here/verify.sh"

if [ "$failures" -gt 0 ]; then
  echo "scenario knob checks: $failures failed"
  exit 1
fi
echo "scenario knob checks: ok"
