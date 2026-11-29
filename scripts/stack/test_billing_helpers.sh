#!/usr/bin/env bash
# Checks billing.sh against a stubbed operator CLI and database, and that the
# scenarios change plans only through it.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-billing-helpers-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}
json_has() { [ -n "${1//[[:space:]]/}" ] && printf '%s' "$1" | jq -e "$2" >/dev/null 2>&1; }
[ ! -f "$here/billing.sh" ] || . "$here/billing.sh"

FINGERPRINT=$(printf 'a%.0s' $(seq 64))
QUOTED_AT=2026-11-29T10:00:00.123456Z
QUOTE="{\"quoted_at\":\"$QUOTED_AT\",\"expires_at\":\"2026-11-29T10:05:00Z\",\"fingerprint\":\"$FINGERPRINT\",\"effects_json\":\"{}\"}"
# operator: the CLI. Like the real one it previews, and exits 0, without
# --review; only a confirmation changes the saved plan.
operator() {
  printf '%s\n' "$*" >>"$work/calls"
  case "$*" in
  *"set-tier"*"--review $FINGERPRINT --quoted-at $QUOTED_AT"*)
    [ "${CONFIRM_FAILS:-0}" = 0 ] || { echo 'billing or usage changed after review' >&2; return 1; }
    echo payg/prepaid >"$work/plan"
    echo '{"tier_name":"payg","billing_model":"prepaid"}'
    ;;
  *"set-tier"*) printf '%s\n' "${PREVIEW-$QUOTE}" && return "${PREVIEW_RC:-0}" ;;
  *"grant show"*) printf '%s\n' "${GRANT-}" && return "${SHOW_RC:-0}" ;;
  *"grant revoke"*) return "${REVOKE_RC:-0}" ;;
  esac
}
pg() { cat "$work/plan"; }
pg_fixture() { printf '%s %s\n' "$1" "$2" >>"$work/writes"; }
reset() {
  rm -f "$work/calls" "$work/writes"
  echo free/postpaid >"$work/plan"
}
change() { reviewed_set_tier operator --tenant-id t1 --tier payg --reason 'a b' >"$work/out" 2>"$work/err"; }

confirms_the_previewed_change() {
  reset
  change && [ "$(wc -l <"$work/calls" | tr -d ' ')" = 2 ] &&
    json_has "$(cat "$work/out")" '.tier_name == "payg"' && saved_plan_is t1 payg/prepaid >/dev/null &&
    grep -qx "admin billing set-tier --tenant-id t1 --tier payg --reason a b --review $FINGERPRINT --quoted-at $QUOTED_AT --output json" "$work/calls"
}
expect "a plan change is previewed, then confirmed with the same arguments" confirms_the_previewed_change
refuses_without_confirming() { # refuses_without_confirming: one call, no change
  reset
  ! change && [ "$(wc -l <"$work/calls" | tr -d ' ')" = 1 ] && saved_plan_is t1 free/postpaid >/dev/null
}
PREVIEW='{"quoted_at":"x"}' expect "a preview without a fingerprint is not confirmed" refuses_without_confirming
PREVIEW="{\"fingerprint\":\"$FINGERPRINT\"}" expect "a preview without its time is not confirmed" refuses_without_confirming
PREVIEW='not json' expect "an unreadable preview is not confirmed" refuses_without_confirming
PREVIEW_RC=1 expect "a refused preview is not confirmed" refuses_without_confirming
reports_refused_confirmation() {
  reset
  ! CONFIRM_FAILS=1 change && grep -q 'changed after review' "$work/err" && saved_plan_is t1 free/postpaid >/dev/null
}
expect "a refused confirmation fails and shows why" reports_refused_confirmation
a_preview_is_not_a_saved_plan() {
  reset
  operator admin billing set-tier --tenant-id t1 >/dev/null && ! saved_plan_is t1 payg/prepaid >/dev/null
}
expect "a preview alone never satisfies the saved-plan check" a_preview_is_not_a_saved_plan

ends() { reset; end_open_grant operator t1 'cleanup' >/dev/null 2>&1; }
revoked() { grep -q 'grant revoke --tenant-id t1 --reason cleanup' "$work/calls"; }
ends_open_grant() { ends && revoked; }
leaves_no_grant() { ends && ! revoked; }
cleanup_fails() { ! ends; }
GRANT='{"grant":{"collection":"invoice"}}' expect "cleanup ends an open grant" ends_open_grant
GRANT='{"grant":null}' expect "cleanup leaves a tenant without a grant alone" leaves_no_grant
SHOW_RC=1 expect "cleanup that cannot read the grant fails" cleanup_fails
GRANT='' expect "cleanup that reads no answer fails" cleanup_fails
GRANT='{"grant":{"collection":"invoice"}}' REVOKE_RC=1 expect "cleanup that cannot end the grant fails" cleanup_fails

identity_is_tenant_scoped() {
  reset
  hold_empty_paid_plan 11111111-1111-1111-1111-111111111111 && release_empty_paid_plan 11111111-1111-1111-1111-111111111111 || return 1
  [ "$(grep -c "^commodore UPDATE commodore.users SET verified=\(false\|true\) WHERE tenant_id='11111111-1111-1111-1111-111111111111'" "$work/writes")" = 2 ]
}
expect "the verified-owner fixture touches only its own tenant, and is undone" identity_is_tenant_scoped

# A bare set-tier previews and exits 0, so a scenario that calls it directly
# runs on the plan it meant to leave.
only_reviewed_changes() {
  local direct
  direct=$(grep -nE 'admin billing set-tier' "$here"/scenarios/*.sh | grep -v '/85-pinned-clip-reconnect\.sh:')
  [ -z "$direct" ] || { printf '%s\n' "$direct" | sed 's/^.*\/scenarios\//    /' | cut -c1-120; return 1; }
}
expect "no scenario calls set-tier without confirming it" only_reviewed_changes

[ "$failures" = 0 ] || { printf '%d failed\n' "$failures"; exit 1; }
