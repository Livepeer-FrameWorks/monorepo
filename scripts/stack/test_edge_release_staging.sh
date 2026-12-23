#!/usr/bin/env bash
# Unit checks for the staging side of the edge release scenarios
# (edge_release_staging.sh, release_targets.py) against a stub operator CLI
# that keeps the release targets in a file and refuses what the real one does.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-release-test.XXXXXX")" && pwd)
trap 'rm -rf "$work"' EXIT
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

mkdir -p "$work/gitops/clusters/staging" "$work/gitops/releases" "$work/state"
touch "$work/gitops/clusters/staging/cluster.yaml"
touch "$work"/gitops/releases/{v0.3.9,v0.3.22,v0.3.23,v0.3.23-rc4,v0.3.24-rc1,v0.3.24,v0.4.0}.yaml
cat >"$work/cli" <<'EOF'
#!/usr/bin/env python3
"""Stub of `cluster releases target`. The edge follows an unpaused target at once."""
import json, os, sys
state = os.environ["STUB_STATE"]
args = sys.argv[1:]
with open(state + ".calls", "a") as f:
    f.write(" ".join(args) + "\n")
if args[:2] != ["--context", "staging"] or "--manifest" not in args:
    sys.exit("the staging context names no cluster, so the manifest must be selected")
args = args[2:]
assert args[:3] == ["cluster", "releases", "target"], args
verb, rest = args[3], args[4:]
def opt(name, default=""):
    return rest[rest.index(name) + 1] if name in rest else default
doc = json.load(open(state))
rows = {r["cluster_id"]: r for r in doc["targets"]}
if verb == "list":
    print(json.dumps(doc))
    sys.exit(0)
row = rows[opt("--cluster-id")]
if verb == os.environ.get("STUB_FAIL"):
    sys.exit("refused")
if verb == "set":
    row.update(channel=opt("--channel"), pinned_version=opt("--version"), follows_channel=False,
               rollout_plan=json.loads(opt("--rollout-plan", "{}")), paused="--paused" in rest)
elif verb == "pause":
    row["paused"] = True
elif verb == "unpause":
    if not row["paused"]:
        sys.exit("is not paused")
    want = sorted(r["cluster_id"] for r in rows.values() if r is not row and not r["paused"]
                  and r["pinned_version"] in ("", row["pinned_version"]))
    if opt("--confirm-checked-clusters") != (",".join(want) or "none"):
        sys.exit("the names are not exactly the other clusters")
    row["paused"] = False
else:
    sys.exit(2)
json.dump(doc, open(state, "w"))
if not row["paused"] and not os.path.exists(state + ".stuck"):
    open(state + ".edge", "w").write(row["pinned_version"])
EOF
chmod +x "$work/cli"
targets() { # targets <media-eu paused> <media-us paused> [media-us version]
  rm -f "$work"/targets.json* "$work/journal"
  cat >"$work/targets.json" <<EOF
{"targets":[
 {"cluster_id":"staging-media-eu","channel":"rc","pinned_version":"v0.3.24-rc1","follows_channel":false,"paused":$1,"rollout_plan":{"max":1},"in_manifest":true},
 {"cluster_id":"staging-media-us","channel":"rc","pinned_version":"${3-v0.3.24-rc1}","follows_channel":$([ -n "${3-x}" ] && echo false || echo true),"paused":$2,"rollout_plan":{},"in_manifest":true}]}
EOF
  cp "$work/targets.json" "$work/found.json"
  echo v0.3.24-rc1 >"$work/targets.json.edge"
}
roll() ( # roll <scenario body>: with the staging side loaded, as a scenario has it
  export STACK_TARGET=staging STACK_LIB_DIR=$here STACK_REPO=$work STACK_STATE_DIR=$work/state STACK_CLI_CONTEXT=staging \
    STACK_VERIFY_CLI=$work/cli STACK_CLI_MANIFEST=$work/gitops/clusters/staging/cluster.yaml STUB_STATE=$work/targets.json \
    STACK_RELEASE_JOURNAL=$work/journal STACK_RELEASE_BACK_SECONDS=1
  # shellcheck disable=SC2034,SC2329
  {
    RELEASE_EDGE=edge RELEASE_CLUSTER=staging-media-eu FOGHORN_A_DB=foghorn_a
    failed=0
    edge_node_id() { echo edge-eu; }
    staging_disruption_allowed() { [ "${NOT_STAGING:-0}" = 0 ]; }
    blocked() { echo "BLOCKED $1"; }
    pass() { :; }
    fail() { echo "FAILED $1"; failed=1; }
    eventually() { shift 2; "$@" >/dev/null || { fail "$1"; return 1; }; }
    release_row() { :; }
    # A published release's components are labelled <version>-h and <version>-m.
    pg() {
      local v
      case "$2" in
        *edge_releases*) v=$(sed -n "s/.*version='\([^']*\)'.*/\1/p" <<<"$2" | tail -1); echo "$v-h|$v-m" ;;
        *) v=$(cat "$work/targets.json.edge"); grep -q "'$v-m'" <<<"$2" && echo 2 || echo 0 ;;
      esac
    }
  }
  # shellcheck source=scripts/stack/edge_release_staging.sh
  . "$here/edge_release_staging.sh"
  eval "$1"
  [ "$failed" = 0 ]
)
as_found() {
  [ -z "$(python3 "$here/release_targets.py" changes "$work/found.json" "$work/targets.json")" ] &&
    [ "$(cat "$work/targets.json.edge")" = v0.3.24-rc1 ] && [ ! -e "$work/journal" ]
}
on_edge() { [ "$(cat "$work/targets.json.edge")" = "$1" ]; }
ROLL='release_begin && release_point stable "$(release_previous)" && [ "$WANT_MIST" = v0.3.23-m ] && on_edge v0.3.23 && [ -s "$work/journal" ] && release_cleanup'
rolls_from() { targets "$@" && roll "$ROLL" >"$work/out" 2>&1 && as_found; }
expect "a paused target rolls to the previous stable release and ends paused on its own" rolls_from true true
expect "a paused target is unpaused naming the clusters that could update too" rolls_from true false v0.3.23
expect "an unpaused target ends unpaused on its own release" rolls_from false false
never_paused() { ! grep -q 'target pause' "$work/targets.json.calls"; }
expect "an unpaused target is never paused" never_paused

