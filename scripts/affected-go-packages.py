#!/usr/bin/env python3
"""Lists the Go packages whose tests a change can affect.

usage: affected-go-packages.py [--base REF] [--repo DIR]

A package is affected when a changed file lies in it, or when its test binary
(the package with its _test.go files) depends on a package a changed file lies
in, across every Go module of the repository. The change is the diff from the
merge base of HEAD and --base to the working tree, plus untracked files. The
default base is master, else origin/master; in a remote-dev workspace, the
commit of master the synced checkout started from (scripts/remote-dev.sh).

A changed file maps to the nearest enclosing package directory; go.mod and go.sum
mark their whole module. A changed file outside every package directory (an
Ansible role, a workflow, a docs page) maps to the packages whose test files
name it, by path or by base name; ansible/ and config/skipper/ map to the
packages that embed or run them (OUTSIDE_INPUTS) and their dependents.

Prints one "<module-dir> <package-dir>" line per affected package, both
repository-relative, sorted. Notes about unmapped files go to stderr.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import os
import subprocess
import sys

# Trees outside every Go module that packages read as inputs. runtimeassets
# embeds the bundle scripts/cli-embed-assets.sh stages from ansible/ and
# config/skipper/, so its importers are affected too; provisioner, ansiblerun
# and cmd run ansible-playbook against the role trees.
OUTSIDE_INPUTS = {
    "ansible/": (
        "cli/internal/runtimeassets",
        "cli/pkg/provisioner",
        "cli/pkg/ansiblerun",
        "cli/cmd",
    ),
    "config/skipper/": ("cli/internal/runtimeassets",),
}


def git(repo: str, *args: str) -> str:
    return subprocess.run(
        ["git", "-C", repo, *args], check=True, capture_output=True, text=True
    ).stdout


def merge_base(repo: str, base: str | None) -> str:
    candidates = (
        [base] if base else ["refs/frameworks/synced-base", "master", "origin/master"]
    )
    for ref in candidates:
        try:
            return git(repo, "merge-base", "HEAD", ref).strip()
        except subprocess.CalledProcessError:
            continue
    sys.exit(f"affected-go-packages: no merge base with {' or '.join(candidates)}")


def changed_files(repo: str, base: str) -> list[str]:
    files = set(git(repo, "diff", "--name-only", base).split("\n"))
    files.update(git(repo, "ls-files", "--others", "--exclude-standard").split("\n"))
    return sorted(f for f in files if f)


def strip_variant(import_path: str) -> str:
    # "x [y.test]" is x recompiled for y's test binary.
    return import_path.split(" ", 1)[0]


def list_module(repo: str, module: str) -> list[tuple[str, str, set[str]]]:
    """Returns (import path, repo-relative dir, deps) per package and test variant.

    -test adds each package's test variants, whose deps include what only its
    _test.go files import."""
    out = subprocess.run(
        [
            "go",
            "list",
            "-e",
            "-test",
            "-tags=nomsgpack",
            "-f",
            '{{.ImportPath}}\t{{.Dir}}\t{{join .Deps " "}}',
            "./...",
        ],
        cwd=os.path.join(repo, module),
        # Each module resolves its siblings through replace directives; a
        # go.work above the checkout would select other modules.
        env={**os.environ, "GOWORK": "off"},
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    entries = []
    for line in out.splitlines():
        import_path, directory, deps = (line.split("\t") + ["", ""])[:3]
        # x.test is the generated main package; its variants carry the deps.
        if not directory or import_path.endswith(".test"):
            continue
        entries.append(
            (
                strip_variant(import_path),
                os.path.relpath(directory, repo),
                {strip_variant(d) for d in deps.split()},
            )
        )
    if not entries:
        # An empty listing would select nothing and pass silently.
        sys.exit(f"affected-go-packages: go list found no packages in {module}")
    return entries


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--base", help="ref to diff against (merge base with HEAD)")
    parser.add_argument("--repo", help="repository root (default: this checkout)")
    args = parser.parse_args()

    repo = args.repo or git(os.getcwd(), "rev-parse", "--show-toplevel").strip()
    repo = os.path.realpath(repo)
    files = changed_files(repo, merge_base(repo, args.base))
    if not files:
        return 0

    modules = sorted(
        os.path.dirname(m) or "."
        for m in git(repo, "ls-files", "go.mod", "*/go.mod").split()
    )
    with concurrent.futures.ThreadPoolExecutor(max_workers=16) as pool:
        listed = dict(zip(modules, pool.map(lambda m: list_module(repo, m), modules)))

    package_dirs: dict[str, str] = {}  # dir -> import path
    module_of: dict[str, str] = {}  # dir -> module
    for module, entries in listed.items():
        for import_path, directory, _ in entries:
            package_dirs.setdefault(directory, import_path)
            module_of[directory] = module

    def enclosing_module(path: str) -> str | None:
        best = None
        for module in modules:
            prefix = "" if module == "." else module + "/"
            if path.startswith(prefix) and (best is None or len(module) > len(best)):
                best = module
        return best

    changed_imports: set[str] = set()
    changed_dirs: set[str] = set()
    whole_modules: set[str] = set()
    unmapped: list[str] = []
    for path in files:
        name = os.path.basename(path)
        if name in ("go.mod", "go.sum") and (os.path.dirname(path) or ".") in listed:
            whole_modules.add(os.path.dirname(path) or ".")
            continue
        directory = os.path.dirname(path)
        module = enclosing_module(path)
        found = None
        root = "" if module == "." else module
        while module is not None:
            if module_of.get(directory) == module:
                found = directory
                break
            if directory in ("", root):
                break
            directory = os.path.dirname(directory)
        if found is not None:
            changed_dirs.add(found)
            changed_imports.add(package_dirs[found])
            continue
        consumers = [
            consumer
            for prefix, packages in OUTSIDE_INPUTS.items()
            if path.startswith(prefix)
            for consumer in packages
            if consumer in package_dirs
        ]
        for consumer in consumers:
            changed_dirs.add(consumer)
            changed_imports.add(package_dirs[consumer])
        if not consumers:
            unmapped.append(path)

    # A file outside every package is an input of the tests that name it.
    unread: list[str] = []
    for path in unmapped:
        hits = set()
        for needle in {path, os.path.basename(path)}:
            try:
                out = git(repo, "grep", "-l", "-F", "-e", needle, "--", "*_test.go")
            except subprocess.CalledProcessError:
                out = ""
            hits.update(os.path.dirname(f) for f in out.split())
        hits &= package_dirs.keys()
        if hits:
            changed_dirs.update(hits)
        else:
            unread.append(path)
    if unread:
        shown = ", ".join(unread[:10])
        more = f" and {len(unread) - 10} more" if len(unread) > 10 else ""
        print(
            f"affected-go-packages: no Go test names {shown}{more}",
            file=sys.stderr,
        )

    affected: set[tuple[str, str]] = set()
    for module, entries in listed.items():
        for _, directory, deps in entries:
            if (
                module in whole_modules
                or directory in changed_dirs
                or (deps & changed_imports)
            ):
                affected.add((module, directory))
    for module, directory in sorted(affected):
        print(f"{module} {directory}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
