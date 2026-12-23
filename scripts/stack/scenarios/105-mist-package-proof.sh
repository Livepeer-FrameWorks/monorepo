#!/usr/bin/env bash
# stack-scenario: manual
# staging: unsafe, needs Mist packages with an altered and with no file list, and would leave a failed install on a real edge
# concurrency: exclusive
# services: cli edge foghorn quartermaster
# Helmsman checks the installed Mist against the package's own file list
# (share/mistserver/SHA256SUMS) after an install, and Foghorn completes the
# Mist warm-up only with a passing check of that update:
#   1. the edge image's Mist, packed with a file list in the format MistServer
#      releases write, ends idle and rollout status shows mist_proof=verified;
#   2. the same files with a list that names a wrong hash for MistController
#      end failed with the proof's mismatch as the last error, and rollout
#      status reports the edge failed with mist_proof=mismatch;
#   3. the image's Mist without a list (MistServer releases before the list)
#      ends idle as before, rollout status shows mist_proof=no_list, and every
#      edge runs the target again.
# Catches: a Mist update that reports success and warms up while the installed
# files are not the package (a partial or altered install), and a package
# without a list that is held back although it proves nothing either way.
. "$(dirname "$0")/../lib.sh"
. "$STACK_LIB_DIR/edge_release.sh"

need jq curl python3 sha256sum tar awk || finish
[ "${STACK_TARGET:-stack}" = stack ] || { blocked 'stages Quartermaster release fixtures, so it runs on the stack only'; finish; }
release_has_target && { blocked "$RELEASE_CLUSTER already has a release target"; finish; }
[ -x "$STACK_REPO/bin/cli" ] || { blocked 'operator CLI binary missing; make build-bin-cli'; finish; }
# shellcheck source=scripts/stack/cli-context.sh
. "$STACK_LIB_DIR/cli-context.sh"
# rollout status reads the cluster's target and edges from the cluster
# manifest the context names, as an operator's run does.
stack_cli_cluster_context "$STACK_STATE_DIR/mist-proof-$(date +%s)" "$RELEASE_CLUSTER" ||
  { fail 'write the stack CLI cluster context'; finish; }

LIST=share/mistserver/SHA256SUMS
cleanup() {
  # A run that stops after step 2 leaves the package with the wrong list
  # installed; without the list, Helmsman's check at its restart (in
  # release_cleanup) reports no_list again.
  stack_exec "$RELEASE_EDGE" rm -f "/opt/frameworks/mistserver/$LIST"
  release_cleanup
}
trap cleanup EXIT

# pack_listed <file> [path]: packs the edge image's Mist tree into RELEASE_DIR
# with a file list as MistServer's scripts/package-manifest.sh writes it: one
# "<sha256>  <path>" line per file or link under the installed directories,
# sorted by bytes, without the list itself. With a path, the list names a
# wrong hash for that file. Prints the artifact's checksum.
pack_listed() {
  local dir="$RELEASE_DIR/tree-$1" wrong=${2:-}
  rm -rf "$dir" && mkdir -p "$dir" || return 1
  stack_exec "$RELEASE_EDGE" tar --hard-dereference -C /usr/share/frameworks/dist/mistserver -czf - . | tar -xzf - -C "$dir" || return 1
  (
    cd "$dir" || exit 1
    mkdir -p share/mistserver && rm -f "$LIST" || exit 1
    # The draft list lives outside the packed tree: the shell creates a redirect target before find runs, so a
    # draft inside the tree would list itself and fail every install's proof.
    find . \( -type f -o -type l \) -print | sed 's|^\./||' | grep -E '^(bin|lib|share|opt)/' | LC_ALL=C sort |
      while IFS= read -r path; do
        printf '%s  %s\n' "$(sha256sum -- "$path" | cut -d' ' -f1)" "$path"
      done >"$dir.list" || exit 1
    awk -v p="$wrong" 'substr($0, 67) == p { printf "%064d  %s\n", 0, p; next } { print }' "$dir.list" >"$LIST" &&
      rm -f "$dir.list"
  ) || return 1
  [ -s "$dir/$LIST" ] || { echo "    the packed tree lists no files" >&2; return 1; }
  if awk 'substr($0, 67) ~ /^share\/mistserver\/SHA256SUMS/ { found = 1 } END { exit !found }' "$dir/$LIST"; then
    echo "    the file list names a SHA256SUMS file, which no install keeps as listed" >&2
    return 1
  fi
  tar -C "$dir" -czf "$RELEASE_DIR/$1" . || return 1
  echo "sha256:$(sha256sum "$RELEASE_DIR/$1" | cut -d' ' -f1)"
}

