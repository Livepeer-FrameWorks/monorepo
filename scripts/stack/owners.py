#!/usr/bin/env python3
"""Which scenario owns an id, from the run's ledgers (scripts/stack/lib.sh
sweep_ledger and ledger_own): stream relay ids and UUIDs, internal and
playback names, VOD, clip and recording hashes, tenants and nodes a scenario
created. Scenarios that run side by side share time windows, so the sweep and
the log check name a finding's scenario by the ids it carries.

  owners.py map <since epoch> <ledger>...            "<id>\\t<scenario>" per owned id
  owners.py ids <scenario> <since epoch> <ledger>... the scenario's own ids, one per line
"""
import json
import os
import re
import sys

SCENARIO = re.compile(r"^\d+-")


def entries(paths, since):
    """Ledger entries written at or after since, from every readable file."""
    out = []
    for path in paths:
        if not path or not os.path.exists(path):
            continue
        with open(path) as f:
            for line in f:
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                if isinstance(e, dict) and e.get("t", 0) >= since:
                    out.append(e)
    return out


def owned_ids(entry):
    """The ids one ledger entry names."""
    kind = entry.get("kind")
    if kind == "created":
        return [v for v in (entry.get("id"), entry.get("stream_uuid")) if v]
    if kind == "owned":
        return [entry["id"]] if entry.get("id") else []
    return []


def load(paths, since):
    """{id: scenario} for every id a scenario's ledger entry names. An id two
    scenarios name (a shared fixture) belongs to neither."""
    owners, shared = {}, set()
    for e in entries(paths, since):
        scenario = e.get("scenario") or ""
        if not SCENARIO.match(scenario):
            continue
        for i in owned_ids(e):
            if i in owners and owners[i] != scenario:
                shared.add(i)
            owners.setdefault(i, scenario)
    for i in shared:
        owners.pop(i, None)
    return owners


def scenario_ids(paths, scenario, since):
    owners = load(paths, since)
    return sorted(i for i, s in owners.items() if s == scenario)


def owner_of(owners, ids):
    """The scenario that owns the first owned id among ids, or None."""
    for i in ids:
        if i and i in owners:
            return owners[i]
    return None


def main(argv):
    if len(argv) >= 2 and argv[0] == "map":
        for i, s in sorted(load(argv[2:], int(argv[1])).items()):
            print(f"{i}\t{s}")
        return 0
    if len(argv) >= 3 and argv[0] == "ids":
        for i in scenario_ids(argv[3:], argv[1], int(argv[2])):
            print(i)
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
