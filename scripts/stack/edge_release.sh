#!/usr/bin/env bash
# Edge release fixtures for the scenarios that roll a stack edge through its
# own update flow: a release is published in Quartermaster's catalog tables
# and made a cluster's release target, which Foghorn's release reconciler
# reads; Helmsman fetches the artifacts from this runner. Sourced after lib.sh.
# The fixtures write Quartermaster rows, so they run on the stack only; on
# staging edge_release_staging.sh rolls between two published releases.

RELEASE_CLUSTER=${FOGHORN_A_CLUSTER:-demo-media}
RELEASE_EDGE=${STACK_EDGE_A_SERVICE:-edge}
# shellcheck disable=SC2034 # read by the scenarios that source this file
RELEASE_NODE=${STACK_EDGE_A_NODE:-edge-node-1}
RELEASE_DIR="$STACK_STATE_DIR/edge-release-$STACK_SCENARIO"
RELEASE_SRV="" RELEASE_BASE="" RELEASE_STAGED="" RELEASE_EDGES=""

# release_edge_arch [service]: the release architecture of an edge.
release_edge_arch() {
  case "$(stack_exec "${1:-$RELEASE_EDGE}" uname -m | tr -d '\r')" in
    x86_64) echo amd64 ;;
    aarch64) echo arm64 ;;
    *) echo "    unknown edge architecture" >&2; return 1 ;;
  esac
}

# release_serve <port>: serves RELEASE_DIR to the edges at RELEASE_BASE, once
# per scenario.
release_serve() {
  [ -z "$RELEASE_SRV" ] || return 0
  rm -rf "$RELEASE_DIR" && mkdir -p "$RELEASE_DIR" && touch "$RELEASE_DIR/ready" || return 1
  python3 -m http.server "$1" --bind 0.0.0.0 --directory "$RELEASE_DIR" >"$RELEASE_DIR.log" 2>&1 &
  RELEASE_SRV=$!
  RELEASE_BASE="http://$(hostname -i | awk '{print $1}'):$1"
  release_served() { stack_exec "$RELEASE_EDGE" curl -sf -o /dev/null -m 5 "$RELEASE_BASE/ready"; }
  eventually 30 "the edge reaches the staged artifacts at $RELEASE_BASE" release_served
}

# release_component <version> <arch> <artifact url> <checksum>: one entry of a
# release's components.
release_component() {
  printf '{"version":"%s","artifacts":{"linux/%s":{"artifact_url":"%s","checksum":"%s"}}}' "$1" "$2" "$3" "$4"
}

# release_pack_image_mist <file> [without-list]: packs the edge image's Mist tree into
# RELEASE_DIR as a release artifact and prints its checksum. Mist's updater
# wants bin/MistController at the archive root and keeps no hard links.
release_pack_image_mist() {
  local file="$RELEASE_DIR/$1"
  case ${2:-} in
    '') set -- ;;
    without-list) set -- --exclude=./share/mistserver/SHA256SUMS ;;
    *) return 1 ;;
  esac
  stack_exec "$RELEASE_EDGE" tar --hard-dereference "$@" -C /usr/share/frameworks/dist/mistserver -czf - . >"$file" || return 1
  echo "sha256:$(sha256sum "$file" | cut -d' ' -f1)"
}

# release_keep_versions <service>: keeps the edge's image-seeded version labels
# for release_cleanup. Helmsman rewrites the file as it records each update.
release_keep_versions() {
  RELEASE_EDGES="$RELEASE_EDGES $1"
  # shellcheck disable=SC2016 # expanded by the edge's shell
  stack_exec "$1" sh -c 'f=/etc/frameworks/component-versions.env
    [ -e "$f.stack-update" ] || cp -p "$f" "$f.stack-update"'
}

# release_target <version> <components json> [rollout plan json]: publishes the
# release and points the cluster's unpaused target at it.
release_target() {
  local plan=${3:-}
  [ -n "$plan" ] || plan='{}'
  release_keep_versions "$RELEASE_EDGE" || return 1
  RELEASE_STAGED="$RELEASE_STAGED $1"
  pg_fixture quartermaster "INSERT INTO quartermaster.edge_releases (channel, version, components) VALUES ('stable', '$1', '$2'::jsonb);
    INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
      VALUES ('$RELEASE_CLUSTER', 'stable', '$1', '$plan', false)
      ON CONFLICT (cluster_id) DO UPDATE SET channel = EXCLUDED.channel, target_version = EXCLUDED.target_version,
        rollout_plan = EXCLUDED.rollout_plan, paused = false, updated_at = NOW()
      RETURNING 1" | grep -q 1
}

# release_drop_target: removes the cluster's target, so the reconciler sends
# nothing more for it.
release_drop_target() {
  pg_fixture quartermaster "DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id='$RELEASE_CLUSTER'" >/dev/null
}

