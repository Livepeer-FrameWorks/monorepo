#!/usr/bin/env python3
"""Checks that the compose environments run internal gRPC on the internal CA.

Foghorn federation binds the cluster a peer claims to the node its
internal-CA leaf names, so every Foghorn needs a leaf issued for its NODE_ID
and the CA, and nothing may switch that binding off. A Foghorn with a CA
dials every other service over TLS, so every gRPC server needs a leaf and
every Go client the CA, as in production (cli/cmd/cluster_provision.go).

The rendered configuration is docker-compose.yml with docker-compose.stack.yml
and every profile, as scripts/stack/up.sh runs it, or the JSON file named as
the first argument.
"""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

REPO = Path(__file__).resolve().parents[2]
ISSUER = "internal-pki"

# Services that serve gRPC, by the Dockerfile they are built from. Periscope
# Query and Periscope Metering share a Dockerfile; only Query serves gRPC.
GRPC_SERVER_DOCKERFILES = {
    "api_balancing/Dockerfile",
    "api_billing/Dockerfile",
    "api_consultant/Dockerfile",
    "api_control/Dockerfile",
    "api_firehose/Dockerfile",
    "api_incidents/Dockerfile",
    "api_realtime/Dockerfile",
    "api_tenants/Dockerfile",
    "api_ticketing/Dockerfile",
    "api_webhooks/Dockerfile",
    "scripts/stack/navigator/Dockerfile",
}
GRPC_SERVER_SERVICES = {"periscope-query"}


def render():
    with tempfile.TemporaryDirectory() as work:
        env = dict(os.environ, COMPOSE_PROFILES="*", ENV_FILE=str(REPO / "config/env/base.env"))
        base = ["docker", "compose", "--project-directory", str(REPO), "-f", str(REPO / "docker-compose.yml"),
                "-f", str(REPO / "docker-compose.stack.yml"), "--env-file", str(REPO / "config/env/base.env")]
        services = subprocess.run(base + ["config", "--services"], env=env, check=True,
                                  capture_output=True, text=True).stdout.split()
        # The stack resets every fixed container name, as scripts/stack/common.sh does.
        reset = Path(work) / "reset.yml"
        reset.write_text("services:\n" + "".join(
            f"  {name}:\n    container_name: !reset null\n    ports: !reset []\n" for name in services))
        rendered = subprocess.run(base + ["-f", str(reset), "config", "--format", "json"], env=env, check=True,
                                  capture_output=True, text=True).stdout
    return json.loads(rendered)


CONFIG = json.loads(Path(sys.argv.pop(1)).read_text()) if len(sys.argv) > 1 else render()
SERVICES = CONFIG["services"]


def dockerfile(service):
    build = service.get("build") or {}
    return build.get("dockerfile", "") if isinstance(build, dict) else ""


def env(service):
    return service.get("environment") or {}


def issuer_layout():
    """Returns the issuer's output volume and the leaves it issues, keyed by
    leaf directory name, each with its (node id, service type)."""
    issuer = SERVICES.get(ISSUER)
    if issuer is None:
        return None, {}
    command = issuer.get("command") or []
    out = command[command.index("-out") + 1] if "-out" in command else ""
    volume = next((m["source"] for m in issuer.get("volumes", []) if m.get("target") == out), None)
    leaves = {}
    for arg in command:
        if "=" in arg and not arg.startswith("-"):
            name, identity = arg.split("=", 1)
            node, _, service_type = identity.partition("/")
            leaves[name] = (node, service_type)
    return volume, leaves


PKI_VOLUME, LEAVES = issuer_layout()


def pki_relative(service, path):
    """Returns path relative to the service's mount of the issuer's volume, or
    None when the path is not on that volume."""
    for mount in service.get("volumes", []):
        if mount.get("type") == "volume" and mount.get("source") == PKI_VOLUME:
            target = mount["target"].rstrip("/") + "/"
            if path and path.startswith(target):
                return path[len(target):]
    return None


