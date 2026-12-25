#!/usr/bin/env bash
# Run the stack scenarios against a deployed cluster: STACK_TARGET=staging make
# verify-stack. `frameworks cluster stack-target` describes the cluster from the
# gitops manifest (endpoints, edges, service journals, database access); the run
# logs in as the platform operator, mints a short-lived API token for its own
# test streams, and revokes it on exit. Scenarios declared "# tenant: qa" or
# "# tenant: test" run as that declared tenant instead (test-tenant.sh).
#
# The scenarios declared "staging: safe" run first. Those declared "staging:
# disruptive" follow, one at a time, and only on the staging cluster itself
# (staging_guard.py): run-disruptive.sh puts back what each one broke and
# checks the cluster's health before the next. Unsafe ones never run
# (scenarios/list.sh). This runner never provisions or tears anything down.
#
#   STACK_DISRUPTIVE=0     run only the safe scenarios
#   STACK_TARGET_CLUSTER   gitops cluster to verify (default staging)
#   FRAMEWORKS_GITOPS_DIR  gitops checkout (default: ../gitops beside the repo)
#   STACK_CLI_CONTEXT      CLI context of that cluster (default staging)
#   STACK_ENDPOINTS_FILE   optional overrides sourced after the derived target
#   STACK_RELEASE_VERSION optional release selector for the artifact comparison
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
cd "$repo" || exit 1
export STACK_TARGET=staging STACK_REPO="$repo"
export STACK_ADAPTER_FILE=${STACK_ADAPTER_FILE:-$here/staging-adapter.sh}
cluster=${STACK_TARGET_CLUSTER:-staging}
gitops=${FRAMEWORKS_GITOPS_DIR:-$repo/../gitops}
export STACK_CLI_CONTEXT=${STACK_CLI_CONTEXT:-staging}
if [ ! -d "$gitops/clusters/$cluster" ]; then
  echo "BLOCKED: no gitops cluster $cluster under $gitops (set FRAMEWORKS_GITOPS_DIR)" >&2
  exit 2
fi

if [ -z "${STACK_STATE_DIR:-}" ]; then
  STACK_STATE_DIR="$repo/.stack/$cluster-$(date -u +%Y%m%dT%H%M%SZ)-$$"
fi
mkdir -p "$STACK_STATE_DIR" || exit 1
chmod 700 "$STACK_STATE_DIR"
export STACK_STATE_DIR
printf '%s evidence: %s\n' "$cluster" "$STACK_STATE_DIR"
# shellcheck source=scripts/stack/run-credentials.sh
. "$here/run-credentials.sh"
# Until cleanup_run takes over, any exit (a BLOCKED login included) still
# removes the credentials written so far.
trap 'purge_run_credentials "$STACK_STATE_DIR"' EXIT

# An interrupt still runs the exit cleanup. run-disruptive.sh is not a
# foreground child, so it is told, and restores before this shell leaves.
disruptive_pid=''
interrupt() {
  trap '' INT TERM HUP
  [ -n "$disruptive_pid" ] && kill -TERM "$disruptive_pid" 2>/dev/null && wait "$disruptive_pid"
  exit "$1"
}
trap 'interrupt 130' INT
trap 'interrupt 143' TERM HUP

# Selection first: an unsafe scenario named for staging, and a disruptive one
# for any other cluster, is refused before anything touches the cluster.
scenarios=() disruptive=0
selection=$(STACK_SCENARIOS="${STACK_SCENARIOS:-default}" bash "$here/scenarios/list.sh") || exit 1
while IFS= read -r path; do
  [ -n "$path" ] && scenarios+=("$path")
  [ -n "$path" ] && grep -q '^# staging: disruptive, ' "$path" && disruptive=$((disruptive + 1))
done <<<"$selection"
[ "${#scenarios[@]}" -gt 0 ] || { echo 'no scenarios selected' >&2; exit 1; }
if [ "$disruptive" -gt 0 ] && ! python3 "$here/staging_guard.py" manifest "$gitops/clusters/$cluster/cluster.yaml"; then
  echo "BLOCKED: $disruptive selected scenarios are disruptive and run only on the staging cluster (STACK_DISRUPTIVE=0 leaves them out)" >&2
  exit 2
fi

