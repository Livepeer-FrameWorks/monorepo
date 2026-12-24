#!/usr/bin/env bash
# Stage functions are called by name (stage_<name>) from the driver loop.
# shellcheck disable=SC2329
# Roll a tagged release onto staging and verify it, as one resumable command:
#
#   release  the tag's Release Platform run succeeded and its gitops manifest is
#            on gitops main (an unmerged release PR stops the run, naming it);
#            the local gitops checkout is fast-forwarded when it is a clean main
#   cli      make build-bin-cli (the CLI from this checkout's source)
#   plan     cluster release plan, then cluster release apply --dry-run
#   apply    cluster release apply --yes
#   edges    edges update through their own flow (Foghorn desired state,
#            Helmsman self-update, Mist rolling updates); this waits, bounded,
#            until every staging edge reports the tag. Only for a re-tag of the
#            same version, whose edge target does not move, it first runs
#            edge provision on the staging edges.
#   doctor   cluster doctor --deep
#   verify   STACK_TARGET=staging make verify-stack
#   ci       the "CI passed" check-run of the tag's commit
#
# Every command is pinned to the staging CLI context and gitops cluster; there is
# no option to point it elsewhere. GitHub is only read. Evidence and per-stage
# logs go to .stack/staging-rollout-<tag>-<UTC time>/; --resume continues the
# newest run of the tag and skips the stages that already passed.
#
# Exit status: 0 every selected stage passed, 1 a stage failed, 2 a stage is
# blocked (unmerged gitops PR, a wait that ran out, a cancelled CI run),
# 64 usage error.
#
#   FRAMEWORKS_GITOPS_DIR  gitops checkout (default ../gitops beside the repo,
#                          else ~/FrameWorks/gitops)
#
# Test seams: STAGING_ROLLOUT_GH, STAGING_ROLLOUT_MAKE, STAGING_ROLLOUT_CLI
# replace gh, make and bin/cli; STAGING_ROLLOUT_POLL is the poll interval in
# seconds (default 30).
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/.." && pwd)"

STAGES=(release cli plan apply edges doctor verify ci)
CONTEXT=staging
CLUSTER=staging
MONOREPO=Livepeer-FrameWorks/monorepo
GITOPS_REPO=Livepeer-FrameWorks/gitops

gh_bin=${STAGING_ROLLOUT_GH:-gh}
make_bin=${STAGING_ROLLOUT_MAKE:-make}
cli_bin=${STAGING_ROLLOUT_CLI:-$repo/bin/cli}
poll=${STAGING_ROLLOUT_POLL:-30}

usage() {
  cat <<'EOF'
usage: scripts/staging-rollout.sh <tag> [options]

  --dry-run          print the plan (stages, commands, waits) and change nothing
  --from STAGE       run STAGE and every later stage
  --only S1,S2       run only these stages (cli is added when a stage needs it)
  --resume           continue the newest run of <tag>; stages that passed are skipped
  --retag            treat the tag as a same-version re-tag (runs edge provision)
  --no-retag         never run edge provision, even when a re-tag is detected
  --release-wait D   wait for the Release Platform run (default 60m)
  --edge-wait D      wait for the edges to report the tag (default 30m)
  --ci-wait D        wait for the CI verdict (default 180m)

stages: release cli plan apply edges doctor verify ci
durations: 90s, 30m, 2h
EOF
}

die_usage() {
  echo "staging-rollout: $*" >&2
  usage >&2
  exit 64
}

duration_seconds() {
  local d=$1
  case $d in
    *[!0-9smh]* | '' | [smh]*) return 1 ;;
    *s) echo "${d%s}" ;;
    *m) echo $((${d%m} * 60)) ;;
    *h) echo $((${d%h} * 3600)) ;;
    *[0-9]) echo "$d" ;;
    *) return 1 ;;
  esac
}

is_stage() {
  local s
  for s in "${STAGES[@]}"; do [ "$s" = "$1" ] && return 0; done
  return 1
}

