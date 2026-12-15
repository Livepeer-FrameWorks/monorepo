#!/usr/bin/env bash
# Runs a command with FRAMEWORKS_POSTGRES_TEST_DSN naming a suite-owned
# PostgreSQL server on loopback, and removes the server when the command exits.
#
# usage: run-postgres-contract-fixture.sh command [args...]
#
# Test helpers that call dockerpg.OpenNativePostgresBaseline create a fresh
# database per test on this server instead of starting a container per test;
# every other helper ignores the variable. The image is the release-pinned
# PostgreSQL of config/infrastructure.yaml, the one the per-test containers run.
# A DSN already in the environment is used as is.
set -euo pipefail

if (( $# == 0 )); then
  echo "usage: $0 command [args...]" >&2
  exit 2
fi
if [[ -n "${FRAMEWORKS_POSTGRES_TEST_DSN:-}" ]]; then
  exec "$@"
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
container="fw-postgres-contract-${PPID}-$$"
container_started=false

cleanup() {
  local status=$?
  if [[ "$container_started" == true ]]; then
    if (( status != 0 )); then
      echo "PostgreSQL contract fixture: last server log lines" >&2
      docker logs --tail 60 "$container" >&2 || true
    fi
    docker rm -fv "$container" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

image=${FRAMEWORKS_POSTGRES_TEST_IMAGE:-}
if [[ -z "$image" ]]; then
  image=$(awk '
    /^[[:space:]]*-[[:space:]]+name:/ { active = ($3 == "postgresql"); next }
    active && /^[[:space:]]+image:/ { image = $2 }
    active && /^[[:space:]]+digest:/ { digest = $2 }
    END {
      if (image == "" || digest == "") exit 1
      print image "@" digest
    }
  ' "$repo_root/config/infrastructure.yaml") || {
    echo "ERROR: could not resolve the PostgreSQL image from config/infrastructure.yaml" >&2
    exit 1
  }
fi

# Data on tmpfs and no fsync: every database is a throwaway test copy. Many test
# processes hold connection pools at once, hence the connection limit.
docker run -d --name "$container" -p 127.0.0.1::5432 \
  -e POSTGRES_PASSWORD=harness -e PGDATA=/pgdata --tmpfs /pgdata:rw \
  "$image" -c max_connections=1000 -c fsync=off -c synchronous_commit=off -c full_page_writes=off >/dev/null
container_started=true

# The entrypoint's initialization server listens on the Unix socket only, so a
# TCP probe answers once the final server is up.
for (( attempt = 0; ; attempt++ )); do
  if docker exec "$container" pg_isready -q -h 127.0.0.1 -U postgres; then
    break
  fi
  if (( attempt >= 120 )); then
    echo "ERROR: PostgreSQL contract fixture $container not ready after 60s" >&2
    exit 1
  fi
  sleep 0.5
done

port=$(docker port "$container" 5432/tcp | awk -F: 'NR == 1 { print $NF }')
if [[ -z "$port" ]]; then
  echo "ERROR: PostgreSQL contract fixture $container published no port" >&2
  exit 1
fi
export FRAMEWORKS_POSTGRES_TEST_DSN="postgres://postgres:harness@127.0.0.1:${port}/postgres?sslmode=disable"
echo "PostgreSQL contract fixture $container on 127.0.0.1:${port}"

status=0
"$@" || status=$?
exit "$status"
