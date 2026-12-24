#!/usr/bin/env bash
# Unit checks for scripts/stack/test-tenant.sh, wallet-login.sh and the session
# path they give lib.sh, with stub scenarios, a stub signer and a stubbed curl,
# so they need no deployment: a scenario declared "tenant: test" runs as the
# wallet test tenant in its own state directory, every other scenario as the
# run's tenant, and a test tenant session a sign-out ended is signed in again
# with the wallet instead of a password. On the compose stack a scenario
# declared "tenant: qa" runs as the fixture's stack-qa customer
# (stack-qa-tenant.sh), never as the demo tenant.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-test-tenant-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

cat >"$work/test.sh" <<'EOF'
#!/usr/bin/env bash
# staging: safe
# tenant: test
printf '%s|%s|%s|%s\n' "$STACK_TENANT_ID" "$STACK_API_TOKEN" "${STACK_SESSION_JAR:-}" "$STACK_STATE_DIR"
EOF
cat >"$work/qa.sh" <<'EOF'
#!/usr/bin/env bash
# staging: safe
# tenant: qa
printf '%s|%s|%s|%s|%s\n' "$STACK_TENANT_ID" "$STACK_API_TOKEN" "$STACK_DEMO_EMAIL" "$STACK_DEMO_PASSWORD" "$STACK_STATE_DIR"
EOF
cat >"$work/plain.sh" <<'EOF'
#!/usr/bin/env bash
# staging: safe
printf '%s|%s|%s|%s\n' "$STACK_TENANT_ID" "$STACK_API_TOKEN" "${STACK_SESSION_JAR:-}" "$STACK_STATE_DIR"
EOF

run_as() { # run_as <scenario> [test token] [qa token]: the tenant, token, session jar and state dir it ran with
  (
    export STACK_STATE_DIR="$work/state" STACK_TENANT_ID=operator-tenant STACK_API_TOKEN=operator-token \
      STACK_TARGET=${RUN_TARGET:-staging}
    mkdir -p "$STACK_STATE_DIR"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    TEST_TENANT_ID=test-tenant TEST_API_TOKEN=${2-test-token}
    TEST_BLOCKED_REASON='no STACK_TEST_TENANT_WALLET_KEY in secrets/staging.env'
    QA_TENANT_ID=qa-tenant QA_API_TOKEN=${3-qa-token} QA_EMAIL=qa@example.test QA_PASSWORD=qa-password
    QA_BLOCKED_REASON='no QA_ACCOUNT_PASSWORD in secrets/staging.env'
    run_scenario_as_its_tenant "$work/$1"
  )
}
test_runs_as_test_tenant() {
  [ "$(run_as test.sh)" = "test-tenant|test-token|$work/state/test-tenant/session.jar|$work/state/test-tenant" ]
}
expect "a scenario declared tenant: test runs as the test tenant in its own state directory" test_runs_as_test_tenant
plain_runs_as_run_tenant() { [ "$(run_as plain.sh)" = "operator-tenant|operator-token||$work/state" ]; }
expect "any other scenario runs as the run's tenant" plain_runs_as_run_tenant
unavailable_blocks() {
  local out rc
  out=$(run_as test.sh '')
  rc=$?
  [ "$rc" = 2 ] && [[ "$out" == BLOCKED*"no STACK_TEST_TENANT_WALLET_KEY"* ]]
}
expect "without the test tenant its scenarios are BLOCKED, never run as the run's tenant" unavailable_blocks
test_runs_as_qa_tenant() {
  [ "$(run_as qa.sh)" = "qa-tenant|qa-token|qa@example.test|qa-password|$work/state/qa-tenant" ]
}
expect "a scenario declared tenant: qa runs as the QA customer with its login, in its own state directory" test_runs_as_qa_tenant
qa_unavailable_blocks() {
  local out rc
  out=$(run_as qa.sh test-token '')
  rc=$?
  [ "$rc" = 2 ] && [[ "$out" == BLOCKED*"no QA_ACCOUNT_PASSWORD"* ]]
}
expect "without the QA tenant its scenarios are BLOCKED, never run as the run's tenant" qa_unavailable_blocks
stack_test_runs_as_run_tenant() {
  [ "$(RUN_TARGET=stack run_as test.sh '')" = "operator-tenant|operator-token||$work/state" ]
}
expect "on the compose stack, which declares no test tenant, a tenant: test scenario runs as the run's tenant" stack_test_runs_as_run_tenant
stack_qa_runs_as_qa_tenant() {
  [ "$(RUN_TARGET=stack run_as qa.sh)" = "qa-tenant|qa-token|qa@example.test|qa-password|$work/state/qa-tenant" ]
}
expect "on the compose stack a tenant: qa scenario runs as the QA customer too" stack_qa_runs_as_qa_tenant
not() { ! "$@"; }
staging_scenarios_declare_a_tenant() {
  local f missing=''
  for f in "$here"/scenarios/[0-9][0-9]-*.sh "$here"/scenarios/[0-9][0-9][0-9]-*.sh; do
    [ -e "$f" ] || continue
    grep -Eq '^# staging: (safe$|disruptive)' "$f" || continue
    grep -Eqx '# tenant: (qa|test|run)' "$f" || missing+=" $(basename "$f")"
  done
  [ -z "$missing" ] || { echo "scenarios that run on staging without a declared tenant:$missing" >&2; return 1; }
}
expect "every scenario that runs on staging declares the tenant it runs as" staging_scenarios_declare_a_tenant
expect "no staging scenario plays back publicly as the run's own, unverified tenant" python3 "$here/playback_accounts.py" "$here"
mkdir -p "$work/playback/scenarios"
printf '%s\n' 'ask() {' '  curl "$1/play/$2/hls"' '}' 'length_of() { ask "$1" "$2"; }' 'other() { :; }' >"$work/playback/lib.sh"
playback_fixture() { # playback_fixture <tenant> <line>: whether a scenario with that tenant and line is accepted
  printf '%s\n' '# staging: disruptive, fixture' "# tenant: $1" "$2" >"$work/playback/scenarios/01-fixture.sh"
  python3 "$here/playback_accounts.py" "$work/playback" >/dev/null
}
expect "a playback check behind two helpers is found" not playback_fixture run 'check "length" length_of a b'
expect "the QA customer may play back" playback_fixture qa 'length_of a b'
expect "a scenario without playback keeps the run's tenant" playback_fixture run 'other # length_of'
expect "a scenario that signs up its own tenant is left out" playback_fixture run $'STACK_TENANT_ID=$(new)\nlength_of a b'

