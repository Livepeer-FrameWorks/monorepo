#!/usr/bin/env bash
# Brings up one production-shaped stack slot (docker-compose.stack.yml on top of
# the two-cell dev stack) and leaves it ready for scenarios.
#
#   STACK_SLOT=N          slot to use (default 1); see scripts/stack/common.sh
#   MIST_SOURCE_DIR=<dir> build MistServer from this checkout (HEAD plus any
#                         uncommitted changes) instead of the pinned release
#
# Seeding follows scripts/verify-two-cell-media.sh: demo + two-cell fixtures,
# then the stack's own rows, then the Foghorn/Helmsman restarts that let fresh
# edges enroll and become routable.
set -euo pipefail

# shellcheck source=scripts/stack/common.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"
cd "$stack_repo_root"
stack_claim_slot || exit 1

ts() { date -u +%H:%M:%S; }
log() { printf '\n[stack-%s %s] %s\n' "$STACK_SLOT" "$(ts)" "$*"; }
fail() { printf '\n[stack-%s %s] ERROR: %s\n' "$STACK_SLOT" "$(ts)" "$*" >&2; exit 1; }
wait_for() { # wait_for <seconds> <description> <command...>
  local deadline=$(($(date +%s) + $1)) what=$2
  shift 2
  until "$@"; do
    [ "$(date +%s)" -ge "$deadline" ] && fail "timed out waiting for $what"
    sleep 3
  done
}
psql_db() { stack_compose exec -T postgres psql -v ON_ERROR_STOP=1 -U "$1" -d "$1" "${@:2}"; }

# The stack runs only what the scenarios exercise. This list is explicit so a
# service added to docker-compose.yml never joins the stack unnoticed; add a
# service here when a scenario starts depending on it. Left out on purpose:
# webapps and docs (chartroom, foredeck, logbook, nginx), support and AI
# (deckhand, steward, chatwoot, ollama).
STACK_SERVICES=(
  internal-pki postgres kafka kafka-init clickhouse
  quartermaster quartermaster-2 commodore commodore-2 purser bridge bridge-2 decklog signalman bosun lookout chandler skipper
  periscope-ingest periscope-ingest-2 periscope-query periscope-metering
  storage-init storage-init-b "s3-$STACK_S3" s3-proxy
  foghorn foghorn-2 foghorn-redis foghorn-b foghorn-b-2 foghorn-redis-b
  edge edge-b stack-navigator
  livepeer-orch-a livepeer-gateway-a livepeer-proxy-a
  livepeer-orch-b livepeer-gateway-b livepeer-proxy-b
  livepeer-chain network-observer network-prober
  webhook-receiver billing-provider mailpit stack-runner listmonk
)

