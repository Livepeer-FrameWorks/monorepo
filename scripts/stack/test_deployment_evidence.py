#!/usr/bin/env python3
"""Verify the judgement of a staging run's deployment evidence.

The staging-rc-rollout fixtures are trimmed from a real run that started while
v0.3.21-rc1 was rolling out: the services were half upgraded and the edges
still targeted v0.3.20 before the run, and everything ran rc1 after it.
"""
import copy
import json
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

here = pathlib.Path(__file__).parent
sys.path.insert(0, str(here))
import deployment_evidence  # noqa: E402

fixtures = here / "testdata" / "deployment-evidence"


def fixture(name):
    return json.loads((fixtures / f"staging-rc-rollout-{name}.json").read_text())


class SettledTest(unittest.TestCase):
    def test_mid_rollout_before_evidence_is_refused(self):
        findings = deployment_evidence.settled_findings(fixture("services-before"), fixture("edges-before"))
        text = "\n".join(findings)
        self.assertIn("chandler-eu runs mixed versions (v0.3.20, v0.3.21-rc1)", text)
        self.assertIn("purser runs v0.3.20, release v0.3.21-rc1 declares v0.3.21-rc1", text)
        self.assertIn("edge cluster staging-media-eu targets stable:v0.3.20, platform release is v0.3.21-rc1", text)
        self.assertIn("edge cluster staging-media-us targets stable:v0.3.20, platform release is v0.3.21-rc1", text)

    def test_settled_deployment_passes(self):
        self.assertEqual(deployment_evidence.settled_findings(fixture("services-after"), fixture("edges-after")), [])

    def test_stable_release_carries_helmsman_from_rc(self):
        services, edges = fixture("services-after"), fixture("edges-after")
        services["release_version"] = "v0.3.21"
        for cluster in edges["clusters"]:
            if cluster["expectation"]["target_release"]:
                cluster["expectation"]["target_release"] = "stable:v0.3.21"
        self.assertEqual(deployment_evidence.settled_findings(services, edges), [])

        # The same binary also serves the RC, so convergence alone cannot
        # distinguish an edge still targeting the previous release.
        edges["clusters"][1]["expectation"]["target_release"] = "rc:v0.3.21-rc1"
        self.assertEqual(deployment_evidence.settled_findings(services, edges), [
            "edge cluster staging-media-eu targets rc:v0.3.21-rc1, platform release is v0.3.21",
        ])

    def test_edges_on_another_release_are_refused_even_when_converged(self):
        edges = fixture("edges-before")
        self.assertTrue(edges["converged"])
        findings = deployment_evidence.settled_findings(fixture("services-after"), edges)
        self.assertCountEqual(findings, [
            f"edge cluster staging-media-{region} targets stable:v0.3.20, platform release is v0.3.21-rc1"
            for region in ("eu", "us")
        ])

    def test_unconverged_edges_are_refused(self):
        edges = fixture("edges-after")
        edges["converged"] = False
        node = edges["clusters"][1]["nodes"][0]
        node["state"], node["phase"] = "pending", "downloading"
        findings = deployment_evidence.settled_findings(fixture("services-after"), edges)
        self.assertEqual(findings[0], "edges have not converged: fw-stg-edge-eu (staging-media-eu) is pending (downloading)")

    def test_unreadable_edge_cluster_is_named(self):
        edges = fixture("edges-after")
        edges["converged"] = False
        edges["clusters"][2]["error"] = "rpc error: unavailable"
        findings = deployment_evidence.settled_findings(fixture("services-after"), edges)
        self.assertIn("edges have not converged: cluster staging-media-us unreadable: rpc error: unavailable", findings)

    def test_mixed_service_versions_are_refused(self):
        services = fixture("services-after")
        chandler = next(s for s in services["services"] if s["name"] == "chandler-us")
        chandler["replicas"][1]["deployed"] = "v0.3.20"
        findings = deployment_evidence.settled_findings(services, fixture("edges-after"))
        self.assertEqual(findings, ["service chandler-us runs mixed versions (v0.3.20, v0.3.21-rc1)"])

    def test_services_that_are_down_are_not_a_rollout(self):
        services = fixture("services-after")
        bosun = next(s for s in services["services"] if s["name"] == "bosun")
        bosun["status"] = bosun["replicas"][0]["status"] = "not running"
        self.assertEqual(deployment_evidence.settled_findings(services, fixture("edges-after")), [])

    def test_missing_evidence_judges_what_is_there(self):
        self.assertEqual(deployment_evidence.settled_findings(None, None), [])
        self.assertEqual(deployment_evidence.settled_findings(None, fixture("edges-before")), [])
        self.assertNotEqual(deployment_evidence.settled_findings(fixture("services-before"), None), [])