# The QA declaration is read from the gitops overlay's accounts and
# customer_billing rows for frameworks-qa, not from any other tenant's rows.
cat >"$work/bootstrap.yaml" <<'EOF'
quartermaster:
  tenants:
    - alias: frameworks-qa
      name: FrameWorks QA
    - alias: frameworks-stack-test
      name: FrameWorks Stack Test

accounts:
  - kind: system_operator
    tenant:
      ref: quartermaster.system_tenant
    users:
      - email: staging@example.test
        role: owner
  - kind: customer
    tenant:
      ref: quartermaster.tenants[frameworks-qa]
    users:
      - email: qa@example.test
        role: owner
  - kind: customer
    tenant:
      ref: quartermaster.tenants[frameworks-stack-test]
    users:
      - email: stack-test@example.test
        role: owner
        wallet: "0x00000000000000000000000000000000000AbC01"

purser:
  customer_billing:
    - tenant:
        ref: quartermaster.system_tenant
      model: postpaid
      tier: free
    - tenant:
        ref: quartermaster.tenants[frameworks-qa]
      model: postpaid
      tier: enterprise
      operator_grant:
        base_fee: "0"
        waive_usage: true
        reason: Internal QA account
    - tenant:
        ref: quartermaster.tenants[frameworks-stack-test]
      model: postpaid
      tier: developer
      operator_grant:
        base_fee: "5"
        reason: Stack test tenant
EOF
declared() { # declared <bootstrap.yaml>: qa_tenant_declaration's output for it
  (
    export STACK_STATE_DIR="$work/decl" STACK_REPO="$here/../.."
    mkdir -p "$STACK_STATE_DIR"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    qa_tenant_declaration "$1"
  )
}
declaration_read() { [ "$(declared "$work/bootstrap.yaml")" = $'qa@example.test\tenterprise\t0\ttrue\t' ]; }
expect "the QA tenant's email, tier and grant come from its own gitops rows" declaration_read
# The same declaration in another YAML layout (flow style, other indentation)
# reads the same, and a field the CLI loader rejects fails the read.
cat >"$work/bootstrap-reformatted.yaml" <<'EOF'
purser:
    customer_billing:
        - {tenant: {ref: "quartermaster.tenants[frameworks-qa]"}, model: postpaid, tier: enterprise,
           operator_grant: {base_fee: "0", waive_usage: true, reason: Internal QA account}}
accounts:
    - tenant: {ref: "quartermaster.tenants[frameworks-qa]"}
      kind: customer
      users: [{email: qa@example.test, role: owner}]
EOF
declaration_survives_reformat() { [ "$(declared "$work/bootstrap-reformatted.yaml")" = $'qa@example.test\tenterprise\t0\ttrue\t' ]; }
expect "the QA declaration reads the same from a reformatted overlay" declaration_survives_reformat
{ cat "$work/bootstrap.yaml"; printf '      tierr: typo\n'; } >"$work/bootstrap-typo.yaml"
declaration_rejects_unknown_field() { ! declared "$work/bootstrap-typo.yaml" >/dev/null 2>&1; }
expect "an overlay the CLI loader rejects gives no QA declaration" declaration_rejects_unknown_field

