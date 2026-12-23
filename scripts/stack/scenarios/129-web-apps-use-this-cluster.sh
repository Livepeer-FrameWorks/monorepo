#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: bridge player
# The deployed web apps belong to the cluster they run on. A headless browser
# signs in through Chartroom's login page: every API request it makes goes to
# this target's Bridge and no request goes to another FrameWorks deployment.
# Foredeck's HTML as served, its links once the page runs, its sitemap and its
# agent files name only this target's hosts. Logbook's do too, and signing in
# from its header goes to this target's Bridge. The discovery files Bridge serves
# to agents, and its answer to an agent without a login, name only this target's
# hosts. The compose stack deploys none of the web apps, so there is nothing to
# open there.
. "$(dirname "$0")/../lib.sh"
if [ "${STACK_TARGET:-stack}" != staging ]; then
  blocked 'the stack deploys no Chartroom, Foredeck or Logbook; they are checked on a deployed target (STACK_TARGET=staging)'
  finish
fi
need node || finish
for name in CHARTROOM_URL FOREDECK_URL LOGBOOK_URL STACK_ROOT_DOMAIN; do
  [ -n "${!name:-}" ] || { fail "cluster stack-target describes no $name"; finish; }
done
[ -n "${QA_EMAIL:-}" ] && [ -n "${QA_PASSWORD:-}" ] || { blocked "no QA customer login: ${QA_BLOCKED_REASON:-unknown}"; finish; }
export CHARTROOM_URL FOREDECK_URL LOGBOOK_URL STACK_ROOT_DOMAIN BRIDGE_URL
export WEB_LOGIN_EMAIL=$QA_EMAIL WEB_LOGIN_PASSWORD=$QA_PASSWORD
check "Chartroom signs in and calls only $BRIDGE_URL" node "$STACK_LIB_DIR/web-addresses.mjs" chartroom
check "Foredeck names only hosts of $STACK_ROOT_DOMAIN" node "$STACK_LIB_DIR/web-addresses.mjs" foredeck
check "Logbook signs in at $BRIDGE_URL and names only hosts of $STACK_ROOT_DOMAIN" node "$STACK_LIB_DIR/web-addresses.mjs" logbook
check "Bridge sends agents only to hosts of $STACK_ROOT_DOMAIN" node "$STACK_LIB_DIR/web-addresses.mjs" bridge
finish
