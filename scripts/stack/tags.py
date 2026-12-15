#!/usr/bin/env python3
"""Which services a stack scenario exercises, and which scenarios a change
needs (scenarios/list.sh STACK_SCENARIOS=affected and smoke).

Every scenario declares
  # services: <service> ...
from SERVICES. A scenario's text naming a service (references()) must be
declared, so the declaration cannot fall behind the scenario
(test_list.sh). A change selects every default scenario declaring a service
its paths map to in affected.tsv, every scenario file it changes, and the
smoke set; a path mapped to "all", or to nothing, selects every default
scenario. Affected-only runs are for the development loop: an rc or a done
claim takes the full default set.

  tags.py refs <scenario file>            services the scenario's text names
  tags.py affected <scenarios dir> [base] scenario numbers a change needs,
                                          comma-separated; the change is the
                                          diff from the merge base with base
                                          (default master) to the working tree
"""
import fnmatch
import glob
import os
import re
import subprocess
import sys

SMOKE = ("01", "05", "06", "07", "47", "112")

# service -> pattern of a scenario's text that exercises it
RULES = {
    "bridge": r"\bgql(_session)?\b|BRIDGE_|\bbridge\b|graphql",
    "commodore": r"commodore|create_stream|createStream",
    "foghorn": r"foghorn|FOGHORN_|media_at|every_replica|placement|\bdvr\b|clip",
    "edge": r"\bedge|EDGE_|helmsman|\bmist|publish|rtmp|\bsrt\b|\bhls\b|whep",
    "quartermaster": r"quartermaster|register_account|bootstrap|enrol",
    "purser": r"purser|billing|prepaid|\btier\b|invoice|wallet|x402",
    "periscope": r"periscope|\bch \"|\bch '|clickhouse|analytics",
    "decklog": r"decklog|kafka|firehose",
    "signalman": r"signalman|websocket|\bws\b|_ws_|subscription",
    "bosun": r"webhook|saw_event|bosun",
    "skipper": r"skipper|consultant|\bmcp\b",
    "network-observer": r"network[-_ ]observ",
    "livepeer": r"livepeer|transcod|ladder|rendition|orchestrator|\bvod\b",
    "cli": r"operator_cli|bin/cli|cli-context|\bcli\b",
    "sdk": r"\bsdk|npm_api",
    "player": r"npm_player|playback-browser|external.player|playwright",
}
SERVICES = tuple(RULES)
HEADER = re.compile(r"^# services: *(.*)$", re.M)
HERE = os.path.dirname(os.path.abspath(__file__))


def references(text):
    return {s for s, rule in RULES.items() if re.search(rule, text, re.I)}


def declared(text):
    """The declared services, or None without exactly one services line."""
    lines = HEADER.findall(text)
    if len(lines) != 1:
        return None
    return set(lines[0].split())


def load_map(path=os.path.join(HERE, "affected.tsv")):
    rules = []
    with open(path) as f:
        for line in f:
            line = line.rstrip("\n")
            if not line or line.startswith("#"):
                continue
            glob_, services = line.split("\t")
            rules.append((glob_, services.split()))
    return rules


def services_of(paths, rules):
    """(services, scenario numbers, everything) for changed paths: the first
    matching rule of each path decides; an unmatched path means everything."""
    services, numbers, everything = set(), set(), False
    for p in paths:
        for glob_, mapped in rules:
            if fnmatch.fnmatch(p, glob_):
                if "all" in mapped:
                    everything = True
                elif "scenario" in mapped:
                    m = re.match(r"(\d+)-", os.path.basename(p))
                    if m:
                        numbers.add(m.group(1))
                else:
                    services.update(s for s in mapped if s != "smoke")
                break
        else:
            everything = True
    if os.environ.get("MIST_SOURCE_DIR"):
        services.update(("edge", "livepeer"))
    return services, numbers, everything


def select(scenarios_dir, paths, rules):
    services, numbers, everything = services_of(paths, rules)
    chosen = set(SMOKE) | numbers
    for f in glob.glob(os.path.join(scenarios_dir, "[0-9]*-*.sh")):
        text = open(f).read()
        if not re.search(r"^# stack-scenario: default$", text, re.M):
            continue
        n = os.path.basename(f).split("-")[0]
        if everything or (declared(text) or set()) & services:
            chosen.add(n)
    return sorted(chosen, key=int)


def changed_paths(base):
    repo = os.path.dirname(os.path.dirname(HERE))
    merge = subprocess.run(["git", "-C", repo, "merge-base", base, "HEAD"], capture_output=True, text=True)
    if merge.returncode != 0:
        raise SystemExit(f"tags.py: no merge base with {base}: {merge.stderr.strip()}")
    out = subprocess.run(["git", "-C", repo, "diff", "--name-only", merge.stdout.strip()],
                         capture_output=True, text=True, check=True).stdout.split()
    untracked = subprocess.run(["git", "-C", repo, "ls-files", "--others", "--exclude-standard"],
                               capture_output=True, text=True, check=True).stdout.split()
    return sorted(set(out) | set(untracked))


def main(argv):
    if len(argv) == 2 and argv[0] == "refs":
        print(" ".join(sorted(references(open(argv[1]).read()))))
        return 0
    if len(argv) in (2, 3) and argv[0] == "affected":
        paths = changed_paths(argv[2] if len(argv) == 3 else "master")
        print(",".join(select(argv[1], paths, load_map())))
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