# mint_run_token recovers a killed run's token and webhook endpoint before it
# mints, and leaves a token another run used recently alone.
mint() { # mint <token last used, seconds ago>: RUN_TOKEN_* and the mutations it sent
  (
    export STACK_STATE_DIR="$work/mint"
    MINT_USED=$(jq -rn --argjson t "$(($(date +%s) - $1))" '$t | todate | sub("Z$"; ".123Z")')
    export MINT_USED
    rm -rf "$STACK_STATE_DIR" && mkdir -p "$STACK_STATE_DIR"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    gql() {
      echo "$1 $2" >>"$STACK_STATE_DIR/calls"
      case "$1" in
        *developerTokensConnection*)
          jq -cn --arg used "$MINT_USED" '{data:{developerTokensConnection:{nodes:[
            {id:"old",tokenName:"stack-x-qa-1",status:"active",lastUsedAt:$used},
            {id:"other",tokenName:"personal",status:"active",lastUsedAt:null}]}}}' ;;
        *webhookEndpointsConnection*)
          echo '{"data":{"webhookEndpointsConnection":{"nodes":[{"id":"hook","description":"stack scenarios"},{"id":"mine","description":"prod"}]}}}' ;;
        *createDeveloperToken*)
          echo '{"data":{"createDeveloperToken":{"__typename":"DeveloperToken","id":"new","tokenValue":"secret"}}}' ;;
        *) echo '{"data":{"revokeDeveloperToken":{"__typename":"DeveloperToken"},"deleteWebhookEndpoint":{"__typename":"DeleteSuccess"}}}' ;;
      esac
    }
    RUN_TOKEN_BUSY_SECONDS=900 mint_run_token jwt stack-x-qa- "QA tenant" >/dev/null
    echo "rc=$? id=$RUN_TOKEN_ID value=$RUN_TOKEN_VALUE"
    grep '^mutation' "$STACK_STATE_DIR/calls" | sed -E 's/^mutation[^{]*\{([a-zA-Z]+).*/\1/' | tr '\n' ' '
    echo
    grep '^mutation' "$STACK_STATE_DIR/calls" | grep -o '"id":"[a-z]*"' | tr '\n' ' '
  )
}
mint_recovers_then_mints() {
  local out
  out=$(mint 3600)
  grep -q '^rc=0 id=new value=secret$' <<<"$out" &&
    grep -q '^revokeDeveloperToken deleteWebhookEndpoint createDeveloperToken $' <<<"$out" &&
    grep -q '^"id":"old" "id":"hook" $' <<<"$out"
}
expect "mint_run_token revokes a killed run's token, deletes its webhook endpoint, then mints" mint_recovers_then_mints
mint_grants_customer_flow_scopes() {
  mint 3600 >/dev/null
  grep createDeveloperToken "$work/mint/calls" | grep -q 'developer:write' &&
    grep createDeveloperToken "$work/mint/calls" | grep -q 'placement:write'
}
expect "the run token may create webhook endpoints and change stream placement policy" mint_grants_customer_flow_scopes
mint_refuses_busy_run() {
  local out
  out=$(mint 60)
  grep -q '^rc=3 id= value=$' <<<"$out" && ! grep -q '^mutation' "$work/mint/calls"
}
expect "mint_run_token changes nothing while another run's token is in use" mint_refuses_busy_run
qa_check() { # qa_check <billing response>: qa_tenant_check's result against the fixture declaration
  (
    export STACK_STATE_DIR="$work/qacheck" STACK_REPO="$here/../.." QA_RESPONSE="$1"
    mkdir -p "$STACK_STATE_DIR"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    gql() { printf '%s' "$QA_RESPONSE"; }
    QA_EMAIL=qa@example.test QA_API_TOKEN=qa-token
    qa_tenant_check "$work/bootstrap.yaml" >/dev/null
  )
}
qa_check_holds() {
  qa_check '{"data":{"billingStatus":{"currentTier":{"tierName":"enterprise"}},"billingLifecycle":{"operatorGrant":{"basePrice":"0.00","waiveUsage":true}}}}'
}
expect "the sweep passes a QA tenant on its declared tier and grant" qa_check_holds
qa_check_fails_on_drift() {
  ! qa_check '{"data":{"billingStatus":{"currentTier":{"tierName":"developer"}},"billingLifecycle":{"operatorGrant":{"basePrice":"0.00","waiveUsage":true}}}}' &&
    ! qa_check '{"data":{"billingStatus":{"currentTier":{"tierName":"enterprise"}},"billingLifecycle":{"operatorGrant":null}}}'
}
expect "the sweep fails a QA tenant whose tier or grant differs from its declaration" qa_check_fails_on_drift