# mist_at <version>: the edge reports Mist at version and its update ended idle.
mist_at() {
  local row
  row=$(release_row "$RELEASE_NODE")
  echo "    mist $(release_mist_version "$RELEASE_NODE") | $row"
  case "$row" in "failed|stable:$1|"*) return 2 ;; esac
  [ "$(release_mist_version "$RELEASE_NODE")" = "$1" ] && [ "${row%%|*}" = idle ]
}
# failed_on_proof <version>: the update to version failed on the package proof.
failed_on_proof() {
  local row
  row=$(release_row "$RELEASE_NODE")
  echo "    $row"
  case "$row" in "failed|stable:$1|"*"package proof mismatch"*) return 0 ;; "idle|stable:$1|"*) return 2 ;; esac
  return 1
}
STATUS_OUT="$STACK_STATE_DIR/mist-proof-status-$(date +%s).txt"
rollout_status() {
  "$STACK_REPO/bin/cli" cluster edges rollout status --cluster-id "$RELEASE_CLUSTER" >"$STATUS_OUT" 2>&1
  local rc=$?
  sed 's/^/    /' "$STATUS_OUT"
  return "$rc"
}
# status_shows <pattern>: rollout status shows pattern on the edge's line.
status_shows() { grep -Eq "^ +$RELEASE_NODE +.*$1" "$STATUS_OUT"; }

arch=$(release_edge_arch) || { fail 'read the edge architecture'; finish; }
release_serve 18905 || { fail 'serve the staged artifacts'; finish; }

log "1. the image's Mist with its file list: the warm-up ends on a verified proof"
sum=$(pack_listed listed.tar.gz) || { fail "pack the image's Mist with a file list"; finish; }
listed="stack-$(date +%s)-proof-listed"
release_target "$listed" "{\"mist\":$(release_component "$listed" "$arch" "$RELEASE_BASE/listed.tar.gz" "$sum")}" ||
  { fail 'stage the listed release'; finish; }
eventually 900 "the edge reports Mist $listed and the update ended idle" mist_at "$listed" || finish
rollout_status || { blocked "the stack CLI could not read the rollout of $RELEASE_CLUSTER"; finish; }
check 'rollout status shows a verified Mist package proof' status_shows 'converged .*mist_proof=verified \('

log '2. the same files with a list that names a wrong hash: the warm-up fails on the proof'
sum=$(pack_listed altered.tar.gz bin/MistController) || { fail 'pack the altered list'; finish; }
altered="stack-$(date +%s)-proof-altered"
release_target "$altered" "{\"mist\":$(release_component "$altered" "$arch" "$RELEASE_BASE/altered.tar.gz" "$sum")}" ||
  { fail 'stage the altered release'; finish; }
eventually 900 "the update to $altered failed on the package proof" failed_on_proof "$altered"
rollout_status
check 'rollout status reports the edge failed with the mismatch' status_shows 'failed .*mist_proof=mismatch \(1 of [0-9]+ files failed, .*bin/MistController: '

log "3. the image's Mist without a list ends idle as before"
sum=$(release_pack_image_mist plain.tar.gz without-list) || { fail "pack the image's Mist without its file list"; finish; }
plain="stack-$(date +%s)-proof-plain"
release_target "$plain" "{\"mist\":$(release_component "$plain" "$arch" "$RELEASE_BASE/plain.tar.gz" "$sum")}" ||
  { fail 'stage the release without a list'; finish; }
eventually 900 "the edge reports Mist $plain and the update ended idle" mist_at "$plain" || finish
rollout_status
check 'rollout status shows no_list for a package without a list' status_shows 'converged .*mist_proof=no_list \('
check 'rollout status reports every edge at the target' grep -q 'All edges run the target release' "$STATUS_OUT"
finish
