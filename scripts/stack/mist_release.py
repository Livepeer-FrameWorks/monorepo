#!/usr/bin/env python3
"""Mist release facts scenario 09 needs to roll an edge between two releases.

previous: picks the Mist release to roll from and prints "<tag> <url> <checksum>".
pages:    checks that /dev/shm holds the statistics pages a Mist release creates.
"""

import argparse
import re
import sys
import urllib.error
import urllib.request

TAG = re.compile(r"^v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?$")
REVISION = re.compile(r"^[0-9a-f]{40}(-dirty)?$")
# From this release Mist lists its numbered statistics segments in an index;
# every older one keeps its statistics on the single page MstStat.
FIRST_INDEXED = (0, 3, 43, 0)


def version_key(version):
    """A comparable key for a tag or `git describe` version, else None."""
    m = TAG.match(version)
    return tuple(int(part or 0) for part in m.groups()) if m else None


def fetch(url):
    """The body of url, or None when the server answers 404."""
    try:
        with urllib.request.urlopen(url, timeout=60) as r:
            return r.read().decode()
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return None
        raise


def mist_release(manifest, arch):
    """(tag, source revision, artifact url, checksum) of a release manifest's Mist."""
    external = selected = False
    artifact = tag = revision = url = checksum = ""
    for line in manifest.splitlines():
        if re.match(r"^[^ #]", line):
            external = line.startswith("external_dependencies:")
        if not external:
            continue
        if line.startswith("  - name: "):
            selected = line.split()[2] == "mistserver"
        if not selected:
            continue
        key, _, value = line.strip().partition(": ")
        value = value.strip().strip('"')
        if line.startswith("    release_tag:"):
            tag = value
        elif line.startswith("    release_index:"):
            m = re.search(r'"source_revision":"([0-9a-f]{40})"', value)
            revision = m.group(1) if m else ""
        elif key == "- name":
            artifact = value
        elif key == "url" and artifact == f"mistserver-linux-{arch}-{tag}.tar.gz":
            url = value
        elif key == "checksum" and artifact == f"mistserver-linux-{arch}-{tag}.tar.gz":
            checksum = value
    return tag, revision, url, checksum


def older(tag, revision, build):
    """Whether a released Mist is another, older build than the one under test.
    A source build reports its commit, which names no order, so any release of
    another commit counts as older."""
    if REVISION.match(build):
        return revision != build
    return version_key(tag) < version_key(build)


def previous(gitops, catalog, arch, build):
    """The newest released Mist, up to the stable channel's, older than build."""
    if not REVISION.match(build) and not version_key(build):
        raise ValueError(f"the build under test reports no usable Mist version ({build!r})")
    channel = fetch(f"{gitops}/channels/stable.yaml") or ""
    m = re.search(r"^platform_version: *\"?([^\s\"]+)", channel, re.M)
    if not m or not version_key(m.group(1)):
        raise ValueError(f"no stable channel version at {gitops}")
    stable = version_key(m.group(1))
    with open(catalog, encoding="utf-8") as f:
        declared = set(re.findall(r"^  - version: (v\d+\.\d+\.\d+)\s*$", f.read(), re.M))
    declared.add(m.group(1))
    for platform in sorted((v for v in declared if version_key(v) <= stable), key=version_key, reverse=True):
        manifest = fetch(f"{gitops}/releases/{platform}.yaml")
        if manifest is None:
            continue
        tag, revision, url, checksum = mist_release(manifest, arch)
        if not version_key(tag):
            raise ValueError(f"{platform} names no Mist release")
        if not older(tag, revision, build):
            continue
        if not url or not checksum:
            raise ValueError(f"{platform} has no linux/{arch} artifact for Mist {tag}")
        return tag, url, checksum, revision
    raise ValueError(f"no release up to {m.group(1)} ships a Mist older than the build under test ({build})")


def is_release(version, tag, revision):
    """Whether the version a Mist reports is the release tag, built from revision.
    A build that did not see its own tag reports the tag before it and its commit."""
    commit = re.match(r"^v?\d+\.\d+\.\d+-\d+-g([0-9a-f]{7,40})$", version)
    return version == tag or bool(commit and revision.startswith(commit.group(1)))


def pages_match(tag, names):
    """Whether the shared pages are exactly the statistics layout tag creates."""
    single = "MstStat" in names
    index = "MstStatIdx" in names
    segment = any(re.match(r"^MstStat\.\d+$", name) for name in names)
    if version_key(tag) >= FIRST_INDEXED:
        return index and segment and not single
    return single and not index and not segment


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    p = sub.add_parser("previous")
    for name in ("gitops", "catalog", "arch", "build"):
        p.add_argument(f"--{name}", required=True)
    p = sub.add_parser("pages", help="reads the page names from stdin")
    p.add_argument("tag")
    p = sub.add_parser("is-release")
    for name in ("version", "tag", "revision"):
        p.add_argument(name)
    args = parser.parse_args()
    if args.command == "is-release":
        return 0 if is_release(args.version, args.tag, args.revision) else 1
    if args.command == "pages":
        return 0 if pages_match(args.tag, set(sys.stdin.read().split())) else 1
    try:
        print(*previous(args.gitops, args.catalog, args.arch, args.build))
    except (OSError, ValueError) as e:
        print(f"    {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