# Stubs: a signer that answers for any key, and a Bridge whose refresh refuses
# a signed-out jar, whose wallet challenge and sign-in work, and whose password
# login is recorded so the checks can see it was never attempted.
mkdir -p "$work/bin"
cat >"$work/bin/walletsign" <<'EOF'
#!/usr/bin/env bash
[ -n "$STACK_WALLET_KEY" ] || exit 1
case "$1" in address) echo 0x00000000000000000000000000000000000abc01 ;; sign) echo "sig-of-${2%%$'\n'*}" ;; esac
EOF
cat >"$work/bin/curl" <<'EOF'
#!/usr/bin/env bash
jar='' prev=''
for a in "$@"; do
  [ "$prev" = -c ] && jar=$a
  prev=$a
done
case " $* " in
  *"/auth/refresh"*) printf 401 ;;
  *"/auth/wallet-challenge"*) echo '{"message":"bridge wants you to sign in"}' ;;
  *"/auth/wallet-login"*) printf 'bridge\tFALSE\t/\tFALSE\t0\taccess_token\twallet-jwt\n' >"$jar"; printf 200 ;;
  *"/auth/login"*) echo login >>"$FIXTURE_DIR/logins"; printf 401 ;;
esac
EOF
chmod +x "$work/bin/walletsign" "$work/bin/curl"
printf 'deadbeef' >"$work/wallet.key"

signed_out_session_signs_in_again() {
  (
    export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" STACK_STATE_DIR="$work/libstate" BRIDGE_URL=http://bridge.test \
      STACK_SESSION_JAR="$work/session.jar" STACK_WALLET_SIGNER="$work/bin/walletsign" STACK_WALLET_KEY_FILE="$work/wallet.key" \
      STACK_SCENARIO=signout STACK_TARGET=staging STACK_ADAPTER_FILE=/dev/null
    mkdir -p "$STACK_STATE_DIR"
    : >"$STACK_SESSION_JAR"
    # shellcheck source=scripts/stack/lib.sh
    . "$here/lib.sh" >/dev/null 2>&1
    [ "$(session_token)" = wallet-jwt ] && [ ! -e "$work/logins" ]
  )
}
expect "a test tenant session a sign-out ended is signed in again with the wallet, not a password" signed_out_session_signs_in_again

body_is_fresh_wallet_login() {
  local out
  out=$(PATH="$work/bin:$PATH" BRIDGE_URL=http://bridge.test STACK_WALLET_SIGNER="$work/bin/walletsign" \
    STACK_WALLET_KEY_FILE="$work/wallet.key" bash "$here/wallet-login.sh" body)
  [ "$(jq -r '.path' <<<"$out")" = /auth/wallet-login ] &&
    [ "$(jq -r '.body.signature' <<<"$out")" = "sig-of-bridge wants you to sign in" ] &&
    [ "$(jq -r '.body.address' <<<"$out")" = 0x00000000000000000000000000000000000abc01 ]
}
expect "wallet-login.sh body signs a fresh challenge for the sign-out probe" body_is_fresh_wallet_login

# A run never creates an account: the test key must be the wallet the
# declaration gives the test tenant's user, and its sign-in must land on that
# declared user. Bridge answers a wallet no account holds by creating one.
mkdir -p "$work/loginbin" "$work/loginrepo/scripts/stack/walletsign"
cp "$here/wallet-login.sh" "$work/loginrepo/scripts/stack/wallet-login.sh"
cat >"$work/loginbin/sops" <<'EOF'
#!/usr/bin/env bash
echo STACK_TEST_TENANT_WALLET_KEY=deadbeef
EOF
cat >"$work/loginbin/go" <<'EOF'
#!/usr/bin/env bash
cp "$FIXTURE_SIGNER" "$3"
EOF
cat >"$work/loginbin/curl" <<'EOF'
#!/usr/bin/env bash
jar='' out='' prev=''
for a in "$@"; do
  [ "$prev" = -c ] && jar=$a
  [ "$prev" = -o ] && out=$a
  prev=$a
done
case " $* " in
  *"/auth/wallet-challenge"*) echo '{"message":"bridge wants you to sign in"}' ;;
  *"/auth/wallet-login"*)
    echo post >>"$FIXTURE_DIR/wallet-login-posts"
    printf 'bridge\tFALSE\t/\tFALSE\t0\taccess_token\twallet-jwt\nbridge\tFALSE\t/\tFALSE\t0\ttenant_id\tsigned-tenant\n' >"$jar"
    printf '%s' "$WALLET_LOGIN_RESPONSE" >"${out:-/dev/null}"
    printf 200 ;;
