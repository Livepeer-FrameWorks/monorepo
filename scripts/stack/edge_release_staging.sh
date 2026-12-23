#!/usr/bin/env bash
# The staging side of edge_release.sh: rolls cell A's edges between two
# published releases with the operator CLI's release-target commands. Foghorn
# and Helmsman do the update; nothing here touches an edge.
#
#   release_begin                     remembers the target as found, or BLOCKED
#   release_point <channel> <version> points the target at a release and sets
#                                     WANT_HELMSMAN and WANT_MIST to its versions
#   release_previous                  the newest stable release older than the
#                                     target as found
#   release_cleanup                   the release and pause as found, with the
#                                     edges back on that release
#
# The target as found is kept in STACK_RELEASE_JOURNAL until it is back, so a
# run killed before its restore stops the next one (run-disruptive.sh) with
# the repair commands.
: "${STACK_RELEASE_JOURNAL:=$STACK_REPO/.stack/staging-edge-release-open.json}"
RELEASE_NODE=$(edge_node_id "$RELEASE_EDGE")
RELEASE_FROM="" RELEASE_FROM_CHANNEL="" RELEASE_RESTORED=1 RELEASE_TOUCHED=0

release_cli() { "$STACK_VERIFY_CLI" --context "$STACK_CLI_CONTEXT" cluster releases target "$@" --manifest "$STACK_CLI_MANIFEST" </dev/null; }
release_list() { release_cli list --output json; }
release_field() { python3 "$STACK_LIB_DIR/release_targets.py" field "$1" "$RELEASE_CLUSTER" "$2"; }
release_now() { # release_now: the targets, read now, in a file
  release_list >"$STACK_STATE_DIR/release-targets-now.json" && printf '%s\n' "$STACK_STATE_DIR/release-targets-now.json"
}

release_begin() {
  local now following
  staging_disruption_allowed || { blocked 'edge releases are rolled only on the staging cluster'; return 1; }
  [ -n "$RELEASE_NODE" ] || { blocked "the node ID of $RELEASE_EDGE cannot be read"; return 1; }
  [ ! -s "$STACK_RELEASE_JOURNAL" ] || { blocked "an earlier run did not put the edge release targets back ($STACK_RELEASE_JOURNAL)"; return 1; }
  now=$(release_now) || { blocked 'the edge release targets cannot be read'; return 1; }
  RELEASE_FROM=$(release_field "$now" pinned_version) && RELEASE_FROM_CHANNEL=$(release_field "$now" channel) || { blocked "$RELEASE_CLUSTER has no release target"; return 1; }
  [ -n "$RELEASE_FROM" ] || { blocked "$RELEASE_CLUSTER follows its channel, so its release cannot be put back exactly"; return 1; }
  # `target set` publishes the release as its channel's newest, which would
  # start updates of every unpaused cluster that follows the channel.
  following=$(python3 "$STACK_LIB_DIR/release_targets.py" followers "$now")
  [ -z "$following" ] || { blocked "unpaused targets follow a channel, so other clusters would update too: $following"; return 1; }
  mkdir -p "$(dirname "$STACK_RELEASE_JOURNAL")"
  cp "$now" "$STACK_RELEASE_JOURNAL" || { blocked 'the targets as found cannot be saved'; return 1; }
  RELEASE_RESTORED=0
  echo "    $RELEASE_CLUSTER is on $RELEASE_FROM_CHANNEL/$RELEASE_FROM, paused: $(release_field "$now" paused)"
}

release_previous() {
  python3 "$STACK_LIB_DIR/release_targets.py" previous "$(dirname "$STACK_CLI_MANIFEST")/../../releases" "$RELEASE_FROM"
}

# release_want <channel> <version>: the component versions of a published release.
release_want() {
  local row
  row=$(pg quartermaster "SELECT COALESCE(components->'helmsman'->>'version', '') || '|' || COALESCE(components->'mist'->>'version', '')
    FROM quartermaster.edge_releases WHERE channel='$1' AND version='$2'")
  WANT_HELMSMAN=${row%%|*} WANT_MIST=${row#*|}
  [ -n "$WANT_HELMSMAN" ] && [ -n "$WANT_MIST" ]
}

release_point() {
  local channel=$1 version=$2 now plan paused others
  now=$(release_now) || return 1
  paused=$(release_field "$now" paused)
  plan=$(release_field "$STACK_RELEASE_JOURNAL" rollout_plan) || return 1
  local -a set=(set --cluster-id "$RELEASE_CLUSTER" --channel "$channel" --version "$version" --rollout-plan "$plan")
  [ "$paused" = true ] && set+=(--paused)
  RELEASE_TOUCHED=1
  release_cli "${set[@]}" || return 1
  if [ "$paused" = true ]; then
    # unpause also proves that no edge of any cluster can be updating.
    now=$(release_now) || return 1
    others=$(python3 "$STACK_LIB_DIR/release_targets.py" others "$now" "$RELEASE_CLUSTER") || return 1
    release_cli unpause --cluster-id "$RELEASE_CLUSTER" --confirm-checked-clusters "$others" || return 1
  fi
  release_want "$channel" "$version"
}

release_back() {
  local got
  got=$(pg "$FOGHORN_A_DB" "SELECT count(*) FROM foghorn.node_components c JOIN foghorn.node_update_state u USING (node_id)
    WHERE c.node_id='$RELEASE_NODE' AND u.phase='idle' AND
      ((c.component='helmsman' AND c.current_version='$WANT_HELMSMAN') OR (c.component='mist' AND c.current_version='$WANT_MIST'))")
  echo "    components of $RELEASE_NODE back on $RELEASE_FROM: ${got:-unknown} of 2 ($(release_row "$RELEASE_NODE"))"
  [ "$got" = 2 ]
}

# release_cleanup: fails the scenario when the target or the edge is not back.
release_cleanup() {
  local now changed
  [ "$RELEASE_RESTORED" = 0 ] || return 0
  RELEASE_RESTORED=1
  [ "$RELEASE_TOUCHED" = 1 ] || { rm -f "$STACK_RELEASE_JOURNAL"; return 0; }
  echo "    putting $RELEASE_CLUSTER back on $RELEASE_FROM_CHANNEL/$RELEASE_FROM"
  now=$(release_now)
  if [ "$(release_field "$now" pinned_version)" != "$RELEASE_FROM" ] || [ "$(release_field "$now" channel)" != "$RELEASE_FROM_CHANNEL" ]; then
    release_point "$RELEASE_FROM_CHANNEL" "$RELEASE_FROM"
  fi
  release_want "$RELEASE_FROM_CHANNEL" "$RELEASE_FROM"
  # An edge still on the other release needs an unpaused target to come back.
  eventually "${STACK_RELEASE_BACK_SECONDS:-1500}" "the edge is back on $RELEASE_FROM" release_back
  if [ "$(release_field "$STACK_RELEASE_JOURNAL" paused)" = true ]; then
    now=$(release_now)
    [ "$(release_field "$now" paused)" = true ] || release_cli pause --cluster-id "$RELEASE_CLUSTER"
  fi
  now=$(release_now) && changed=$(python3 "$STACK_LIB_DIR/release_targets.py" changes "$STACK_RELEASE_JOURNAL" "$now") || changed='the edge release targets cannot be read'
  if [ -n "$changed" ]; then
    fail "the edge release targets are as they were found: $changed"
    return 1
  fi
  release_back >/dev/null || return 1
  rm -f "$STACK_RELEASE_JOURNAL"
  pass "the edge and its release target are as they were found"
}