# A slot's environment is generated once per slot state: fresh platform secrets
# from the CLI's generator (correct formats, nothing committed), a random
# Postgres password, and the ClickHouse passwords the compose ClickHouse service
# hardcodes for its dev users.
if [ ! -s "$ENV_FILE" ]; then
  log "generating the slot environment ($ENV_FILE)"
  secrets="$STACK_STATE_DIR/secrets.env"
  rm -f "$secrets"
  stack_generate_shared_secrets "$secrets" ||
    fail "could not generate platform secrets"
  # The dev Postgres init script creates every service role with
  # POSTGRES_PASSWORD, so the service DSN passwords must be that same value.
  pg_password="$(openssl rand -hex 16)"
  grep -vE '^DATABASE_(RUNTIME_)?PASSWORD=' "$secrets" >"$secrets.tmp" && mv "$secrets.tmp" "$secrets"
  {
    printf 'POSTGRES_PASSWORD=%s\n' "$pg_password"
    printf 'DATABASE_PASSWORD=%s\n' "$pg_password"
    printf 'DATABASE_RUNTIME_PASSWORD=%s\n' "$pg_password"
    # Edge A enrolls with the demo seed's bootstrap token (edge-b's is fixed in
    # the base compose); without it cell A never has a node.
    printf 'EDGE_ENROLLMENT_TOKEN=demo_bootstrap_token_for_local_development_testing_only\n'
    # Both edges' MistController creates its API account from this, and
    # Helmsman logs in with it; the dev Mist configs carry no account.
    printf 'MIST_API_PASSWORD=%s\n' "$(openssl rand -hex 16)"
    # The network observer's prober and Bridge credential.
    printf 'NETWORK_OBSERVER_SECRET=%s\n' "$(openssl rand -hex 32)"
    # Cross-cell placement and origin pull run over federation, which the dev
    # .env leaves off for cell A (cell B's compose service hardcodes it on).
    # Each Foghorn authenticates to its peers with its internal-pki leaf.
    # Edges advertise their node domain, which resolves inside the slot
    # network: the other cell's Mist pulls DTSC from the public URL's host,
    # and the runner follows viewer redirects (docker-compose.stack.yml).
    printf 'CHANDLER_BASE_URL=http://chandler:18020\n'
    printf 'EDGE_PUBLIC_URL=https://edge-node-1.demo-media.frameworks.network/view\n'
    printf 'FEDERATION_ENABLED=true\n'
    printf 'CLICKHOUSE_PASSWORD=frameworks_dev\n'
    printf 'CLICKHOUSE_READONLY_PASSWORD=readonly_dev\n'
    printf 'CLICKHOUSE_ANALYTICS_PASSWORD=analytics_dev\n'
    printf 'SUPPLIER_NAME=FrameWorks-Stack-Test\n'
    printf 'SUPPLIER_ADDRESS=Stack-Test-1-Amsterdam\n'
    printf 'SUPPLIER_VAT_NUMBER=NL000000000B01\n'
    printf 'SUPPLIER_REGISTRATION_NUMBER=00000000\n'
    printf 'SUPPLIER_COUNTRY=NL\n'
  } >>"$secrets"
  (cd scripts/env && GOCACHE="${GOCACHE:-$PWD/.gocache}" go run . --secrets "$secrets" --output "$ENV_FILE") ||
    fail "could not generate the slot environment"
fi
grep -qE '^MIST_API_PASSWORD="?[^"[:space:]]' "$ENV_FILE" ||
  fail "$ENV_FILE has no MIST_API_PASSWORD, so the edges' Mist would start without an API account: remove it and rerun to regenerate the slot environment"
grep -qE '^NETWORK_OBSERVER_SECRET="?[^"[:space:]]' "$ENV_FILE" ||
  fail "$ENV_FILE has no NETWORK_OBSERVER_SECRET, so the network observer cannot start: remove it and rerun to regenerate the slot environment"
# The stack runs the go-livepeer release the next platform release bakes, unless the
# caller names an image. It goes into the slot env file so every later compose
# command of this slot interpolates the same image.
if [ -z "${GO_LIVEPEER_IMAGE:-}" ]; then
  glp_tag="$(scripts/resolve-golivepeer-release.sh "$STACK_STATE_DIR/go-livepeer-release.json")" ||
    fail "could not resolve the latest go-livepeer release"
  GO_LIVEPEER_IMAGE="livepeerframeworks/go-livepeer:$glp_tag"
fi
export GO_LIVEPEER_IMAGE
grep -v '^GO_LIVEPEER_IMAGE=' "$ENV_FILE" >"$ENV_FILE.tmp" || true
printf 'GO_LIVEPEER_IMAGE="%s"\n' "$GO_LIVEPEER_IMAGE" >>"$ENV_FILE.tmp"
mv "$ENV_FILE.tmp" "$ENV_FILE"
log "go-livepeer image $GO_LIVEPEER_IMAGE"
env_value() { sed -n "s/^$1=\"\{0,1\}\([^\"]*\)\"\{0,1\}$/\1/p" "$ENV_FILE" | tail -1; }
set_env_value() {
  grep -v "^$1=" "$ENV_FILE" >"$ENV_FILE.tmp" || true
  printf '%s="%s"\n' "$1" "$2" >>"$ENV_FILE.tmp"
  mv "$ENV_FILE.tmp" "$ENV_FILE"
}
# Listmonk creates its Super Admin from this on first start; the slot keeps it
# so a rerun against the same Postgres volume can still sign in.
[ -n "$(env_value LISTMONK_ADMIN_PASSWORD)" ] || set_env_value LISTMONK_ADMIN_PASSWORD "$(openssl rand -hex 16)"
command -v openssl >/dev/null || fail "openssl is required for the gateway certificates"
stack_ensure_gateway_certs
stack_ensure_ca

