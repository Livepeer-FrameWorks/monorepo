#!/usr/bin/env python3
"""Which services a stack scenario exercises, and which scenarios a change
needs (STACK_SCENARIOS=affected and smoke; verify.sh without STACK_SCENARIOS).

Every scenario declares
  # services: <service> ...
from SERVICES. A scenario's text naming a service (references()) must be
declared, so the declaration cannot fall behind the scenario
(test_list.sh). A change selects the smoke set, every scenario file it
changes, and every default scenario one of its paths reaches. affected.tsv
says how each path reaches the stack; the import graph, the use of the
scripts/stack helpers and the compose services are read from the source when
the selection is made. A path nothing maps selects every default scenario, and
so does the absence of any change.

  tags.py refs <scenario file>            services the scenario's text names
  tags.py affected <scenarios dir> [base] scenario numbers a change needs,
                                          comma-separated; why, on stderr. The
                                          change is the diff from the merge
                                          base with base to the working tree.
                                          base is master by default; in a
                                          remote-dev workspace, the point of
                                          master the synced checkout started
                                          from (scripts/remote-dev.sh)
"""
import collections
import fnmatch
import functools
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
    "lookout": r"lookout",
    "chandler": r"chandler|\bthumbnail|_thumbnails|poster|sprite",
    "privateer": r"privateer",
    "network-observer": r"network[-_ ]observ",
    "livepeer": r"livepeer|transcod|ladder|rendition|orchestrator|\bvod\b",
    "cli": r"operator_cli|bin/cli|cli-context|\bcli\b",
    "sdk": r"\bsdk|npm_api",
    "player": r"npm_player|playback-browser|external.player|playwright",
}
SERVICES = tuple(RULES)
HEADER = re.compile(r"^# services: *(.*)$", re.M)
HERE = os.path.dirname(os.path.abspath(__file__))
STACK = "scripts/stack/"
SCENARIOS = STACK + "scenarios/"
COMPOSE = ("docker-compose.yml", "docker-compose.stack.yml")
# Databases whose service has another name, or is not in the stack.
DATABASES = {"network_observer": "network-observer", "navigator": None, "listmonk": None, "chatwoot": None}
# How a mapping other than a service or a scenario number is resolved.
WORDS = ("all", "smoke", "scenario", "go", "helper", "compose", "database")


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
            glob_, mapped = line.split("\t")
            mapped = mapped.split()
            unknown = [m for m in mapped if m not in WORDS and m not in RULES and not m.isdigit()]
            if unknown:
                raise SystemExit(f"tags.py: {path}: {glob_} maps to unknown {unknown}")
            rules.append((glob_, mapped))
    return rules


def git(repo, *args):
    return subprocess.run(["git", "-C", repo, *args], capture_output=True, text=True, errors="replace")


def without_comments(text):
    return "\n".join(line for line in text.split("\n") if not re.match(r"\s*(#|//)", line))


def shell_units(text):
    """{function name: body, "": the rest} of a shell file, comments left out.
    A body ends at the first closing brace in column 0."""
    units, rest, name = collections.defaultdict(str), [], None
    for line in without_comments(text).split("\n"):
        start = re.match(r"([A-Za-z_][\w-]*)\(\) *[{(]", line) if name is None else None
        if start:
            name = start.group(1)
            units[name] += line + "\n"
            if re.search(r"[})]\s*$", line):
                name = None
        elif name is not None:
            units[name] += line + "\n"
            if re.match(r"[})]", line):
                name = None
        elif line.strip():
            rest.append(line)
    units[""] = "\n".join(rest)
    return dict(units)


def whole_file(text):
    return {"": without_comments(text)}


def compose_blocks(text):
    """{service: block, "": everything outside services} of a compose file."""
    blocks, section, name = collections.defaultdict(str), "", ""
    for line in without_comments(text).split("\n"):
        if re.match(r"\S", line):
            section, name = line.split(":")[0], ""
        elif section == "services" and re.match(r"  [\w-]+:", line):
            name = line.strip().split(":")[0]
        if line.strip():
            blocks[name] += line + "\n"
    return dict(blocks)


class Reach:
    """What one path reaches in the running stack."""

    def __init__(self):
        self.services, self.numbers, self.everything, self.notes = set(), set(), None, []

    def add(self, other):
        self.services |= other.services
        self.numbers |= other.numbers
        self.everything = self.everything or other.everything
        self.notes += other.notes


