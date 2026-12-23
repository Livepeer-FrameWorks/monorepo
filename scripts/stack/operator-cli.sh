#!/usr/bin/env bash
# The operator CLI for scenarios that run on the compose stack and on staging.
# Source it after lib.sh.
#
#   operator_cli <args...>               the CLI against this target
#   retire_signup <email>                closes the tenant a scenario signed up
#
# On the stack the CLI reads the fixture context (cli-context.sh). On staging
# it is the run's pinned binary with the operator's context, signed in as the
# run's platform operator.
if [ "${STACK_TARGET:-stack}" = staging ]; then
  OPERATOR_CLI=${STACK_VERIFY_CLI:-$STACK_REPO/bin/cli}
  [ -x "$OPERATOR_CLI" ] && [ -n "${STACK_CLI_CONTEXT:-}" ] || {
    blocked 'staging needs the run'"'"'s CLI binary and operator context'
    finish
  }
  operator_cli() {
    local jwt
    jwt=$(session_token) || return 1
    FW_USER_TOKEN="$jwt" "$OPERATOR_CLI" --context "$STACK_CLI_CONTEXT" "$@"
  }
  # Closing is permanent, so it needs proof that the tenant is the one this
  # scenario signed up: its only user is the scenario's own tagged address.
  retire_signup() {
    local email=$1 tenant users name
    if ! [[ "$email" =~ ^[A-Za-z0-9._-]+\+[A-Za-z0-9._-]+@[A-Za-z0-9.-]+$ ]]; then
      echo "not closing a tenant: '$email' is no sign-up address of a scenario" >&2
      return 1
    fi
    tenant=$(pg commodore "SELECT COALESCE(max(tenant_id::text), 'none') FROM commodore.users WHERE email='$email'")
    case "$tenant" in
      none) return 0 ;;
      '' | *[!0-9a-f-]*) echo "the tenant of $email cannot be read, so it was not closed" >&2; return 1 ;;
    esac
    users=$(pg commodore "SELECT count(*) FROM commodore.users WHERE tenant_id='$tenant'")
    if [ "$users" != 1 ]; then
      echo "not closing tenant $tenant: it has ${users:-an unreadable number of} users, not only $email" >&2
      return 1
    fi
    name=$(operator_cli admin tenants get "$tenant" --output json | jq -r '.tenant.name // empty')
    if [ -z "$name" ] || ! operator_cli admin tenants deactivate "$tenant" --yes --tenant-name "$name" \
      --reason 'staging scenario finished with its own sign-up' --output json >/dev/null; then
      echo "tenant $tenant ($email) was not closed. Repair: frameworks --context $STACK_CLI_CONTEXT admin tenants deactivate $tenant" >&2
      return 1
    fi
    echo "closed tenant $tenant ($email)"
  }
else
  [ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
  # shellcheck source=scripts/stack/cli-context.sh
  . "$STACK_LIB_DIR/cli-context.sh"
  operator_cli() { "$STACK_REPO/bin/cli" "$@"; }
  # The tenant goes with the stack's volumes.
  retire_signup() { :; }
fi