class ChangedTest(unittest.TestCase):
    def test_changed_component_under_the_same_target_is_flagged(self):
        before = fixture("edges-after")
        after = copy.deepcopy(before)
        cluster = after["clusters"][1]
        cluster["expectation"]["expected_component_versions"]["helmsman"] = "v0.3.21"
        cluster["nodes"][0]["reported_component_versions"]["helmsman"] = "v0.3.21"
        self.assertCountEqual(deployment_evidence.change_findings(None, before, None, after), [
            "edge cluster staging-media-eu expected helmsman: v0.3.21-rc1 -> v0.3.21",
            "edge node fw-stg-edge-eu helmsman: v0.3.21-rc1 -> v0.3.21",
        ])

    def test_rollout_during_the_run_is_flagged(self):
        findings = deployment_evidence.change_findings(
            fixture("services-before"), fixture("edges-before"), fixture("services-after"), fixture("edges-after"))
        text = "\n".join(findings)
        self.assertIn("service purser on fw-stg-core: v0.3.20 -> v0.3.21-rc1", text)
        self.assertIn("service chandler-eu on fw-stg-eu-3: v0.3.20 -> v0.3.21-rc1", text)
        self.assertIn("edge cluster staging-media-eu target release: stable:v0.3.20 -> rc:v0.3.21-rc1", text)
        self.assertIn("edge node fw-stg-edge-us helmsman: v0.3.20 -> v0.3.21-rc1", text)
        self.assertNotIn("bosun", text)

    def test_identical_evidence_passes(self):
        self.assertEqual(deployment_evidence.change_findings(
            fixture("services-after"), fixture("edges-after"), fixture("services-after"), fixture("edges-after")), [])

    def test_observation_times_and_attempts_are_not_changes(self):
        services, edges = fixture("services-after"), fixture("edges-after")
        later_services, later_edges = copy.deepcopy(services), copy.deepcopy(edges)
        later_services["observed_from"] = later_edges["observed_at"] = "2026-12-18T19:00:00Z"
        later_edges["clusters"][1]["nodes"][0]["deadline"] = "2026-12-18T19:05:00Z"
        later_edges["clusters"][1]["nodes"][0]["attempt"]["attempt_id"] = "other"
        self.assertEqual(deployment_evidence.change_findings(services, edges, later_services, later_edges), [])

    def test_same_version_new_executable_is_flagged(self):
        after = fixture("services-after")
        bosun = next(s for s in after["services"] if s["name"] == "bosun")
        bosun["replicas"][0]["native_artifact"]["running_executable_sha256"] = "0" * 64
        findings = deployment_evidence.change_findings(fixture("services-after"), None, after, None)
        self.assertEqual(findings, ["service bosun on fw-stg-core executable: bb21e1a5679d -> 000000000000"])

    def test_unknown_after_values_are_not_changes(self):
        after = fixture("services-after")
        bosun = next(s for s in after["services"] if s["name"] == "bosun")
        bosun["replicas"][0]["deployed"] = ""
        bosun["replicas"][0].pop("native_artifact")
        self.assertEqual(deployment_evidence.change_findings(fixture("services-after"), None, after, None), [])
        self.assertEqual(deployment_evidence.change_findings(None, None, fixture("services-after"), fixture("edges-after")), [])


class CommandTest(unittest.TestCase):
    def setUp(self):
        self.dir = pathlib.Path(tempfile.mkdtemp())

    def tearDown(self):
        shutil.rmtree(self.dir)

    def place(self, point, services, edges):
        for kind, name in (("services", services), ("edges", edges)):
            if name:
                shutil.copy(fixtures / f"staging-rc-rollout-{kind}-{name}.json", self.dir / f"{kind}-{point}.json")

    def run_helper(self, *args):
        return subprocess.run([sys.executable, str(here / "deployment_evidence.py"), *args, str(self.dir)],
                              capture_output=True, text=True, check=False)

    def test_settled_command_refuses_mid_rollout(self):
        self.place("before", "before", "before")
        proc = self.run_helper("settled", "--point", "before")
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertIn("edge cluster staging-media-eu targets stable:v0.3.20", proc.stdout)

    def test_settled_command_passes_settled_and_empty_evidence(self):
        self.place("before", "after", "after")
        self.assertEqual(self.run_helper("settled", "--point", "before").returncode, 0)
        (self.dir / "services-before.json").write_text("")
        (self.dir / "edges-before.json").write_text("not json")
        self.assertEqual(self.run_helper("settled", "--point", "before").returncode, 0)

    def test_unchanged_command(self):
        self.place("before", "before", "before")
        self.place("after", "after", "after")
        proc = self.run_helper("unchanged")
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertIn("edge node fw-stg-edge-eu helmsman: v0.3.20 -> v0.3.21-rc1", proc.stdout)
        self.place("before", "after", "after")
        proc = self.run_helper("unchanged")
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)


class VerifyTargetTest(unittest.TestCase):
    def test_judgements_bracket_the_scenarios(self):
        lines = (here / "verify-target.sh").read_text().splitlines()

        def at(text):
            return next(i for i, line in enumerate(lines) if text in line)

        self.assertLess(at("capture_deployment_evidence before"), at("deployment_evidence.py\" settled"))
        self.assertLess(at("deployment_evidence.py\" settled"), at("schedule.py"))
        self.assertLess(at("bash \"$here/sweep.sh\""), at("capture_deployment_evidence after"))
        self.assertLess(at("capture_deployment_evidence after"), at("deployment_evidence.py\" unchanged"))
        self.assertLess(at("deployment_evidence.py\" unchanged"), at("==== staging summary ===="))


if __name__ == "__main__":
    unittest.main()