esac
EOF
chmod +x "$work/loginbin/sops" "$work/loginbin/go" "$work/loginbin/curl"
test_login() { # test_login <declaration> <login response>: rc, TEST_BLOCKED_REASON and sign-in posts
  (
    export PATH="$work/loginbin:$PATH" FIXTURE_DIR="$work" FIXTURE_SIGNER="$work/bin/walletsign" \
      STACK_STATE_DIR="$work/loginstate" STACK_REPO="$work/loginrepo" BRIDGE_URL=http://bridge.test \
      WALLET_LOGIN_RESPONSE=$2
    rm -rf "$STACK_STATE_DIR" "$work/wallet-login-posts"
    mkdir -p "$STACK_STATE_DIR/bin"
    ln -s "$work/decl/bin/bootstrapdecl" "$STACK_STATE_DIR/bin/bootstrapdecl"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    mint_run_token() { RUN_TOKEN_ID=tok RUN_TOKEN_VALUE=val; }
    cleanup_run_objects() { :; }
    test_tenant_login "$work/secrets.env" "$1" staging >/dev/null 2>&1
    echo "rc=$? tenant=$TEST_TENANT_ID reason=$TEST_BLOCKED_REASON posts=$(wc -l <"$work/wallet-login-posts" 2>/dev/null | tr -d ' ')"
  )
}
login_as_declared_user() {
  [[ "$(test_login "$work/bootstrap.yaml" '{"user":{"email":"stack-test@example.test","tenant_id":"signed-tenant"}}')" == "rc=0 tenant=signed-tenant reason= posts=1" ]]
}
expect "the test wallet signs in as the declared stack-test user" login_as_declared_user
login_refuses_undeclared_account() {
  local out
  out=$(test_login "$work/bootstrap.yaml" '{"user":{"email":"","tenant_id":"new-wallet-tenant"}}')
  [[ "$out" == "rc=1 tenant= reason="*"not the declared stack-test@example.test"* ]]
}
expect "a wallet sign-in that lands on an undeclared account blocks the test tenant" login_refuses_undeclared_account
sed 's/0x00000000000000000000000000000000000AbC01/0x00000000000000000000000000000000000Def02/' "$work/bootstrap.yaml" >"$work/bootstrap-otherwallet.yaml"
login_refuses_undeclared_wallet() {
  local out
  out=$(test_login "$work/bootstrap-otherwallet.yaml" '{"user":{"email":"stack-test@example.test","tenant_id":"signed-tenant"}}')
  [[ "$out" == "rc=1 tenant= reason=STACK_TEST_TENANT_WALLET_KEY is wallet"*"posts=" ]]
}
expect "a test key that is not the declared wallet never signs in" login_refuses_undeclared_wallet

# The sweep covers what test tenant scenarios created: a second pass over the
# test tenant's own ledger with its own token, without repeating the doctor.
mkdir -p "$work/sweeprepo/scripts/stack"
cat >"$work/sweeprepo/scripts/stack/sweep.sh" <<'EOF'
#!/usr/bin/env bash
printf '%s|%s|%s|%s|%s|%s\n' "$STACK_TENANT_ID" "$STACK_API_TOKEN" "$STACK_STATE_DIR" "${STACK_SWEEP_DOCTOR:-1}" "$1" "$2" >>"$FIXTURE_DIR/sweeps"
EOF
sweep_as_test_tenant() { # sweep_as_test_tenant <test token> <ledger present 0|1>: the sweeps it ran
  (
    export STACK_STATE_DIR="$work/sweepstate" STACK_TENANT_ID=operator-tenant STACK_API_TOKEN=operator-token \
      STACK_REPO="$work/sweeprepo" FIXTURE_DIR="$work"
    rm -rf "$STACK_STATE_DIR" "$work/sweeps"
    mkdir -p "$STACK_STATE_DIR/test-tenant"
    [ "$2" = 1 ] && echo '{"kind":"created"}' >"$STACK_STATE_DIR/test-tenant/sweep-ledger.jsonl"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    TEST_TENANT_ID=test-tenant TEST_API_TOKEN=$1
    test_tenant_sweep 1700000000 "$work/windows.tsv"
    cat "$work/sweeps" 2>/dev/null
  )
}
sweeps_test_ledger() {
  [ "$(sweep_as_test_tenant test-token 1)" = "test-tenant|test-token|$work/sweepstate/test-tenant|0|1700000000|$work/windows.tsv" ]
}
expect "the sweep checks the test tenant's ledger with its token, without a second doctor" sweeps_test_ledger
no_test_sweep_without_ledger() { [ -z "$(sweep_as_test_tenant test-token 0)" ]; }
expect "no test tenant sweep when no test tenant scenario created anything" no_test_sweep_without_ledger

# up.sh's headless sign-in of the bootstrap-declared QA wallet passes only when
# Bridge returns the declared user in its tenant, and signs with the real
# signer for the test key 0x...01.
mkdir -p "$work/walletbin"
cat >"$work/walletbin/curl" <<'EOF'
#!/usr/bin/env bash
out='' prev=''
for a in "$@"; do
  [ "$prev" = -o ] && out=$a
  [ "$prev" = --data ] && echo "$a" >>"$FIXTURE_DIR/wallet-posts"
  prev=$a