# release_image_mist_version: the version of the Mist build in the edge image.
release_image_mist_version() {
  stack_exec "$RELEASE_EDGE" /command/s6-setuidgid frameworks /usr/share/frameworks/dist/mistserver/bin/MistController -v 2>&1 |
    tr -d '\r' | sed -n 's/^Version: \([^,]*\),.*/\1/p' | head -1
}

# release_stage_previous_mist <version>: makes the cluster's target a release
# whose only component is the newest released Mist older than the edge
# image's build (mist_release.py, read from STACK_GITOPS_URL); sets PREV_MIST
# (its tag), PREV_MIST_REVISION, WANT_MIST and an empty WANT_HELMSMAN. Fails before staging when no
# such release can be fetched. The artifacts are served at port 18990.
release_stage_previous_mist() {
  local v=$1 arch build release url sum got
  arch=$(release_edge_arch) || return 1
  build=$(release_image_mist_version)
  release=$(python3 "$STACK_LIB_DIR/mist_release.py" previous --gitops "$STACK_GITOPS_URL" \
    --catalog "$STACK_REPO/cli/internal/releases/catalog.yaml" --arch "$arch" --build "$build") || return 1
  # shellcheck disable=SC2034 # the revision is read by the scenarios that source this file
  read -r PREV_MIST url sum PREV_MIST_REVISION <<<"$release"
  echo "    rolling from Mist $PREV_MIST to the edge's build $build"
  release_serve 18990 || return 1
  # The release tarball carries bin/MistController at its root, the layout
  # Helmsman's Mist updater installs.
  curl -fsSL -m 900 -o "$RELEASE_DIR/previous-mist.tar.gz" "$url" || { echo "    download $url failed"; return 1; }
  got=sha256:$(sha256sum "$RELEASE_DIR/previous-mist.tar.gz" | cut -d' ' -f1)
  [ "$got" = "$sum" ] || { echo "    $url is $got, its release manifest names $sum"; return 1; }
  WANT_HELMSMAN="" WANT_MIST="$v-$PREV_MIST"
  release_target "$v" "{\"mist\":$(release_component "$WANT_MIST" "$arch" "$RELEASE_BASE/previous-mist.tar.gz" "$sum")}"
}

# release_stage_image <version>: makes the cluster's target a release of the
# edge image's own Helmsman binary and Mist tree under new version labels;
# sets WANT_HELMSMAN and WANT_MIST.
release_stage_image() {
  local v=$1 arch hs ms
  arch=$(release_edge_arch) && release_serve 18990 || return 1
  stack_exec "$RELEASE_EDGE" tar -C /usr/share/frameworks/dist/helmsman -czf - helmsman >"$RELEASE_DIR/helmsman.tar.gz" || return 1
  ms=$(release_pack_image_mist mist.tar.gz) || return 1
  hs=sha256:$(sha256sum "$RELEASE_DIR/helmsman.tar.gz" | cut -d' ' -f1)
  WANT_HELMSMAN="$v-helmsman" WANT_MIST="$v-mist"
  release_target "$v" "{\"helmsman\":$(release_component "$WANT_HELMSMAN" "$arch" "$RELEASE_BASE/helmsman.tar.gz" "$hs"),
    \"mist\":$(release_component "$WANT_MIST" "$arch" "$RELEASE_BASE/mist.tar.gz" "$ms")}"
}

# release_pause <true|false>: pauses or resumes the cluster's target.
release_pause() {
  pg_fixture quartermaster "UPDATE quartermaster.cluster_release_targets SET paused = $1, updated_at = NOW()
    WHERE cluster_id = '$RELEASE_CLUSTER' RETURNING 1" | grep -q 1
}

# release_has_target: whether the cluster has a release target already. A
# scenario that finds one leaves it alone and is BLOCKED.
release_has_target() {
  [ -n "$(pg quartermaster "SELECT 1 FROM quartermaster.cluster_release_targets WHERE cluster_id='$RELEASE_CLUSTER'")" ]
}

# release_row <node>: the node's saved update as "phase|target|last error".
release_row() {
  pg "$FOGHORN_A_DB" "SELECT phase || '|' || COALESCE(target_release, '') || '|' || COALESCE(last_error, '')
    FROM foghorn.node_update_state WHERE node_id = '$1'"
}

# release_mist_version <node>: the Mist version the node reports.
release_mist_version() {
  pg "$FOGHORN_A_DB" "SELECT COALESCE(current_version, '') FROM foghorn.node_components
    WHERE node_id = '$1' AND component = 'mist'"
}