def leaf_name(service):
    rel = pki_relative(service, env(service).get("GRPC_TLS_CERT_PATH", ""))
    if rel is None:
        return None
    parts = rel.split("/")
    if len(parts) != 3 or parts[0] != "services" or parts[2] != "tls.crt":
        return None
    key = pki_relative(service, env(service).get("GRPC_TLS_KEY_PATH", ""))
    return parts[1] if key == f"services/{parts[1]}/tls.key" else None


def is_platform_go_service(name, service):
    # Edges (Helmsman) and the network prober run outside the mesh: they reach
    # only public endpoints, never an internal-CA listener.
    return (dockerfile(service).startswith("api_") and dockerfile(service) != "api_sidecar/Dockerfile"
            and name != "network-prober")


def is_grpc_server(name, service):
    return dockerfile(service) in GRPC_SERVER_DOCKERFILES or name in GRPC_SERVER_SERVICES


class InternalTLS(unittest.TestCase):
    def test_an_issuer_writes_the_internal_pki_volume(self):
        self.assertIsNotNone(PKI_VOLUME, f"no {ISSUER} service writes the internal CA and leaves")

    def test_no_service_admits_insecure_federation(self):
        for name, service in SERVICES.items():
            self.assertFalse("FEDERATION_ALLOW_INSECURE_DEV" in env(service),
                             f"{name} sets FEDERATION_ALLOW_INSECURE_DEV")

    def test_every_foghorn_presents_a_leaf_for_its_node(self):
        foghorns = [name for name, service in SERVICES.items() if dockerfile(service) == "api_balancing/Dockerfile"]
        self.assertGreaterEqual(len(foghorns), 4, foghorns)
        for name in foghorns:
            service = SERVICES[name]
            with self.subTest(foghorn=name):
                leaf = leaf_name(service)
                self.assertIsNotNone(leaf, f"{name}: GRPC_TLS_CERT_PATH/KEY_PATH are not an issued leaf")
                self.assertIn(leaf, LEAVES, f"{name}: leaf {leaf} is not issued")
                self.assertEqual(LEAVES[leaf], (env(service).get("NODE_ID"), "foghorn"),
                                 f"{name}: its leaf must name its NODE_ID and service foghorn")
                self.assertEqual(pki_relative(service, env(service).get("GRPC_TLS_CA_PATH", "")), "ca.crt", name)

    def test_every_grpc_server_serves_an_issued_leaf(self):
        for name, service in SERVICES.items():
            if is_grpc_server(name, service):
                with self.subTest(service=name):
                    self.assertIn(leaf_name(service), LEAVES, f"{name}: serves gRPC without an issued leaf")

    def test_every_internal_client_trusts_the_internal_ca(self):
        clients = [name for name, service in SERVICES.items() if is_platform_go_service(name, service)]
        clients += [name for name, service in SERVICES.items()
                    if name == "stack-runner" or "-gateway" in (service.get("command") or [])]
        for name in clients:
            with self.subTest(service=name):
                self.assertEqual(pki_relative(SERVICES[name], env(SERVICES[name]).get("GRPC_TLS_CA_PATH", "")),
                                 "ca.crt", f"{name}: GRPC_TLS_CA_PATH is not the issued CA")

    def test_livepeer_gateways_report_to_decklog_over_tls(self):
        gateways = [name for name, service in SERVICES.items() if "-gateway" in (service.get("command") or [])]
        self.assertTrue(gateways)
        for name in gateways:
            self.assertIn(env(SERVICES[name]).get("FRAMEWORKS_DECKLOG_TLS_MODE"), ("tls", "mtls"), name)

    def test_no_healthcheck_dials_plaintext_grpc(self):
        for name, service in SERVICES.items():
            test = (service.get("healthcheck") or {}).get("test") or []
            self.assertNotIn("-plaintext", " ".join(test), name)


if __name__ == "__main__":
    unittest.main()