log "1/7 edge media stack (slot project $COMPOSE_PROJECT_NAME, subnet $STACK_SUBNET)"
if [ -n "${MIST_SOURCE_DIR:-}" ]; then
  mist_src="$(cd "$MIST_SOURCE_DIR" && pwd)"
  [ -f "$mist_src/meson.build" ] || fail "MIST_SOURCE_DIR=$MIST_SOURCE_DIR is not a MistServer checkout"
  revision="$(git -C "$mist_src" rev-parse HEAD)"
  [ -z "$(git -C "$mist_src" status --porcelain)" ] || revision="$revision-dirty"
  ctx="$STACK_STATE_DIR/mist-context"
  rm -rf "$ctx" && mkdir -p "$ctx/source"
  # Tracked files plus local modifications, with mtimes kept so the cached
  # build directory recompiles only what changed.
  (cd "$mist_src" && git ls-files -z --cached --others --exclude-standard | tar --null -T - -cf -) | tar -xf - -C "$ctx/source"
  cp scripts/stack/mist.Dockerfile "$ctx/Dockerfile"
  cp scripts/stack/stage-mist-tree.sh "$ctx/stage-mist-tree.sh"
  log "building MistServer $revision from $mist_src"
  DOCKER_BUILDKIT=1 docker build --target out --build-arg "MIST_SOURCE_REVISION=$revision" \
    --output "type=local,dest=$STACK_STATE_DIR/mist" "$ctx"
  export EDGE_DEV_MIST_TAR="$STACK_STATE_DIR/mist/mist.tar.gz"
fi
# edge/dist is one staging directory per checkout. Slots brought up at once
# from the same checkout stage and build their edge image from it in turn;
# interleaved, one slot's image would carry another slot's Mist and Helmsman.
mkdir -p "$stack_repo_root/.stack"
exec 8>>"$stack_repo_root/.stack/edge-dist.lock" || fail "cannot open the edge staging lock"
if command -v flock >/dev/null 2>&1; then
  flock 8 || fail "could not take the edge staging lock"
else
  perl -MFcntl=:flock -e 'open(my $fh, ">>&=8") or exit 1; flock($fh, LOCK_EX) or exit 1' ||
    fail "could not take the edge staging lock"
fi
make --no-print-directory edge-dev-dist
stack_compose build edge
exec 8>&-
stack_write_edge_trust_bundle "$STACK_EDGE_IMAGE" || fail "could not write the edge CA bundle"

log "2/7 databases and control plane"
stack_compose up -d --build postgres foghorn-redis foghorn-redis-b quartermaster billing-provider purser commodore bridge decklog storage-init "s3-$STACK_S3" s3-proxy
wait_for 180 "postgres" stack_compose exec -T postgres pg_isready -q
pg_user="$(sed -n 's/^POSTGRES_USER="\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' "$ENV_FILE" | head -1)"
stack_compose exec -T postgres psql -U "$pg_user" -d postgres -Atc "SELECT 1 FROM pg_database WHERE datname='foghorn_b'" | grep -q 1 ||
  fail "database foghorn_b is missing: the two-cell profile needs a fresh volume (scripts/stack/down.sh, then rerun)"
stack_compose exec -T postgres psql -U "$pg_user" -d postgres -Atc "SELECT 1 FROM pg_database WHERE datname='network_observer'" | grep -q 1 ||
  fail "database network_observer is missing: the slot's Postgres volume predates it (scripts/stack/down.sh, then rerun)"