make build-bin-cli >"$STACK_STATE_DIR/build-cli.log" 2>&1 || { echo "CLI build failed: $STACK_STATE_DIR/build-cli.log" >&2; exit 1; }
# shellcheck source=scripts/stack/staging-cli.sh
. "$here/staging-cli.sh"
pin_staging_cli "$repo/bin/cli" || { echo "Cannot pin staging CLI" >&2; exit 1; }
readonly STACK_VERIFY_CLI
trap 'release_staging_cli; purge_run_credentials "$STACK_STATE_DIR"' EXIT
target="$STACK_STATE_DIR/target"
if ! "$STACK_VERIFY_CLI" --context "$STACK_CLI_CONTEXT" cluster stack-target --gitops-dir "$gitops" --cluster "$cluster" \
  --out-dir "$target" >"$STACK_STATE_DIR/stack-target.log" 2>&1; then
  echo "BLOCKED: cluster stack-target failed: $STACK_STATE_DIR/stack-target.log" >&2
  exit 2
fi
set -a
# shellcheck source=/dev/null
. "$target/target.env"
if [ -n "${STACK_ENDPOINTS_FILE:-}" ]; then
  # shellcheck source=/dev/null
  . "$STACK_ENDPOINTS_FILE"
fi
set +a
# shellcheck source=/dev/null
. "$target/operator.env"
rm -f "$target/operator.env"
# Scenarios that sign in (session_token) use the operator's login; object
# listings (s3-prefix-empty.py) use cell A's store keys.
export STACK_DEMO_EMAIL=$STACK_OPERATOR_EMAIL STACK_DEMO_PASSWORD=$STACK_OPERATOR_PASSWORD
unset STACK_OPERATOR_PASSWORD
# The same check again over what the run will really use: the described target,
# whatever STACK_ENDPOINTS_FILE changed in it, and the CLI context.
export STACK_CLI_CONTEXT_FILE="$target/cli-context.json"
"$STACK_VERIFY_CLI" --context "$STACK_CLI_CONTEXT" --output json context show "$STACK_CLI_CONTEXT" >"$STACK_CLI_CONTEXT_FILE" 2>/dev/null
if [ "$disruptive" -gt 0 ] && ! python3 "$here/staging_guard.py" target; then
  echo 'BLOCKED: the run would act on something other than the staging cluster, so its disruptive scenarios are refused' >&2
  exit 2
fi
[ -n "${STACK_S3_ACCESS_KEY:-}" ] && export STACK_S3_ACCESS_KEY STACK_S3_SECRET_KEY
# lib.sh fills in the compose stack's receiver; only an explicit one counts here.
receiver_override=${WEBHOOK_RECEIVER_URL:-}
# shellcheck source=scripts/stack/lib.sh
. "$here/lib.sh"
if ! stack_services >/dev/null; then
  echo 'BLOCKED: the stack-target service map is empty' >&2
  exit 2
fi
if [ "${STACK_MAIL_MODE:-mailpit}" = imap ]; then
  for required in STACK_TEST_EMAIL_BASE STACK_MAIL_IMAP_HOST STACK_MAIL_IMAP_USER STACK_MAIL_IMAP_PASSWORD STACK_SMTP_PORT; do
    if [ -z "${!required:-}" ]; then
      echo "BLOCKED: staging IMAP verification needs $required" >&2
      exit 2
    fi
  done
