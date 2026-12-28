#!/usr/bin/env python3
"""Checks which scenarios a change selects (tags.py affected, affected.tsv) and
what verify.sh runs without STACK_SCENARIOS, on a small repository of its own:
the real selector and map, a few services and packages, and stub scenarios."""
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
PKG = "github.com/Livepeer-FrameWorks/monorepo/pkg"
SMOKE = ["01", "05", "06", "07", "47", "112"]
# number -> (tag, services, body)
SCENARIOS = {
    **{n: ("default", "bridge", "") for n in SMOKE},
    "20": ("default", "purser", ". ../lib.sh\nshared_step\n"),
    "21": ("default", "bosun", ". ../lib.sh\nonly_here\n"),
    "22": ("default", "edge", ". ../lib.sh\n. ../lone.sh\nlone_step\n"),
    "23": ("default", "signalman", ". ../lib.sh\nouter_step\n"),
    "24": ("default", "skipper", ". ../lib.sh\n"),
    "25": ("default", "livepeer", ". ../lib.sh\n"),
    "09": ("manual", "edge", ". ../lib.sh\n. ../rare.sh\n"),
}
DEFAULT = sorted((n for n, s in SCENARIOS.items() if s[0] == "default"), key=int)
FILES = {
    "README.md": "docs\n",
    "Makefile": "all:\n\ttrue\n",
    ".gitignore": ".stack/\nbin/\n",
    ".github/workflows/ci.yml": "name: CI\n",
    "pkg/go.mod": f"module {PKG}\n",
    "pkg/proto/alpha.proto": f'syntax = "proto3";\noption go_package = "{PKG}/proto/alpha;alphapb";\n',
    "pkg/proto/alpha/alpha.pb.go": "package alphapb\n",
    "pkg/wide/wide.go": "package wide\n",
    "pkg/wide/wide_test.go": "package wide\n",
    "pkg/mid/mid.go": f'package mid\n\nimport "{PKG}/deep"\n\nvar _ = deep.V\n',
    "pkg/deep/deep.go": "package deep\n\nvar V = 1\n",
    "pkg/deep/data/list.conf": "a\n",
    "pkg/testhelp/testhelp.go": "package testhelp\n",
    "pkg/database/sql/embed.go": "package sql\n",
    "pkg/database/sql/schema/purser.sql": "SELECT 1;\n",
    "pkg/database/sql/migrations/bosun/v1/001_x.sql": "SELECT 1;\n",
    "api_billing/go.mod": "module frameworks/api_billing\n",
    "api_billing/main.go": f'package main\n\nimport (\n\t"fmt"\n\n\tpb "{PKG}/proto/alpha"\n\t"{PKG}/wide"\n)\n',
    "api_webhooks/go.mod": "module frameworks/api_webhooks\n",
    "api_webhooks/main.go": f'package main\n\nimport (\n\tpb "{PKG}/proto/alpha"\n\t"{PKG}/wide"\n)\n',
    "api_realtime/go.mod": "module frameworks/api_realtime\n",
    "api_realtime/main.go": f'package main\n\nimport "frameworks/api_realtime/inner"\n',
    "api_realtime/inner/inner.go": f'package inner\n\nimport (\n\t"{PKG}/mid"\n\t"{PKG}/wide"\n)\n',
    "api_consultant/go.mod": "module frameworks/api_consultant\n",
    "api_consultant/main_test.go": f'package main\n\nimport "{PKG}/testhelp"\n',
    "api_dns/go.mod": "module frameworks/api_dns\n",
    "api_dns/main.go": "package main\n",
    "scripts/stack/lib.sh": (
        "#!/usr/bin/env bash\n: \"${A:=1}\"\nshared_step() { echo a; }\nonly_here() {\n  echo b\n}\n"
        "inner_step() {\n  echo c\n}\nouter_step() {\n  inner_step\n}\n"
    ),
    "scripts/stack/lone.sh": "lone_step() {\n  python3 lone_tool.py\n}\n",
    "scripts/stack/lone_tool.py": "print(1)\n",
    "scripts/stack/rare.sh": "rare_step() { :; }\n",
    "scripts/stack/test_lone.py": "import lone_tool\n",
    "docker-compose.yml": (
        "x-a: 1\nservices:\n  purser:\n    build:\n      dockerfile: api_billing/Dockerfile\n    mem_limit: 1g\n"
        "  postgres:\n    image: pg\nvolumes:\n  data:\n"
    ),
}


def run(*cmd, **kw):
    return subprocess.run([str(c) for c in cmd], capture_output=True, text=True, **kw)


