#!/usr/bin/env bash
# Static check: a scenario that enrolls an edge beside the stack's own
# (start_private_edge) retires it on every exit. The function its EXIT trap
# runs, or a function that one calls, must call retire_extra_edge
# (scripts/stack/extra_edge.sh), which evicts the node through the operator
# CLI, removes its container and waits until Foghorn no longer tracks it. An
# extra edge left registered and active counts as an enrolled edge in every
# later rollout check of its cluster.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-extra-edge-test.XXXXXX")" && pwd)
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

# body_of <file> <function>: the lines of a function defined as "name() {".
body_of() {
  awk -v name="$2" '
    $0 ~ "^[[:space:]]*" name "\\(\\)[[:space:]]*\\{" { inside = 1; depth = 0 }
    inside {
      print
      depth += gsub(/\{/, "{") - gsub(/\}/, "}")
      if (depth <= 0) { inside = 0 }
    }' "$1"
}

# retires_extra_edges <file>: the file's EXIT trap reaches retire_extra_edge,
# directly or through one function it calls.
retires_extra_edges() {
  local file=$1 handler body callee
  handler=$(sed -n "s/^[[:space:]]*trap[[:space:]]\{1,\}\([A-Za-z_][A-Za-z0-9_]*\)[[:space:]]\{1,\}EXIT.*/\1/p" "$file" | tail -1)
  [ -n "$handler" ] || return 1
  body=$(body_of "$file" "$handler")
  grep -q 'retire_extra_edge ' <<<"$body" && return 0
  for callee in $(grep -oE '\b[A-Za-z_][A-Za-z0-9_]*\b' <<<"$body" | sort -u); do
    [ "$callee" = "$handler" ] && continue
    grep -q 'retire_extra_edge ' <<<"$(body_of "$file" "$callee")" && return 0
  done
  return 1
}

# Fixtures: the check passes a retiring trap and fails the others.
cat >"$work/retires.sh" <<'EOF'
cleanup() {
  retire_extra_edge "$edge" "$node" "$cluster" || fail 'retire'
}
trap cleanup EXIT
start_private_edge "$edge" "$node" "$cluster" token password
EOF
cat >"$work/through.sh" <<'EOF'
cleanup() {
  retire_extra_edge "$edge" "$node" "$cluster"
}
on_exit() { cleanup || true; }
trap on_exit EXIT
start_private_edge "$edge" "$node" "$cluster" token password
EOF
cat >"$work/stops.sh" <<'EOF'
cleanup() {
  docker stop "$edge"
}
trap cleanup EXIT
start_private_edge "$edge" "$node" "$cluster" token password
EOF
cat >"$work/untrapped.sh" <<'EOF'
start_private_edge "$edge" "$node" "$cluster" token password
retire_extra_edge "$edge" "$node" "$cluster"
EOF
expect "a trap that retires the edge passes" retires_extra_edges "$work/retires.sh"
expect "a trap that retires the edge through a function it calls passes" retires_extra_edges "$work/through.sh"
does_not_retire() { ! retires_extra_edges "$1"; }
expect "a trap that only stops the container fails" does_not_retire "$work/stops.sh"
expect "a retire that a failure before it would skip fails" does_not_retire "$work/untrapped.sh"

every_extra_edge_retired() {
  local f ok=0
  for f in "$here"/scenarios/[0-9][0-9]-*.sh "$here"/scenarios/[0-9][0-9][0-9]-*.sh; do
    [ -e "$f" ] || continue
    grep -q 'start_private_edge ' "$f" || continue
    if ! retires_extra_edges "$f"; then
      echo "      $(basename "$f") enrolls an extra edge without retiring it in its EXIT trap"
      ok=1
    fi
  done
  return "$ok"
}
expect "every scenario that enrolls an extra edge retires it on exit" every_extra_edge_retired

# verify.sh builds bin/cli only for scenarios that need it; a scenario that
# retires an extra edge needs it for the eviction even when it never names it.
# shellcheck source=scripts/stack/needs_cli.sh
. "$here/needs_cli.sh"
operator_cli_scenarios_get_the_binary() {
  local f missed=0
  while IFS= read -r f; do
    stack_scenario_needs_cli "$f" || { echo "    $(basename "$f") sources operator-cli.sh without the CLI being built"; missed=1; }
  done < <(grep -l 'operator-cli\.sh' "$here"/scenarios/*.sh)
  return "$missed"
}
expect 'every scenario that sources operator-cli.sh gets the CLI built' operator_cli_scenarios_get_the_binary
every_retiring_scenario_builds_cli() {
  local f ok=0
  for f in "$here"/scenarios/*.sh; do
    grep -q 'retire_extra_edge' "$f" || continue
    if ! stack_scenario_needs_cli "$f"; then
      echo "      $(basename "$f") retires an extra edge, but verify.sh would not build bin/cli for it"
      ok=1
    fi
  done
  return "$ok"
}
expect "every scenario that retires an extra edge gets bin/cli built" every_retiring_scenario_builds_cli

if [ "$failures" -gt 0 ]; then
  echo "extra edge cleanup checks: $failures failed"
  exit 1
fi
echo "extra edge cleanup checks: ok"