# ---- arguments ---------------------------------------------------------------

tag=""
dry_run=0
from=""
only=""
resume=0
retag_mode=auto
release_wait=3600
edge_wait=1800
ci_wait=10800

while [ $# -gt 0 ]; do
  case $1 in
    -h | --help) usage; exit 0 ;;
    --dry-run) dry_run=1 ;;
    --resume) resume=1 ;;
    --retag) retag_mode=yes ;;
    --no-retag) retag_mode=no ;;
    --from | --only | --release-wait | --edge-wait | --ci-wait)
      [ $# -ge 2 ] || die_usage "$1 needs a value"
      opt=$1 val=$2
      shift
      case $opt in
        --from) from=$val ;;
        --only) only=$val ;;
        *)
          secs=$(duration_seconds "$val") || die_usage "$opt: not a duration: $val"
          case $opt in
            --release-wait) release_wait=$secs ;;
            --edge-wait) edge_wait=$secs ;;
            --ci-wait) ci_wait=$secs ;;
          esac
          ;;
      esac
      ;;
    -*) die_usage "unknown option: $1" ;;
    *)
      [ -z "$tag" ] || die_usage "one tag only (got $tag and $1)"
      tag=$1
      ;;
  esac
  shift
done

[ -n "$tag" ] || die_usage "missing <tag>"
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || die_usage "not a release tag: $tag"
[ -z "$from" ] || [ -z "$only" ] || die_usage "--from and --only exclude each other"

# selected[i] is 1 when STAGES[i] runs in this invocation.
selected=()
if [ -n "$only" ]; then
  IFS=, read -r -a wanted <<<"$only"
  for w in "${wanted[@]}"; do is_stage "$w" || die_usage "unknown stage: $w"; done
  for s in "${STAGES[@]}"; do
    hit=0
    for w in "${wanted[@]}"; do [ "$w" = "$s" ] && hit=1; done
    selected+=("$hit")
  done
else
  [ -z "$from" ] || is_stage "$from" || die_usage "unknown stage: $from"
  on=$([ -z "$from" ] && echo 1 || echo 0)
  for s in "${STAGES[@]}"; do
    [ "$s" = "$from" ] && on=1
    selected+=("$on")
  done
fi
# plan, apply, edges and doctor run bin/cli; it is always this checkout's build.
for i in 2 3 4 5; do [ "${selected[$i]}" = 1 ] && selected[1]=1; done

gitops=${FRAMEWORKS_GITOPS_DIR:-}
if [ -z "$gitops" ]; then
  if [ -d "$repo/../gitops/clusters/$CLUSTER" ]; then
    gitops="$(cd "$repo/../gitops" && pwd)"
  else
    gitops="$HOME/FrameWorks/gitops"
  fi
fi

# ---- run directory and stage ledger -------------------------------------------

