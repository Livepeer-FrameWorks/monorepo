# shellcheck shell=bash
# stack_scenario_needs_cli <scenario file>: whether the scenario runs the
# operator CLI (bin/cli), directly, through cli-context.sh or
# operator-cli.sh, or through extra_edge.sh, whose retire_extra_edge evicts the edge with the CLI.
stack_scenario_needs_cli() {
  grep -q 'bin/cli\|cli-context\.sh\|operator-cli\.sh\|extra_edge\.sh' "$1"
}
