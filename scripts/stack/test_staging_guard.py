#!/usr/bin/env python3
"""Unit checks for staging_guard.py: only the staging cluster is staging."""
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
STAGING = """---
version: v1
registry_owner: frameworks-gitops-staging
type: cluster
profile: staging
channel: candidate
root_domain: staging.frameworks.network
hosts:
  core: {cluster: staging-core}
clusters:
  staging-core:
    name: Core
  staging-media-eu:
    name: EU
services:
  bridge: {}
"""
PRODUCTION = (STAGING.replace("frameworks-gitops-staging", "frameworks-gitops-production")
              .replace("profile: staging", "profile: production")
              .replace("staging.frameworks.network", "frameworks.network")
              .replace("staging-", "production-"))


class Guard(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = pathlib.Path(self.tmp.name)

    def manifest(self, text=STAGING, cluster="staging"):
        path = self.root / "gitops/clusters" / cluster / "cluster.yaml"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
        return str(path)

    def guard(self, *args, **env):
        result = subprocess.run([sys.executable, str(HERE / "staging_guard.py"), *args], capture_output=True, text=True,
                                env={"PATH": os.environ["PATH"], **env})
        return result.returncode, result.stderr

    def target(self, context=None, manifest=None, **changes):
        manifest = manifest or self.manifest()
        out = self.root / "target"
        out.mkdir(exist_ok=True)
        (out / "service-map.txt").write_text("edge|ops@10.0.0.1|frameworks-helmsman.service\n")
        env = {
            "STACK_CLI_MANIFEST": manifest,
            "STAGING_SERVICE_MAP_FILE": str(out / "service-map.txt"),
            "BRIDGE_URL": "https://bridge.staging.frameworks.network",
            "FOGHORN_A_URL": "https://foghorn.staging-media-eu.staging.frameworks.network",
            "FOGHORN_B_URL": "https://foghorn.staging-media-us.staging.frameworks.network",
            "EDGE_A_HOST": "edge-eu.staging-media-eu.staging.frameworks.network",
            "EDGE_B_HOST": "edge-us.staging-media-us.staging.frameworks.network",
        }
        (out / "target.env").write_text("".join(f"{k}='{v}'\n" for k, v in env.items()))
        (out / "context.json").write_text(json.dumps(
            {"name": "staging", "endpoints": {}, "gitops": {"cluster": "staging"}} if context is None else context))
        env["STACK_CLI_CONTEXT_FILE"] = str(out / "context.json")
        env.update(changes)
        return self.guard("target", **env)

    def refused(self, result, reason):
        self.assertEqual(result[0], 1, result)
        self.assertIn(reason, result[1])

    def test_staging_is_accepted(self):
        self.assertEqual(self.guard("manifest", self.manifest()), (0, ""))
        self.assertEqual(self.target(), (0, ""))

    def test_production_manifest_is_refused(self):
        self.refused(self.guard("manifest", self.manifest(PRODUCTION, "production")), "profile is production")
        # Also when it sits in the staging folder, or only one line of it was changed.
        self.refused(self.guard("manifest", self.manifest(PRODUCTION)), "registry_owner is frameworks-gitops-production")
        disguised = PRODUCTION.replace("profile: production", "profile: staging")
        self.refused(self.guard("manifest", self.manifest(disguised)), "root_domain is frameworks.network")

    def test_unknown_or_overridden_cluster_is_refused(self):
        for cluster in ("production", "customer-a", "staging-copy"):
            with self.subTest(cluster):
                self.refused(self.guard("manifest", self.manifest(cluster=cluster)), "not clusters/staging/cluster.yaml")
        self.refused(self.guard("manifest", str(self.root / "absent.yaml")), "unreadable")
        self.refused(self.guard("manifest", self.manifest("profile: staging\n")), "registry_owner is missing")
        self.refused(self.guard("manifest", self.manifest(STAGING + "profile: production\n")), "profile is missing")

    def test_no_variable_makes_another_target_staging(self):
        production = self.manifest(PRODUCTION, "production")
        self.refused(self.target(manifest=production, STACK_TARGET="staging", STACK_TARGET_CLUSTER="staging"), "profile is production")
        self.refused(self.guard("target", STACK_TARGET="staging"), "STACK_CLI_MANIFEST is unset")

    def test_endpoint_overrides_are_refused(self):
        self.refused(self.target(BRIDGE_URL="https://bridge.frameworks.network"), "BRIDGE_URL")
        self.refused(self.target(FOGHORN_A_URLS="https://foghorn.media-eu.frameworks.network"), "FOGHORN_A_URLS")
        self.refused(self.target(EDGE_A_HOST="staging.frameworks.network.example.com"), "EDGE_A_HOST")
        self.refused(self.target(EDGE_B_HOST=""), "EDGE_B_HOST is unset")
        other = self.root / "other-map.txt"
        other.write_text("edge|ops@192.0.2.1|frameworks-helmsman.service\n")
        self.refused(self.target(STAGING_SERVICE_MAP_FILE=str(other)), "service map")

    def test_cli_context(self):
        # An operator's staging context may have no cluster_id.
        for context in ({"cluster_id": "staging-core"}, {"gitops": {"cluster": "staging"}},
                        {"gitops": {"manifest_path": self.manifest()}},
                        {"endpoints": {"bridge_url": "https://bridge.staging.frameworks.network"}}):
            with self.subTest(context):
                self.assertEqual(self.target(context=context), (0, ""))
        for context, reason in (
                ({"cluster_id": "production-core", "gitops": {"cluster": "staging"}}, "points at cluster production-core"),
                ({"gitops": {"cluster": "production"}}, "gitops cluster is production"),
                ({"gitops": {"cluster": "staging"}, "endpoints": {"bridge_url": "https://bridge.frameworks.network"}}, "bridge_url"),
                ({"endpoints": {"bridge_url": "http://localhost:18000"}}, "names staging"),
                # An absolute path is joined to local_path too, as the CLI does.
                ({"gitops": {"source": "local", "local_path": str(self.root / "gitops"), "manifest_path": self.manifest()}},
                 "context's manifest is")):
            with self.subTest(context):
                self.refused(self.target(context=context), reason)
        self.refused(self.target(STACK_CLI_CONTEXT_FILE="/nonexistent"), "context is unreadable")

    def test_cli_context_of_a_local_gitops_checkout(self):
        """The manifest path of such a context is relative to its checkout, not to the current directory."""
        self.manifest()
        production = self.manifest(PRODUCTION, "production")
        checkout = str(self.root / "gitops")

        def context(path, local_path=checkout):
            return {"name": "staging", "endpoints": {"bridge_url": "https://bridge.staging.frameworks.network"},
                    "gitops": {"source": "local", "local_path": local_path, "manifest_path": path, "cluster": "staging"}}

        self.assertEqual(self.target(context=context("clusters/staging/cluster.yaml")), (0, ""))
        for path in ("clusters/production/cluster.yaml", "clusters/staging/../production/cluster.yaml", "clusters/absent/cluster.yaml"):
            with self.subTest(path):
                self.refused(self.target(context=context(path)), "context's manifest is")
        # A folder named staging that leads to production is production.
        (self.root / "other/clusters/staging").mkdir(parents=True)
        (self.root / "other/clusters/staging/cluster.yaml").symlink_to(production)
        self.refused(self.target(context=context("clusters/staging/cluster.yaml", str(self.root / "other"))), "context's manifest is")
        self.refused(self.target(context=context("clusters/staging/cluster.yaml", "")), "context's manifest is")

    def verify(self, **env):
        """verify-target.sh up to its first step after the selection, which a stub `make` ends."""
        bin_dir = self.root / "bin"
        bin_dir.mkdir(exist_ok=True)
        make = bin_dir / "make"
        make.write_text("#!/bin/sh\nexit 1\n")
        make.chmod(0o755)
        result = subprocess.run(
            ["bash", str(HERE / "verify-target.sh")], capture_output=True, text=True,
            env={"PATH": f"{bin_dir}:{os.environ['PATH']}", "HOME": str(self.root), "STACK_STATE_DIR": str(self.root / "state"),
                 "FRAMEWORKS_GITOPS_DIR": str(self.root / "gitops"), **env})
        return result.returncode, result.stderr

    def test_a_run_with_disruptive_scenarios_starts_only_on_staging(self):
        self.manifest()
        self.manifest(PRODUCTION, "production")
        self.manifest(STAGING, "staging-copy")
        disruptive = {"STACK_SCENARIOS": "01,72"}
        code, err = self.verify(**disruptive)
        self.assertEqual((code, "CLI build failed" in err), (1, True), err)
        for cluster in ("production", "staging-copy"):
            with self.subTest(cluster):
                code, err = self.verify(STACK_TARGET_CLUSTER=cluster, **disruptive)
                self.assertEqual((code, "run only on the staging cluster" in err), (2, True), err)
                # The safe scenarios alone may still verify another cluster.
                code, err = self.verify(STACK_TARGET_CLUSTER=cluster, STACK_SCENARIOS="default", STACK_DISRUPTIVE="0")
                self.assertEqual((code, "CLI build failed" in err), (1, True), err)
        code, err = self.verify(STACK_TARGET_CLUSTER="unknown", **disruptive)
        self.assertEqual((code, "no gitops cluster unknown" in err), (2, True), err)


if __name__ == "__main__":
    unittest.main()
