#!/usr/bin/env python3
"""Checks affected-prepush-stages.py against this repository's CI workflow and
VERIFY_PREPUSH_STAGES."""
import importlib.util
import pathlib
import re
import sys
import unittest

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location("stages", ROOT / "scripts/affected-prepush-stages.py")
stages = importlib.util.module_from_spec(spec)
spec.loader.exec_module(stages)
WORKFLOW = (ROOT / ".github/workflows/ci.yml").read_text()
MAKEFILE = (ROOT / "Makefile").read_text()
ALL = re.search(r"^VERIFY_PREPUSH_STAGES := ((?:.*\\\n)*.*)$", MAKEFILE, re.M).group(1).replace("\\\n", " ").split()


def selected(*paths):
    return {s.split("+")[0] for s, _ in stages.affected(WORKFLOW, ALL, list(paths))}


class Stages(unittest.TestCase):
    def test_every_stage_but_the_audit_has_a_ci_filter(self):
        filters = stages.path_filters(WORKFLOW)
        for name in (s.split("+")[0] for s in ALL):
            if name != stages.EXPLAIN_AUDIT:
                names = stages.job_filters(WORKFLOW, stages.JOB_OF_STAGE.get(name, name.removeprefix("verify-")))
                self.assertTrue(names, name)
                self.assertLessEqual(set(names), set(filters), name)

    def test_docs_select_only_the_formatting_stage(self):
        self.assertEqual(selected("docs/architecture/tls.md"), {"verify-frontend-lint"})

    def test_a_service_change_selects_its_own_yugabyte_contracts(self):
        got = selected("api_dns/internal/store/store.go")
        self.assertIn("verify-go-lint", got)
        self.assertIn("verify-yugabyte-service-navigator", got)
        self.assertIn("verify-yugabyte-explain-audit", got)
        self.assertNotIn("verify-yugabyte-contracts", got)
        self.assertNotIn("verify-frontend-build", got)

    def test_a_schema_change_selects_the_full_yugabyte_stage(self):
        got = selected("pkg/database/sql/schema/purser.sql")
        self.assertIn("verify-yugabyte-contracts", got)
        self.assertIn("verify-migration-release-state", got)

    def test_the_makefile_selects_what_ci_runs_for_it(self):
        self.assertIn("verify-yugabyte-contracts", selected("Makefile"))

    def test_a_path_no_filter_names_selects_nothing(self):
        self.assertEqual(selected("scripts/stack/lib.sh"), set())

    def test_an_unknown_stage_and_a_clean_tree_run(self):
        got = stages.affected(WORKFLOW, ["verify-new-thing"], ["docs/x.md"])
        self.assertEqual([s for s, _ in got], ["verify-new-thing"])
        self.assertEqual([s for s, _ in stages.affected(WORKFLOW, ALL, [])], ALL)

    def test_each_service_stage_is_a_make_target(self):
        self.assertRegex(MAKEFILE, r"(?m)^verify-yugabyte-service-%:")


if __name__ == "__main__":
    unittest.main()