fi
# Without a mailbox, a default selection leaves out what reads sign-up mail;
# the summary names it. It also counts the scenarios that never run on staging.
mailbox=1 skipped=() left_out=''
[ "${STACK_MAIL_MODE:-mailpit}" = imap ] || mailbox=0
selection=$(STACK_HAS_MAILBOX=$mailbox STACK_SCENARIOS="${STACK_SCENARIOS:-default}" bash "$here/scenarios/list.sh" 2>"$STACK_STATE_DIR/skipped.log") || exit 1
while IFS= read -r line; do
  case "$line" in 'skipped on staging: '*) skipped+=("${line#skipped on staging: }") ;; 'left out on staging: '*) left_out=${line#left out on staging: } ;; esac
done <"$STACK_STATE_DIR/skipped.log"
scenarios=()
while IFS= read -r path; do
  [ -n "$path" ] && scenarios+=("$path")
done <<<"$selection"
[ "${#scenarios[@]}" -gt 0 ] || { echo 'no scenarios left to run: they need a mailbox (STACK_MAIL_MODE=imap)' >&2; exit 2; }

# The run's own API token: the operator's tenant, revoked when the run ends.
login=$(mktemp "$STACK_STATE_DIR/login.XXXXXX")
jar="$STACK_STATE_DIR/operator.jar"
# operator_login [body file]: a new operator session in $jar; prints its HTTP status.
operator_login() {
  curl -s -m 30 -c "$jar" -o "${1:-/dev/null}" -w '%{http_code}' "$BRIDGE_URL/auth/login" -H 'Content-Type: application/json' \
    --data "$(jq -cn --arg e "$STACK_DEMO_EMAIL" --arg p "$STACK_DEMO_PASSWORD" --argjson b "$(bot_fields)" '{email:$e, password:$p} + $b')"
}
# operator_session_jwt: a live operator access token. Scenario 37 signs out
# every session of the operator account, so a refused refresh signs in again.
operator_session_jwt() {
  refresh_session_token "$jar" 2>/dev/null && return 0
  [ "$(operator_login)" = 200 ] || return 1
  awk '$6 == "access_token" { print $7 }' "$jar" | tail -1
}
code=$(operator_login "$login")
STACK_TENANT_ID=$(jq -r '.user.tenant_id // empty' "$login" 2>/dev/null)
rm -f "$login"
operator_jwt=$(awk '$6 == "access_token" { print $7 }' "$jar" | tail -1)
if [ "$code" != 200 ] || [ -z "$STACK_TENANT_ID" ] || [ -z "$operator_jwt" ]; then
  echo "BLOCKED: operator login to $BRIDGE_URL failed (HTTP $code)" >&2
  exit 2
fi
token_id=""
receiver_ssh=()
receiver_dir=""
sdk_venv="$STACK_STATE_DIR/sdk-venv"
# shellcheck source=scripts/stack/test-tenant.sh
. "$here/test-tenant.sh"
keepalive_pid=""
cleanup_run() {
  local jwt code endpoint
  [ -n "$keepalive_pid" ] && kill "$keepalive_pid" 2>/dev/null
  rm -rf "$sdk_venv"
  test_tenant_cleanup
  qa_tenant_cleanup
  # After the sweep: what the scenarios created, while the run's token still works.
  if [ -n "$token_id" ]; then
    cleanup_run_objects "$STACK_API_TOKEN" | tee "$STACK_STATE_DIR/cleanup.log"
  fi
  endpoint=$(awk '{print $1}' "$STACK_STATE_DIR/webhook-endpoint" 2>/dev/null)
  if [ -n "$endpoint" ]; then
    jwt=$(operator_session_jwt) || jwt=$operator_jwt
    gql 'mutation($id:ID!){deleteWebhookEndpoint(id:$id){__typename}}' "$(jq -cn --arg id "$endpoint" '{id:$id}')" "$jwt" >/dev/null
    echo "run webhook endpoint $endpoint deleted"
  fi
  if [ -n "$receiver_dir" ]; then
    "${receiver_ssh[@]}" "kill \$(cat $receiver_dir/pid) 2>/dev/null; rm -rf $receiver_dir" </dev/null
  fi
  if [ -n "$token_id" ]; then
    jwt=$(operator_session_jwt) || jwt=$operator_jwt
    gql 'mutation($id:ID!){revokeDeveloperToken(id:$id){__typename}}' "$(jq -cn --arg id "$token_id" '{id:$id}')" "$jwt" >/dev/null
    code=$(curl -s -m 15 -o /dev/null -w '%{http_code}' "$BRIDGE_GRAPHQL_URL" -H "Authorization: Bearer $STACK_API_TOKEN" \
      -H 'Content-Type: application/json' --data '{"query":"{streamsConnection(page:{first:1}){totalCount}}"}')
    if [ "$code" = 401 ]; then
      echo "run API token $token_id revoked (HTTP 401 after revocation)"
    else
      echo "WARN: run API token $token_id still answers HTTP $code after revocation" >&2
    fi
  fi
  rm -f "$jar"
  purge_run_credentials "$STACK_STATE_DIR"
}
trap 'cleanup_run; release_staging_cli' EXIT

# A run killed before its exit cleanup leaves its tokens, webhook endpoints and
# objects behind; this run recovers them. A stack token of any of the run's
# tenants used in the last 15 minutes belongs to a run still in progress, which
# this one must not disturb.
export RUN_TOKEN_BUSY_SECONDS=900
mint_run_token "$operator_jwt" "stack-$cluster-" operator
case $? in
  0) ;;
  3)
    echo "BLOCKED: another $cluster run is in progress: $RUN_TOKEN_ERROR" >&2
    exit 2
    ;;
  *)
    echo "BLOCKED: $RUN_TOKEN_ERROR" >&2
    exit 2
    ;;
