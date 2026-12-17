#!/usr/bin/env bash
# The staging suite may outlive a rebuild of bin/cli in the same checkout.
pin_staging_cli() {
  local dir
  dir=$(mktemp -d "${TMPDIR:-/tmp}/fw-staging-cli.XXXXXX") || return 1
  if ! cp "$1" "$dir/cli"; then
    rm -f "$dir/cli"
    rmdir "$dir"
    return 1
  fi
  export STACK_VERIFY_CLI="$dir/cli"
}

release_staging_cli() {
  rm -f "$STACK_VERIFY_CLI"
  rmdir "${STACK_VERIFY_CLI%/*}"
}

staging_doctor() (
  # Development builds prefer roles found by walking up from the working
  # directory. The stack target supplies an absolute manifest path.
  cd / || exit 1
  "$STACK_VERIFY_CLI" "$@"
)
