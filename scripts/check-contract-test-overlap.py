#!/usr/bin/env python3
"""Fails when a gate target runs the same real-engine test in two contracts.

usage: check-contract-test-overlap.py [-f MAKEFILE] TARGET...

Walks every target the TARGETs depend on or call through $(MAKE) (see
check-make-target-covered.py), collects each CONTRACT_GO_TEST invocation (module,
packages, -run pattern), including the migration-contract/<label> pattern targets
(MC_<label>), and matches each pattern against the Test functions declared in
those packages. A test two invocations select runs twice in one gate.
"""

from __future__ import annotations

import argparse
import collections
import glob
import importlib.util
import os
import re
import shlex
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "make_covered", os.path.join(HERE, "check-make-target-covered.py")
)
make_covered = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(make_covered)

CONTRACT = re.compile(r"(?:run-go-contract-test\.sh|\$\(CONTRACT_GO_TEST\)) (\S+) (\S+) (.*)$")
TEST_FUNC = re.compile(r"^func (Test\w+)\(", re.M)


def run_pattern(args: str) -> str | None:
    try:
        tokens = shlex.split(args)
    except ValueError:
        return None
    for i, token in enumerate(tokens):
        if token == "-run" and i + 1 < len(tokens):
            return tokens[i + 1]
        if token.startswith("-run="):
            return token[len("-run="):]
    return None


def packages(args: str) -> list[str]:
    return [t for t in args.split() if t.startswith("./")]


def test_functions(root: str, module: str, package: str) -> set[tuple[str, str]]:
    recursive = package.endswith("/...")
    base = os.path.join(root, module, package[: -len("/...")] if recursive else package)
    pattern = os.path.join(base, "**", "*_test.go") if recursive else os.path.join(base, "*_test.go")
    found = set()
    for path in glob.glob(pattern, recursive=recursive):
        with open(path, encoding="utf-8") as handle:
            for name in TEST_FUNC.findall(handle.read()):
                found.add((os.path.relpath(os.path.dirname(path), root), name))
    return found


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("-f", dest="makefile", default="Makefile")
    parser.add_argument("--root", help="tree the modules live in (default: the Makefile's directory)")
    parser.add_argument("targets", nargs="+")
    args = parser.parse_args()
    root = args.root or os.path.dirname(os.path.abspath(args.makefile))

    variables, prerequisites, recipes = make_covered.parse(make_covered.make_database(args.makefile, root))
    reached = make_covered.closure(args.targets, variables, prerequisites, recipes)

    invocations: list[tuple[str, str, str]] = []  # (label, module, arguments)
    for target in sorted(reached):
        if target.startswith("migration-contract/"):
            label = target[len("migration-contract/"):]
            contract = make_covered.expand(variables.get("MC_" + label, ""), variables)
            module, _, rest = contract.partition(" ")
            invocations.append((label, module, rest))
            continue
        for line in recipes.get(target, []):
            match = CONTRACT.search(make_covered.expand(line, variables))
            if match:
                invocations.append((match.group(2), match.group(1), match.group(3)))

    selected: dict[tuple[str, str], list[str]] = collections.defaultdict(list)
    for label, module, rest in invocations:
        pattern = run_pattern(rest)
        if not pattern:
            continue
        top = re.compile(pattern.split("/")[0])
        for package in packages(rest):
            for directory, name in test_functions(root, module, package):
                if top.search(name):
                    selected[(directory, name)].append(label)

    twice = {key: labels for key, labels in selected.items() if len(labels) > 1}
    if twice:
        print(f"{len(twice)} tests run in more than one contract of {' '.join(args.targets)}:", file=sys.stderr)
        for (directory, name), labels in sorted(twice.items()):
            print(f"  {directory} {name}: {', '.join(labels)}", file=sys.stderr)
        return 1
    print(f"{len(selected)} tests, each in one contract of {' '.join(args.targets)}.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