run_dir=""
if [ "$resume" = 1 ]; then
  # Run directories end in a UTC timestamp, so glob order is age order.
  shopt -s nullglob
  runs=("$repo/.stack/staging-rollout-$tag-"*/)
  shopt -u nullglob
  [ "${#runs[@]}" -eq 0 ] || { run_dir=${runs[${#runs[@]}-1]}; run_dir=${run_dir%/}; }
  [ -n "$run_dir" ] || die_usage "--resume: no earlier run of $tag under $repo/.stack"
fi
if [ -z "$run_dir" ]; then
  run_dir="$repo/.stack/staging-rollout-$tag-$(date -u +%Y%m%dT%H%M%SZ)"
fi

# Latest recorded status of a stage in this run directory, empty when none.
recorded_status() {
  [ -f "$run_dir/stages.tsv" ] || return 0
  awk -F'\t' -v s="$1" '$1 == s { st = $2 } END { if (st != "") print st }' "$run_dir/stages.tsv"
}

record() {
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >>"$run_dir/stages.tsv"
}

say() {
  printf '[staging-rollout %s] %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$run_dir/run.log"
}

# ---- the plan (also what --dry-run prints) -------------------------------------

describe_stage() {
  local g=$gitops c="$cli_bin --context $CONTEXT"
  local m="--gitops-dir $g --cluster $CLUSTER"
  case $1 in
    release)
      echo "  gh api: Release Platform run of $tag on the tag's commit succeeded (waits up to $((release_wait / 60))m)"
      echo "  gh api: releases/$tag.yaml on $GITOPS_REPO main names that commit; otherwise stop naming the open release PR (never merged here)"
      echo "  git -C $g pull --ff-only, only when the checkout is a clean main that lacks the manifest"
      ;;
    cli) echo "  $make_bin build-bin-cli" ;;
    plan)
      echo "  $c cluster release plan --version $tag $m"
      echo "  $c cluster release apply --version $tag --dry-run $m"
      ;;
    apply) echo "  $c cluster release apply --version $tag --yes $m" ;;
    edges)
      case $retag_mode in
        yes) echo "  re-tag (--retag): (cd $g && ANSIBLE_COLLECTIONS_ON_ANSIBLE_VERSION_MISMATCH=ignore $c edge provision --manifest clusters/$CLUSTER/edge.yaml --cluster-manifest cluster.yaml --parallel 1)" ;;
        no) echo "  edge provision never runs (--no-retag)" ;;
        auto) echo "  only if an earlier successful Release Platform run of $tag built another commit (a re-tag): (cd $g && ANSIBLE_COLLECTIONS_ON_ANSIBLE_VERSION_MISMATCH=ignore $c edge provision --manifest clusters/$CLUSTER/edge.yaml --cluster-manifest cluster.yaml --parallel 1)" ;;
      esac
      echo "  $c --output json cluster edges rollout status $m, every ${poll}s until every cluster targets :$tag and has converged (up to $((edge_wait / 60))m)"
      ;;
    doctor) echo "  $c cluster doctor --deep --crashes-since <start of the rollout> $m" ;;
    verify) echo "  STACK_TARGET=staging FRAMEWORKS_GITOPS_DIR=$g STACK_CLI_CONTEXT=$CONTEXT STACK_RELEASE_VERSION=$tag STACK_STATE_DIR=$run_dir/verify $make_bin verify-stack" ;;
    ci) echo "  gh api: \"CI passed\" check-run of the tag's commit on $MONOREPO completed with success (waits up to $((ci_wait / 60))m)" ;;
  esac
}

print_plan() {
  echo "staging rollout of $tag"
  echo "  context: $CONTEXT  cluster: $CLUSTER  gitops: $gitops"
  echo "  run dir: $run_dir"
  local i s st
  for i in "${!STAGES[@]}"; do
    s=${STAGES[$i]}
    if [ "${selected[$i]}" != 1 ]; then
      echo "- $s: not selected"
      continue
    fi
    st=$(recorded_status "$s")
    if [ "$st" = ok ]; then
      echo "- $s: passed in this run directory, skipped"
      continue
    fi
    echo "- $s:"
    describe_stage "$s"
  done
}

if [ "$dry_run" = 1 ]; then
  print_plan
  exit 0
fi

mkdir -p "$run_dir" || exit 1
chmod 700 "$run_dir"

[ -f "$gitops/clusters/$CLUSTER/cluster.yaml" ] && [ -f "$gitops/clusters/$CLUSTER/edge.yaml" ] || {
  say "BLOCKED: no $CLUSTER cluster and edge manifest under $gitops (set FRAMEWORKS_GITOPS_DIR)"
  exit 2
}

# ---- GitHub reads ----------------------------------------------------------------