wait_for 180 "quartermaster schema" psql_db quartermaster -Atc "SELECT 1 FROM quartermaster.services LIMIT 1"

log "3/7 demo, two-cell and stack fixtures"
make --no-print-directory seed-demo-postgres >/dev/null
psql_db quartermaster -q < pkg/database/sql/seeds/demo/postgres/two-cell/quartermaster.sql >/dev/null
psql_db quartermaster -q < scripts/stack/seed.sql >/dev/null
# Reuse one declared system-tenant operator across scenarios. The fixture's
# accounts run in release apply's order (Quartermaster, Purser, Commodore
# --accounts-only) twice: the first pass creates the QA customer, its operator
# grant and its wallet link, the second must change nothing.
bootstrap_accounts_pass() { # bootstrap_accounts_pass <log>: one pass; its outputs in <log>
  stack_compose exec -T quartermaster /app/quartermaster bootstrap --file /dev/stdin < scripts/stack/bootstrap.yaml >"$1" 2>&1 &&
    stack_compose exec -T purser /app/purser bootstrap --file /dev/stdin < scripts/stack/bootstrap.yaml >>"$1" 2>&1 &&
    stack_compose exec -T commodore /app/commodore bootstrap --accounts-only --file /dev/stdin < scripts/stack/bootstrap.yaml >>"$1" 2>&1
}
. "$stack_repo_root/scripts/stack/bootstrap-results.sh"
bootstrap_log="$(mktemp)"
bootstrap_accounts_pass "$bootstrap_log" || fail "stack account bootstrap failed: $(tail -5 "$bootstrap_log")"
grep -Eq '^commodore bootstrap accounts: created=[0-9]+ updated=[0-9]+ noop=[0-9]+$' "$bootstrap_log" ||
  fail "stack account bootstrap printed no accounts result: $(tail -5 "$bootstrap_log")"
: >"$bootstrap_log"
bootstrap_accounts_pass "$bootstrap_log" || fail "second stack account bootstrap failed: $(tail -5 "$bootstrap_log")"
for section in 'quartermaster bootstrap tenants' 'purser bootstrap customer_billing' 'commodore bootstrap accounts'; do
  bootstrap_section_unchanged "$section" "$bootstrap_log" ||
    fail "second stack account bootstrap changed $section: $(grep "^$section:" "$bootstrap_log")"
done
rm -f "$bootstrap_log"

live_processes="$(stack_compose exec -T purser /app/purser bootstrap tier-processes --tier payg --lifecycle live)"
[ -n "$live_processes" ] || fail "could not compose the default live ladder from the billing tier catalog"
psql_db purser -q -v live="$live_processes" -v window="${STACK_DVR_WINDOW_SECONDS:-120}" < scripts/stack/seed-purser.sql >/dev/null
stack_compose up -d --no-deps storage-init storage-init-b >/dev/null
# Both cells' buckets exist before any Foghorn mints a presigned URL into them.
stack_compose build stack-runner >/dev/null
stack_compose run --rm --no-deps -T --entrypoint python3 stack-runner /repo/scripts/stack/s3-init.py \
  fw-stack-central-primary fw-stack-us-primary || fail "could not create the per-cell S3 buckets ($STACK_S3)"
# Commodore's newsletter opt-in calls Listmonk as an API user. The token goes
# into the slot env before the full-stack start below, which recreates
# Commodore with it.
stack_compose up -d --no-deps listmonk >/dev/null
listmonk_token="$(stack_compose run --rm --no-deps -T \
  -e LISTMONK_ADMIN_USER="$(env_value LISTMONK_ADMIN_USER)" \
  -e LISTMONK_ADMIN_PASSWORD="$(env_value LISTMONK_ADMIN_PASSWORD)" \
  -e LISTMONK_API_USERNAME="$(env_value LISTMONK_API_USERNAME)" \
  --entrypoint python3 stack-runner /repo/scripts/stack/listmonk-api-user.py http://listmonk:9000)" ||
  fail "could not create the Listmonk API user"
set_env_value LISTMONK_API_TOKEN "$listmonk_token"

