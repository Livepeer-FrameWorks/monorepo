#!/usr/bin/env bash
# Account verification helpers for stack scenarios. A fresh Free signup is
# unverified: its streams play only as the owner's preview, and restream
# targets and pull sources are refused. A scenario that tests something else
# on a fresh signup verifies it as an operator first, with the stack
# bootstrap fixture's platform operator (operator@stack.test).
#
# On staging the operator is the run's own (operator-cli.sh).
#
#   operator_verify_tenant <tenant id> <reason>    verify through the operator CLI
#   operator_unverify_tenant <tenant id> <reason>  unverify and hold
#   operator_tenant_verification <tenant id>       the tenant's verification as JSON
#   account_verified [token]                       the signed-in tenant's verified flag
#
# Needs the CLI context (cli-context.sh) and lib.sh.
# shellcheck source=scripts/stack/cli-context.sh
[ "${STACK_TARGET:-stack}" = staging ] || { [ -n "${XDG_CONFIG_HOME:-}" ] && [ -f "$XDG_CONFIG_HOME/frameworks/config.yaml" ]; } || . "$STACK_LIB_DIR/cli-context.sh"
VERIFICATION_OPERATOR_JAR="$STACK_STATE_DIR/verification-operator.cookies"

verification_operator_cli() {
  local code jwt
  if [ "${STACK_TARGET:-stack}" = staging ]; then operator_cli "$@"; return; fi
  code=$(jq -cn --arg e operator@stack.test --arg p stack-operator-password --argjson b "$(bot_fields)" '{email:$e,password:$p} + $b' |
    curl -s -m 20 -c "$VERIFICATION_OPERATOR_JAR" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login") || return 1
  [ "$code" = 200 ] || { printf 'operator login failed: HTTP %s\n' "$code" >&2; return 1; }
  jwt=$(awk '$6=="access_token"{print $7}' "$VERIFICATION_OPERATOR_JAR" | tail -1)
  [ -n "$jwt" ] || return 1
  FW_USER_TOKEN="$jwt" "$STACK_REPO/bin/cli" "$@"
}

operator_verify_tenant() { verification_operator_cli admin tenants verify "$1" --reason "$2" --output json; }
operator_unverify_tenant() { verification_operator_cli admin tenants unverify "$1" --reason "$2" --output json; }
operator_tenant_verification() { verification_operator_cli admin tenants verification "$1" --output json; }

account_verified() {
  # jq's // treats false as missing, so the flag is selected by type instead.
  gql '{accountVerification{verified}}' '{}' "${1:-$STACK_API_TOKEN}" | jq -r '.data.accountVerification.verified | select(type == "boolean")'
}