done
case " $* " in
  *"/auth/wallet-challenge"*) echo '{"message":"sign in to the stack"}' ;;
  *"/auth/wallet-login"*) printf '%s' "$WALLET_LOGIN_RESPONSE" >"$out"; printf 200 ;;
esac
EOF
chmod +x "$work/walletbin/curl"
bootstrap_wallet_login() { # bootstrap_wallet_login <login response>
  rm -f "$work/wallet-posts"
  PATH="$work/walletbin:$PATH" FIXTURE_DIR="$work" BRIDGE_URL=http://bridge.test WALLET_LOGIN_RESPONSE=$1 \
    bash "$here/bootstrap-wallet-login.sh" qa@stack.test qa-tenant-id >/dev/null 2>&1
}
wallet_login_as_declared_user() {
  bootstrap_wallet_login '{"user":{"email":"qa@stack.test","tenant_id":"qa-tenant-id"}}' &&
    grep -q '"address":"0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf"' "$work/wallet-posts"
}
expect "the declared QA wallet signs in as qa@stack.test in its tenant" wallet_login_as_declared_user
wallet_login_refuses_new_account() {
  ! bootstrap_wallet_login '{"user":{"email":"","tenant_id":"new-wallet-tenant"}}' &&
    ! bootstrap_wallet_login '{"user":{"email":"qa@stack.test","tenant_id":"other-tenant"}}'
}
expect "a wallet sign-in that lands in a new or other tenant fails the stack bring-up" wallet_login_refuses_new_account

# The compose stack's runner signs in as the QA customer its rendered fixture
# declares (stack-qa, qa@stack.test with the fixture's password), and verify.sh
# runs every scenario through that path: a tenant: qa scenario never runs as
# the demo tenant, whose API token lacks developer:write.
mkdir -p "$work/stackbin"
cat >"$work/stackbin/curl" <<'EOF'
#!/usr/bin/env bash
jar='' out='' data='' prev=''
for a in "$@"; do
  [ "$prev" = -c ] && jar=$a
  [ "$prev" = -o ] && out=$a
  [ "$prev" = --data ] && data=$a
  prev=$a
done
case " $* " in
  *"/auth/login"*)
    echo "$data" >>"$FIXTURE_DIR/stack-logins"
    printf 'bridge\tFALSE\t/\tFALSE\t0\taccess_token\tqa-jwt\n' >"$jar"
    echo '{"user":{"tenant_id":"stack-qa-tenant","platform_operator":false}}' >"${out:-/dev/null}"
    printf 200 ;;
  *"/graphql"*)
    case "$data" in
      *mutation*) echo "$data" >>"$FIXTURE_DIR/stack-mutations" ;;
    esac
    case "$data" in
      *developerTokensConnection*)
        # FIXTURE_QA_TOKEN_USED: when another run's QA token was last used.
        jq -cn --arg used "${FIXTURE_QA_TOKEN_USED:-}" '{data:{developerTokensConnection:{nodes:(if $used == "" then [] else
          [{id:"other-run",tokenName:"stack-slot-8-qa-1",status:"active",lastUsedAt:$used}] end)}}}' ;;
      *createDeveloperToken*)
        echo "$data" >>"$FIXTURE_DIR/stack-mints"
        echo '{"data":{"createDeveloperToken":{"__typename":"DeveloperToken","id":"qa-tok","tokenValue":"qa-secret"}}}' ;;
      *) echo '{"data":{}}' ;;
    esac ;;
