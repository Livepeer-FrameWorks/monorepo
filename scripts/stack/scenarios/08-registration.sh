#!/usr/bin/env bash
# stack-scenario: default
# staging: disruptive, outgoing SMTP is refused on Commodore's host for about 10 s and a dead-man timer lifts it
# staging-needs: mailbox
# tenant: run
# concurrency: exclusive
# services: bridge cli commodore quartermaster
# Self-service signup end to end through the stack's Mailpit SMTP: register ->
# verification email -> verify -> login -> first stream, plus delivery through
# the account-email outbox when the first SMTP attempt fails.
# Catches: N7 (verification email sent once, a failed send left the account
# unverifiable), the register flow never exercised end to end on staging.
. "$(dirname "$0")/../lib.sh"

need jq curl python3 || finish
need_mailbox || finish
# shellcheck source=scripts/stack/operator-cli.sh
[ "${STACK_TARGET:-stack}" != staging ] || . "$STACK_LIB_DIR/operator-cli.sh"
COOKIES="$STACK_STATE_DIR/register-cookies"

register() { # register <email> <password>: prints the response body, then the HTTP status on its own line
  local body code
  body=$(mktemp "${TMPDIR:-/tmp}/fw-register-body.XXXXXX")
  code=$(register_account "$1" "$2" Stack Tester "$body")
  printf '%s\n%s\n' "$(cat "$body")" "$code"
  rm -f "$body"
}
log "register -> email -> verify -> login -> first stream"
EMAIL=$(test_email "$(date +%s)-$RANDOM") EMAIL2="" smtp_cut=0
cleanup() {
  local rc=0
  [ "$smtp_cut" = 0 ] || mail_fault_stop || rc=1
  [ "${STACK_TARGET:-stack}" = staging ] || return "$rc"
  retire_signup "$EMAIL" || rc=1
  [ -z "$EMAIL2" ] || retire_signup "$EMAIL2" || rc=1
  return "$rc"
}
trap 'rc=$?; cleanup || rc=1; exit "$rc"' EXIT
PASSWORD="Stack-$(openssl rand -hex 8 2>/dev/null || echo $RANDOM$RANDOM)"
R=$(register "$EMAIL" "$PASSWORD")
code=$(echo "$R" | tail -1)
if [ "$code" = 201 ]; then
  pass "register accepted"
elif echo "$R" | grep -qi "bot verification"; then
  blocked "the stack's bot check refused the scenario (configure the Turnstile test secret or leave Turnstile unset): $R"
  finish
else
  fail "register: $R"
  finish
