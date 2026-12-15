#!/usr/bin/env bash
# Check the remote-dev toolchain a job needs before it waits for a slot.
#
# Usage: remote-dev-preflight.sh [command...]
#
# Runs on the remote-dev host inside a slot checkout. Every job needs Git, Go at
# the repository's go directive or newer, Node 24 with pnpm, and a reachable
# Docker daemon. A command that runs Molecule also needs the Molecule virtualenv
# with the ansible-core series CI installs (ansible/requirements-ci-molecule.txt).
# A tooling failure found here costs seconds; found after a queue wait it costs
# the wait plus the run up to the failing step. Exits 78 naming each repair.
set -uo pipefail

# Runs in the slot checkout; a job runs a copy of this script from its job directory.
repo=$PWD
user_name=$(id -un)
molecule_venv=${REMOTE_DEV_MOLECULE_VENV:-/srv/frameworks-dev/cache/$user_name/molecule-venv}
failures=()

fail() {
  failures+=("$1")
}

for tool in git flock setsid; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is not installed on the host"
done

required_go=$(awk '$1 == "go" {print $2; exit}' "$repo/pkg/go.mod" 2>/dev/null)
if ! command -v go >/dev/null 2>&1; then
  fail "go is not on PATH"
elif [[ -n $required_go ]]; then
  actual_go=$(go env GOVERSION 2>/dev/null)
  actual_go=${actual_go#go}
  actual_go=${actual_go%%-*}
  if [[ -z $actual_go || $(printf '%s\n%s\n' "$required_go" "$actual_go" | sort -V | head -1) != "$required_go" ]]; then
    fail "go ${actual_go:-unknown} is older than the go $required_go directive in pkg/go.mod; update the host Go package"
  fi
fi

if [[ ${1:-} == pnpm && ${2:-} == runtime ]]; then
  : # The command installs the Node runtime this check asks for.
elif ! command -v node >/dev/null 2>&1; then
  fail "node is not on PATH; initialize it with: scripts/remote-dev.sh run <slot> pnpm runtime set node 24 -g"
else
  node_major=$(node -p 'process.versions.node.split(".")[0]' 2>/dev/null)
  [[ $node_major == 24 ]] ||
    fail "node ${node_major:-unknown} is not Node 24; initialize it with: scripts/remote-dev.sh run <slot> pnpm runtime set node 24 -g"
fi
command -v pnpm >/dev/null 2>&1 || fail "pnpm is not on PATH"

if ! command -v docker >/dev/null 2>&1; then
  fail "docker is not installed on the host"
elif ! timeout 30 docker version --format '{{.Server.Version}}' >/dev/null 2>&1; then
  fail "the Docker daemon does not answer; check that $user_name is in the docker group and dockerd runs"
fi

if [[ " $* " == *molecule* ]]; then
  repair="python3 -m venv $molecule_venv && $molecule_venv/bin/pip install -r ansible/requirements-ci-molecule.txt"
  required_core=$(awk -F'==' '$1 == "ansible-core" {print $2; exit}' "$repo/ansible/requirements-ci-molecule.txt" 2>/dev/null)
  if ! command -v molecule >/dev/null 2>&1; then
    fail "molecule is not on PATH (expected in $molecule_venv/bin); create it with: $repair"
  else
    molecule_bin=$(dirname "$(readlink -f "$(command -v molecule)")")
    # Molecule runs ansible-playbook from PATH; the host's own ansible is a different release than CI's.
    playbook=$(command -v ansible-playbook 2>/dev/null)
    [[ -n $playbook && $(dirname "$(readlink -f "$playbook")") == "$molecule_bin" ]] ||
      fail "ansible-playbook on PATH is ${playbook:-missing}, not the Molecule virtualenv's ($molecule_bin); run the job through scripts/remote-dev.sh, which puts the virtualenv first"
    core=$("$molecule_bin/python" -c 'import ansible; print(ansible.__version__)' 2>/dev/null)
    # Patterns such as 2.17.* are globs on purpose.
    # shellcheck disable=SC2053
    if [[ -n $required_core && $core != $required_core ]]; then
      fail "the Molecule virtualenv has ansible-core ${core:-missing}, CI installs ${required_core}; refresh it with: $repair"
    fi
    "$molecule_bin/python" -c 'import molecule_plugins.docker' >/dev/null 2>&1 ||
      fail "the Molecule virtualenv lacks molecule-plugins[docker]; refresh it with: $repair"
  fi
fi

if (( ${#failures[@]} )); then
  for failure in "${failures[@]}"; do
    printf 'remote-dev-preflight: %s\n' "$failure" >&2
  done
  exit 78
fi