class Selector:
    def __init__(self, repo, rules, base=None):
        self.repo, self.rules, self.base = repo, rules, base

    # The tree

    @functools.cached_property
    def files(self):
        out = git(self.repo, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
        if out.returncode != 0:
            raise SystemExit(f"tags.py: {out.stderr.strip()}")
        return sorted({p for p in out.stdout.split("\0") if p and os.path.isfile(os.path.join(self.repo, p))})

    @functools.lru_cache(maxsize=None)
    def read(self, path):
        try:
            with open(os.path.join(self.repo, path), errors="replace") as f:
                return f.read()
        except (FileNotFoundError, IsADirectoryError):
            return ""

    def before(self, path):
        """The file at the base of the change; "" when it did not exist or the base is unknown."""
        return git(self.repo, "show", f"{self.base}:{path}").stdout if self.base else ""

    def changed_units(self, path, split):
        old, new = split(self.before(path)), split(self.read(path))
        return {u for u in old.keys() | new.keys() if old.get(u, "").strip() != new.get(u, "").strip()}

    # Go: a package reaches what the packages importing it are built into

    @functools.cached_property
    def modules(self):
        """Module name -> its directory, longest name first."""
        found = {}
        for p in self.files:
            if os.path.basename(p) == "go.mod":
                name = re.search(r"^module\s+(\S+)", self.read(p), re.M)
                if name:
                    found[name.group(1)] = os.path.dirname(p)
        return dict(sorted(found.items(), key=lambda m: -len(m[0])))

    def package_dir(self, name):
        for module, directory in self.modules.items():
            if name == module or name.startswith(module + "/"):
                return os.path.join(directory, name[len(module) + 1:]).rstrip("/")
        return None

    @functools.cached_property
    def sources(self):
        """The Go files the stack can build: not the tests."""
        return [p for p in self.files if p.endswith(".go") and not p.endswith("_test.go")]

    @functools.cached_property
    def importers(self):
        """Package directory -> directories whose non-test files import it."""
        found = collections.defaultdict(set)
        for p in self.sources:
            for block in re.finditer(r'^import\s*(?:\((.*?)^\)|([^\n(]*"[^"\n]+"))', self.read(p), re.M | re.S):
                for name in re.findall(r'"([^"\n]+)"', block.group(1) or block.group(2)):
                    directory = self.package_dir(name)
                    if directory is not None:
                        found[directory].add(os.path.dirname(p))
        return found

    def go(self, path):
        packages = {os.path.dirname(p) for p in self.sources}
        directory = os.path.dirname(path)
        generated = path.endswith(".proto") and re.search(
            r'^option go_package = "([^;"]+)', self.read(path) or self.before(path), re.M)
        if generated:
            directory = self.package_dir(generated.group(1))
            if directory is None:
                return None
        elif path.endswith(".go"):
            if directory not in packages:
                return Reach()  # Deleted, or only tests: nothing builds it.
        else:
            while directory and directory not in packages:
                directory = os.path.dirname(directory)
            if not directory:
                return None
        seen, queue, reach = {directory}, [directory], Reach()
        while queue:
            for importer in self.importers.get(queue.pop(), ()):
                if importer not in seen:
                    seen.add(importer)
                    queue.append(importer)
        for source in {os.path.dirname(p): p for p in self.sources if os.path.dirname(p) in seen}.values():
            if not source.startswith("pkg/"):
                reach.add(self.mapped(source, whole=True))
        return reach

    # scripts/stack: a helper reaches the scenarios that use it

    @staticmethod
    def split(path):
        return shell_units if path.endswith(".sh") and not Selector.number(path) else whole_file

    @functools.cached_property
    def helpers(self):
        """[(file, function or "", the words of its text)] of scripts/stack; a scenario is one unit."""
        return [(p, unit, self.words(p, body)) for p in self.files
                if p.startswith(STACK) and not p.endswith((".md", ".tsv", "go.sum"))
                for unit, body in self.split(p)(self.read(p)).items()]

    @staticmethod
    def words(path, text):
        """What a text can use: file names, "/directory", imported Python
        modules and, in a shell file, every name (it may be a function)."""
        words = set(re.findall(r"[A-Za-z_][\w-]*(?:\.[A-Za-z]+)+", text)) | set(re.findall(r"/[A-Za-z_][\w-]*", text))
        words |= {"import " + m for m in re.findall(r"^\s*(?:import|from) +(\w+)", text, re.M)}
        words |= {"import " + m for m in re.findall(r"\bimport (\w+)", text)}
        return words | set(re.findall(r"\w+", text)) if path.endswith(".sh") else words

    @staticmethod
    def number(path):
        m = re.match(re.escape(SCENARIOS) + r"(\d+)-[^/]*\.sh$", path)
        return m and m.group(1)

    @functools.cached_property
    def sourced(self):
        """File names some shell file sources, whose functions others can call."""
        return {name for p in self.files if p.startswith(STACK) and p.endswith(".sh")
                for name in re.findall(r"^\s*(?:\.|source) .*?([\w.-]+\.sh)\b", self.read(p), re.M)}

    def uses(self, user, words, path, unit):
        """Whether the text of the file user, with these words, uses a unit of path."""
        name = os.path.basename(path)
        if unit:
            return unit in words and (user == path or name in self.sourced)
        if user == path:
            return False
        if name in ("main.go", "go.mod", "go.sum", "Dockerfile"):  # A module, used by its directory.
            return "/" + os.path.basename(os.path.dirname(path)) in words
        return name in words or path.endswith(".py") and "import " + name[:-3] in words

    def helper(self, path, whole):
        changed = self.split(path)(self.read(path)).keys() if whole else self.changed_units(path, self.split(path))
        test = os.path.basename(path).startswith("test_") or path.startswith(STACK + "testdata/")
        used = test or any(self.uses(p, words, path, "") for p, _, words in self.helpers
                           if not os.path.basename(p).startswith("test_"))
        reach, manual = Reach(), set()
        # Compose mounts or builds some helpers itself.
        for service, block in ((s, b) for c in COMPOSE for s, b in compose_blocks(self.read(c)).items() if s):
            if re.search(re.escape(path) + r"(?![\w.-])", block):
                used = True
                if changed:
                    reach.add(self.compose_service(service))
        if not used:
            return None
        queue = [(path, unit) for unit in changed]
        seen = set(queue)
        while queue:
            used_unit = queue.pop()
            for p, unit, words in self.helpers:
                if (p, unit) in seen or not self.uses(p, words, *used_unit):
                    continue
                seen.add((p, unit))
                number = self.number(p)
                if number:
                    (reach.numbers if number in self.defaults else manual).add(number)
                elif "helper" in (self.rule(p) or ["helper"]):
                    queue.append((p, unit))
                else:
                    through = self.mapped(p)
                    if through.everything:
                        through.everything = f"{p} uses it, and every scenario depends on that"
                    reach.add(through)
        if manual and not reach.everything:
            reach.notes.append(f"manual scenarios using {path}, not selected: {','.join(sorted(manual, key=int))}")
        return reach

    # Compose: a service's block reaches that service

    def compose_service(self, name):
        reach = Reach()
        for compose in COMPOSE:
            built = re.search(r"^\s+dockerfile: (\S+/\S+)", compose_blocks(self.read(compose)).get(name, ""), re.M)
            if built and not built.group(1).startswith(STACK):
                return self.mapped(built.group(1))
        reach.services = references(name)
        if not reach.services:
            reach.everything = f"every scenario depends on the compose service {name}"
        return reach

    def compose(self, path):
        reach = Reach()
        for unit in sorted(self.changed_units(path, compose_blocks)):
            if unit:
                reach.add(self.compose_service(unit))
            else:
                reach.everything = "it changes what every compose service shares"
        return reach

    def database(self, path):
        m = re.match(r"pkg/database/sql/(?:schema|layout|migrations|prechecks|seeds/demo/postgres(?:/two-cell)?)/([a-z_]+)[/.]", path)
        if not m:
            return None
        reach, service = Reach(), DATABASES.get(m.group(1), m.group(1))
        if service and service not in RULES:
            return None
        if service:
            reach.services.add(service)
        return reach

    # The selection

    def rule(self, path):
        return next((mapped for glob_, mapped in self.rules if fnmatch.fnmatch(path, glob_)), None)

    def mapped(self, path, whole=False):
        """What a path reaches, everything when nothing maps it; whole: as if all of a helper had changed."""
        reach = Reach()
        for word in self.rule(path) or ["unmapped"]:
            if word in ("go", "helper", "compose", "database"):
                found = self.helper(path, whole) if word == "helper" else getattr(self, word)(path)
                if found is None:
                    word = "unmapped"
                else:
                    reach.add(found)
            if word == "unmapped":
                reach.everything = "nothing maps it (affected.tsv)"
            elif word == "all":
                reach.everything = "every scenario depends on it"
            elif word == "scenario":
                reach.numbers |= {self.number(path)} & {self.number(p) for p in self.files}
            elif word.isdigit():
                reach.numbers.add(word)
            elif word in RULES:
                reach.services.add(word)
        return reach

    def reach(self, path):
        # Go tests are not in what the stack builds, except the billing runner's.
        if path.endswith("_test.go") and "stack_verify" not in self.read(path):
            return Reach()
        return self.mapped(path)

    @functools.cached_property
    def defaults(self):
        """number -> declared services of every default scenario."""
        return {self.number(p): declared(self.read(p)) or set() for p in self.files
                if self.number(p) and re.search(r"^# stack-scenario: default$", self.read(p), re.M)}

    def select(self, paths):
        """(scenario numbers, why): why is one line per reason."""
        causes, everything, notes = collections.defaultdict(list), collections.defaultdict(list), []
        for path in paths:
            reach = self.reach(path)
            notes += reach.notes
            if reach.everything:
                everything[reach.everything].append(path)
            for target in sorted(reach.services | reach.numbers):
                causes[target].append(path)
        if not paths:
            everything["there is no change to select by"] = []
        elif os.environ.get("MIST_SOURCE_DIR"):
            causes["edge"].append("MIST_SOURCE_DIR")
            causes["livepeer"].append("MIST_SOURCE_DIR")
        chosen = set(SMOKE) | {t for t in causes if t.isdigit()}
        chosen |= {n for n, services in self.defaults.items() if services & causes.keys()}
        why = []
        if everything:
            chosen |= self.defaults.keys()
            why.append(f"every default scenario ({len(self.defaults)}), because")
            why += [f"  {reason}{': ' if by else ''}{', '.join(by)}" for reason, by in everything.items()]
        else:
            why.append(f"{len(chosen & self.defaults.keys())} of {len(self.defaults)} default scenarios, "
                       "those the change can affect; STACK_SCENARIOS=default runs all")
            why.append(f"  smoke set: {','.join(SMOKE)}")
            grouped = collections.defaultdict(list)
            for target, by in causes.items():
                numbers = [target] if target.isdigit() else [n for n, s in self.defaults.items() if target in s]
                if target.isdigit() and all(self.number(p) == target for p in by):
                    by = ["the changed scenario files"]
                grouped["" if target.isdigit() else target + " ", tuple(by)] += numbers
            for (service, by), numbers in grouped.items():
                more = f" and {len(by) - 2} more" if len(by) > 2 else ""
                why.append(f"  {service}({', '.join(by[:2])}{more}): {','.join(sorted(numbers, key=int)) or 'none'}")
        return sorted(chosen, key=int), why + ["  " + n for n in notes]


def merge_base(repo, base):
    # A workspace's own master stays where its clone started, so the synced base comes first.
    for ref in [base] if base else ["refs/frameworks/synced-base", "master", "origin/master"]:
        out = git(repo, "merge-base", ref, "HEAD")
        if out.returncode == 0:
            return out.stdout.strip()
    raise SystemExit(f"tags.py: no merge base with {base or 'master'}: {out.stderr.strip()}")


def changed_paths(repo, base):
    # A renamed file changes both of its names.
    diff = git(repo, "diff", "--name-only", "--no-renames", "-z", base)
    if diff.returncode != 0:
        raise SystemExit(f"tags.py: {diff.stderr.strip()}")
    untracked = git(repo, "ls-files", "-z", "--others", "--exclude-standard").stdout
    return sorted({p for p in (diff.stdout + untracked).split("\0") if p})


def main(argv):
    if len(argv) == 2 and argv[0] == "refs":
        print(" ".join(sorted(references(open(argv[1]).read()))))
        return 0
    if len(argv) in (2, 3) and argv[0] == "affected":
        repo = os.path.dirname(os.path.dirname(HERE))
        base = merge_base(repo, argv[2] if len(argv) == 3 else None)
        numbers, why = Selector(repo, load_map(), base).select(changed_paths(repo, base))
        print("\n".join(why), file=sys.stderr)
        print(",".join(numbers))
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
