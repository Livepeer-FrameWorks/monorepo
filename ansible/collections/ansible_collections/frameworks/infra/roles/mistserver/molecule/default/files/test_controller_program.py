"""Test controller-program.py with a simulated /proc and systemctl.

Usage: test_controller_program.py CONTROLLER_PROGRAM

Reads no real process and starts none. After the tests pass, each change in
MUTANTS is made to a copy of the script in memory, and its test must then fail.
"""
import contextlib
import io
import json
import sys
from unittest import mock

CONTROLLER = "/simulated/bin/MistController"
OLD, NEW, OTHER = (1, 10), (1, 20), (1, 30)


class World:
    """Processes as pid -> dict(parent, path, id, state, error)."""

    def __init__(self, processes, main=100, on_read=None):
        self.processes = processes
        self.main = main
        self.on_read = on_read or (lambda world, pid: None)
        self.now = 0.0

    def process(self, pid):
        if pid not in self.processes:
            raise FileNotFoundError(pid)
        return self.processes[pid]

    def readlink(self, path):
        pid = int(path.split("/")[2])
        process = self.process(pid)
        if process.get("error"):
            raise process["error"](pid)
        return process["path"]

    def stat(self, path):
        if path == CONTROLLER:
            return mock.Mock(st_dev=NEW[0], st_ino=NEW[1])
        pid = int(path.split("/")[2])
        identity = self.process(pid)["id"]
        self.on_read(self, pid)
        return mock.Mock(st_dev=identity[0], st_ino=identity[1])

    def open(self, path, *_args):
        pid = int(path.split("/")[2])
        if pid in self.processes and self.processes[pid].get("gone"):
            raise FileNotFoundError(path)
        process = self.process(pid)
        return io.StringIO("%d (Mist (x) y) %s %d 0" % (pid, process.get("state", "S"), process["parent"]))

    def listdir(self, _path):
        return ["self"] + [str(pid) for pid in self.processes]

    def run(self, _command, **_kwargs):
        output = "MainPID=%d\nActiveState=inactive\nSubState=dead\nResult=success\n" % self.main
        return mock.Mock(returncode=0, stdout=output, stderr="")

    def sleep(self, seconds):
        self.now += seconds


def run(source, world, timeout="0"):
    """Return the script's state, or "error" when it exits with a message."""
    output = io.StringIO()
    with mock.patch("os.readlink", world.readlink), mock.patch("os.stat", world.stat), \
            mock.patch("os.listdir", world.listdir), mock.patch("os.path.realpath", lambda path: path), \
            mock.patch("subprocess.run", world.run), mock.patch("time.sleep", world.sleep), \
            mock.patch("time.monotonic", lambda: world.now), \
            mock.patch("sys.argv", ["script", "unit", CONTROLLER, timeout]), contextlib.redirect_stdout(output):
        try:
            exec(compile(source, "controller-program.py", "exec"), {"__name__": "script", "open": world.open})
        except SystemExit as exit_error:
            return "error" if exit_error.code else "ok"
    return json.loads(output.getvalue())["state"]


def controller(parent, identity, **extra):
    return dict({"parent": parent, "path": CONTROLLER, "id": identity}, **extra)


def with_child(**extra):
    return World({100: controller(1, NEW), 101: controller(100, NEW, **extra)})


def zombie_child(source):
    return run(source, with_child(state="Z", error=FileNotFoundError)), "current"


def child_ends_with_permission_error(source):
    return run(source, with_child(state="Z", error=PermissionError)), "current"


def live_unreadable_child(source):
    return run(source, with_child(error=PermissionError)), "error"


def process_ends_during_listing(source):
    return run(source, with_child(gone=True)), "current"


def main_ends_after_children(source):
    def end(world, pid):
        if pid == 101:
            world.main = 0
    world = with_child()
    world.on_read = end
    return run(source, world), "stopped"


def main_takes_over_during_read(source):
    def take_over(world, pid):
        if pid == 101:
            world.processes[100]["id"] = NEW
    world = World({100: controller(1, OLD), 101: controller(100, NEW)}, on_read=take_over)
    return run(source, world), "current"


def main_stays_zombie(source):
    return run(source, World({100: controller(1, NEW, state="Z", error=FileNotFoundError)})), "error"


def outdated_child(source):
    return run(source, World({100: controller(1, NEW), 101: controller(100, OLD)})), "outdated"


def other_program_of_child(source):
    world = with_child()
    world.processes[102] = {"parent": 100, "path": "/simulated/bin/MistInHLS", "id": OTHER}
    return run(source, world), "current"


def controller_of_another_parent(source):
    world = with_child()
    world.processes[200] = controller(1, OLD)
    return run(source, world), "current"


def replaced_file(source):
    processes = {100: {"parent": 1, "path": CONTROLLER + " (deleted)", "id": OLD}}
    return run(source, World(processes)), "outdated"


def takeover_finishes_while_waiting(source):
    class Waiting(World):
        def sleep(self, seconds):
            super().sleep(seconds)
            if self.now >= 1:
                self.processes[100]["id"] = NEW
    return run(source, Waiting({100: controller(1, OLD)}), "5"), "current"


MUTANTS = [
    (zombie_child, "        except Changed:\n            # An ended child",
     "        except ZeroDivisionError:\n            # An ended child"),
    (child_ends_with_permission_error, '[0] in "ZX"', '[0] in "X"'),
    (live_unreadable_child, '[0] in "ZX"', '[0] in "ZXS"'),
    (process_ends_during_listing, "        except Changed:\n            continue\n\n\ndef inspect(",
     "        except ZeroDivisionError:\n            continue\n\n\ndef inspect("),
    (main_ends_after_children, 'read_unit(unit)["MainPID"] != values["MainPID"] or ', ""),
    (main_takes_over_during_read, " or program(pid) != main_program", ""),
    (main_stays_zombie, "    except (FileNotFoundError, ProcessLookupError):\n        raise Changed()\n    except PermissionError",
     "    except (FileNotFoundError, ProcessLookupError):\n        return sys.argv[2], file_id(sys.argv[2])\n    except PermissionError"),
    (outdated_child, "            outdated.append(child)", "            pass"),
    (other_program_of_child, "if path == expected and identity", "if identity"),
    (controller_of_another_parent, "[1] == parent:", "[1] >= 0:"),
    (replaced_file, "path = path[: -len(DELETED)]", "pass"),
    (takeover_finishes_while_waiting, 'if state != "outdated" or time', "if True or time"),
]


def main():
    with open(sys.argv[1]) as handle:
        source = handle.read()
    failures = 0
    for test, old, new in MUTANTS:
        got, want = test(source)
        if got != want:
            print("FAIL %s: got %s, want %s" % (test.__name__, got, want))
            failures += 1
            continue
        if source.count(old) != 1:
            print("FAIL %s: the script has %d times: %r" % (test.__name__, source.count(old), old))
            failures += 1
            continue
        changed, want = test(source.replace(old, new))
        if changed == want:
            print("FAIL %s: passes without the check it covers" % test.__name__)
            failures += 1
            continue
        print("ok %s: %s; without its check: %s" % (test.__name__, got, changed))
    print("%d of %d tests failed" % (failures, len(MUTANTS)))
    return 1 if failures else 0


sys.exit(main())
