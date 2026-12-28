#!/usr/bin/env python3
"""Checks that verify-prepush.sh ends a hung stage and no working one, with throwaway stages in a throwaway
repository. A `docker` and a `dockerd` of its own stand in for the real ones."""
import os
import pathlib
import re
import shutil
import signal
import subprocess
import tempfile
import time
import unittest

ROOT = pathlib.Path(__file__).resolve().parent.parent
COPIED = ("scripts/verify-prepush.sh", "scripts/run-labelled.sh", "scripts/stage-watchdog.py")
IDLE = 3
# Longer than the idle limit, so a stage that is still working when it passes proves it was not ended.
WORK = 3 * IDLE
# A stage that ends only by itself would take this long.
LIMIT = 60

BUSY = "end=$$(($$(date +%s) + {0})); while [ $$(date +%s) -lt $$end ]; do :; done".format(WORK)
MAKEFILE = f"""SHELL := /bin/bash
quick first-after-slow-setup second-after-slow-setup first-after-hung-setup second-after-hung-setup:
	@echo $@ ran
slow-setup:
	@{BUSY}
hung-setup:
	@sleep 1000
fails:
	@echo broken; exit 3
hung:
	@echo started; echo $$$$ >$(PIDS)/hung; sleep 1001 & sleep 1002
hung-ignoring-term:
	@trap '' TERM; echo $$$$ >$(PIDS)/ignoring; while :; do sleep 1003; done
hung-orphan:
	@( python3 -c 'import time; time.sleep(1004)' & ) ; echo main process done
busy:
	@{BUSY}
busy-child:
	@( {BUSY} ) & wait
busy-short-children:
	@for i in $$(seq 1 {WORK * 5}); do /bin/bash -c 'for ((i = 0; i < 100000; i++)); do :; done'; sleep 0.1; done
talking:
	@for i in $$(seq 1 {WORK}); do echo $$i; sleep 1; done
container:
	@docker run -d image >/dev/null; sleep {WORK}
container-idle:
	@docker run -d image >/dev/null; sleep 1005
other-containers:
	@sleep 1006
image-build:
	@docker build .
interrupted:
	@trap 'echo cleaned >$(PIDS)/cleaned; exit 1' TERM; echo $$$$ >$(PIDS)/interrupted; while :; do sleep 0.2; done
"""
# Runs nothing: records the label of each container, reports CPU for them, and lets a build wait on its daemon.
DOCKER = f"""#!/bin/bash
echo "$*" >>"$FAKE_DOCKER/calls"
case $1 in
  run) for word in "$@"; do case $word in frameworks.verify-prepush.stage=*) echo "$word" >>"$FAKE_DOCKER/labels" ;; esac; done ;;
  ps) for word in "$@"; do case $word in
        label=*) if grep -qxF "${{word#label=}}" "$FAKE_DOCKER/labels" 2>/dev/null; then echo c0ffee; fi ;; esac; done ;;
  stats) echo "$(cat "$FAKE_DOCKER/cpu")%" ;;
  build) sleep {WORK} ;;
esac
"""


