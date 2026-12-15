#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge foghorn periscope purser
# API-token scopes as Bridge and the services behind it enforce them:
#   1. a token with exactly billing:read reads billingStatus including
#      liveUsage, which Periscope serves to Bridge's service identity;
#   2. a token with the dashboard's default scopes reads capabilities: the
#      sections it may not read are null with FORBIDDEN errors at their own
#      paths naming the missing scope in extensions.required_scope, and the
#      response is not nulled;
#   3. a token with placement:read and billing:read reads every section.
# Catches: billingStatus nulled for billing:read tokens by Periscope's
# analytics:read rule, capabilities nulling all data without placement:read,
# FORBIDDEN errors that do not say which scope is missing.
. "$(dirname "$0")/../lib.sh"

need jq curl || finish

TOKEN_IDS=()
revoke_tokens() {
  local id
  for id in "${TOKEN_IDS[@]}"; do
    gql_session 'mutation($id:ID!){revokeDeveloperToken(id:$id){__typename}}' "$(jq -cn --arg id "$id" '{id:$id}')" >/dev/null || true
  done
}
trap revoke_tokens EXIT

scoped_token() { # scoped_token <comma-separated scopes>: prints the token value
  local r
  r=$(gql_session 'mutation($i:CreateDeveloperTokenInput!){createDeveloperToken(input:$i){__typename ... on DeveloperToken{id tokenValue}}}' \
    "$(jq -cn --arg p "$1" '{i:{name:("stack scopes " + $p),permissions:$p,expiresIn:1}}')") || return 1
  local id
  id=$(echo "$r" | jq -r '.data.createDeveloperToken.id // empty')
  [ -n "$id" ] || return 1
  TOKEN_IDS+=("$id")
  echo "$r" | jq -r '.data.createDeveloperToken.tokenValue'
}

log "billing:read alone reads billingStatus including liveUsage"
if BILLING=$(scoped_token billing:read); then
  R=$(gql '{billingStatus{billingStatus liveUsage{streamHours egressGb}}}' '{}' "$BILLING")
  check "billingStatus.liveUsage resolves for a billing:read token" \
    json_has "$R" '(.errors == null) and (.data.billingStatus.liveUsage.streamHours != null)'
else
  fail "createDeveloperToken billing:read"
fi

CAPS='{capabilities{observedAt tenant{platformOperator} clusters{clusterId}}}'
log "default scopes read capabilities with per-section refusals"
if DEFAULT=$(scoped_token streams:read,streams:write,analytics:read); then
  R=$(gql "$CAPS" '{}' "$DEFAULT")
  check "capabilities resolves without placement:read" json_has "$R" '.data.capabilities.observedAt != null'
  check "the tenant section is refused naming billing:read" json_has "$R" \
    '[.errors[]? | select(.path == ["capabilities","tenant"] and .extensions.code == "FORBIDDEN" and .extensions.required_scope == "billing:read")] | length == 1'
  check "the clusters section is refused naming placement:read" json_has "$R" \
    '[.errors[]? | select(.path == ["capabilities","clusters"] and .extensions.code == "FORBIDDEN" and .extensions.required_scope == "placement:read")] | length == 1'
  M=$(gql '{billingStatus{billingStatus}}' '{}' "$DEFAULT")
  check "a field outside the token's scopes names the scope it needs" json_has "$M" \
    '[.errors[]? | select(.extensions.code == "FORBIDDEN" and .extensions.required_scope == "billing:read")] | length >= 1'
else
  fail "createDeveloperToken default scopes"
fi

log "placement:read and billing:read read every capabilities section"
if FULL=$(scoped_token placement:read,billing:read); then
  R=$(gql "$CAPS" '{}' "$FULL")
  check "both sections resolve" json_has "$R" '(.errors == null) and (.data.capabilities.tenant != null) and (.data.capabilities.clusters != null)'
else
  fail "createDeveloperToken placement:read,billing:read"
fi

finish
