#!/usr/bin/env bash
# scripts/staging-rollout.sh: argument parsing, stage selection, the dry-run
# plan, and the stage driver against stub gh, make and CLI binaries.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
script="$repo/scripts/staging-rollout.sh"
fixture=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/staging-rollout-test.XXXXXX")" && pwd)
trap 'rm -rf "$fixture"' EXIT

tag=v9.9.9-rc1
sha=1111111111111111111111111111111111111111
failures=0

fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

# ---- fixtures ------------------------------------------------------------------

# A copy of the script inside a fake repo, so run directories land in the fixture.
mkdir -p "$fixture/repo/scripts" "$fixture/repo/bin" "$fixture/stubs"
cp "$script" "$fixture/repo/scripts/staging-rollout.sh"
under_test="$fixture/repo/scripts/staging-rollout.sh"

gitops="$fixture/gitops"
mkdir -p "$gitops/clusters/staging" "$gitops/releases"
touch "$gitops/clusters/staging/cluster.yaml" "$gitops/clusters/staging/edge.yaml"
printf 'platform_version: %s\ngit_commit: %s\n' "$tag" "$sha" >"$gitops/releases/$tag.yaml"

calls="$fixture/calls.log"

cat >"$fixture/stubs/gh" <<EOF
#!/usr/bin/env bash
# Answers the gh api reads staging-rollout.sh makes, after --jq.
echo "gh \$*" >>"$calls"
path=""
for a in "\$@"; do case \$a in repos/*) path=\$a ;; esac; done
case \$path in
  repos/*/git/ref/tags/*) echo "commit $sha" ;;
  *actions/workflows/release.yml/runs*)
    case "\$*" in
      *'length'*) echo "\${FAKE_OTHER_RELEASE_RUNS:-0}" ;;
      *) printf '42|completed|%s|https://example.invalid/run/42\n' "\${FAKE_RELEASE_CONCLUSION:-success}" ;;
    esac
    ;;
  *check-runs*) printf 'completed|%s|https://example.invalid/ci\n' "\${FAKE_CI_CONCLUSION:-success}" ;;
  *contents/releases/*)
    [ "\${FAKE_PR_MERGED:-1}" = 1 ] || exit 1
    printf 'platform_version: $tag\ngit_commit: $sha\n'
    ;;
  *pulls*)
    if [ "\${FAKE_PR_MERGED:-1}" = 1 ]; then
      printf '208|closed|2026-12-15T11:29:10Z|https://example.invalid/pull/208\n'
    else
      printf '208|open||https://example.invalid/pull/208\n'
    fi
    ;;
  *) echo "unexpected gh call: \$*" >&2; exit 9 ;;
esac
EOF

# Use Make's real failure status even when the runner distinguishes failure from blockage.
mkdir -p "$fixture/repo/scripts/stack"
cp "$repo/scripts/stack/verify.sh" "$fixture/repo/scripts/stack/"
cat >"$fixture/repo/scripts/stack/verify-target.sh" <<'EOF'
exit "${FAKE_VERIFY_RC:-0}"
EOF
cat >"$fixture/repo/Makefile" <<'EOF'
verify-stack:
	@test "$${FAKE_FIXTURE_FAILURE:-0}" = 0
	@bash scripts/stack/verify.sh
EOF

cat >"$fixture/stubs/make" <<EOF
#!/usr/bin/env bash
echo "make \$* STACK_TARGET=\${STACK_TARGET:-} FRAMEWORKS_GITOPS_DIR=\${FRAMEWORKS_GITOPS_DIR:-} STACK_STATE_DIR=\${STACK_STATE_DIR:-}" >>"$calls"
case \$1 in
  verify-stack) exec make verify-stack ;;
esac
EOF

cat >"$fixture/stubs/cli" <<EOF
#!/usr/bin/env bash
echo "cli \$* ANSIBLE=\${ANSIBLE_COLLECTIONS_ON_ANSIBLE_VERSION_MISMATCH:-} pwd=\$PWD" >>"$calls"
case "\$*" in
  *"rollout status"*)
    if [ -n "\${FAKE_EDGE_REPORT:-}" ]; then
      printf '%s\n' "\$FAKE_EDGE_REPORT"
      exit 0
    fi
    printf '{"converged":%s,"clusters":[{"expectation":{"cluster_id":"cell-a","target_release":"candidate:%s"},"nodes":[{"node_id":"edge-1","state":"%s"}]}]}\n' \
      "\${FAKE_EDGES_CONVERGED:-true}" "\${FAKE_EDGE_TARGET:-$tag}" "\${FAKE_EDGE_STATE:-converged}"
    [ "\${FAKE_EDGE_STATE:-converged}" != failed ]
    ;;
  version) echo "frameworks $tag" ;;
  *"release apply"*"--yes"*)
    if [ "\${FAKE_APPLY_DATA_MIGRATION:-0}" = 1 ]; then
      echo "run: frameworks cluster data-migrate run purser.backfill"
      exit 1
    fi
    ;;
esac
EOF
chmod +x "$fixture/stubs/"*

run() {
  STAGING_ROLLOUT_GH="$fixture/stubs/gh" STAGING_ROLLOUT_MAKE="$fixture/stubs/make" \
    STAGING_ROLLOUT_CLI="$fixture/stubs/cli" STAGING_ROLLOUT_POLL=0 FRAMEWORKS_GITOPS_DIR="$gitops" \
    "$under_test" "$@"
}

expect_exit() {
  local want=$1 label=$2
  shift 2
  local got=0
  run "$@" >"$fixture/out" 2>&1 || got=$?
  if [ "$got" != "$want" ]; then
    fail "$label: exit $got, want $want"
    sed 's/^/    /' "$fixture/out" >&2
  fi
}

expect_out() {
  local label=$1 pattern=$2
  grep -qE -- "$pattern" "$fixture/out" || {
    fail "$label: output lacks /$pattern/"
    sed 's/^/    /' "$fixture/out" >&2
  }
}

expect_no_out() {
  local label=$1 pattern=$2
  if grep -qE -- "$pattern" "$fixture/out"; then
    fail "$label: output has /$pattern/"
    sed 's/^/    /' "$fixture/out" >&2
  fi
}

expect_call() {
  grep -qE -- "$2" "$calls" || {
    fail "$1: no call matching /$2/"
    sed 's/^/    /' "$calls" >&2
  }
}

expect_no_call() {
  if grep -qE -- "$2" "$calls"; then
    fail "$1: unexpected call matching /$2/"
    sed 's/^/    /' "$calls" >&2
  fi
}

fresh() {
  rm -rf "$fixture/repo/.stack"
  : >"$calls"
}

# ---- argument parsing -------------------------------------------------------------

expect_exit 64 "missing tag" --dry-run
expect_exit 64 "not a release tag" main --dry-run
expect_exit 64 "two tags" "$tag" v1.0.0 --dry-run
expect_exit 64 "unknown option" "$tag" --context production --dry-run
expect_exit 64 "unknown stage in --only" "$tag" --only apply,deploy --dry-run
expect_exit 64 "unknown stage in --from" "$tag" --from deploy --dry-run
expect_exit 64 "--from with --only" "$tag" --from apply --only ci --dry-run
expect_exit 64 "bad duration" "$tag" --edge-wait soon --dry-run
expect_exit 64 "--resume without a run" "$tag" --resume --dry-run
expect_exit 0 "help" --help

# ---- stage selection (dry run) -----------------------------------------------------

fresh
expect_exit 0 "full plan" "$tag" --dry-run
for s in release cli plan apply edges doctor verify ci; do expect_out "full plan" "^- $s:$"; done
expect_out "full plan pins the context" "context: staging  cluster: staging"
expect_out "full plan applies the tag" "cluster release apply --version $tag --yes --gitops-dir $gitops --cluster staging"
expect_out "full plan verifies staging" "STACK_TARGET=staging .*verify-stack"
expect_out "auto re-tag is conditional" "only if an earlier successful Release Platform run"
[ ! -e "$fixture/repo/.stack" ] || fail "dry run created a run directory"
[ ! -s "$calls" ] || fail "dry run called gh, make or the CLI: $(cat "$calls")"

expect_exit 0 "--from doctor" "$tag" --from doctor --dry-run
for s in release plan apply edges; do expect_out "--from doctor" "^- $s: not selected$"; done
for s in cli doctor verify ci; do expect_out "--from doctor" "^- $s:$"; done

expect_exit 0 "--only ci" "$tag" --only ci --dry-run
expect_out "--only ci" "^- cli: not selected$"
expect_out "--only ci" "^- ci:$"

expect_exit 0 "--only doctor adds cli" "$tag" --only doctor --dry-run
expect_out "--only doctor adds cli" "^- cli:$"
expect_out "--only doctor adds cli" "^- verify: not selected$"

expect_exit 0 "--retag" "$tag" --only edges --retag --dry-run
expect_out "--retag" "re-tag \(--retag\): .*edge provision --manifest clusters/staging/edge.yaml --cluster-manifest cluster.yaml --parallel 1"
expect_exit 0 "--no-retag" "$tag" --only edges --no-retag --dry-run
expect_out "--no-retag" "edge provision never runs"

# ---- driver ----------------------------------------------------------------------

fresh
FAKE_PR_MERGED=0 expect_exit 2 "unmerged gitops PR blocks" "$tag"
expect_out "unmerged gitops PR blocks" "gitops release PR #208 is not merged: https://example.invalid/pull/208"
expect_out "unmerged gitops PR blocks" "^release +blocked"
expect_no_call "unmerged gitops PR blocks" "^make |^cli "
expect_no_call "never writes to GitHub" "gh .*( -X | --method |/merge)|^gh (pr|release|workflow) "

FAKE_RELEASE_CONCLUSION=failure expect_exit 1 "failed release run" "$tag" --resume
expect_out "failed release run" "Release Platform run 42 concluded failure"

: >"$calls"
expect_exit 0 "resume completes" "$tag" --resume
for s in release cli plan apply edges doctor verify ci; do expect_out "resume completes" "^$s +ok "; done
expect_call "plan dry-run" "^cli --context staging cluster release apply --version $tag --dry-run --gitops-dir $gitops --cluster staging"
expect_call "apply" "^cli --context staging cluster release apply --version $tag --yes --gitops-dir $gitops --cluster staging"
expect_call "doctor" "^cli --context staging cluster doctor --deep --crashes-since [1-9][0-9]{9} --gitops-dir $gitops --cluster staging"
expect_call "verify on staging" "^make verify-stack STACK_TARGET=staging FRAMEWORKS_GITOPS_DIR=$gitops STACK_STATE_DIR=$fixture/repo/.stack/staging-rollout-$tag-[0-9TZ]+/verify"
expect_no_call "no re-tag, no provision" "edge provision"
[ "$(find "$fixture/repo/.stack" -maxdepth 1 -name "staging-rollout-$tag-*" | wc -l | tr -d ' ')" = 1 ] ||
  fail "--resume started a second run directory"

: >"$calls"
expect_exit 0 "a finished run skips every stage" "$tag" --resume
expect_no_call "a finished run skips every stage" "^make |^cli "

fresh
FAKE_OTHER_RELEASE_RUNS=1 expect_exit 0 "detected re-tag provisions edges" "$tag"
expect_call "detected re-tag provisions edges" "^cli --context staging edge provision --manifest clusters/staging/edge.yaml --cluster-manifest cluster.yaml --parallel 1 ANSIBLE=ignore pwd=$gitops$"

fresh
FAKE_OTHER_RELEASE_RUNS=1 expect_exit 0 "--no-retag never provisions" "$tag" --no-retag
expect_no_call "--no-retag never provisions" "edge provision"

fresh
empty_cluster='{"expectation":{"cluster_id":"core","target_release":""},"nodes":null}'
media_cluster='{"expectation":{"cluster_id":"media","target_release":"candidate:'"$tag"'"},"nodes":[{"node_id":"edge-1","state":"converged"}]}'
FAKE_EDGE_REPORT='{"converged":true,"clusters":['"$empty_cluster,$media_cluster"']}' \
  expect_exit 0 "clusters without enrolled edges have no target" "$tag" --only edges --edge-wait 0s

fresh
FAKE_EDGE_REPORT='{"converged":true,"clusters":['"$empty_cluster"']}' \
  expect_exit 2 "no enrolled edges cannot prove a rollout" "$tag" --only edges --edge-wait 0s

fresh
missing_target='{"expectation":{"cluster_id":"media-b","target_release":""},"nodes":[{"node_id":"edge-2","state":"converged"}]}'
FAKE_EDGE_REPORT='{"converged":true,"clusters":['"$media_cluster,$missing_target"']}' \
  expect_exit 2 "an enrolled edge still requires a target" "$tag" --only edges --edge-wait 0s

fresh
FAKE_EDGE_TARGET=v9.9.8 expect_exit 2 "edges on another target time out" "$tag" --edge-wait 0s
expect_out "edges on another target time out" "edges not on $tag after 0m: cell-a target candidate:v9.9.8"
expect_out "edges on another target time out" "^doctor +- "

fresh
FAKE_EDGES_CONVERGED=false FAKE_EDGE_STATE=failed expect_exit 1 "failed edge update" "$tag"
expect_out "failed edge update" "edge update failed: .*edge-1=failed"

fresh
FAKE_APPLY_DATA_MIGRATION=1 expect_exit 2 "apply waiting on data migrations" "$tag"
expect_out "apply waiting on data migrations" "cluster data-migrate run purser.backfill"
expect_out "apply waiting on data migrations" "^apply +blocked"

fresh
FAKE_VERIFY_RC=2 expect_exit 2 "blocked verify" "$tag"
expect_out "blocked verify" "^verify +blocked"
FAKE_FIXTURE_FAILURE=1 expect_exit 1 "resume fails before the runner starts" "$tag" --resume
expect_out "resume fails before the runner starts" "^verify +failed"
fresh
FAKE_VERIFY_RC=1 expect_exit 1 "failed verify" "$tag"
expect_out "failed verify" "^verify +failed"

fresh
FAKE_CI_CONCLUSION=failure expect_exit 1 "red CI" "$tag"
expect_out "red CI" "^ci +failed .*CI failure: https://example.invalid/ci"
fresh
FAKE_CI_CONCLUSION=cancelled expect_exit 2 "cancelled CI has no verdict" "$tag"
expect_out "cancelled CI has no verdict" "^ci +blocked .*CI run cancelled"

fresh
rm "$gitops/releases/$tag.yaml"
expect_exit 2 "local gitops without the manifest and not a clean main" "$tag" --only release
expect_out "local gitops without the manifest and not a clean main" "is not a clean main checkout"

if [ "$failures" -gt 0 ]; then
  echo "$failures staging-rollout check(s) failed" >&2
  exit 1
fi
echo "ok: staging-rollout parses arguments, selects stages and drives them"
