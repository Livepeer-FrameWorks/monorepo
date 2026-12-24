#!/usr/bin/env python3
"""Tells whether a run's target is the FrameWorks staging cluster.

Scenarios declared "# staging: disruptive" stop services and cut networks, so
they run only where this check passes. The identity comes from the gitops
cluster manifest, and everything the run would act on has to agree with it:

  staging_guard.py manifest <cluster.yaml>
      the manifest is clusters/staging/cluster.yaml and declares staging's
      profile, registry owner and root domain
  staging_guard.py target
      the manifest in STACK_CLI_MANIFEST passes, every endpoint of the
      environment is a name under staging's root domain, the service map is the
      one `cluster stack-target` wrote beside this manifest's target.env, and
      the CLI context (STACK_CLI_CONTEXT_FILE, `context show --output json`)
      belongs to staging

Exit 0 when it is staging; exit 1 with every reason on stderr otherwise.
"""

import json
import os
import pathlib
import re
import sys
from urllib.parse import urlsplit

IDENTITY = {
    "profile": "staging",
    "registry_owner": "frameworks-gitops-staging",
    "root_domain": "staging.frameworks.network",
}
CLUSTER = "staging"
PLATFORM_DOMAIN = "frameworks.network"
URL_NAMES = (
    "BRIDGE_URL", "BRIDGE_GRAPHQL_URL", "BRIDGE_WS_URL", "CHANDLER_URL",
    "FOGHORN_A_URL", "FOGHORN_A_URLS", "FOGHORN_B_URL", "FOGHORN_B_URLS",
    "EDGE_A_RTMP", "EDGE_B_RTMP",
)
HOST_NAMES = ("EDGE_A_HOST", "EDGE_B_HOST")
REQUIRED = ("BRIDGE_URL", "FOGHORN_A_URL", "FOGHORN_B_URL", "EDGE_A_HOST", "EDGE_B_HOST")


def scalar(text, key):
    """A top-level scalar of a YAML mapping; None when absent or repeated."""
    found = re.findall(rf"^{re.escape(key)}:[ \t]*(.*)$", text, re.M)
    if len(found) != 1:
        return None
    value = re.sub(r"\s+#.*$", "", found[0]).strip()
    return value[1:-1] if len(value) > 1 and value[0] == value[-1] and value[0] in "\"'" else value


def cluster_ids(text):
    block = re.search(r"^clusters:[ \t]*\n((?:[ \t].*\n|\n)*)", text + "\n", re.M)
    return set(re.findall(r"^  ([A-Za-z0-9._-]+):", block.group(1), re.M)) if block else set()


def manifest_findings(path):
    if not path:
        return ["no cluster manifest (STACK_CLI_MANIFEST is unset)"], ""
    file = pathlib.Path(path)
    try:
        text = file.read_text()
        real = file.resolve(strict=True)
    except OSError as error:
        return [f"the cluster manifest is unreadable: {error}"], ""
    findings = []
    if real.name != "cluster.yaml" or real.parent.name != CLUSTER or real.parent.parent.name != "clusters":
        findings.append(f"the manifest is {real}, not clusters/{CLUSTER}/cluster.yaml")
    for key, want in IDENTITY.items():
        got = scalar(text, key)
        if got != want:
            findings.append(f"the manifest's {key} is {got or 'missing'}, staging's is {want}")
    return findings, text


def under(host, domain):
    return bool(host) and (host == domain or host.endswith("." + domain))


def in_staging(host):
    return under(host, IDENTITY["root_domain"])


def host_of(url):
    try:
        return urlsplit(url if "://" in url else "//" + url).hostname or ""
    except ValueError:
        return ""


def context_manifest(gitops):
    """The manifest path the CLI resolves (cli/pkg/inventory/resolve.go): that
    of a local gitops checkout is joined to local_path, also when absolute."""
    if gitops.get("source") != "local":
        return gitops["manifest_path"]
    if not gitops.get("local_path"):
        return ""
    return f"{gitops['local_path']}/{gitops['manifest_path']}"


def context_findings(context, text):
    """The CLI context must name staging at least once and nothing else ever.

    An operator's staging context may have no cluster_id: commands that need
    one select the manifest explicitly.
    """
    findings, named = [], False
    cluster = context.get("cluster_id") or ""
    if cluster:
        named = cluster in cluster_ids(text)
        if not named:
            findings.append(f"the CLI context points at cluster {cluster}, which the manifest does not have")
    gitops = context.get("gitops") or {}
    if gitops.get("cluster"):
        if gitops["cluster"] == CLUSTER:
            named = True
        else:
            findings.append(f"the CLI context's gitops cluster is {gitops['cluster']}")
    if gitops.get("manifest_path"):
        path = context_manifest(gitops)
        if manifest_findings(path)[0]:
            findings.append(f"the CLI context's manifest is {path or gitops['manifest_path']}")
        else:
            named = True
    for name, value in sorted((context.get("endpoints") or {}).items()):
        host = host_of(value) if isinstance(value, str) else ""
        if in_staging(host):
            named = True
        elif under(host, PLATFORM_DOMAIN):
            findings.append(f"the CLI context's {name} is {value}")
    if not findings and not named:
        findings.append("nothing in the CLI context names staging (frameworks context set-gitops-cluster)")
    return findings


def target_findings(env):
    manifest = env.get("STACK_CLI_MANIFEST", "")
    findings, text = manifest_findings(manifest)
    for name in REQUIRED:
        if not env.get(name):
            findings.append(f"{name} is unset")
    for name in URL_NAMES:
        for url in env.get(name, "").split():
            if not in_staging(host_of(url)):
                findings.append(f"{name} {url} is outside {IDENTITY['root_domain']}")
    for name in HOST_NAMES:
        if env.get(name) and not in_staging(env[name]):
            findings.append(f"{name} {env[name]} is outside {IDENTITY['root_domain']}")

    service_map = pathlib.Path(env.get("STAGING_SERVICE_MAP_FILE") or "/nonexistent")
    described = service_map.parent / "target.env"
    try:
        if not service_map.read_text().strip():
            raise OSError(f"{service_map} is empty")
        written = dict(re.findall(r"^([A-Z0-9_]+)='(.*)'$", described.read_text(), re.M))
    except OSError as error:
        findings.append(f"the service map is not one that cluster stack-target wrote: {error}")
    else:
        for name in ("STACK_CLI_MANIFEST", "STAGING_SERVICE_MAP_FILE"):
            if written.get(name) != env.get(name):
                findings.append(f"{name} differs from the target description in {described}")

    try:
        context = json.loads(pathlib.Path(env.get("STACK_CLI_CONTEXT_FILE") or "/nonexistent").read_text())
        if not isinstance(context, dict):
            raise ValueError("not an object")
    except (OSError, ValueError) as error:
        findings.append(f"the CLI context is unreadable: {error}")
    else:
        findings += context_findings(context, text)
    return findings


def main(argv):
    if len(argv) == 2 and argv[0] == "manifest":
        findings, _ = manifest_findings(argv[1])
    elif argv == ["target"]:
        findings = target_findings(os.environ)
    else:
        print(__doc__, file=sys.stderr)
        return 2
    for finding in findings:
        print(f"not the staging cluster: {finding}", file=sys.stderr)
    return 1 if findings else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
