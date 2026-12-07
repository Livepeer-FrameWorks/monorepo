"""Hold a component's install lock across the tasks of one install.

Usage:
  install-lock.py take DIR WAIT HOLD
  install-lock.py release HANDLE

The lock is an exclusive flock(2) on DIR/.install.lock, the lock that Helmsman
and the edge container's seed hold while they change the files in DIR. Linux
and macOS both have flock(2); macOS has no flock(1) command, so the role runs
this script on both.

take waits up to WAIT seconds for the lock. A background process then keeps it
until release ends that process or HOLD seconds pass, and take prints one JSON
object whose "handle" is passed to release. When WAIT passes, take exits with 1
and leaves the lock alone.

release ends the background process and waits until the lock is free. It exits
with 1 when HOLD ran out first: another installer could then have changed DIR
during the install.

Runs on Python 3.7, the oldest version that Ansible supports on a host.
"""
import fcntl
import json
import os
import shutil
import sys
import tempfile
import time

LOCK_FILE = ".install.lock"
POLL = 0.1
RELEASE_WAIT = 30


def take(directory, wait, hold):
    path = os.path.join(directory, LOCK_FILE)
    # A lock file another account made can still be read, and reading is
    # enough to lock it.
    lock = os.open(path, os.O_RDONLY | os.O_CREAT, 0o644)
    if lock < 3:
        # The background process points 0, 1 and 2 at /dev/null.
        moved = fcntl.fcntl(lock, fcntl.F_DUPFD, 3)
        os.close(lock)
        lock = moved
    deadline = time.monotonic() + wait
    while True:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            break
        except BlockingIOError:
            if time.monotonic() >= deadline:
                sys.exit("another installer held %s for %s seconds" % (path, wait))
            time.sleep(POLL)
    handle = tempfile.mkdtemp(prefix="frameworks-install-lock-")
    child = os.fork()
    if child == 0:
        os.setsid()
        if os.fork() != 0:
            os._exit(0)
        keep(lock, handle, hold)
    os.waitpid(child, 0)
    # The lock belongs to the open file, which the background process keeps
    # open after this process exits.
    print(json.dumps({"handle": handle, "lock": path}))


def keep(lock, handle, hold):
    # The caller reads this process's output until every copy of it is closed.
    null = os.open(os.devnull, os.O_RDWR)
    for descriptor in (0, 1, 2):
        os.dup2(null, descriptor)
    os.closerange(3, lock)
    os.closerange(lock + 1, 65536)
    deadline = time.monotonic() + hold
    release = os.path.join(handle, "release")
    while not os.path.exists(release):
        if time.monotonic() >= deadline:
            os.close(lock)
            open(os.path.join(handle, "expired"), "w").close()
            os._exit(0)
        time.sleep(POLL)
    os.close(lock)
    shutil.rmtree(handle, ignore_errors=True)
    os._exit(0)


def release(handle):
    if not os.path.basename(handle).startswith("frameworks-install-lock-"):
        sys.exit("not an install lock handle: %s" % handle)
    if not os.path.isdir(handle):
        sys.exit("the install lock of %s is no longer held" % handle)
    open(os.path.join(handle, "release"), "w").close()
    deadline = time.monotonic() + RELEASE_WAIT
    while os.path.isdir(handle):
        if os.path.exists(os.path.join(handle, "expired")):
            shutil.rmtree(handle, ignore_errors=True)
            sys.exit("the install lock was given up before the install ended; another installer may have changed its files")
        if time.monotonic() >= deadline:
            sys.exit("the install lock was not released within %d seconds" % RELEASE_WAIT)
        time.sleep(POLL)


def main():
    if len(sys.argv) == 5 and sys.argv[1] == "take":
        take(sys.argv[2], float(sys.argv[3]), float(sys.argv[4]))
    elif len(sys.argv) == 3 and sys.argv[1] == "release":
        release(sys.argv[2])
    else:
        sys.exit(__doc__)


try:
    main()
except OSError as error:
    sys.exit("install lock: %s" % error)