esac
token_id=$RUN_TOKEN_ID STACK_API_TOKEN=$RUN_TOKEN_VALUE
# No other run is in progress, so earlier runs' evidence directories hold only
# what a killed run could not remove.
for stale_dir in "$repo/.stack/$cluster"-*/; do
  [ "${stale_dir%/}" = "$STACK_STATE_DIR" ] || purge_run_credentials "$stale_dir"
done
export STACK_TENANT_ID STACK_API_TOKEN
echo "run API token $token_id for tenant $STACK_TENANT_ID"
# Scenario objects a killed run left (its ledger died with it, so by name).
cleanup_run_objects "$STACK_API_TOKEN" | sed 's/^cleanup:/recovering a killed run:/'
# Scenarios declared "tenant: test" run as the wallet test tenant, those
# declared "tenant: qa" as the QA customer.
for path in "${scenarios[@]}"; do
  if scenario_needs_test_tenant "$path"; then
    test_tenant_login "$gitops/secrets/$cluster.env" "$gitops/clusters/$cluster/bootstrap.yaml" "$cluster"
    case $? in
      0) ;;
      3)
        echo "BLOCKED: another $cluster run is in progress: $TEST_BLOCKED_REASON" >&2
        exit 2
        ;;
      *) echo "WARN: $TEST_BLOCKED_REASON; test tenant scenarios will report BLOCKED" >&2 ;;
    esac
    break
  fi
done
for path in "${scenarios[@]}"; do
  if scenario_needs_qa_tenant "$path"; then
    qa_tenant_login "$gitops/secrets/$cluster.env" "$gitops/clusters/$cluster/bootstrap.yaml" "$cluster"
    case $? in
      0) ;;
      3)
        echo "BLOCKED: another $cluster run is in progress: $QA_BLOCKED_REASON" >&2
        exit 2
        ;;
      *) echo "WARN: $QA_BLOCKED_REASON; QA tenant scenarios will report BLOCKED" >&2 ;;
    esac
    break
  fi
done
# Scenarios use one tenant's token at a time; the others stay in use too, so a
# second run finds every token of this one busy.
keepalive_pid=$(keep_run_tokens_in_use $$ "$STACK_API_TOKEN" "$QA_API_TOKEN" "$TEST_API_TOKEN")

# Webhook deliveries need a receiver the cluster can reach and this runner can
# read: the development host (scripts/remote-dev.sh's inventory) serves
# webhook-receiver.py for the run. Without it the webhook checks fail.
dev_inventory="$gitops/development/hosts.enc.yaml"
receiver_ready=$receiver_override
if [ -z "$receiver_override" ] && [ -f "$dev_inventory" ]; then
  dev_host=${REMOTE_DEV_HOST:-$(sops --decrypt --extract '["hosts"]["remotedev"]["address"]' "$dev_inventory" 2>/dev/null)}
  dev_port=${REMOTE_DEV_PORT:-$(sops --decrypt --extract '["hosts"]["remotedev"]["port"]' "$dev_inventory" 2>/dev/null)}
  if [ -n "$dev_host" ]; then
    receiver_ssh=(ssh -o BatchMode=yes -o ConnectTimeout=10 -p "${dev_port:-22}" "${REMOTE_DEV_USER:-$(id -un)}@$dev_host")
    receiver_dir="/tmp/fw-stack-receiver-$cluster-$$"
    for _ in 1 2 3 4 5; do
      receiver_port=$((20000 + RANDOM % 10000))
      "${receiver_ssh[@]}" "mkdir -p $receiver_dir && cat >$receiver_dir/receiver.py && cd $receiver_dir &&
        (RECEIVER_DATA=$receiver_dir RECEIVER_PORT=$receiver_port nohup python3 receiver.py >receiver.log 2>&1 & echo \$! >pid)" \
        <"$here/webhook-receiver.py" || break
      up=0
      for _ in 1 2 3 4 5; do
        curl -fs -m 3 -o /dev/null "http://$dev_host:$receiver_port/requests" && { up=1; break; }
        sleep 1
      done
      if [ "$up" = 1 ]; then
        export WEBHOOK_RECEIVER_URL="http://$dev_host:$receiver_port" WEBHOOK_TARGET_URL="http://$dev_host:$receiver_port/hooks"
        echo "webhook receiver for the run: $WEBHOOK_RECEIVER_URL"
        receiver_ready=$WEBHOOK_RECEIVER_URL
        break
      fi
      "${receiver_ssh[@]}" "kill \$(cat $receiver_dir/pid) 2>/dev/null" </dev/null
    done
  fi
