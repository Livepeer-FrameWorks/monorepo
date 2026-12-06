#!/usr/bin/env python3
"""Exercise the kernel OOM fixture against a fake /proc, cgroup and docker."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent
sys.path.insert(0, str(ROOT))
import processing_oom_pressure as fixture  # noqa: E402

MIB = 1 << 20
VICTIM, CONTROLLER, SIDECAR, ZOMBIE = 40, 10, 11, 12


def write_process(proc, pid, comm, birth, state="S", adj=0):
    directory = proc / str(pid)
    directory.mkdir(parents=True)
    (directory / "stat").write_text(f"{pid} ({comm}) {state} " + " ".join(["0"] * 18) + f" {birth} 0 0\n")
    (directory / "oom_score_adj").write_text(f"{adj}\n")


def build_edge(root, pids=((CONTROLLER, "MistController", "100"), (SIDECAR, "helmsman", "101"),
                           (VICTIM, "MistProcAV", "400"))):
    proc, cgroup = root / "proc", root / "cgroup"
    cgroup.mkdir(parents=True)
    for pid, comm, birth in pids:
        write_process(proc, pid, comm, birth, adj=-5 if pid == SIDECAR else 0)
    (cgroup / "cgroup.procs").write_text("".join(f"{pid}\n" for pid, _, _ in pids))
    (cgroup / "memory.current").write_text(f"{600 * MIB}\n")
    (cgroup / "memory.stat").write_text(f"anon {480 * MIB}\ninactive_file {90 * MIB}\nactive_file {10 * MIB}\n")
    (cgroup / "memory.events").write_text("max 0\noom 0\noom_kill 3\n")
    return proc, cgroup


class Helper:
    def __init__(self, proc, cgroup):
        self.process = subprocess.Popen([sys.executable, "-c", fixture.HELPER, str(proc), str(cgroup)],
                                        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                        text=True)
        assert json.loads(self.process.stdout.readline()) == {"ready": True}

    def ask(self, line):
        self.process.stdin.write(line + "\n")
        self.process.stdin.flush()
        reply = self.process.stdout.readline()
        if not reply:
            self.process.wait(timeout=10)
            return {"exit": self.process.returncode, "stderr": self.process.stderr.read()}
        return json.loads(reply)

    def close(self):
        try:
            self.process.stdin.close()
        except BrokenPipeError:
            pass
        self.process.wait(timeout=10)
        self.process.stdout.close()
        self.process.stderr.close()


def adjustments(proc):
    return {int(path.name): int((path / "oom_score_adj").read_text()) for path in proc.iterdir()}


class HelperTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(prefix="fw-oom-fixture-")
        self.root = Path(self.directory.name)

    def tearDown(self):
        self.directory.cleanup()

    def test_pin_leaves_the_processor_as_the_only_candidate_and_restore_puts_every_value_back(self):
        proc, cgroup = build_edge(self.root)
        helper = Helper(proc, cgroup)
        try:
            self.assertEqual(helper.ask(f"pin {VICTIM} 400"), {"oom_kills": 3, "unkillable_processes": 2})
            self.assertEqual(adjustments(proc), {CONTROLLER: -1000, SIDECAR: -1000, VICTIM: 1000})
            self.assertEqual(helper.ask("restore"), {"restored": 3, "restore_failures": []})
            self.assertEqual(adjustments(proc), {CONTROLLER: 0, SIDECAR: -5, VICTIM: 0})
        finally:
            helper.close()

    def test_restore_skips_a_process_whose_pid_was_reused(self):
        proc, cgroup = build_edge(self.root)
        helper = Helper(proc, cgroup)
        try:
            helper.ask(f"pin {VICTIM} 400")
            (proc / str(VICTIM) / "stat").write_text(f"{VICTIM} (other) S " + " ".join(["0"] * 18) + " 999 0 0\n")
            self.assertEqual(helper.ask("restore"), {"restored": 2, "restore_failures": []})
            self.assertEqual(adjustments(proc)[VICTIM], 1000)
        finally:
            helper.close()

    def test_pin_refuses_a_processor_that_exited_before_the_freeze(self):
        proc, cgroup = build_edge(self.root)
        helper = Helper(proc, cgroup)
        try:
            reply = helper.ask(f"pin {VICTIM} 401")
            self.assertNotEqual(reply.get("exit"), 0)
            self.assertIn("exited before the edge was frozen", reply["stderr"])
            self.assertEqual(adjustments(proc), {CONTROLLER: 0, SIDECAR: -5, VICTIM: 0})
        finally:
            helper.close()

    def test_pin_ignores_zombies_but_restores_and_refuses_when_a_live_process_stays_killable(self):
        for state, expected in (("Z", True), ("S", False)):
            with self.subTest(state=state):
                root = self.root / state
                proc, cgroup = build_edge(root, ((CONTROLLER, "MistController", "100"), (ZOMBIE, "MistOutHTTP", "102"),
                                                 (SIDECAR, "helmsman", "101"), (VICTIM, "MistProcAV", "400")))
                write_stat = (proc / str(ZOMBIE) / "stat")
                write_stat.write_text(f"{ZOMBIE} (MistOutHTTP) {state} " + " ".join(["0"] * 18) + " 102 0 0\n")
                (proc / str(ZOMBIE) / "oom_score_adj").unlink()
                (proc / str(ZOMBIE) / "oom_score_adj").mkdir()
                helper = Helper(proc, cgroup)
                try:
                    reply = helper.ask(f"pin {VICTIM} 400")
                    if expected:
                        self.assertEqual(reply, {"oom_kills": 3, "unkillable_processes": 2})
                    else:
                        self.assertIn(f"could not make edge process {ZOMBIE} unkillable", reply["stderr"])
                        live = {pid: value for pid, value in adjustments_of(proc).items() if pid != ZOMBIE}
                        self.assertEqual(live, {CONTROLLER: 0, SIDECAR: -5, VICTIM: 0})
                finally:
                    helper.close()

    def test_measure_asks_below_everything_reclaim_cannot_take_and_widens_each_step(self):
        proc, cgroup = build_edge(self.root)
        helper = Helper(proc, cgroup)
        try:
            held = 500 * MIB
            for step, gap in ((0, 4 * MIB), (1, 8 * MIB), (3, 32 * MIB)):
                self.assertEqual(helper.ask(f"measure {step}"),
                                 {"oom_kills": 3, "current": 600 * MIB, "held": held, "target": held - gap})
            self.assertEqual(helper.ask("measure 12")["target"], 16 * MIB)
        finally:
            helper.close()


def adjustments_of(proc):
    values = {}
    for path in proc.iterdir():
        try:
            values[int(path.name)] = int((path / "oom_score_adj").read_text())
        except IsADirectoryError:
            pass
    return values


FAKE_DOCKER = r'''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
root = Path(os.environ["FAKE_ROOT"]); proc, cgroup = root / "proc", root / "cgroup"
state_path = root / "docker.json"
state = json.loads(state_path.read_text())
def save(): state_path.write_text(json.dumps(state))
def log(*entry): state["calls"].append(list(entry)); save()
args = sys.argv[1:]
MIB = 1 << 20
if args[0] == "inspect" and args[1] == "--format":
    print("sha256:runner")
elif args[0] == "inspect":
    print(json.dumps([{"Config": {"Labels": {"com.docker.compose.project": "fw-stack-7"}},
                       "HostConfig": {"Memory": state["memory"], "MemorySwap": state["memory_swap"]}}]))
elif args[0] == "ps":
    print("runner")
elif args[0] in ("pause", "unpause"):
    state["paused"] = args[0] == "pause"; log(args[0])
elif args[0] == "update":
    target = int(args[2]); log("update", target, state["paused"])
    if target >= 1 << 30:
        state["memory"], state["memory_swap"] = target, int(args[4]); save(); sys.exit(0)
    assert state["paused"], "limit lowered while the edge runs"
    for path in proc.iterdir():
        expected = 1000 if path.name == "40" else -1000
        assert int((path / "oom_score_adj").read_text()) == expected, ("killable bystander", path.name)
    stat = dict(line.split() for line in (cgroup / "memory.stat").read_text().splitlines())
    current = int((cgroup / "memory.current").read_text()) - int(stat["inactive_file"]) - int(stat["active_file"])
    (cgroup / "memory.stat").write_text("inactive_file 0\nactive_file 0\n")
    if current - state["slab"] <= target:
        state["slab"] -= current - target
        (cgroup / "memory.current").write_text(str(target)); save()
    else:
        events = dict(line.split() for line in (cgroup / "memory.events").read_text().splitlines())
        (cgroup / "memory.events").write_text("oom_kill %d\n" % (int(events["oom_kill"]) + state["kills_per_oom"]))
        (proc / "40" / "stat").unlink(); (proc / "40" / "oom_score_adj").unlink(); (proc / "40").rmdir()
        (cgroup / "cgroup.procs").write_text("10\n11\n")
        (cgroup / "memory.current").write_text(str(current - 200 * MIB)); save()
elif args[0] == "run":
    code = args[args.index("-c") + 1]
    if "saved = {}" in code:
        os.execv(sys.executable, [sys.executable, "-c", code, str(proc), str(cgroup)])
    elif "no stable owned native AV processor" in code:
        print(json.dumps({"processor": {"pid": 40, "birth": "400", "anonymous_bytes": 200 * MIB},
                          "services": {"10": {"comm": "MistController", "birth": "100"},
                                       "11": {"comm": "helmsman", "birth": "101"}}}))
    elif "selected processor survived" in code:
        log("check", state["paused"], state["memory"])
        assert not (proc / "40").exists(), "selected processor survived the claimed OOM"
        print("native processor killed; controller and sidecar stayed alive")
    else:
        sys.exit("unexpected container")
else:
    sys.exit("unexpected docker " + " ".join(args))
'''


class ForceTest(unittest.TestCase):
    def run_force(self, kills_per_oom=1):
        directory = tempfile.TemporaryDirectory(prefix="fw-oom-force-")
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        proc, cgroup = build_edge(root)
        bin_dir = root / "bin"
        bin_dir.mkdir()
        (bin_dir / "docker").write_text(FAKE_DOCKER)
        (bin_dir / "docker").chmod(0o755)
        (root / "docker.json").write_text(json.dumps({"calls": [], "paused": False, "memory": 1 << 30,
                                                      "memory_swap": 1 << 30, "slab": 6 * MIB,
                                                      "kills_per_oom": kills_per_oom}))
        env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}", FAKE_ROOT=str(root),
                   COMPOSE_PROJECT_NAME="fw-stack-7", STACK_TARGET="stack")
        result = subprocess.run([sys.executable, str(ROOT / "processing_oom_pressure.py"), "edge",
                                 "processing+" + "a" * 32, str(root / "proof.json")],
                                env=env, capture_output=True, text=True, timeout=60)
        return result, root, json.loads((root / "docker.json").read_text()), proc

    def test_one_kernel_kill_in_a_frozen_edge_then_limits_scores_and_execution_come_back(self):
        result, root, docker, proc = self.run_force()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(docker["calls"], [
            ["pause"],
            ["update", 500 * MIB - 4 * MIB, True],
            ["update", 496 * MIB - 8 * MIB, True],
            ["update", 1 << 30, True],
            ["unpause"],
            ["check", False, 1 << 30],
        ])
        proof = json.loads((root / "proof.json").read_text())
        self.assertEqual((proof["initial_oom_kills"], proof["final_oom_kills"]), (3, 4))
        self.assertEqual(proof["unkillable_processes"], 2)
        self.assertEqual(adjustments(proc), {CONTROLLER: 0, SIDECAR: -5})

    def test_a_second_kernel_kill_fails_the_fixture_and_still_restores_the_edge(self):
        result, _, docker, proc = self.run_force(kills_per_oom=2)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("did not take exactly one kernel kill", result.stderr)
        self.assertEqual(docker["calls"][-2:], [["update", 1 << 30, True], ["unpause"]])
        self.assertEqual(adjustments(proc), {CONTROLLER: 0, SIDECAR: -5})


if __name__ == "__main__":
    unittest.main()
