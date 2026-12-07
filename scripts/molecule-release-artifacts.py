#!/usr/bin/env python3
"""Print the released artifacts a role's Molecule scenario reads from the environment.

Usage: molecule-release-artifacts.py <artifact-map.yaml> <role>

Reads the role's entries from the artifact map (.github/molecule-release-artifacts.yaml),
fetches the published release manifest it names, and prints one KEY=VALUE line per
environment variable, ready to append to $GITHUB_ENV. A role without entries prints
nothing. Fails when the manifest lacks an artifact or its checksum.
"""

import json
import sys
import urllib.request

import yaml


def fail(message):
    print(f"molecule-release-artifacts: {message}", file=sys.stderr)
    sys.exit(1)


def by_name(entries, name, section):
    for entry in entries or []:
        if entry.get("name") == name:
            return entry
    fail(f"release manifest has no {section} entry {name!r}")


def artifact_for_arch(entry, arch, what):
    for artifact in entry.get("artifacts") or []:
        if artifact.get("arch") == arch:
            return artifact
    fail(f"{what} has no {arch} artifact")


def mist_platform(manifest, profile, arch):
    mist = by_name(manifest.get("external_dependencies"), "mistserver", "external_dependencies")
    index = mist.get("release_index")
    if isinstance(index, str):
        index = json.loads(index)
    platform = arch.replace("-", "/", 1)
    try:
        return index["profiles"][profile]["platforms"][platform]
    except (KeyError, TypeError):
        fail(f"mistserver release index has no {profile} profile for {platform}")


def url_and_checksum(artifact, what):
    url, checksum = artifact.get("url", ""), artifact.get("checksum", "")
    if not url or not checksum:
        fail(f"{what} lacks a URL or checksum")
    return url, checksum


def main():
    if len(sys.argv) != 3:
        fail("usage: molecule-release-artifacts.py <artifact-map.yaml> <role>")
    with open(sys.argv[1], encoding="utf-8") as handle:
        artifact_map = yaml.safe_load(handle)
    entries = (artifact_map.get("roles") or {}).get(sys.argv[2]) or {}
    if not entries:
        return
    release, arch = artifact_map["release"], artifact_map["arch"]
    manifest_url = artifact_map["manifest_url"].replace("{release}", release)
    with urllib.request.urlopen(manifest_url, timeout=60) as response:
        manifest = yaml.safe_load(response.read())
    if manifest.get("platform_version") != release:
        fail(f"{manifest_url} is for {manifest.get('platform_version')!r}, not {release}")

    for prefix, source in entries.items():
        kind, _, name = source.partition(":")
        if kind == "native_binary":
            entry = by_name(manifest.get("native_binaries"), name, "native_binaries")
            url, checksum = url_and_checksum(artifact_for_arch(entry, arch, name), name)
        elif kind == "infrastructure":
            entry = by_name(manifest.get("infrastructure"), name, "infrastructure")
            url, checksum = url_and_checksum(artifact_for_arch(entry, arch, name), name)
        elif kind == "mistserver":
            artifact = mist_platform(manifest, name, arch).get("artifact") or {}
            url, checksum = url_and_checksum(artifact, f"mistserver {name}")
        elif kind == "mistserver_host":
            host = mist_platform(manifest, name, arch).get("host") or {}
            print(f"{prefix}_PACKAGES={json.dumps(host.get('system_packages') or [])}")
            print(f"{prefix}_PACKAGE_MANAGER={host.get('package_manager', '')}")
            continue
        else:
            fail(f"{prefix}: unknown source kind {kind!r}")
        print(f"{prefix}_URL={url}")
        print(f"{prefix}_CHECKSUM={checksum}")


if __name__ == "__main__":
    main()