log "4/7 full stack"
stack_compose up -d --build --remove-orphans "${STACK_SERVICES[@]}"
# Purser caches tier config, Commodore caches resolved processes; both must see
# the stack overrides before the first stream.
stack_compose restart purser commodore >/dev/null

log "5/7 edge enrollment"
# A freshly enrolled edge stays unroutable until Foghorn's activation probe
# reaches its Caddy over HTTPS or the node reconnects with its resolved
# fingerprint; the Helmsman restart is that reconnect, so a probe the Foghorn
# restart cuts short cannot leave an edge unroutable. Give first-boot
# enrollment time to land.
sleep 20
stack_compose restart foghorn foghorn-2 foghorn-b foghorn-b-2 >/dev/null
sleep 15
for edge in edge edge-b; do
  stack_compose exec -T "$edge" /command/s6-svc -r /run/service/helmsman >/dev/null
done

log "6/7 health"
unhealthy() { stack_unsettled_services; }
settled() { [ -z "$(unhealthy)" ]; }
deadline=$(($(date +%s) + 300))
until settled; do
  if [ "$(date +%s)" -ge "$deadline" ]; then
    printf '%s\n' "$(unhealthy)" >&2
    fail "services did not become healthy"
  fi
  sleep 5
done

log "6b/7 edges connected and demo session"
# Every scenario needs both edges enrolled and reporting to their cell; a
# missing enrollment otherwise surfaces as every placement refusing.
edge_reporting() {
  stack_compose logs --since 30s "$1" 2>/dev/null | grep -q "Sent node lifecycle update to Foghorn"
}
for edge in edge edge-b; do
  wait_for 120 "$edge enrolled and reporting to its Foghorn" edge_reporting "$edge"
done
# The demo user's seeded password is not published; the stack sets its own so
# scenarios can hold a real user session for developer actions (webhook
# endpoints, API tokens) the scoped demo API token must not have.
psql_db commodore -q -c "UPDATE commodore.users SET password_hash = crypt('$STACK_DEMO_PASSWORD', gen_salt('bf', 10)) WHERE email = '$STACK_DEMO_EMAIL'" >/dev/null ||
  fail "could not set the demo user's stack password"
# The QA customer's declared wallet signs in headlessly as that user.
qa_tenant_id="$(psql_db quartermaster -Atc "SELECT tenant_id FROM quartermaster.bootstrap_tenant_aliases WHERE alias = 'stack-qa'")"
[ -n "$qa_tenant_id" ] || fail "the stack-qa tenant alias is not in Quartermaster"
# An enterprise tenant's API rate limit is its tenant row's (100 requests a
# minute by default), which a bootstrap declaration cannot set. The QA tenants
# get the developer tier's 600 a minute, as the demo tenant has, so scenarios
# of one tenant running side by side do not queue on the limit.
psql_db quartermaster -q -c "UPDATE quartermaster.tenants SET rate_limit_per_minute = 600, rate_limit_burst = 120
  WHERE id IN (SELECT tenant_id FROM quartermaster.bootstrap_tenant_aliases WHERE alias LIKE 'stack-qa%')" >/dev/null ||
  fail "could not set the QA tenants' API rate limit"
