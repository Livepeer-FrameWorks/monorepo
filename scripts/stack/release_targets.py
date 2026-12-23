#!/usr/bin/env python3
"""Compares two `cluster releases target list --output json` documents.

  release_targets.py changes <before.json> <after.json>
      prints each edge release target that differs, with the command that puts
      it back
  release_targets.py field <list.json> <cluster id> <field>
      one value of one target (true/false for booleans)
  release_targets.py others <list.json> <cluster id>
      the other manifest clusters `target unpause --confirm-checked-clusters`
      wants named: unpaused, and on the same version or following a channel
  release_targets.py followers <list.json>
      every unpaused target that follows a channel
  release_targets.py previous <gitops releases dir> <version>
      the newest stable release older than <version>'s own stable release
"""
import json
import os
import re
import sys

FIELDS = ("channel", "pinned_version", "follows_channel", "paused", "rollout_plan")


def load(path):
    with open(path) as f:
        document = json.load(f)
    rows = document if isinstance(document, list) else document.get("targets")
    return {row["cluster_id"]: row for row in rows or []}


def describe(row):
    if row is None:
        return "missing"
    release = f"{row.get('channel')}/{row.get('pinned_version') or 'latest'}"
    return f"{release} {'paused' if row.get('paused') else 'unpaused'}"


def repair(cluster, before, after):
    if before is None:
        return "no command removes a target; pause it: " + repair(cluster, {**after, "paused": True}, after)
    same_release = after is not None and all(before.get(k) == after.get(k) for k in FIELDS if k != "paused")
    # The manifest is named because an operator's context may name no cluster.
    command = f"frameworks --context {os.environ.get('STACK_CLI_CONTEXT', 'staging')} cluster releases target"
    manifest = f" --manifest {os.environ.get('STACK_CLI_MANIFEST', '<cluster.yaml>')}"
    if same_release and before.get("paused"):
        return f"{command} pause --cluster-id {cluster}{manifest}"
    if same_release:
        return f"{command} unpause --cluster-id {cluster}{manifest}"
    words = [command, "set", "--cluster-id", cluster, "--channel", before["channel"]]
    was_paused = before.get("paused")
    now_paused = after is None or after.get("paused")
    if before.get("pinned_version"):
        words += ["--version", before["pinned_version"]]
    words += ["--rollout-plan", "'" + json.dumps(before.get("rollout_plan") or {}) + "'"]
    if now_paused:
        words.append("--paused")
    steps = [" ".join(words) + manifest]
    if now_paused:
        steps.append(f"{command} unpause --cluster-id {cluster}{manifest}")
    if was_paused:
        # A paused target would leave the edges on the other release.
        steps.append("wait until `cluster edges rollout status` reports its edges converged")
        steps.append(f"{command} pause --cluster-id {cluster}{manifest}")
    return ", then ".join(steps)


def changes(before, after):
    for cluster in sorted(set(before) | set(after)):
        old, new = before.get(cluster), after.get(cluster)
        if old and new and all(old.get(k) == new.get(k) for k in FIELDS):
            continue
        yield (f"the edge release target of {cluster} is {describe(new)}, it was {describe(old)}. "
               f"Repair: {repair(cluster, old, new)}")


def others(rows, cluster):
    own = rows[cluster]
    names = sorted(
        name for name, row in rows.items()
        if name != cluster and row.get("in_manifest", True) and not row.get("paused")
        and (row.get("follows_channel") or not row.get("pinned_version") or row["pinned_version"] == own.get("pinned_version"))
    )
    return ",".join(names) or "none"


def followers(rows):
    return " ".join(sorted(
        name for name, row in rows.items()
        if not row.get("paused") and (row.get("follows_channel") or not row.get("pinned_version"))
    ))


def previous(releases, version):
    base = re.match(r"v(\d+)\.(\d+)\.(\d+)", version)
    if not base:
        return None
    limit = tuple(map(int, base.groups()))
    found = [tuple(map(int, m.groups())) for m in
             (re.fullmatch(r"v(\d+)\.(\d+)\.(\d+)\.yaml", name) for name in os.listdir(releases)) if m]
    older = [release for release in found if release < limit]
    return "v" + ".".join(map(str, max(older))) if older else None


def main(argv):
    if len(argv) == 3 and argv[0] == "changes":
        for line in changes(load(argv[1]), load(argv[2])):
            print(line)
        return 0
    if len(argv) == 4 and argv[0] == "field":
        value = load(argv[1])[argv[2]].get(argv[3], "")
        print(json.dumps(value) if not isinstance(value, str) else value)
        return 0
    if len(argv) == 3 and argv[0] == "others":
        print(others(load(argv[1]), argv[2]))
        return 0
    if len(argv) == 2 and argv[0] == "followers":
        print(followers(load(argv[1])))
        return 0
    if len(argv) == 3 and argv[0] == "previous":
        release = previous(argv[1], argv[2])
        if release is None:
            return 1
        print(release)
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