class Affected(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="fw-stack-affected-")
        self.addCleanup(tmp.cleanup)
        self.repo = pathlib.Path(tmp.name).resolve() / "repo"
        for path, text in FILES.items():
            self.write(path, text)
        for number, (tag, services, body) in SCENARIOS.items():
            self.write(f"scripts/stack/scenarios/{number}-x.sh",
                       f"#!/usr/bin/env bash\n# stack-scenario: {tag}\n# staging: safe\n# services: {services}\n{body}")
        for name in ("tags.py", "affected.tsv"):
            shutil.copy(HERE / name, self.repo / "scripts/stack" / name)
        shutil.copy(HERE / "scenarios/list.sh", self.repo / "scripts/stack/scenarios/list.sh")
        self.git("init", "-q", "-b", "master")
        self.commit()

    def write(self, path, text):
        target = self.repo / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text)

    def append(self, path, text="changed\n"):
        with open(self.repo / path, "a") as f:
            f.write(text)

    def replace(self, path, old, new):
        text = (self.repo / path).read_text()
        self.assertIn(old, text)
        self.write(path, text.replace(old, new))

    def git(self, *args):
        out = run("git", "-C", self.repo, "-c", "user.name=t", "-c", "user.email=t@t", *args)
        self.assertEqual(out.returncode, 0, out.stderr)
        return out.stdout

    def commit(self):
        self.git("add", "-A")
        self.git("commit", "-q", "--allow-empty", "-m", "c")

    def affected(self, *base):
        env = {k: v for k, v in os.environ.items() if k != "MIST_SOURCE_DIR"}
        out = run(sys.executable, self.repo / "scripts/stack/tags.py", "affected",
                  self.repo / "scripts/stack/scenarios", *base, env=env)
        self.assertEqual(out.returncode, 0, out.stderr)
        return out.stdout.strip().split(","), out.stderr

    def selects(self, *extra):
        numbers, why = self.affected()
        self.assertEqual(numbers, sorted({*SMOKE, *extra}, key=int), why)
        return why

    def selects_all(self):
        numbers, why = self.affected()
        self.assertEqual(numbers, DEFAULT, why)
        return why

    def test_proto_file_selects_its_two_services(self):
        self.append("pkg/proto/alpha.proto", "// x\n")
        why = self.selects("20", "21")
        self.assertIn("pkg/proto/alpha.proto", why)
        self.assertRegex(why, r"purser.*: .*20")

    def test_generated_proto_code_selects_its_two_services(self):
        self.append("pkg/proto/alpha/alpha.pb.go", "// x\n")
        self.selects("20", "21")

    def test_widely_imported_package_selects_every_importer(self):
        self.append("pkg/wide/wide.go", "// x\n")
        self.selects("20", "21", "23")

    def test_transitively_imported_package(self):
        self.append("pkg/deep/deep.go", "// x\n")
        self.selects("23")

    def test_embedded_file_belongs_to_its_package(self):
        self.append("pkg/deep/data/list.conf")
        self.selects("23")

    def test_go_tests_never_reach_the_stack(self):
        self.append("pkg/wide/wide_test.go", "// x\n")
        self.append("pkg/testhelp/testhelp.go", "// x\n")
        self.selects()

    def test_new_untracked_package_file(self):
        self.write("pkg/deep/more.go", "package deep\n")
        self.selects("23")

    def test_deleted_package(self):
        self.git("rm", "-q", "-r", "pkg/testhelp")
        self.selects()

    def test_schema_and_migration_files_select_their_service(self):
        self.append("pkg/database/sql/schema/purser.sql")
        self.selects("20")
        self.append("pkg/database/sql/migrations/bosun/v1/001_x.sql")
        self.selects("20", "21")

    def test_helper_used_by_one_scenario(self):
        self.append("scripts/stack/lone.sh", "# x\nX=1\n")
        self.assertIn("scripts/stack/lone.sh", self.selects("22"))

    def test_helper_used_through_another_helper(self):
        self.append("scripts/stack/lone_tool.py", "print(2)\n")
        self.selects("22")

    def test_helper_of_manual_scenarios_only_names_them(self):
        self.append("scripts/stack/rare.sh", "X=1\n")
        self.assertRegex(self.selects(), r"manual.*09")

    def test_function_of_an_executed_helper_stays_inside_it(self):
        self.write("scripts/stack/run_me.sh", "shared_step() {\n  echo own\n}\nshared_step\n")
        self.write("scripts/stack/scenarios/22-x.sh", (self.repo / "scripts/stack/scenarios/22-x.sh").read_text() + "bash ../run_me.sh\n")
        self.commit()
        self.replace("scripts/stack/run_me.sh", "own", "mine")
        self.selects("22")

    def test_go_module_of_the_stack_selects_the_scenario_building_it(self):
        self.write("scripts/stack/tool/main.go", f'package main\n\nimport "{PKG}/deep"\n')
        self.write("scripts/stack/scenarios/22-x.sh", (self.repo / "scripts/stack/scenarios/22-x.sh").read_text() + "(cd ../tool && go build .)\n")
        self.commit()
        self.append("pkg/deep/deep.go", "// x\n")
        self.selects("22", "23")

    def test_library_function_selects_its_callers(self):
        self.replace("scripts/stack/lib.sh", "echo b", "echo bb")
        self.selects("21")

    def test_library_function_reached_through_another(self):
        self.replace("scripts/stack/lib.sh", "echo c", "echo cc")
        self.selects("23")

    def test_library_top_level_selects_every_user(self):
        self.replace("scripts/stack/lib.sh", ":=1", ":=2")
        self.selects("20", "21", "22", "23", "24", "25")

    def test_library_comment_selects_the_smoke_set(self):
        self.append("scripts/stack/lib.sh", "# a note\n")
        self.selects()

    def test_self_tests_and_ci_select_the_smoke_set(self):
        self.append("scripts/stack/test_lone.py", "print(3)\n")
        self.append(".github/workflows/ci.yml", "# x\n")
        self.append("README.md")
        self.selects()

    def test_service_no_scenario_exercises_selects_the_smoke_set(self):
        self.append("api_dns/main.go", "// x\n")
        self.selects()

    def test_compose_block_selects_its_service(self):
        self.replace("docker-compose.yml", "1g", "2g")
        self.selects("20")

    def test_shared_compose_parts_select_everything(self):
        self.replace("docker-compose.yml", "x-a: 1", "x-a: 2")
        self.assertIn("docker-compose.yml", self.selects_all())

    def test_unmapped_path_selects_everything_and_is_named(self):
        self.write("brand_new/thing.txt", "x\n")
        self.write("scripts/stack/unused.sh", "true\n")
        self.append("api_billing/main.go", "// x\n")
        why = self.selects_all()
        self.assertRegex(why, r"nothing maps it.*brand_new/thing\.txt")
        self.assertRegex(why, r"scripts/stack/unused\.sh")
        self.assertNotIn("api_billing/main.go", why)

    def test_changed_scenario_selects_itself(self):
        self.append("scripts/stack/scenarios/09-x.sh", "true\n")
        self.selects("09")

    def test_clean_master_selects_every_default_scenario(self):
        self.assertIn("no change", self.selects_all())

    def test_base_a_synced_workspace_records_comes_first(self):
        self.append("pkg/deep/deep.go", "// x\n")
        self.commit()
        self.git("update-ref", "refs/frameworks/synced-base", "HEAD")
        self.git("checkout", "-q", "--detach")
        self.append("api_billing/main.go", "// x\n")
        self.commit()
        self.git("branch", "-f", "master", "HEAD~2")
        self.selects("20")