# Every cell a Foghorn runs in must have a platform-official media cluster that
# the cell's Foghorn serves, an enrolled edge reports into and the QA customer
# is entitled to, as each staging cell has. A cell whose only edge sits in a
# tenant's private cluster refuses every customer's ingest there.
uncovered_cells="$(psql_db quartermaster -Atc "
  SELECT cell FROM (
    SELECT DISTINCT COALESCE(NULLIF(c.cell_id, ''), c.cluster_id) AS cell
    FROM quartermaster.service_instances si
    JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = si.cluster_id
    WHERE si.service_id = 'foghorn' AND si.status = 'running'
  ) cells
  WHERE NOT EXISTS (
    SELECT 1 FROM quartermaster.infrastructure_clusters m
    WHERE COALESCE(NULLIF(m.cell_id, ''), m.cluster_id) = cells.cell
      AND m.is_platform_official AND m.is_active
      AND EXISTS (SELECT 1 FROM quartermaster.service_cluster_assignments a
                  JOIN quartermaster.service_instances f ON f.id = a.service_instance_id
                  WHERE a.cluster_id = m.cluster_id AND a.is_active AND f.service_id = 'foghorn')
      AND EXISTS (SELECT 1 FROM quartermaster.infrastructure_nodes n
                  WHERE n.cluster_id = m.cluster_id AND n.node_type = 'edge' AND n.status = 'active')
      AND EXISTS (SELECT 1 FROM quartermaster.tenant_cluster_access t
                  WHERE t.cluster_id = m.cluster_id AND t.tenant_id = '$qa_tenant_id'
                    AND t.is_active AND t.subscription_status = 'active')
  ) ORDER BY cell")" || fail "could not read the cells' customer media clusters"
[ -z "$uncovered_cells" ] ||
  fail "cells without a platform media cluster with an enrolled edge the QA customer may ingest to: ${uncovered_cells//$'\n'/ }"
stack_compose run --rm --no-deps -T --entrypoint bash stack-runner /repo/scripts/stack/bootstrap-wallet-login.sh \
  qa@stack.test "$qa_tenant_id" || fail "the bootstrap-declared wallet did not sign in as qa@stack.test"

log "7/7 Livepeer gateways discoverable"
log "6c/7 edge public URLs answering"
# Each edge's public URL is its own Caddy, serving the production Caddyfile
# Helmsman renders from the seeded cluster certificate. The bootstrap Caddyfile
# Caddy starts with answers 503 under Caddy's internal CA, which the runner
# does not trust, so only the activated edge passes.
edge_public_answering() {
  local code
  code=$(stack_compose exec -T stack-runner curl -s -o /dev/null -w '%{http_code}' -m 5 "https://$1/view/") || return 1
  case "$code" in 000 | 502 | 503 | 504) return 1 ;; esac
}
for domain in edge-node-1.demo-media.frameworks.network edge-node-b.demo-media-us.frameworks.network; do
  wait_for 120 "$domain serving the production Caddyfile over HTTPS" edge_public_answering "$domain"
done

# Foghorn fans out only to gateway instances whose healthy verdict is younger
# than Quartermaster's freshness bound (300 seconds unless configured).
gateways_healthy() {
  local stale
  stale=$(stack_compose exec -T quartermaster printenv NAVIGATOR_DNS_HEALTH_STALE_SECONDS 2>/dev/null) || stale=''
  case "$stale" in '' | *[!0-9]*) stale=300 ;; esac
  [ "$(psql_db quartermaster -Atc "SELECT count(*) FROM quartermaster.service_instances WHERE instance_id IN ('stack-livepeer-gateway-a','stack-livepeer-gateway-b') AND health_status = 'healthy' AND last_health_check > NOW() - INTERVAL '$stale seconds'")" = 2 ]
}
wait_for 180 "both Livepeer gateways healthy in Quartermaster" gateways_healthy

# Peer cells learn each other's Foghorn addresses from Quartermaster, which
# names only healthy Foghorns.
foghorns_healthy() {
  [ "$(psql_db quartermaster -Atc "SELECT count(DISTINCT si.advertise_host) FROM quartermaster.service_instances si JOIN quartermaster.services svc ON svc.service_id = si.service_id WHERE svc.type = 'foghorn' AND si.protocol = 'grpc' AND si.status = 'running' AND si.health_status = 'healthy' AND si.advertise_host IN ('foghorn', 'foghorn-2', 'foghorn-b', 'foghorn-b-2')")" = 4 ]
}
wait_for 120 "all four Foghorns healthy in Quartermaster" foghorns_healthy

stack_compose ps --status running --services | sort -u >"$STACK_STATE_DIR/ready-services"
date -u +%Y-%m-%dT%H:%M:%SZ >"$STACK_STATE_DIR/ready"
log "slot $STACK_SLOT ready (project $COMPOSE_PROJECT_NAME)"