begin_blocked() { roll release_begin | grep -q "BLOCKED.*$1" && [ ! -e "$work/journal" ] && ! grep -Eq 'target (set|pause|unpause)' "$work/targets.json.calls" 2>/dev/null; }
follower_refused() { targets true false '' && begin_blocked 'follow a channel'; }
expect "an unpaused follower of a channel refuses the roll" follower_refused
other_cluster_refused() { targets true true && NOT_STAGING=1 begin_blocked 'only on the staging cluster'; }
expect "off the staging cluster nothing is read or changed" other_cluster_refused
open_journal() { targets true true && echo '{}' >"$work/journal" && roll release_begin | grep -q 'BLOCKED an earlier run'; }
expect "an earlier run's unrestored targets refuse the roll" open_journal
nothing_changed() { targets true true && roll 'release_begin && release_cleanup' >/dev/null && as_found && ! grep -q ' set ' "$work/targets.json.calls"; }
expect "a scenario that stops before the roll changes nothing" nothing_changed
refused_unpause() {
  targets true true
  STUB_FAIL=unpause roll 'release_begin; release_point stable v0.3.23 && exit 9; unset STUB_FAIL; release_cleanup' >"$work/out" 2>&1 && as_found
}
expect "a refused unpause fails the roll and the target is put back" refused_unpause
kept_when_stuck() {
  targets true true
  ! roll 'release_begin && release_point stable v0.3.23; touch "$STUB_STATE.stuck"; release_cleanup' >"$work/out" 2>&1 && [ -s "$work/journal" ]
}
expect "an edge that does not come back fails the scenario and keeps the record" kept_when_stuck

previous_of() { [ "$(python3 "$here/release_targets.py" previous "$work/gitops/releases" "$1")" = "$2" ]; }
expect "the release before a candidate is the newest older stable one" previous_of v0.3.24-rc1 v0.3.23
expect "versions compare by number" previous_of v0.3.22 v0.3.9
expect "no older release is an error" bash -c "! python3 '$here/release_targets.py' previous '$work/gitops/releases' v0.3.9"
repair_brings_edges_back() {
  local out
  targets true true
  sed 's/"v0.3.24-rc1","follows_channel":false,"paused":true,"rollout_plan":{"max":1}/"v0.3.23","follows_channel":false,"paused":false,"rollout_plan":{"max":1}/' "$work/found.json" >"$work/now.json"
  out=$(python3 "$here/release_targets.py" changes "$work/found.json" "$work/now.json")
  grep -q 'target set --cluster-id staging-media-eu --channel rc --version v0.3.24-rc1' <<<"$out" && ! grep -q -- '--paused' <<<"$out" &&
    grep -q 'reports its edges converged, then .*target pause --cluster-id staging-media-eu' <<<"$out"
}
expect "the repair of a rolled target brings its edges back before it pauses" repair_brings_edges_back

[ "$failures" = 0 ] || { echo "staging edge release checks: $failures failed"; exit 1; }
echo "staging edge release checks: ok"