esac
EOF
chmod +x "$work/stackbin/curl"
cat >"$work/stack-qa.sh" <<'EOF'
#!/usr/bin/env bash
# tenant: qa
printf '%s|%s|%s|%s|%s\n' "$STACK_TENANT_ID" "$STACK_API_TOKEN" "$STACK_DEMO_EMAIL" "$STACK_DEMO_PASSWORD" "$STACK_STATE_DIR"
EOF
stack_runner() { # stack_runner <stack-qa-tenant.sh args...>: as stack-runner runs it in slot 8
  PATH="$work/stackbin:$PATH" FIXTURE_DIR="$work" STACK_SLOT=8 STACK_STATE_DIR="$work/stackstate" \
    STACK_BOOTSTRAPDECL="$work/decl/bin/bootstrapdecl" bash "$here/stack-qa-tenant.sh" "$@"
}
stack_login_then_run_as_qa() {
  rm -rf "$work/stackstate" "$work/stack-logins" "$work/stack-mints"
  stack_runner login >/dev/null 2>&1 &&
    [ "$(stack_runner run "$work/stack-qa.sh")" = "stack-qa-tenant|qa-secret|qa@stack.test|stack-qa-password|$work/stackstate/qa-tenant" ] &&
    [ "$(jq -r '.email + " " + .password' "$work/stack-logins")" = "qa@stack.test stack-qa-password" ] &&
    grep -q 'stack-slot-8-qa-' "$work/stack-mints" && grep -q 'developer:write' "$work/stack-mints"
}
expect "the stack runner signs in as the fixture's stack-qa customer and runs tenant: qa scenarios with its token" stack_login_then_run_as_qa
# Scheduler workers (schedule.py) run tenant: qa scenarios side by side, each
# as its own declared customer with its own state directory.
stack_workers_run_as_their_own_qa() {
  rm -rf "$work/stackstate" "$work/stack-logins"
  stack_runner login >/dev/null 2>&1 && STACK_WORKER=2 stack_runner login >/dev/null 2>&1 &&
    [ "$(STACK_WORKER=2 stack_runner run "$work/stack-qa.sh")" = "stack-qa-tenant|qa-secret|qa2@stack.test|stack-qa-password|$work/stackstate/qa-tenant-2" ] &&
    [ "$(stack_runner run "$work/stack-qa.sh")" = "stack-qa-tenant|qa-secret|qa@stack.test|stack-qa-password|$work/stackstate/qa-tenant" ] &&
    [ "$(jq -r .email "$work/stack-logins" | tr '\n' ' ')" = "qa@stack.test qa2@stack.test " ]
}
expect "scheduler worker 2 signs in and runs tenant: qa scenarios as stack-qa-2, apart from worker 1" stack_workers_run_as_their_own_qa
cat >"$work/stack-run-dir.sh" <<'EOF'
#!/usr/bin/env bash
# tenant: qa
printf '%s\n' "${STACK_RUN_STATE_DIR:-unset}"
EOF
tenant_scenario_knows_run_dir() { [ "$(STACK_WORKER=2 stack_runner run "$work/stack-run-dir.sh")" = "$work/stackstate" ]; }
expect "a scenario run as a declared tenant gets the run's state directory (STACK_RUN_STATE_DIR)" tenant_scenario_knows_run_dir
stack_run_without_login_blocks() {
  local out rc
  rm -rf "$work/stackstate"
  out=$(stack_runner run "$work/stack-qa.sh")
  rc=$?
  [ "$rc" = 2 ] && [[ "$out" == BLOCKED*"did not sign in as the QA tenant"* ]]
}
expect "a stack tenant: qa scenario without the QA sign-in is BLOCKED, never run as the demo tenant" stack_run_without_login_blocks
# A deployed target is shared by runs from several hosts. A run's QA token is
# in use while its operator token idles through QA scenarios, so the QA
# sign-in itself must leave a token another run used recently alone: staging
# lost a live run's QA token, webhook endpoint and recording streams to a
# second run's sign-in this way.
qa_login_beside_live_run() { # qa_login_beside_live_run <busy window>: login rc and mutations sent
  local rc
  rm -rf "$work/stackstate" "$work/stack-mutations"
  FIXTURE_QA_TOKEN_USED=$(jq -rn --argjson t "$(($(date +%s) - 60))" '$t | todate | sub("Z$"; ".123Z")') \
    RUN_TOKEN_BUSY_SECONDS=$1 stack_runner login >/dev/null 2>&1
  rc=$?
  echo "rc=$rc mutations=$(grep -c . "$work/stack-mutations" 2>/dev/null || echo 0)"
}
qa_login_leaves_live_run_alone() { [ "$(qa_login_beside_live_run 900)" = "rc=3 mutations=0" ]; }
expect "with a busy window the QA sign-in changes nothing while another run's QA token is in use" qa_login_leaves_live_run_alone
qa_login_recovers_without_window() { [ "$(qa_login_beside_live_run '')" = "rc=0 mutations=2" ]; }
expect "without a busy window (one compose slot) the QA sign-in revokes the previous run's QA token and mints" qa_login_recovers_without_window
# verify-target sets the window before any sign-in and keeps every token it
# minted in use for the whole run, so a second run finds them busy.
verify_target_guards_all_tokens() {
  local f="$here/verify-target.sh" window_line mint_line keep_line
  window_line=$(grep -n '^export RUN_TOKEN_BUSY_SECONDS=' "$f" | head -1 | cut -d: -f1)
  mint_line=$(grep -n '^mint_run_token "\$operator_jwt"' "$f" | head -1 | cut -d: -f1)
  keep_line=$(grep -n 'keep_run_tokens_in_use \$\$ "\$STACK_API_TOKEN" "\$QA_API_TOKEN" "\$TEST_API_TOKEN"' "$f" | head -1 | cut -d: -f1)
  [ -n "$window_line" ] && [ -n "$mint_line" ] && [ -n "$keep_line" ] && [ "$window_line" -lt "$mint_line" ] &&
    [ "$(grep -n 'qa_tenant_login "\$gitops' "$f" | head -1 | cut -d: -f1)" -lt "$keep_line" ]
}
expect "verify-target applies the busy window to every sign-in and keeps the run's operator, QA and test tokens in use" verify_target_guards_all_tokens
keepalive_touches_tokens_while_run_lives() {
  (
    export STACK_STATE_DIR="$work/keepalive" RUN_TOKEN_KEEPALIVE_SECONDS=1
    rm -rf "$STACK_STATE_DIR" && mkdir -p "$STACK_STATE_DIR"
    # shellcheck source=scripts/stack/test-tenant.sh
    . "$here/test-tenant.sh" || exit 1
    gql() { echo "${3:-}" >>"$STACK_STATE_DIR/used"; }
    sleep 30 &
    run=$!
    loop=$(keep_run_tokens_in_use "$run" op-token "" qa-token)
    sleep 2
    kill "$run"
    wait "$run" 2>/dev/null
    sleep 2
    kill -0 "$loop" 2>/dev/null && exit 1
    grep -qx op-token "$STACK_STATE_DIR/used" && grep -qx qa-token "$STACK_STATE_DIR/used" && ! grep -qx '' "$STACK_STATE_DIR/used"
  )
}
expect "the keepalive uses each run token until the run's process exits, then stops" keepalive_touches_tokens_while_run_lives
stack_verify_uses_tenant_path() {
  ! grep -q 'stack-runner bash "$path"' "$here/verify.sh" "$here/run-one.sh" &&
    grep -q 'run-one.sh' "$here/verify.sh" &&
    grep -q 'stack-qa-tenant.sh run "$path"' "$here/run-one.sh" &&
    grep -q 'stack-qa-tenant.sh login' "$here/verify.sh" &&
    grep -q 'stack-qa-tenant.sh sweep' "$here/verify.sh"
}
expect "the stack's verify.sh signs in the QA tenant, runs every scenario as its declared tenant and sweeps the QA tenant" stack_verify_uses_tenant_path

key_is_named_for_its_role() {
  grep -q 'STACK_TEST_TENANT_WALLET_KEY' "$here/test-tenant.sh" && ! grep -q 'STACK_PRICED_TENANT_WALLET_KEY' "$here/test-tenant.sh"
}
expect "the wallet key is read as STACK_TEST_TENANT_WALLET_KEY" key_is_named_for_its_role

# Credentials never outlive the run in its evidence directory.
credentials_purged() {
  local d="$work/evidence"
  rm -rf "$d"
  mkdir -p "$d/test-tenant" "$d/target"
  for f in session-04.jwt operator.jar login.abc123 billing-cookies test-tenant/session-22.jwt test-tenant/session.jar \
    test-tenant/wallet.key test-tenant/walletsign target/operator.env cli-restart.env; do echo secret >"$d/$f"; done
  for f in sweep-ledger.jsonl cleanup.log target/target.env test-tenant/sweep-ledger.jsonl; do echo evidence >"$d/$f"; done
  (
    # shellcheck source=scripts/stack/run-credentials.sh
    . "$here/run-credentials.sh" && purge_run_credentials "$d"
  )
  [ -z "$(find "$d" -type f -exec grep -l secret {} +)" ] && [ "$(find "$d" -type f | wc -l | tr -d ' ')" = 4 ]
}
expect "a run's credential files are removed and its evidence kept" credentials_purged
purge_installed_before_first_credential() {
  # The purge trap is set before the operator login writes its jar, so a run
  # that stops at login (BLOCKED) leaves no credential behind either.
  local trap_line jar_line
  trap_line=$(grep -n "trap 'purge_run_credentials" "$here/verify-target.sh" | head -1 | cut -d: -f1)
  jar_line=$(grep -n '^code=\$(operator_login' "$here/verify-target.sh" | head -1 | cut -d: -f1)
  [ -n "$trap_line" ] && [ -n "$jar_line" ] && [ "$trap_line" -lt "$jar_line" ] &&
    grep -q 'purge_run_credentials "$STACK_STATE_DIR"' "$here/verify-target.sh" &&
    grep -q 'purge_run_credentials "$stale_dir"' "$here/verify-target.sh"
}
expect "verify-target purges credentials on every exit and a killed run's leftovers at start" purge_installed_before_first_credential

retention_policy_uses_billing_session() {
  (
    session_token() { echo qa-billing-session; }
    gql() { [ "${3:-}" = qa-billing-session ] || return 1; echo '{"data":{"setVodOriginalPolicy":{"effectiveKeepVodOriginals":false}}}'; }
    eval "$(sed -n '/^set_policy() {/,/^}/p' "$here/scenarios/68-vod-original-retention.sh")"
    set_policy false >/dev/null
  )
}
expect 'original-retention billing writes use the tenant session rather than the restricted run token' retention_policy_uses_billing_session

[ "$failures" = 0 ] && echo "test tenant checks: ok"
exit "$failures"
