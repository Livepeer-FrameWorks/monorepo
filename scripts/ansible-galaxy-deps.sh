#!/usr/bin/env bash
# Installs the pinned collections and roles of ansible/requirements.yml into
# ansible/.cache. Galaxy is down at times and answers some requests with a body
# ansible-galaxy cannot read, so each attempt falls back to the same versions
# from their GitHub repositories (ansible/requirements-github.yml). Used by the
# CI action ansible-galaxy-deps and by `make ansible-galaxy-install`.
set -uo pipefail

cd "$(dirname "$0")/../ansible" || exit 1
mkdir -p .cache/collections .cache/roles

warn() {
  if [[ -n ${GITHUB_ACTIONS:-} ]]; then
    echo "::warning::$*"
  else
    echo "ansible-galaxy-deps: $*" >&2
  fi
}

for attempt in 1 2 3; do
  if ansible-galaxy collection install -r requirements.yml -p .cache/collections &&
    ansible-galaxy role install --force -r requirements.yml --roles-path .cache/roles; then
    exit 0
  fi
  warn "Galaxy did not serve the collections and roles; installing them from GitHub"
  if ansible-galaxy collection install --no-deps -r requirements-github.yml -p .cache/collections &&
    ansible-galaxy role install --force -r requirements-github.yml --roles-path .cache/roles; then
    exit 0
  fi
  warn "ansible-galaxy install attempt ${attempt} failed"
  if [[ ${attempt} -lt 3 ]]; then
    sleep $((attempt * 30))
  fi
done
exit 1