fi
[ -n "$receiver_ready" ] || echo 'WARN: no webhook receiver for the run; webhook checks will fail' >&2

repeat=${STACK_REPEAT:-1}
case "$repeat" in
  '' | *[!0-9]*) echo 'STACK_REPEAT must be an integer from 1 to 100' >&2; exit 1 ;;
esac
if [ "$repeat" -lt 1 ] || [ "$repeat" -gt 100 ]; then
  echo 'STACK_REPEAT must be an integer from 1 to 100' >&2
  exit 1
fi

# Scenario 07's SDK smokes and 37's WebSocket probes run here, not in
# stack-runner: the TS smoke needs npm_api's dist, and the Python smoke and the
# probes a venv with the Python SDK's dependencies (websockets among them).
if printf '%s\n' "${scenarios[@]}" | grep -qE '/(07|37)-'; then
  # shellcheck source=scripts/stack/sdk-prereqs.sh
  . "$here/sdk-prereqs.sh"
  if printf '%s\n' "${scenarios[@]}" | grep -q '/07-'; then
    build_npm_api_dist "$repo"
  fi
  if sdk_bin=$(python_sdk_venv "$repo" "$sdk_venv"); then
    export PATH="$sdk_bin:$PATH"
  else
    echo 'WARN: the Python SDK venv could not be built; the Python SDK smoke and the WebSocket probes will report BLOCKED' >&2
  fi
fi

# Scenario 129 opens the deployed web apps in this machine's Chromium.
if printf '%s\n' "${scenarios[@]}" | grep -q '/129-'; then
  # shellcheck source=scripts/stack/sdk-prereqs.sh
  . "$here/sdk-prereqs.sh"
  install_stack_browser_deps "$repo" && install_stack_chromium "$repo" ||
    echo 'WARN: the stack browser could not be installed; the web app checks will fail' >&2
fi

capture_deployment_evidence() {
  local point=$1 service_pid edge_pid resource_pid service_rc edge_rc resource_rc
  local -a cli=("$STACK_VERIFY_CLI" --context "$STACK_CLI_CONTEXT" --gitops-dir "$gitops" --cluster "$cluster")
  local -a status_args=(cluster status --evidence)
  [ -z "${STACK_RELEASE_VERSION:-}" ] || status_args+=(--version "$STACK_RELEASE_VERSION")
  "${cli[@]}" "${status_args[@]}" \
    >"$STACK_STATE_DIR/services-$point.json" 2>"$STACK_STATE_DIR/services-$point.log" &
  service_pid=$!
  "${cli[@]}" cluster edges rollout status --evidence \
    >"$STACK_STATE_DIR/edges-$point.json" 2>"$STACK_STATE_DIR/edges-$point.log" &
  edge_pid=$!
  "${cli[@]}" cluster diagnose resources >"$STACK_STATE_DIR/resources-$point.log" 2>&1 &
  resource_pid=$!
  wait "$service_pid"
  service_rc=$?
  wait "$edge_pid"
  edge_rc=$?
  wait "$resource_pid"
  resource_rc=$?
  printf '{"services_exit":%d,"edges_exit":%d,"resources_exit":%d}\n' "$service_rc" "$edge_rc" "$resource_rc" >"$STACK_STATE_DIR/evidence-$point.json"
  if [ "$resource_rc" -ne 0 ]; then
    printf 'WARN: cluster diagnose resources exited %d. See %s/resources-%s.log\n' "$resource_rc" "$STACK_STATE_DIR" "$point" >&2
    awk '/^Host: / { host=$2 } /\[FAIL\]/ { print host, $0 }' "$STACK_STATE_DIR/resources-$point.log" >&2
  fi
  if [ "$service_rc" -ne 0 ] || [ "$edge_rc" -ne 0 ]; then
    printf 'WARN: %s deployment evidence is incomplete (services %d, edges %d). See %s\n' \
      "$point" "$service_rc" "$edge_rc" "$STACK_STATE_DIR" >&2
  fi
}