tag_sha=""
resolve_tag_sha() {
  [ -n "$tag_sha" ] && return 0
  if [ -s "$run_dir/sha" ]; then
    tag_sha=$(cat "$run_dir/sha")
    return 0
  fi
  local ref type sha
  ref=$("$gh_bin" api "repos/$MONOREPO/git/ref/tags/$tag" --jq '.object.type + " " + .object.sha' 2>>"$run_dir/run.log") || {
    say "tag $tag is not on $MONOREPO"
    return 1
  }
  type=${ref%% *} sha=${ref#* }
  if [ "$type" = tag ]; then
    sha=$("$gh_bin" api "repos/$MONOREPO/git/tags/$sha" --jq .object.sha 2>>"$run_dir/run.log") || return 1
  fi
  [[ $sha =~ ^[0-9a-f]{40}$ ]] || { say "tag $tag resolved to '$sha', not a commit"; return 1; }
  tag_sha=$sha
  echo "$sha" >"$run_dir/sha"
}

# Readers print '|'-joined fields: read with IFS=$'\t' would merge the empty
# conclusion or merged_at of a running run or open PR into the next field.

# id, status, conclusion and URL of the newest Release Platform run of the tag's commit.
release_run() {
  "$gh_bin" api "repos/$MONOREPO/actions/workflows/release.yml/runs?branch=$tag&event=push&per_page=50" \
    --jq "[.workflow_runs[] | select(.head_sha == \"$tag_sha\")] | sort_by(.created_at) | last // empty | [.id, .status, (.conclusion // \"\"), .html_url] | map(tostring) | join(\"|\")"
}

# status, conclusion and URL of the commit's "CI passed" check-run.
ci_check() {
  "$gh_bin" api "repos/$MONOREPO/commits/$tag_sha/check-runs?check_name=CI%20passed" \
    --jq '.check_runs | sort_by(.started_at) | last // empty | [.status, (.conclusion // ""), .html_url] | map(tostring) | join("|")'
}

# A same-version re-tag: an earlier Release Platform run of this tag succeeded on
# another commit, so staging already targets this version.
detect_retag() {
  local n
  n=$("$gh_bin" api "repos/$MONOREPO/actions/workflows/release.yml/runs?branch=$tag&event=push&per_page=50" \
    --jq "[.workflow_runs[] | select(.conclusion == \"success\" and .head_sha != \"$tag_sha\")] | length") || return 2
  [ "${n:-0}" -gt 0 ]
}

manifest_commit() {
  sed -n 's/^git_commit:[[:space:]]*//p' | head -n 1 | tr -d '"'"'"' \r'
}

# ---- stages ----------------------------------------------------------------------
# Each stage returns 0 (ok), 1 (failed) or 2 (blocked) and sets stage_note.

stage_note=""

run_logged() {
  local log=$1
  shift
  echo "+ $*" >>"$log"
  "$@" 2>&1 | tee -a "$log"
  return "${PIPESTATUS[0]}"
}

stage_release() {
  resolve_tag_sha || { stage_note="cannot resolve $tag on GitHub"; return 1; }
  say "$tag is commit $tag_sha"

  local deadline=$((SECONDS + release_wait)) row id status conclusion url
  while :; do
    row=$(release_run 2>>"$run_dir/run.log") || row=""
    IFS='|' read -r id status conclusion url <<<"$row"
    if [ "${status:-}" = completed ]; then
      if [ "$conclusion" = success ]; then
        say "Release Platform run $id succeeded: $url"
        break
      fi
      stage_note="Release Platform run $id concluded $conclusion: $url"
      return 1
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      stage_note="Release Platform run of $tag ${status:-not found} after $((release_wait / 60))m${url:+: $url}"
      return 2
    fi
    say "Release Platform run of $tag: ${status:-not started}; waiting"
    sleep "$poll"
  done

  local ci
  ci=$(ci_check 2>>"$run_dir/run.log") || ci=""
  say "CI passed on $tag_sha so far: ${ci:-no check-run yet}"

  local remote
  remote=$("$gh_bin" api -H 'Accept: application/vnd.github.raw' "repos/$GITOPS_REPO/contents/releases/$tag.yaml?ref=main" 2>/dev/null | manifest_commit)
  if [ "$remote" != "$tag_sha" ]; then
    local pr number _state merged prurl
    pr=$("$gh_bin" api "repos/$GITOPS_REPO/pulls?head=${GITOPS_REPO%%/*}:release/$tag&state=all&sort=created&direction=desc" \
      --jq '.[0] // empty | [.number, .state, (.merged_at // ""), .html_url] | map(tostring) | join("|")' 2>>"$run_dir/run.log") || pr=""
    IFS='|' read -r number _state merged prurl <<<"$pr"
    if [ -n "${number:-}" ] && [ -z "${merged:-}" ]; then
      stage_note="gitops release PR #$number is not merged: $prurl. Merge it, then rerun with --resume"
    elif [ -n "${number:-}" ]; then
      stage_note="gitops main has releases/$tag.yaml for ${remote:-no commit}, not $tag_sha, though PR #$number is merged: $prurl"
    else
      stage_note="no gitops release PR for $tag yet (branch release/$tag on $GITOPS_REPO)"
    fi
    return 2
  fi
  say "gitops main carries releases/$tag.yaml for $tag_sha"

  local local_commit
  local_commit=$(manifest_commit <"$gitops/releases/$tag.yaml" 2>/dev/null)
  if [ "$local_commit" != "$tag_sha" ]; then
    local branch dirty
    branch=$(git -C "$gitops" rev-parse --abbrev-ref HEAD 2>/dev/null)
    dirty=$(git -C "$gitops" status --porcelain 2>/dev/null)
    if [ "$branch" != main ] || [ -n "$dirty" ]; then
      stage_note="$gitops lacks releases/$tag.yaml for $tag_sha and is not a clean main checkout; update it to origin/main"
      return 2
    fi
    run_logged "$run_dir/release.log" git -C "$gitops" pull --ff-only || {
      stage_note="git pull --ff-only in $gitops failed: $run_dir/release.log"
      return 2
    }
    local_commit=$(manifest_commit <"$gitops/releases/$tag.yaml" 2>/dev/null)
    [ "$local_commit" = "$tag_sha" ] || {
      stage_note="$gitops still lacks releases/$tag.yaml for $tag_sha after pulling"
      return 2
    }
  fi
  stage_note="release run green, gitops manifest $tag_sha"
}

stage_cli() {
  (cd "$repo" && run_logged "$run_dir/cli.log" "$make_bin" build-bin-cli) || {
    stage_note="make build-bin-cli failed: $run_dir/cli.log"
    return 1
  }
  stage_note="$("$cli_bin" version 2>/dev/null | head -n 1)"
}

cli_staging() {
  "$cli_bin" --context "$CONTEXT" "$@"
}

stage_plan() {
  local log="$run_dir/plan.log"
  run_logged "$log" cli_staging cluster release plan --version "$tag" --gitops-dir "$gitops" --cluster "$CLUSTER" || {
    stage_note="release plan failed: $log"
    return 1
  }
  run_logged "$log" cli_staging cluster release apply --version "$tag" --dry-run --gitops-dir "$gitops" --cluster "$CLUSTER" || {
    stage_note="release apply --dry-run failed: $log"
    return 1
  }
  stage_note="plan and dry-run clean"
}

stage_apply() {
  local log="$run_dir/apply.log"
  if ! run_logged "$log" cli_staging cluster release apply --version "$tag" --yes --gitops-dir "$gitops" --cluster "$CLUSTER"; then
    if grep -q 'data-migrate' "$log"; then
      say "release apply stopped for data migrations; the commands it printed:"
      grep 'data-migrate' "$log" | tee -a "$run_dir/run.log"
      stage_note="release apply waits for data migrations (see $log); run them, then --resume"
      return 2
    fi
    stage_note="release apply failed: $log"
    return 1
  fi
  stage_note="applied"
}

# Reads the rollout once into $run_dir/edges.json; 0 when every enrolled edge
# targets the tag and converged, 1 when a node's update failed, 3 otherwise (a read that
# failed without a node failure is retried until the wait runs out).
edges_read() {
  local out="$run_dir/edges.json" rc
  cli_staging --output json cluster edges rollout status --gitops-dir "$gitops" --cluster "$CLUSTER" \
    >"$out" 2>>"$run_dir/edges.log"
  rc=$?
  cat "$out" >>"$run_dir/edges.log"
  # The CLI skips target resolution for clusters with no enrolled edges.
  # Require at least one actual edge and a matching target for every populated cluster.
  if [ "$rc" = 0 ] && jq -e --arg t ":$tag" '
    .converged == true and
    ([.clusters[] | select((.nodes | length) > 0)] |
      length > 0 and all(.[]; (.expectation.target_release // "") | endswith($t)))
  ' "$out" >/dev/null 2>&1; then
    return 0
  fi
  if [ "$rc" != 0 ] && jq -e 'any(.clusters[]?.nodes[]?; .state == "failed")' "$out" >/dev/null 2>&1; then
    return 1
  fi
  return 3
}

edges_summary() {
  jq -r '.clusters[] | "\(.expectation.cluster_id // "?") target \(.expectation.target_release // "?"): " + ([.nodes[]? | "\(.node_id)=\(.state)"] | join(", "))' \
    "$run_dir/edges.json" 2>/dev/null | paste -sd ';' -
}

stage_edges() {
  local retag=0
  case $retag_mode in
    yes) retag=1 ;;
    no) retag=0 ;;
    auto)
      resolve_tag_sha || { stage_note="cannot resolve $tag on GitHub"; return 1; }
      detect_retag
      case $? in
        0) retag=1 ;;
        1) retag=0 ;;
        *) stage_note="cannot read the Release Platform runs of $tag to detect a re-tag"; return 2 ;;
      esac
      ;;
  esac
  if [ "$retag" = 1 ]; then
    say "$tag is a same-version re-tag: provisioning the staging edges"
    (cd "$gitops" && export ANSIBLE_COLLECTIONS_ON_ANSIBLE_VERSION_MISMATCH=ignore &&
      run_logged "$run_dir/edges-provision.log" cli_staging edge provision --manifest "clusters/$CLUSTER/edge.yaml" --cluster-manifest cluster.yaml --parallel 1) || {
      stage_note="edge provision failed: $run_dir/edges-provision.log"
      return 1
    }
  fi

  local deadline=$((SECONDS + edge_wait)) rc
  while :; do
    edges_read
    rc=$?
    case $rc in
      0)
        stage_note="converged$([ "$retag" = 1 ] && echo ' after re-tag provision'): $(edges_summary)"
        return 0
        ;;
      1)
        stage_note="edge update failed: $(edges_summary) ($run_dir/edges.log)"
        return 1
        ;;
    esac
    if [ "$SECONDS" -ge "$deadline" ]; then
      stage_note="edges not on $tag after $((edge_wait / 60))m: $(edges_summary)"
      return 2
    fi
    say "edges: $(edges_summary); waiting"
    sleep "$poll"
  done
}

