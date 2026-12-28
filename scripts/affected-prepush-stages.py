#!/usr/bin/env python3
"""Prints the verify-prepush stages a change can affect, one per line.

usage: affected-prepush-stages.py [--repo DIR] [--base REF] STAGE[+SETUP]...

STAGE[+SETUP]... is VERIFY_PREPUSH_STAGES. A stage runs the checks of one or
more CI jobs, so it is affected when the path filters of .github/workflows/ci.yml
would run one of those jobs for the change since the merge base with master
(scripts/stack/tags.py: committed, uncommitted and untracked files). Where CI
would run the Yugabyte contracts of single services, verify-yugabyte-contracts
is replaced by verify-yugabyte-service-<service>. A stage this script does not
know is always printed, and so is every stage when nothing changed. Which filter
selected each stage goes to stderr.
"""
import argparse
import json
import os
import re
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(ROOT, "scripts", "stack"))
import tags  # noqa: E402

# Stages whose CI job is not verify-<job>; the audit's job runs on every push.
JOB_OF_STAGE = {"verify-sdks": "sdk", "verify-yugabyte-contracts": "database-yugabyte"}
EXPLAIN_AUDIT = "verify-yugabyte-explain-audit"


def path_filters(workflow):
    """filter name -> its globs, from the paths-filter step."""
    filters, name = {}, None
    block = workflow[workflow.index("filters: |"):]
    for line in block.split("\n")[1:]:
        header = re.match(r" {12}(\w+):$", line)
        entry = re.match(r" {14}- '([^']+)'$", line)
        if header:
            name = header.group(1)
            filters[name] = []
        elif entry:
            filters[name].append(entry.group(1))
        elif line.strip() and not line.strip().startswith("#"):
            break
    return filters


def job_filters(workflow, job):
    """The filters whose match runs a CI job, or None when it has no such condition."""
    body = re.search(rf"^  {re.escape(job)}:\n((?:    .*\n|\n)*)", workflow, re.M)
    condition = body and re.search(r"^    if: (.*)$", body.group(1), re.M)
    return re.findall(r"needs\.changes\.outputs\.(\w+) == 'true'", condition.group(1)) or None if condition else None


def matches(path, glob_):
    pattern = re.escape(glob_).replace(r"\*\*/", "(?:.*/)?").replace(r"\*\*", ".*").replace(r"\*", "[^/]*")
    return re.fullmatch(pattern, path) is not None


def affected(workflow, stages, paths):
    """[(stage spec, why)]"""
    filters = path_filters(workflow)
    hit = {name: next((p for p in paths for g in globs if matches(p, g)), None) for name, globs in filters.items()}
    services = json.loads(re.search(r"YUGABYTE_SERVICE_FILTERS: '(\{.*\})'", workflow).group(1))
    selected = []
    for spec in stages:
        stage = spec.split("+")[0]
        if stage == EXPLAIN_AUDIT:
            names = ["database", "yugabyte_core", *services]
            hit["explainaudit"] = next((p for p in paths if p.startswith("scripts/explainaudit/")), None)
            names.append("explainaudit")
        else:
            names = job_filters(workflow, JOB_OF_STAGE.get(stage, stage.removeprefix("verify-")))
        if not paths or names is None or any(n not in hit for n in names):
            selected.append((spec, "no change to select by" if not paths else "no CI path filter"))
            continue
        name = next((n for n in names if hit[n]), None)
        if name:
            selected.append((spec, f"{name}: {hit[name]}"))
        elif stage == "verify-yugabyte-contracts":
            selected += [(f"verify-yugabyte-service-{s}", f"{n}: {hit[n]}") for n, s in services.items() if hit[n]]
    return selected


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--repo", default=ROOT)
    parser.add_argument("--base")
    parser.add_argument("stages", nargs="+")
    args = parser.parse_args()
    with open(os.path.join(args.repo, ".github/workflows/ci.yml")) as f:
        workflow = f.read()
    paths = tags.changed_paths(args.repo, tags.merge_base(args.repo, args.base))
    selected = affected(workflow, args.stages, paths)
    print(f"verify-affected: {len(selected)} stages for {len(paths)} changed paths; "
          f"make verify-prepush runs all {len(args.stages)}", file=sys.stderr)
    for spec, why in selected:
        print(f"  {spec.split('+')[0]} ({why})", file=sys.stderr)
        print(spec)
    return 0


if __name__ == "__main__":
    sys.exit(main())
