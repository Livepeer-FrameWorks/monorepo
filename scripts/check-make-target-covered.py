#!/usr/bin/env python3
"""Fails unless one make target only reruns what a set of gate stages runs.

usage: check-make-target-covered.py [-f MAKEFILE] TARGET STAGES_VARIABLE

STAGES_VARIABLE names a variable listing stages as <target>[+<setup>] (the shape
of VERIFY_PREPUSH_STAGES). TARGET is covered when it has no recipe line of its
own other than sub-make calls, and every target it depends on or calls through
$(MAKE) is reachable from those stages the same way. A gate that runs the stages
then never needs TARGET as well.

The rules come from make's own database (make -pRrq), so variables inside
prerequisites and $(MAKE) calls are expanded by make or here, recursively.
"""

from __future__ import annotations

import argparse
import os
import re
import shlex
import subprocess
import sys

VAR_REF = re.compile(r"\$[({]([A-Za-z_][A-Za-z0-9_./-]*)[)}]")
ADDPREFIX = re.compile(r"\$\(addprefix ([^,$()]*),([^$()]*)\)")
TARGET_LINE = re.compile(r"^([^\s#:=][^:=]*?):(?![:=])\s*(.*)$")
VARIABLE_LINE = re.compile(r"^([A-Za-z_][A-Za-z0-9_./-]*) [:+?]?= ?(.*)$")
SHELL_OPERATORS = {";", "&&", "||", "|", "(", ")"}


def make_database(makefile: str, cwd: str | None = None) -> str:
    if not os.path.isfile(makefile):
        sys.exit(f"{makefile}: no such makefile")
    return subprocess.run(
        ["make", "-pRrq", "-f", os.path.abspath(makefile), "__check_target_covered__"],
        cwd=cwd or os.path.dirname(os.path.abspath(makefile)),
        capture_output=True,
        text=True,
    ).stdout


def parse(database: str) -> tuple[dict[str, str], dict[str, list[str]], dict[str, list[str]]]:
    variables: dict[str, str] = {}
    prerequisites: dict[str, list[str]] = {}
    recipes: dict[str, list[str]] = {}
    current = None
    for line in database.splitlines():
        if line.startswith("\t"):
            if current is not None:
                recipes.setdefault(current, []).append(line[1:])
            continue
        # make prints "#  ..." notes between a rule and its recipe.
        if line.startswith("#"):
            continue
        current = None
        if not line:
            continue
        variable = VARIABLE_LINE.match(line)
        if variable:
            variables.setdefault(variable.group(1), variable.group(2))
            continue
        target = TARGET_LINE.match(line)
        if target and not target.group(1).startswith("."):
            for name in target.group(1).split():
                prerequisites.setdefault(name, []).extend(target.group(2).split())
                current = name
    return variables, prerequisites, recipes


def expand(text: str, variables: dict[str, str], depth: int = 0) -> str:
    """Expands $(NAME) references and $(addprefix P,LIST); other functions stay."""
    if depth > 20:
        return text
    expanded = VAR_REF.sub(
        lambda m: variables.get(m.group(1), m.group(0)) if m.group(1) != "MAKE" else m.group(0),
        text,
    )
    expanded = ADDPREFIX.sub(
        lambda m: " ".join(m.group(1) + word for word in m.group(2).split()), expanded
    )
    return expanded if expanded == text else expand(expanded, variables, depth + 1)


def make_calls(line: str) -> list[str] | None:
    """Targets a recipe line hands to $(MAKE), or None if it runs something else."""
    line = line.lstrip("@+-")
    try:
        tokens = shlex.split(line, posix=True)
    except ValueError:
        tokens = line.split()
    targets: list[str] = []
    in_make = False
    saw_make = False
    skip_next = False
    for token in tokens:
        if token in ("$(MAKE)", "${MAKE}"):
            in_make = saw_make = True
            continue
        if not in_make:
            continue
        if token in SHELL_OPERATORS or token.endswith(";"):
            in_make = False
            continue
        if skip_next:
            skip_next = False
            continue
        if token in ("-C", "-f", "-j", "-l", "-o", "-W"):
            skip_next = token != "-j"
            continue
        # Flags, variable assignments and make functions left unexpanded.
        if token.startswith("-") or "=" in token or token.isdigit() or "$(" in token or "${" in token or token.endswith(")"):
            continue
        targets.append(token)
    return targets if saw_make else None


def dependencies(target, variables, prerequisites, recipes):
    deps = [expand(p, variables) for p in prerequisites.get(target, [])]
    own = []
    for line in recipes.get(target, []):
        calls = make_calls(expand(line, variables))
        if calls is None:
            if line.strip():
                own.append(line.strip())
        else:
            deps.extend(calls)
    return [d for part in deps for d in part.split()], own


def closure(starts, variables, prerequisites, recipes):
    seen: set[str] = set()
    pending = list(starts)
    while pending:
        target = pending.pop()
        if target in seen:
            continue
        seen.add(target)
        deps, _ = dependencies(target, variables, prerequisites, recipes)
        pending.extend(deps)
    return seen


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("-f", dest="makefile", default="Makefile")
    parser.add_argument("target")
    parser.add_argument("stages_variable")
    args = parser.parse_args()

    variables, prerequisites, recipes = parse(make_database(args.makefile))
    if args.target not in prerequisites:
        print(f"{args.target}: no such target in {args.makefile}", file=sys.stderr)
        return 1
    if args.stages_variable not in variables:
        print(f"{args.stages_variable}: no such variable in {args.makefile}", file=sys.stderr)
        return 1
    stages = [
        part
        for stage in expand(variables[args.stages_variable], variables).split()
        for part in stage.split("+")
    ]
    covered = closure(stages, variables, prerequisites, recipes)
    deps, own = dependencies(args.target, variables, prerequisites, recipes)
    missing = [d for d in deps if d not in covered]
    problems = [f"runs `{line}` itself" for line in own]
    problems += [f"depends on {d}, which no {args.stages_variable} stage runs" for d in missing]
    if problems:
        print(f"{args.target} is no longer a subset of {args.stages_variable}:", file=sys.stderr)
        for problem in problems:
            print(f"  {problem}", file=sys.stderr)
        return 1
    print(f"{args.target} runs nothing that {args.stages_variable} does not.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