# rollout_started: the epoch in the run directory's name. The doctor judges the
# crashes since then; earlier ones are not this release's.
rollout_started() {
  python3 -c 'import calendar, sys, time; print(calendar.timegm(time.strptime(sys.argv[1][-16:], "%Y%m%dT%H%M%SZ")))' "$run_dir"
}

stage_doctor() {
  run_logged "$run_dir/doctor.log" cli_staging cluster doctor --deep --crashes-since "$(rollout_started)" --gitops-dir "$gitops" --cluster "$CLUSTER" || {
    stage_note="doctor reported problems: $run_dir/doctor.log"
    return 1
  }
  stage_note="healthy"
}

stage_verify() {
  local verdict="$run_dir/verify/runner.exit"
  # A failed Make prerequisite on resume must not reuse an earlier verdict.
  if ! mkdir -p "$run_dir/verify" || ! : >"$verdict"; then
    stage_note="cannot prepare verification evidence: $run_dir/verify"
    return 1
  fi
  if (cd "$repo" && STACK_TARGET=staging FRAMEWORKS_GITOPS_DIR="$gitops" STACK_CLI_CONTEXT="$CONTEXT" \
    STACK_RELEASE_VERSION="$tag" STACK_STATE_DIR="$run_dir/verify" \
    run_logged "$run_dir/verify.log" "$make_bin" verify-stack); then
    stage_note="scenarios green: $run_dir/verify"
  elif [ "$(<"$verdict")" = 2 ]; then
    stage_note="verify-stack blocked: $run_dir/verify.log"
    return 2
  else
    stage_note="verify-stack failed: $run_dir/verify.log"
    return 1
  fi
}