capture_deployment_evidence before
# Scenarios against a deployment that is still rolling out test the rollout,
# not a release: their 503s and restarts would read as product failures.
if ! in_flight=$(python3 "$here/deployment_evidence.py" settled --point before "$STACK_STATE_DIR"); then
  printf 'BLOCKED: the %s deployment is not settled; rerun once the rollout has finished:\n%s\n' "$cluster" "$in_flight" >&2
  exit 2
fi
# A database that refuses writes fails scenarios at random.
# shellcheck source=scripts/stack/staging-disk.sh
. "$here/staging-disk.sh"
if ! short=$(staging_disk_check); then
  printf 'BLOCKED: the %s database is short of disk space:\n%s\n' "$cluster" "$short" >&2
  exit 2
fi
run_since="$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)"
sweep_since=$(date +%s)
sweep_windows="$STACK_STATE_DIR/sweep-scenarios.tsv"
: >"$sweep_windows"
failed=0 blocked=0 summary=()
for name in ${skipped[@]+"${skipped[@]}"}; do summary+=("SKIPPED  $name"); done
[ -z "$left_out" ] || summary+=("LEFT OUT  $left_out")
# schedule.py runs the "concurrency: parallel" scenarios on $workers workers,
# then the exclusive ones alone; run-one.sh runs each as its declared tenant.
# The workers share the cluster's QA customer and test tenant (and their
# ledgers and webhook endpoints), and its API rate limit: gql waits out a 429.
workers=${STACK_WORKERS:-3}
case "$workers" in
  1 | 2 | 3 | 4) ;;
  *) echo 'STACK_WORKERS must be 1 to 4' >&2; exit 1 ;;
esac
export STACK_RUN_SINCE=$sweep_since
export QA_TENANT_ID QA_API_TOKEN QA_TOKEN_ID QA_EMAIL QA_PASSWORD QA_BLOCKED_REASON
export TEST_TENANT_ID TEST_API_TOKEN TEST_TOKEN_ID TEST_BLOCKED_REASON
results="$STACK_STATE_DIR/scenario-results.tsv"
jobs="$STACK_STATE_DIR/scenario-jobs.tsv"
disruptive_jobs="$STACK_STATE_DIR/disruptive-jobs.tsv"
: >"$results"
: >"$jobs"
: >"$disruptive_jobs"
for path in "${scenarios[@]}"; do
  name="$(basename "$path" .sh)"
  to=$jobs
  grep -q '^# staging: disruptive, ' "$path" && to=$disruptive_jobs
  for iteration in $(seq 1 "$repeat"); do
    printf '%s (%s/%s)\t%s\n' "$name" "$iteration" "$repeat" "$path" >>"$to"
  done
done
python3 "$here/schedule.py" --jobs "$jobs" --workers "$workers" --durations "$repo/.stack/$cluster-scenario-durations.tsv" \
  --phases "$STACK_STATE_DIR/scenario-phases.tsv" --logs "$STACK_STATE_DIR/scenario-logs" -- bash "$here/run-one.sh"
# The safe scenarios' window is judged before the first fault: no service may
# log an error in it.
printf '\n==== logcheck ====\n'
if bash "$here/logcheck.sh" "$run_since"; then
  summary+=("PASS     logcheck")
else
  summary+=("FAIL     logcheck"); failed=1
