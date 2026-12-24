"""Lists the staging scenarios that play back publicly as the run's own account.

On a deployed target that account is the operator's, which is unverified, so its
public playback is refused. A scenario plays back when it asks a /play address
itself or calls a lib.sh function that does, directly or through another one. A
scenario that signs up its own account sets STACK_TENANT_ID and is left out.
"""
import pathlib
import re
import sys

PLAY = re.compile(r"/play/")


def code(text):
    return "\n".join(line for line in text.splitlines() if not line.lstrip().startswith("#"))


def playback_helpers(library):
    bodies = {}
    for match in re.finditer(r"^(\w+)\(\) *([{(].*?)(?=^\w+\(\) *[{(]|\Z)", code(library), re.M | re.S):
        bodies[match[1]] = match[2]
    found = {name for name, body in bodies.items() if PLAY.search(body)}
    while True:
        more = {name for name, body in bodies.items() if name not in found and calls(body, found)}
        if not more:
            return found
        found |= more


def calls(text, names):
    return sorted(set(re.findall(r"(?<![\w$./-])[A-Za-z_]\w*(?![\w=])", text)) & names)


def offenders(directory):
    directory = pathlib.Path(directory)
    helpers = playback_helpers((directory / "lib.sh").read_text())
    for path in sorted((directory / "scenarios").glob("[0-9]*-*.sh")):
        text = path.read_text()
        if not re.search(r"^# staging: (safe$|disruptive)", text, re.M) or not re.search(r"^# tenant: run$", text, re.M):
            continue
        if re.search(r"^\s*(export )?STACK_TENANT_ID=", text, re.M):
            continue
        used = calls(code(text), helpers) + (["/play/"] if PLAY.search(code(text)) else [])
        if used:
            yield path.name, used


if __name__ == "__main__":
    bad = list(offenders(sys.argv[1]))
    for name, used in bad:
        print(f"{name} plays back as the run's account: {', '.join(used)}")
    sys.exit(bool(bad))
