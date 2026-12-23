#!/usr/bin/env python3
"""Compares two `cluster releases target list --output json` documents.

  release_targets.py changes <before.json> <after.json>
      prints each edge release target that differs, with the command that puts
      it back
  release_targets.py field <list.json> <cluster id> <field>
      one value of one target (true/false for booleans)
"""
import json
import os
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
    if before.get("pinned_version"):
        words += ["--version", before["pinned_version"]]
    words += ["--rollout-plan", "'" + json.dumps(before.get("rollout_plan") or {}) + "'"]
    if before.get("paused"):
        words.append("--paused")
    return " ".join(words) + manifest


def changes(before, after):
    for cluster in sorted(set(before) | set(after)):
        old, new = before.get(cluster), after.get(cluster)
        if old and new and all(old.get(k) == new.get(k) for k in FIELDS):
            continue
        yield (f"the edge release target of {cluster} is {describe(new)}, it was {describe(old)}. "
               f"Repair: {repair(cluster, old, new)}")


def main(argv):
    if len(argv) == 3 and argv[0] == "changes":
        for line in changes(load(argv[1]), load(argv[2])):
            print(line)
        return 0
    if len(argv) == 4 and argv[0] == "field":
        value = load(argv[1])[argv[2]].get(argv[3], "")
        print(json.dumps(value) if not isinstance(value, str) else value)
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