fi
R2=$(register "$EMAIL" "$PASSWORD")
check "registering the same address again gets the same answer" [ "$R2" = "$R" ]
eventually 60 "verification email delivered" mail_seen "$EMAIL"
TOKEN=$(mail_token "$EMAIL")
check "email carries a verify link" [ -n "$TOKEN" ]
V=$(jq -cn --arg t "$TOKEN" '{token:$t}' | curl -s -m 20 -w '\n%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
check "verify link accepted ($(echo "$V" | tail -1))" [ "$(echo "$V" | tail -1)" = 200 ]
V=$(jq -cn --arg t "$TOKEN" '{token:$t}' | curl -s -m 20 -w '\n%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
check "a second click on the same link reports already verified ($(echo "$V" | tail -1))" \
  json_has "$(echo "$V" | sed '$d')" '.already_verified == true'
V=$(jq -cn '{token:"not-a-verification-token"}' | curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
check "an unknown token stays refused ($V)" [ "$V" = 400 ]
L=$(jq -cn --arg e "$EMAIL" --arg p "$PASSWORD" --argjson b "$(bot_fields)" '{email:$e,password:$p} + $b' |
  curl -s -m 20 -c "$COOKIES" -w '\n%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login")
check "login after verification ($(echo "$L" | tail -1))" [ "$(echo "$L" | tail -1)" = 200 ]
ACCESS=$(awk '$6=="access_token"{print $7}' "$COOKIES" 2>/dev/null)
if [ -n "$ACCESS" ]; then
  S=$(gql 'mutation($i:CreateStreamInput!){createStream(input:$i){__typename ... on Stream{id playbackId}}}' '{"i":{"name":"first stream"}}' "$ACCESS")
  check "the new tenant creates its first stream" json_has "$S" '.data.createStream.__typename == "Stream"'
else
  fail "login set no access_token cookie"
fi

log "newsletter preference survives login and repeat opt-in"
NEWS=$(curl -s -m 20 -b "$COOKIES" -w '\n%{http_code}' -H 'Content-Type: application/json' --data '{"subscribed":true}' "$BRIDGE_URL/auth/me/newsletter")
check "newsletter opt-in accepted" [ "${NEWS##*$'\n'}" = 200 ]
STATUS=$(curl -s -m 20 -b "$COOKIES" "$BRIDGE_URL/auth/me/newsletter")
check "newsletter opt-in reads back" json_has "$STATUS" '.subscribed == true'
NEWS=$(curl -s -m 20 -b "$COOKIES" -w '\n%{http_code}' -H 'Content-Type: application/json' --data '{"subscribed":true}' "$BRIDGE_URL/auth/me/newsletter")
check "newsletter repeat opt-in accepted" [ "${NEWS##*$'\n'}" = 200 ]

log "outbox: first SMTP attempt fails, a retry delivers"
if [ "${STACK_TARGET:-stack}" = staging ] && declare -F mail_fault_start >/dev/null; then
  EMAIL2=$(test_email "retry-$(date +%s)-$RANDOM")
  smtp_cut=1
  mail_fault_start || { blocked 'staging SMTP fault could not be installed'; finish; }
  R=$(register "$EMAIL2" "$PASSWORD")
  check "register accepted while SMTP refuses" [ "$(echo "$R" | tail -1)" = 201 ]
  sleep 8
  no_mail() { ! mail_seen "$1"; }
  check "nothing delivered while SMTP refuses" no_mail "$EMAIL2"
  check 'SMTP is reachable again' mail_fault_stop
  smtp_cut=0
  eventually 120 "outbox retry delivers the verification email" mail_seen "$EMAIL2"
  T2=$(mail_token "$EMAIL2")
  V2=$(jq -cn --arg t "$T2" '{token:$t}' | curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
  check "the retried link verifies ($V2)" [ "$V2" = 200 ]
elif curl -s -m 5 -o /dev/null -w '%{http_code}' "$MAILPIT_API/api/v1/chaos" | grep -q 200; then
  EMAIL2=$(test_email "retry-$(date +%s)-$RANDOM")
  curl -s -m 5 -X PUT -H 'Content-Type: application/json' "$MAILPIT_API/api/v1/chaos" \
    --data '{"Recipient":{"ErrorCode":451,"Probability":100}}' >/dev/null
  R=$(register "$EMAIL2" "$PASSWORD")
  check "register accepted while SMTP refuses" [ "$(echo "$R" | tail -1)" = 201 ]
  sleep 8
  no_mail() { ! mail_seen "$1"; }
  check "nothing delivered while SMTP refuses" no_mail "$EMAIL2"
  curl -s -m 5 -X PUT -H 'Content-Type: application/json' "$MAILPIT_API/api/v1/chaos" \
    --data '{"Recipient":{"ErrorCode":451,"Probability":0}}' >/dev/null
  # The outbox backs off from 30 s; allow two retries.
  eventually 120 "outbox retry delivers the verification email" mail_seen "$EMAIL2"
  T2=$(mail_token "$EMAIL2")
  V2=$(jq -cn --arg t "$T2" '{token:$t}' | curl -s -m 20 -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/verify")
  check "the retried link verifies ($V2)" [ "$V2" = 200 ]
else
  blocked "outbox retry needs Mailpit with --enable-chaos"
fi
finish