class VerifyDefault(Affected):
    """verify.sh and verify-target.sh with stubs for what would touch Docker."""

    def verify(self, **env):
        for name in ("verify.sh", "verify-target.sh", "scenario-knobs.sh", "run-credentials.sh"):
            shutil.copy(HERE / name, self.repo / "scripts/stack" / name)
        self.write("scripts/stack/common.sh",
                   'stack_repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"\n'
                   'STACK_SLOT=1 STACK_STATE_DIR="$stack_repo_root/.stack/slot-1" ENV_FILE=/dev/null/none\n'
                   'mkdir -p "$STACK_STATE_DIR"\nstack_require_slot() { :; }\nstack_slot_foreign_owner() { :; }\n'
                   'stack_compose() { :; }\n')
        self.write("scripts/stack/down.sh", "true\n")
        self.write("scripts/stack/up.sh", "echo up; exit 1\n")
        self.write("scripts/stack/scenarios/list.sh", 'echo "list.sh got ${STACK_SCENARIOS-unset}" >&2\nexit 1\n')
        self.write("gitops/clusters/staging/cluster.yaml", "x\n")
        self.commit()
        self.git("branch", "-f", "base", "HEAD")
        clean = {k: v for k, v in os.environ.items() if not k.startswith(("STACK_", "MIST_"))}
        return lambda: (lambda out: out.stdout + out.stderr)(
            run("bash", self.repo / "scripts/stack/verify.sh", env={**clean, **env}))

    def test_without_a_selection_the_affected_scenarios_run(self):
        verify = self.verify()
        self.append("api_billing/main.go", "// x\n")
        out = verify()
        self.assertIn("01,05,06,07,20,47,112", out)
        self.assertRegex(out, r"7 of 12 default scenarios.*STACK_SCENARIOS=default runs all")

    def test_without_a_selection_a_clean_master_runs_the_default_set(self):
        out = self.verify()()
        self.assertRegex(out, r"(?s)every default scenario.*no change")
        self.assertIn("20,21,22,23,24,25,47,112", out)

    def test_an_explicit_default_is_not_narrowed(self):
        verify = self.verify(STACK_SCENARIOS="default")
        self.append("api_billing/main.go", "// x\n")
        self.assertNotIn("7 of 12", verify())

    def test_staging_runs_the_default_set_whatever_changed(self):
        verify = self.verify(STACK_TARGET="staging", FRAMEWORKS_GITOPS_DIR=str(self.repo / "gitops"))
        self.append("api_billing/main.go", "// x\n")
        self.assertIn("list.sh got default", verify())


# The inherited selection cases run once, in Affected.
for _name in [n for n in dir(Affected) if n.startswith("test_")]:
    setattr(VerifyDefault, _name, None)

if __name__ == "__main__":
    unittest.main()
