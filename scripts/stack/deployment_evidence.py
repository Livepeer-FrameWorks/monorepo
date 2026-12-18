#!/usr/bin/env python3
"""Judge the deployment evidence a staging run records around its scenarios.

verify-target.sh writes `cluster status --evidence` to services-<point>.json
and `cluster edges rollout status --evidence` to edges-<point>.json before and
after the scenarios. A run only tests a release when that release is the one
deployed for the whole run:

  deployment_evidence.py settled --point before DIR
      exit 1 and name what is in flight when services run mixed versions or
      not the release they report, the edges have not converged, or an edge
      cluster targets another release than the platform's
  deployment_evidence.py unchanged DIR
      exit 1 and name what changed when the deployed versions or executables
      of the after evidence differ from the before evidence

Evidence that is missing or unreadable is judged as far as it goes: the capture
already warns about it, and an unknown value is never a finding.
"""

import argparse
import json
import pathlib
import sys

# Service statuses that mean a replica runs another version than the release
# declares; other statuses (not running, inspection failed) are health, which
# the scenarios and the sweep judge.
ROLLOUT_STATUSES = {"mixed versions", "upgrade available"}


def load(path):
    try:
        value = json.loads(pathlib.Path(path).read_text())
    except (OSError, ValueError):
        return None
    return value if isinstance(value, dict) else None


def _services(evidence):
    return [s for s in (evidence or {}).get("services") or [] if isinstance(s, dict) and s.get("name")]


def _clusters(evidence):
    return [c for c in (evidence or {}).get("clusters") or [] if isinstance(c, dict)]


def _cluster_id(cluster):
    return (cluster.get("expectation") or {}).get("cluster_id") or "?"


def _release_version(target):
    """The version of a Foghorn target release ("channel:version")."""
    return target.rpartition(":")[2]


def settled_findings(services, edges):
    findings = []
    release = (services or {}).get("release_version") or ""
    for service in _services(services):
        versions = sorted({r.get("deployed") for r in service.get("replicas") or [] if r.get("deployed")})
        if len(versions) > 1:
            findings.append(f"service {service['name']} runs mixed versions ({', '.join(versions)})")
        elif service.get("status") in ROLLOUT_STATUSES:
            findings.append(
                f"service {service['name']} runs {service.get('deployed') or 'unknown'}, "
                f"release {release or 'unknown'} declares {service.get('available') or 'unknown'}"
            )
    if edges is not None and edges.get("converged") is not True:
        stuck = []
        for cluster in _clusters(edges):
            if cluster.get("error"):
                stuck.append(f"cluster {_cluster_id(cluster)} unreadable: {cluster['error']}")
            for node in cluster.get("nodes") or []:
                if node.get("state") != "converged":
                    phase = f" ({node['phase']})" if node.get("phase") else ""
                    error = f": {node['last_error']}" if node.get("last_error") else ""
                    stuck.append(f"{node.get('node_id')} ({node.get('cluster_id')}) is {node.get('state')}{phase}{error}")
        findings.append("edges have not converged" + (": " + "; ".join(stuck) if stuck else ""))
    if release:
        for cluster in _clusters(edges):
            expectation = cluster.get("expectation") or {}
            target = expectation.get("target_release") or ""
            if target and _release_version(target) != release:
                findings.append(f"edge cluster {_cluster_id(cluster)} targets {target}, platform release is {release}")
            helmsman = (expectation.get("expected_component_versions") or {}).get("helmsman") or ""
            if helmsman and helmsman != release:
                findings.append(f"edge cluster {_cluster_id(cluster)} expects helmsman {helmsman}, platform release is {release}")
    return findings


def _executables(artifacts):
    """component -> running executable digest of an edge node's artifacts."""
    native = (artifacts or {}).get("native") or {}
    return {k: v.get("running_executable_sha256") for k, v in native.items() if isinstance(v, dict)}


def _service_fingerprint(evidence):
    out = {}
    for service in _services(evidence):
        for replica in service.get("replicas") or []:
            key = (service["name"], replica.get("host"))
            out[key] = {
                "": replica.get("deployed"),
                "executable": (replica.get("native_artifact") or {}).get("running_executable_sha256"),
                "image": replica.get("artifact_digest"),
            }
    return out


def _edge_fingerprint(evidence):
    clusters, nodes = {}, {}
    for cluster in _clusters(evidence):
        expectation = cluster.get("expectation") or {}
        cluster_id = _cluster_id(cluster)
        clusters[cluster_id] = {"target release": expectation.get("target_release")}
        for component, version in (expectation.get("expected_component_versions") or {}).items():
            clusters[cluster_id][f"expected {component}"] = version
        for node in cluster.get("nodes") or []:
            values = dict(node.get("reported_component_versions") or {})
            for component, digest in _executables(node.get("artifacts")).items():
                values[f"{component} executable"] = digest
            nodes[node.get("node_id")] = values
    return clusters, nodes


def _short(field, value):
    return value.removeprefix("sha256:")[:12] if "executable" in field or field == "image" else value


def _compare(label, before, after):
    findings = []
    for key in sorted(set(before) & set(after), key=str):
        for field in sorted(set(before[key]) & set(after[key])):
            old, new = before[key][field], after[key][field]
            if old and new and old != new:
                name = label(key) + (f" {field}" if field else "")
                findings.append(f"{name}: {_short(field, old)} -> {_short(field, new)}")
    return findings


def change_findings(before_services, before_edges, after_services, after_edges):
    findings = _compare(
        lambda key: f"service {key[0]} on {key[1]}",
        _service_fingerprint(before_services),
        _service_fingerprint(after_services),
    )
    clusters_before, nodes_before = _edge_fingerprint(before_edges)
    clusters_after, nodes_after = _edge_fingerprint(after_edges)
    findings += _compare(lambda key: f"edge cluster {key}", clusters_before, clusters_after)
    findings += _compare(lambda key: f"edge node {key}", nodes_before, nodes_after)
    return findings


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    settled = sub.add_parser("settled")
    settled.add_argument("--point", default="before")
    settled.add_argument("dir")
    unchanged = sub.add_parser("unchanged")
    unchanged.add_argument("dir")
    args = parser.parse_args()
    root = pathlib.Path(args.dir)
    if args.command == "settled":
        findings = settled_findings(load(root / f"services-{args.point}.json"), load(root / f"edges-{args.point}.json"))
    else:
        findings = change_findings(
            load(root / "services-before.json"),
            load(root / "edges-before.json"),
            load(root / "services-after.json"),
            load(root / "edges-after.json"),
        )
    for finding in findings:
        print(f"  {finding}")
    return 1 if findings else 0


if __name__ == "__main__":
    sys.exit(main())