fi
if [ -s "$disruptive_jobs" ]; then
  printf '\n==== disruptive scenarios, one at a time ====\n'
  disruptive_since="$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)"
  bash "$here/run-disruptive.sh" "$disruptive_jobs" &
  disruptive_pid=$!
  wait "$disruptive_pid"
  rc=$?
  disruptive_pid=''
  case "$rc" in
    0) summary+=("PASS     every service, edge, firewall and release target is back") ;;
    2) summary+=("BLOCKED  disruptive scenarios: refused, or the cluster was unhealthy before them"); blocked=1 ;;
    *) summary+=("FAIL     the run stopped with the cluster broken: $STACK_STATE_DIR/disruptive-stopped"); failed=1 ;;
  esac
  printf '\n==== logcheck (disruptive scenarios) ====\n'
  if STACK_LOGCHECK_FAULTS=1 bash "$here/logcheck.sh" "$disruptive_since"; then
    summary+=("PASS     logcheck of the disruptive scenarios")
  else
    summary+=("FAIL     logcheck of the disruptive scenarios"); failed=1
  fi
fi
while IFS=$'\t' read -r label _; do
  row=$(awk -F'\t' -v l="$label" '$1 == l { print $3 "\t" $4 }' "$results" | tail -1)
  rc=${row%%$'\t'*} logs=${row##*$'\t'}
  case "$rc" in
    0) summary+=("PASS     $label") ;;
    2) summary+=("BLOCKED  $label"); blocked=1 ;;
    '')
      if grep -qF "$label"$'\t' "$disruptive_jobs"; then
        summary+=("BLOCKED  $label (not run)"); blocked=1
      else
        summary+=("FAIL     $label (no result)"); failed=1
      fi
      continue
      ;;
    *) summary+=("FAIL     $label (exit $rc)"); failed=1 ;;
  esac
  if [ "$logs" = 1 ]; then
    summary+=("PASS     $label logs")
  else
    summary+=("FAIL     $label logs"); failed=1
  fi
done < <(cat "$jobs" "$disruptive_jobs")
# The same sweep as the stack's, read-only: API, ClickHouse and Postgres reads,
# and the operator CLI's cluster doctor for host health.
if [ "${STACK_SWEEP:-1}" != 0 ]; then
  printf '\n==== sweep ====\n'
  sweep_started=$(date +%s)
  bash "$here/sweep.sh" "$sweep_since" "$sweep_windows"
  rc=$?
  label="sweep ($(($(date +%s) - sweep_started))s)"
  case "$rc" in
    0) summary+=("PASS     $label") ;;
    2) summary+=("BLOCKED  $label"); blocked=1 ;;
    *) summary+=("FAIL     $label"); failed=1 ;;
  esac
  if [ -n "$TEST_API_TOKEN" ] && [ -s "$(test_tenant_dir)/sweep-ledger.jsonl" ]; then
    printf '\n==== sweep (test tenant) ====\n'
    sweep_started=$(date +%s)
    test_tenant_sweep "$sweep_since" "$sweep_windows"
    rc=$?
    label="sweep test tenant ($(($(date +%s) - sweep_started))s)"
    case "$rc" in
      0) summary+=("PASS     $label") ;;
      2) summary+=("BLOCKED  $label"); blocked=1 ;;
      *) summary+=("FAIL     $label"); failed=1 ;;
    esac
  fi
  if [ -n "$QA_API_TOKEN" ]; then
    printf '\n==== sweep (QA tenant) ====\n'
    sweep_started=$(date +%s)
    qa_tenant_sweep "$sweep_since" "$sweep_windows" "$gitops/clusters/$cluster/bootstrap.yaml"
    rc=$?
    label="sweep QA tenant ($(($(date +%s) - sweep_started))s)"
    case "$rc" in
      0) summary+=("PASS     $label") ;;
      2) summary+=("BLOCKED  $label"); blocked=1 ;;
      *) summary+=("FAIL     $label"); failed=1 ;;
    esac
  fi
fi
capture_deployment_evidence after
if ! changed=$(python3 "$here/deployment_evidence.py" unchanged "$STACK_STATE_DIR"); then
  printf '\nThe %s deployment changed during the run, so its results are not evidence for either release:\n%s\n' "$cluster" "$changed" >&2
  summary+=("FAIL     deployment unchanged during the run"); failed=1
fi
printf '\n==== staging summary ====\n'
printf '%s\n' "${summary[@]}" | tee "$STACK_STATE_DIR/scenario-results.txt"
[ ! -s "$STACK_STATE_DIR/disruptive-stopped" ] || cat "$STACK_STATE_DIR/disruptive-stopped" >&2
[ "$failed" -ne 0 ] && exit 1
[ "$blocked" -ne 0 ] && exit 2
exit 0