class Repository:
    """A repository with the stages above, and what verify-prepush did in it."""

    def __init__(self, container_cpu):
        self.dir = pathlib.Path(tempfile.mkdtemp(prefix="fw-prepush-")).resolve()
        self.repo, self.pids, self.docker = self.dir / "repo", self.dir / "pids", self.dir / "docker"
        for path in (self.repo / "scripts", self.pids, self.docker):
            path.mkdir(parents=True)
        for path in COPIED:
            if (ROOT / path).exists():
                shutil.copy(ROOT / path, self.repo / path)
        (self.repo / "Makefile").write_text(MAKEFILE)
        (self.docker / "docker").write_text(DOCKER)
        (self.docker / "docker").chmod(0o755)
        (self.docker / "cpu").write_text(container_cpu)
        self.env = {
            **{k: v for k, v in os.environ.items() if not k.startswith(("GIT_", "MAKE", "MFLAGS", "VERIFY_PREPUSH"))},
            "PATH": f"{self.docker}{os.pathsep}{os.environ['PATH']}", "FAKE_DOCKER": str(self.docker),
            "PIDS": str(self.pids), "VERIFY_PREPUSH_IDLE_SECONDS": str(IDLE),
        }
        git = ["git", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "core.hooksPath=/dev/null"]
        for command in (["init", "-q"], ["add", "."], ["commit", "-qm", "test: fixture"]):
            subprocess.run([*git, *command], cwd=self.repo, env=self.env, check=True)

    def start(self, *stages):
        self.run = subprocess.Popen(
            [self.repo / "scripts/verify-prepush.sh", str(len(stages)), *stages], cwd=self.repo, env=self.env,
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, encoding="utf-8", start_new_session=True,
        )

    def finish(self):
        """Waits for the end and reads the result of each stage."""
        try:
            self.output, _ = self.run.communicate(timeout=LIMIT)
            self.ended = True
        except subprocess.TimeoutExpired:
            self.ended, self.output = False, ""
        self.results = {
            stage: result for result, stage in re.findall(r"^  (PASS|FAIL|SKIP)\s+(\S+)", self.output, re.M)
        }

    def remove(self):
        """Also ends what a stage that was not ended left running."""
        for line in processes(self.dir, r"(sleep|.*sleep\() ?100\d\)?"):
            try:
                os.kill(int(line.split()[0]), signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass
        self.run.wait(10)
        self.run.stdout.close()
        shutil.rmtree(self.dir, True)


def processes(directory, pattern):
    """The `pid command` of the processes whose command names the directory or is the pattern."""
    listed = subprocess.run(["ps", "-axww", "-o", "pid=,command="], capture_output=True, text=True).stdout
    lines = [line.strip() for line in listed.splitlines()]
    return [
        line for line in lines
        if directory and str(directory) in line or re.fullmatch(rf"\d+\s+{pattern}", line)
    ]


class Stages(unittest.TestCase):
    """One run of verify-prepush with every kind of stage in it, so each also shows that the others continue."""

    maxDiff = None

    @classmethod
    def setUpClass(cls):
        cls.repository = Repository(container_cpu="35.10")
        cls.addClassCleanup(cls.repository.remove)
        daemon = subprocess.Popen(["bash", "-c", "exec -a dockerd bash -c 'while :; do :; done'"])
        cls.addClassCleanup(daemon.wait)
        cls.addClassCleanup(daemon.kill)
        cls.repository.start(
            "hung", "hung-ignoring-term", "hung-orphan", "busy", "busy-child", "busy-short-children", "talking",
            "container", "other-containers", "image-build", "fails", "quick",
            "first-after-slow-setup+slow-setup", "second-after-slow-setup+slow-setup",
            "first-after-hung-setup+hung-setup", "second-after-hung-setup+hung-setup",
        )
        cls.repository.finish()
        cls.results, cls.output = cls.repository.results, cls.repository.output

    def setUp(self):
        self.assertTrue(self.repository.ended, f"verify-prepush still ran after {LIMIT} s")

    def assert_ended(self, stage, pattern):
        self.assertEqual(self.results[stage], "FAIL", self.output)
        self.assertIn(f"[{stage}] stage-watchdog: ended {stage} because it hung", self.output)
        self.assertEqual(processes(None, pattern), [])

    def assert_not_ended(self, *stages):
        self.assertEqual({stage: self.results[stage] for stage in stages}, dict.fromkeys(stages, "PASS"), self.output)

    def test_the_run_fails_and_reports_every_stage(self):
        self.assertEqual(self.repository.run.returncode, 1)
        self.assertEqual(len(self.results), 16)
        self.assert_not_ended("quick", "talking")

    def test_a_hung_stage_is_ended_with_its_process_tree_in_the_log(self):
        self.assert_ended("hung", r"sleep 100[12]")
        shell = (self.repository.pids / "hung").read_text().strip()
        for seconds in (1001, 1002):
            self.assertRegex(self.output, rf"\[hung\]\s+\d+\s+{shell}\s.*  sleep {seconds}")

    def test_a_stage_that_ignores_sigterm_is_killed(self):
        self.assert_ended("hung-ignoring-term", "sleep 1003")
        with self.assertRaises(ProcessLookupError):
            os.kill(int((self.repository.pids / "ignoring").read_text()), 0)

    def test_a_process_left_behind_with_the_output_open_is_a_hang(self):
        self.assertIn("[hung-orphan] main process done", self.output)
        self.assert_ended("hung-orphan", r".*sleep\(1004\)")

    def test_a_quiet_stage_that_uses_cpu_is_not_ended(self):
        self.assert_not_ended("busy", "busy-child", "busy-short-children")

    def test_a_quiet_stage_whose_container_uses_cpu_is_not_ended(self):
        self.assert_not_ended("container")

    def test_the_container_of_another_stage_does_not_keep_a_hung_stage(self):
        self.assert_ended("other-containers", "sleep 1006")

    def test_a_quiet_image_build_whose_daemon_uses_cpu_is_not_ended(self):
        self.assert_not_ended("image-build")

    def test_waiting_for_a_setup_is_not_a_hang(self):
        self.assert_not_ended("first-after-slow-setup", "second-after-slow-setup")

    def test_a_hung_setup_fails_its_stage_and_frees_the_next(self):
        self.assert_ended("first-after-hung-setup", "sleep 1000")
        self.assert_ended("second-after-hung-setup", "sleep 1000")

    def test_a_failing_stage_keeps_its_status(self):
        self.assertIn("=== fails failed (status 2)", self.output)


class Runs(unittest.TestCase):
    def repository(self):
        repository = Repository(container_cpu="0.00")
        self.addCleanup(repository.remove)
        return repository

    def test_a_hung_stage_with_an_idle_container_ends_with_its_container(self):
        repository = self.repository()
        repository.start("container-idle")
        repository.finish()
        self.assertEqual(repository.results, {"container-idle": "FAIL"})
        self.assertIn("rm -fv c0ffee", (repository.docker / "calls").read_text().splitlines())
        self.assertEqual(processes(None, "sleep 1005"), [])

    def test_an_interrupt_lets_a_stage_clean_up(self):
        repository = self.repository()
        repository.start("interrupted")
        deadline = time.monotonic() + 20
        while not (repository.pids / "interrupted").exists() and time.monotonic() < deadline:
            time.sleep(0.1)
        repository.run.terminate()
        repository.finish()
        self.assertEqual(repository.run.returncode, 143, repository.output)
        self.assertTrue((repository.pids / "cleaned").exists(), repository.output)
        self.assertFalse((repository.dir / "repo.prepush").exists())


if __name__ == "__main__":
    unittest.main()
