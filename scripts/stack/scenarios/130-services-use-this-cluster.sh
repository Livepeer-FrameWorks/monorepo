#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: test
# concurrency: exclusive
# services: bridge commodore foghorn lookout skipper
# The services name the addresses of the cluster they run on. What Bridge tells
# agents (its discovery files, where it sends one without a login, its list of
# knowledge sources and its self-hosting prompt) names only this cluster's hosts.
#
# On a deployed target that is its own Bridge, and the public addresses that
# Skipper, Lookout, Commodore and Foghorn run with are this cluster's too.
#
# The compose stack has no public addresses. There the Bridge image of the
# stack runs beside it with those of a cluster of another name: before and after
# a restart it names only that cluster, and without its own address it leaves
# out the files that need it, says so in its log, and serves the rest.
. "$(dirname "$0")/../lib.sh"
need node curl || finish
# The run's API token may not read what the consultant knows; a signed-in owner may.
MCP_TOKEN=$(session_token) || { blocked "no session of the test tenant"; finish; }
export MCP_TOKEN
bridge_names() { # bridge_names <address> <public URL> <root domain>
  BRIDGE_URL=$1 BRIDGE_PUBLIC_URL=$2 STACK_ROOT_DOMAIN=$3 node "$STACK_LIB_DIR/web-addresses.mjs" bridge
}

if [ "${STACK_TARGET:-stack}" = staging ]; then
  [ -n "${STACK_ROOT_DOMAIN:-}" ] || { fail "cluster stack-target describes no STACK_ROOT_DOMAIN"; finish; }
  check "Bridge sends agents only to hosts of $STACK_ROOT_DOMAIN" bridge_names "$BRIDGE_URL" "$BRIDGE_URL" "$STACK_ROOT_DOMAIN"
  for address in "skipper WEBAPP_PUBLIC_URL" "skipper DOCS_PUBLIC_URL" "skipper BRAND_DOMAIN" \
    "skipper SECURITY_POLICY_URL" "lookout MARKETING_PUBLIC_URL" "commodore SECURITY_POLICY_URL" \
    "${FOGHORN_A_SERVICES[0]} SECURITY_POLICY_URL"; do
    read -r service name <<<"$address"
    value=$(service_env "$service" "$name")
    host=${value#*://} host=${host%%/*}
    case "$host" in
      "$STACK_ROOT_DOMAIN" | *".$STACK_ROOT_DOMAIN") pass "$service runs with $name=$value" ;;
      *) fail "$service runs with $name=${value:-<empty>}, not a host of $STACK_ROOT_DOMAIN" ;;
    esac
  done
  finish
fi

ROOT=cluster.example.net
other=$COMPOSE_PROJECT_NAME-bridge-addresses-$$
settings=$(mktemp)
trap 'docker rm -f "$other" >/dev/null 2>&1; rm -f "$settings"' EXIT
own=$(container_of bridge)
start_other() { # start_other [without <NAME>]
  local without=${2:-}
  docker rm -f "$other" >/dev/null 2>&1
  {
    docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$own" |
      grep -vE '^(GATEWAY_PUBLIC_URL|WEBAPP_PUBLIC_URL|DOCS_PUBLIC_URL|MARKETING_PUBLIC_URL|BRAND_DOMAIN|ABUSE_EMAIL|SECURITY_POLICY_URL)=|^$'
    printf '%s\n' "GATEWAY_PUBLIC_URL=https://bridge.$ROOT" "WEBAPP_PUBLIC_URL=https://chartroom.$ROOT" \
      "DOCS_PUBLIC_URL=https://logbook.$ROOT" "MARKETING_PUBLIC_URL=https://$ROOT" "BRAND_DOMAIN=$ROOT" \
      "ABUSE_EMAIL=abuse@$ROOT" "SECURITY_POLICY_URL=https://$ROOT/security" | grep -v "^${without:-none}="
  } >"$settings"
  docker run -d --name "$other" --env-file "$settings" --volumes-from "$own:ro" --memory 512m \
    --network "$(docker inspect -f '{{range $name, $_ := .NetworkSettings.Networks}}{{println $name}}{{end}}' "$own" | head -n 1)" \
    "$(docker inspect -f '{{.Image}}' "$own")" >/dev/null
}
code() { curl -s -m 10 -o /dev/null -w '%{http_code}' "http://$other:18000$1"; }
answers() { [ "$(code /health)" = 200 ]; }

check "a Bridge of $ROOT starts from the stack's image" start_other || finish
eventually 60 "it answers" answers || { docker logs --tail 20 "$other"; finish; }
check "it sends agents only to hosts of $ROOT" bridge_names "http://$other:18000" "https://bridge.$ROOT" "$ROOT"
docker restart -t 10 "$other" >/dev/null
eventually 60 "it answers after a restart" answers || { docker logs --tail 20 "$other"; finish; }
check "after the restart it still sends agents only to hosts of $ROOT" bridge_names "http://$other:18000" "https://bridge.$ROOT" "$ROOT"

check "a Bridge without its own public address starts" start_other without GATEWAY_PUBLIC_URL
eventually 60 "it answers without that address" answers || { docker logs --tail 20 "$other"; finish; }
check "it does not serve the MCP discovery file, which would name another deployment" [ "$(code /.well-known/mcp.json)" = 404 ]
check "its log names the missing address" grep -q 'GATEWAY_PUBLIC_URL is not set' <<<"$(docker logs "$other" 2>&1)"
check "it still serves the security contact, which needs no Bridge address" [ "$(code /.well-known/security.txt)" = 200 ]
finish
