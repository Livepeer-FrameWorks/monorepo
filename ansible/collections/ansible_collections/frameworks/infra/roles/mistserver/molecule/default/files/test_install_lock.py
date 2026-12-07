"""Test install-lock.py with real processes and a real lock file.

Usage: test_install_lock.py INSTALL_LOCK

Runs on Linux and macOS. The other installer is this process, which takes the
same flock(2) that Helmsman and the edge container's seed take.
"""
import fcntl
import json
import os
import subprocess
import sys
import tempfile
import time

SCRIPT = os.path.abspath(sys.argv[1])
FAILURES = []


def helper(*args, timeout=20):
    return subprocess.run(
        [sys.executable, "-I", SCRIPT] + [str(arg) for arg in args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        universal_newlines=True,
        timeout=timeout,
    )


def held_by_other(directory):
    """Report whether the lock of directory is taken, as Helmsman would see it."""
    lock = os.open(os.path.join(directory, ".install.lock"), os.O_RDONLY | os.O_CREAT, 0o644)
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        return False
    except BlockingIOError:
        return True
    finally:
        os.close(lock)


def take(directory, wait=5, hold=60):
    result = helper("take", directory, wait, hold)
    if result.returncode != 0:
        raise AssertionError("take failed: %s" % result.stderr)
    lines = result.stdout.splitlines()
    if len(lines) != 1:
        raise AssertionError("take printed more than one line: %r" % result.stdout)
    return json.loads(lines[0])["handle"]


def check(name, condition, detail=""):
    if not condition:
        FAILURES.append("%s %s" % (name, detail))


def test_take_holds_until_release(directory):
    handle = take(directory)
    check("take holds the lock after it returns", held_by_other(directory))
    time.sleep(0.5)
    check("the lock stays held", held_by_other(directory))
    result = helper("release", handle)
    check("release succeeds", result.returncode == 0, result.stderr)
    check("release frees the lock", not held_by_other(directory))
    check("release removes the handle", not os.path.exists(handle))


def test_second_take_waits_for_release(directory):
    first = take(directory)
    second = subprocess.Popen(
        [sys.executable, "-I", SCRIPT, "take", directory, "20", "60"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        universal_newlines=True,
    )
    time.sleep(1.5)
    check("the second take still waits", second.poll() is None)
    helper("release", first)
    output, errors = second.communicate(timeout=20)
    check("the second take succeeds after the release", second.returncode == 0, errors)
    handle = json.loads(output)["handle"]
    check("the second take holds the lock", held_by_other(directory))
    helper("release", handle)


def test_take_waits_for_another_installer(directory):
    other = os.open(os.path.join(directory, ".install.lock"), os.O_RDONLY | os.O_CREAT, 0o644)
    fcntl.flock(other, fcntl.LOCK_EX)
    try:
        started = time.monotonic()
        result = helper("take", directory, 1, 60)
        waited = time.monotonic() - started
        check("take gives up while another installer holds the lock", result.returncode == 1, result.stdout)
        check("take waits before it gives up", waited >= 1, "waited %.2f" % waited)
        check("take names the lock", "another installer held" in result.stderr, result.stderr)
        check("take prints no handle", result.stdout == "", result.stdout)
    finally:
        os.close(other)


def test_expired_hold_fails_release(directory):
    handle = take(directory, hold=0.5)
    time.sleep(1.5)
    check("an expired hold frees the lock", not held_by_other(directory))
    result = helper("release", handle)
    check("release fails after the hold expired", result.returncode == 1, result.stderr)
    check("release says the lock was given up", "given up" in result.stderr, result.stderr)
    check("release removes an expired handle", not os.path.exists(handle))


def test_release_refuses_other_paths(directory):
    result = helper("release", directory)
    check("release refuses a path that is no handle", result.returncode == 1, result.stderr)
    check("release leaves that path", os.path.isdir(directory))


def main():
    tests = [
        test_take_holds_until_release,
        test_second_take_waits_for_release,
        test_take_waits_for_another_installer,
        test_expired_hold_fails_release,
        test_release_refuses_other_paths,
    ]
    for test in tests:
        with tempfile.TemporaryDirectory() as directory:
            try:
                test(directory)
            except (AssertionError, subprocess.SubprocessError, ValueError, KeyError) as error:
                FAILURES.append("%s: %s" % (test.__name__, error))
    if FAILURES:
        sys.exit("\n".join(FAILURES))
    print("%d install lock tests passed" % len(tests))


main()