stage_ci() {
  resolve_tag_sha || { stage_note="cannot resolve $tag on GitHub"; return 1; }
  local deadline=$((SECONDS + ci_wait)) row status conclusion url
  while :; do
    row=$(ci_check 2>>"$run_dir/run.log") || row=""
    IFS='|' read -r status conclusion url <<<"$row"
    if [ "${status:-}" = completed ]; then
      case $conclusion in
        success) stage_note="CI passed: $url"; return 0 ;;
        cancelled | skipped | stale) stage_note="CI run $conclusion, no verdict: $url"; return 2 ;;
        *) stage_note="CI $conclusion: $url"; return 1 ;;
      esac
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      stage_note="CI ${status:-not started} on $tag_sha after $((ci_wait / 60))m${url:+: $url}"
      return 2
    fi
    say "CI passed on $tag_sha: ${status:-no check-run yet}; waiting"
    sleep "$poll"
  done
}

# ---- driver ------------------------------------------------------------------------

summary() {
  local s st secs note
  {
    echo
    echo "staging rollout of $tag${tag_sha:+ ($tag_sha)}"
    printf '%-8s %-8s %8s  %s\n' stage result time note
    for s in "${STAGES[@]}"; do
      st="" secs="" note=""
      if [ -f "$run_dir/stages.tsv" ]; then
        IFS=$'\t' read -r _ st secs note < <(awk -F'\t' -v s="$s" '$1 == s { l = $0 } END { print l }' "$run_dir/stages.tsv")
      fi
      [ -n "$st" ] || st="-"
      [ -n "$secs" ] && secs="$((secs / 60))m$((secs % 60))s"
      printf '%-8s %-8s %8s  %s\n' "$s" "$st" "${secs:--}" "$note"
    done
    echo "evidence: $run_dir"
  } | tee "$run_dir/summary.txt"
}

say "run dir $run_dir"
overall=0
for i in "${!STAGES[@]}"; do
  s=${STAGES[$i]}
  [ "${selected[$i]}" = 1 ] || continue
  if [ "$(recorded_status "$s")" = ok ] && { [ "$s" != cli ] || [ -x "$cli_bin" ]; }; then
    say "$s: passed earlier in this run, skipped"
    continue
  fi
  say "== $s"
  stage_note=""
  start=$SECONDS
  "stage_$s"
  rc=$?
  secs=$((SECONDS - start))
  case $rc in
    0) result=ok ;;
    2) result=blocked ;;
    *) result=failed ;;
  esac
  record "$s" "$result" "$secs" "$stage_note"
  say "$s: $result${stage_note:+, $stage_note}"
  if [ "$result" != ok ]; then
    overall=$([ "$result" = blocked ] && echo 2 || echo 1)
    break
  fi
done

summary
if [ "$overall" != 0 ]; then
  echo "rerun with: scripts/staging-rollout.sh $tag --resume"
fi
exit "$overall"
