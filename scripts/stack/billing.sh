#!/usr/bin/env bash
# Operator plan changes for the billing scenarios. Source it after lib.sh. Each
# helper that runs the CLI takes the scenario's own function for it, so every
# call keeps that scenario's context and operator session.

# reviewed_set_tier <cli function> <set-tier arguments...>: previews a plan
# change and confirms that preview with the same arguments; prints the
# assignment. A preview alone exits 0 and changes nothing.
reviewed_set_tier() {
  local run=$1 quote review quoted_at
  shift
  quote=$("$run" admin billing set-tier "$@" --output json) || return 1
  review=$(jq -r '.fingerprint // "" | select(length == 64)' <<<"$quote" 2>/dev/null)
  quoted_at=$(jq -r '.quoted_at // ""' <<<"$quote" 2>/dev/null)
  if [ -z "$review" ] || [ -z "$quoted_at" ]; then
    echo "set-tier preview has no fingerprint or quote time: $quote" >&2
    return 1
  fi
  "$run" admin billing set-tier "$@" --review "$review" --quoted-at "$quoted_at" --output json
}

# saved_plan_is <tenant> <tier>/<billing model>: what Purser stored.
saved_plan_is() {
  local plan
  plan=$(pg purser "SELECT tier.tier_name || '/' || sub.billing_model
    FROM purser.tenant_subscriptions sub JOIN purser.billing_tiers tier ON tier.id = sub.tier_id
    WHERE sub.tenant_id = '$1'")
  [ "$plan" = "$2" ] || { echo "    saved plan: ${plan:-unreadable}, want $2"; return 1; }
}

# Purser returns an empty PAYG account to Free while it has a verified owner or
# admin. hold_empty_paid_plan <tenant> marks them unverified, so an unfunded
# PAYG plan stays in place. An unverified user cannot log in;
# release_empty_paid_plan <tenant> undoes it.
hold_empty_paid_plan() { set_owners_verified "$1" false; }
release_empty_paid_plan() { set_owners_verified "$1" true; }
set_owners_verified() {
  pg_fixture commodore "UPDATE commodore.users SET verified=$2 WHERE tenant_id='$1' AND role IN ('owner','admin')" >/dev/null
}

# end_open_grant <cli function> <tenant> <reason>: ends the tenant's grant when
# it has one. Fails when the grant cannot be read or ended.
end_open_grant() {
  local shown
  shown=$("$1" admin billing grant show --tenant-id "$2" --output json) || return 1
  json_has "$shown" 'has("grant")' || { echo "grant show for $2 answered: ${shown:-nothing}" >&2; return 1; }
  json_has "$shown" '.grant == null' && return 0
  "$1" admin billing grant revoke --tenant-id "$2" --reason "$3" --output json >/dev/null
}