# release_sends <since> <node> <target release> <component>: how many updates
# with that component the Foghorn replicas of cell A logged as sent to the node
# for that release since then.
release_sends() {
  log_json "$1" "select(.msg == \"Sending node update\" and .node_id == \"$2\" and .target_release == \"$3\")
    | select(any(.components[]?; startswith(\"$4 \"))) | .node_id" "${FOGHORN_A_SERVICES[@]}" | grep -c .
}

# release_on_image_mist <service>: whether the edge has its image's Mist
# installed and its controller runs that build. Root in the container lacks
# CAP_SYS_PTRACE, so the controller's own user opens its /proc/<pid>/exe.
release_on_image_mist() {
  # shellcheck disable=SC2016 # expanded by the edge's shell
  stack_exec "$1" sh -c 'diff -rq --no-dereference -x .install.lock /usr/share/frameworks/dist/mistserver /opt/frameworks/mistserver >/dev/null || exit 1
    p=$(pgrep -o -x MistController) || exit 1
    /command/s6-setuidgid frameworks cmp -s "/proc/$p/exe" /usr/share/frameworks/dist/mistserver/bin/MistController'
}

# release_wait_recordings <service>: waits a bounded time until the edge's Mist
# writes no recording. A recording ends some seconds after its publisher, and
# replacing Mist before that would cut it off. An edge whose Mist does not
# answer writes none.
release_wait_recordings() {
  local deadline pushes
  deadline=$(($(date +%s) + ${RELEASE_RECORDING_SECONDS:-120}))
  while pushes=$(mist_api "$1" '{"push_list":true}' 2>/dev/null |
    jq '[.push_list[]? | select(.[2:4] | map(tostring) | any(contains("/dvr/")))] | length') && [ "${pushes:-0}" -gt 0 ]; do
    [ "$(date +%s)" -lt "$deadline" ] || { echo "    $1 still writes $pushes recordings; replacing its Mist"; return 0; }
    sleep 2
  done
}

# release_restore_edge <service>: puts back the edge's image-seeded version
# labels and restarts Helmsman, so the edge reports them again. The edge seed
# replaces an installed component on a later image only while its label is the
# image-seeded one. An edge that is not on its image's Mist, as after a run
# that stopped on another release, first gets that Mist from the edge seed,
# which installs a component whose program is missing. Helmsman is down
# meanwhile, so an update it had started cannot install over it.
release_restore_edge() {
  local deadline
  # shellcheck disable=SC2016 # expanded by the edge's shell
  stack_exec "$1" sh -c 'f=/etc/frameworks/component-versions.env
    [ -e "$f.stack-update" ]' || return 0
  release_on_image_mist "$1" || release_wait_recordings "$1"
  stack_exec "$1" /command/s6-svc -wD -T 60000 -d /run/service/helmsman || return 1
  # shellcheck disable=SC2016 # expanded by the edge's shell
  stack_exec "$1" sh -c 'f=/etc/frameworks/component-versions.env
    mv "$f.stack-update" "$f" && chown frameworks:frameworks "$f"' || return 1
  if ! release_on_image_mist "$1"; then
    echo "    $1 is not on its image's Mist; installing it again"
    stack_exec "$1" /command/s6-svc -wD -T 60000 -d /run/service/mistserver &&
      stack_exec "$1" rm -f /opt/frameworks/mistserver/bin/MistController &&
      stack_exec "$1" /usr/share/frameworks/dist/helmsman/helmsman seed-edge
    stack_exec "$1" /command/s6-svc -u /run/service/mistserver
  fi
  stack_exec "$1" /command/s6-svc -u /run/service/helmsman || return 1
  deadline=$(($(date +%s) + ${RELEASE_RESTORE_SECONDS:-60}))
  until release_on_image_mist "$1"; do
    [ "$(date +%s)" -lt "$deadline" ] || { echo "    $1 is still not on its image's Mist"; return 1; }
    sleep 2
  done
}

# release_cleanup: the target goes first, so the reconciler cannot send the
# release again; then the releases and the edges. Fails when an edge is not
# back on its image's build, which the next scenario would then test.
release_cleanup() {
  local v edge rc=0
  if [ -n "$RELEASE_STAGED" ]; then
    pg_fixture quartermaster "DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id='$RELEASE_CLUSTER'" >/dev/null
    for v in $RELEASE_STAGED; do
      pg_fixture quartermaster "DELETE FROM quartermaster.edge_releases WHERE channel='stable' AND version='$v'" >/dev/null
    done
  fi
  for edge in $RELEASE_EDGES; do
    release_restore_edge "$edge" || rc=1
  done
  [ -z "$RELEASE_SRV" ] || kill "$RELEASE_SRV" 2>/dev/null
  RELEASE_STAGED="" RELEASE_EDGES="" RELEASE_SRV=""
  return "$rc"
}

if [ "${STACK_TARGET:-stack}" = staging ]; then
  # shellcheck source=scripts/stack/edge_release_staging.sh
  . "$STACK_LIB_DIR/edge_release_staging.sh"
fi
