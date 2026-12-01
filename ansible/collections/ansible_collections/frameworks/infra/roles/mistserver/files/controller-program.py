"""Report whether a systemd unit's MistController runs the installed program.

Usage: controller-program.py UNIT CONTROLLER TIMEOUT

Only the unit's main process and its direct children are read, so a controller
of another unit is never considered. No Mist program is started and no signal
is sent. Prints one JSON object whose "state" is:

  stopped   the unit has no main process; the detail has systemd's states and
            result, which tell a crash from a stop
  current   the main process runs the installed file, and so does each child
            that runs MistController
  outdated  a controller runs a file that was replaced, after waiting up to
            TIMEOUT seconds for a takeover to finish
  other     the main process runs another program than CONTROLLER

Exits with 1 and a message on stderr when it cannot tell. Runs on Python 3.7,
the oldest version that Ansible supports on a host.
"""
import json
import os
import subprocess
import sys
import time

DELETED = " (deleted)"
PROPERTIES = ("MainPID", "ActiveState", "SubState", "Result")
# Reads that start over because a process ended or changed, 0.1 seconds apart.
MAX_READS = 50


class Changed(Exception):
    """A process ended or changed its program while it was read."""


def read_unit(unit):
    command = ["systemctl", "show", unit] + ["--property=" + name for name in PROPERTIES]
    result = subprocess.run(
        command, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True, timeout=30
    )
    values = dict(line.split("=", 1) for line in result.stdout.splitlines() if "=" in line)
    if result.returncode != 0 or not values.get("MainPID", "").isdigit():
        raise RuntimeError(
            "systemctl show %s failed (exit code %d): %s"
            % (unit, result.returncode, result.stderr.strip() or "no MainPID in its output")
        )
    return values


def state_and_parent(pid):
    try:
        with open("/proc/%d/stat" % pid) as handle:
            # The name in parentheses can contain spaces.
            fields = handle.read().rpartition(")")[2].split()
    except (FileNotFoundError, ProcessLookupError):
        raise Changed()
    return fields[0], int(fields[1])


def file_id(path):
    # A process keeps the inode of its program in use, so a replacement cannot
    # have the same one. Contents are not compared: an update can replace other
    # Mist programs and leave the contents of MistController the same.
    info = os.stat(path)
    return (info.st_dev, info.st_ino)


def program(pid):
    link = "/proc/%d/exe" % pid
    try:
        path = os.readlink(link)
        identity = file_id(link)
    except (FileNotFoundError, ProcessLookupError):
        raise Changed()
    except PermissionError:
        # Linux also reports this for a process that ends during the read. One
        # that still runs must not be skipped, so that fails.
        if state_and_parent(pid)[0] in "ZX":
            raise Changed()
        raise
    if path.endswith(DELETED):
        path = path[: -len(DELETED)]
    return path, identity


def children(parent):
    for entry in os.listdir("/proc"):
        if not entry.isdigit():
            continue
        try:
            if state_and_parent(int(entry))[1] == parent:
                yield int(entry)
        except Changed:
            continue


def inspect(unit, controller):
    values = read_unit(unit)
    pid = int(values["MainPID"])
    if pid == 0:
        return "stopped", "%s has no main process (systemd state %s/%s, last result %s)" % (
            unit, values.get("ActiveState"), values.get("SubState"), values.get("Result")
        )
    expected = os.path.realpath(controller)
    try:
        installed = file_id(expected)
    except FileNotFoundError:
        installed = None
    main_program = program(pid)
    if main_program[0] != expected:
        return "other", "the main process %d of %s runs %s" % (pid, unit, main_program[0])
    outdated = [pid] if main_program[1] != installed else []
    for child in children(pid):
        try:
            path, identity = program(child)
        except Changed:
            # An ended child, also one that its parent has not reaped, runs
            # nothing. The read of the main process below still has to match.
            continue
        if path == expected and identity != installed:
            outdated.append(child)
    if read_unit(unit)["MainPID"] != values["MainPID"] or program(pid) != main_program:
        raise Changed()
    if outdated:
        return "outdated", "processes of %s that run a replaced %s: %s" % (
            unit, expected, ", ".join(str(number) for number in outdated)
        )
    return "current", "%s runs %s" % (unit, expected)


def inspect_unchanged(unit, controller):
    for _ in range(MAX_READS):
        try:
            return inspect(unit, controller)
        except Changed:
            time.sleep(0.1)
    raise RuntimeError("the processes of %s kept changing while they were read" % unit)


def main():
    unit, controller, timeout = sys.argv[1], sys.argv[2], float(sys.argv[3])
    deadline = time.monotonic() + timeout
    while True:
        state, detail = inspect_unchanged(unit, controller)
        if state != "outdated" or time.monotonic() >= deadline:
            print(json.dumps({"state": state, "detail": detail}))
            return
        time.sleep(0.25)


try:
    main()
except (OSError, RuntimeError, subprocess.SubprocessError) as error:
    sys.exit("Cannot read the program that MistServer runs: %s" % error)
