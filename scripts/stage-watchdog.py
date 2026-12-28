#!/usr/bin/env python3
"""Runs a verify-prepush stage and ends it when it hangs.

usage: stage-watchdog.py --name STAGE [--idle-seconds N] [--waiting FILE] -- COMMAND [ARG...]

Passes the command's output through and exits with its status. A stage hangs when for N seconds (600) it wrote no
output and used no CPU to speak of: less than 0.5% of one core over that time, which leaves room for the timers of an
idle process. Then its process tree goes to the output, every process and container of the stage is ended, and the
exit status is 124. While FILE exists the stage waits for its turn and does not count as hung.

CPU is that of
- the command and all its descendants, also those whose parent has exited;
- the containers the stage started through `docker run` or `docker create`, which a docker command placed first in
  its PATH labels;
- the Docker daemon while the stage runs a `docker build`, `pull`, `push` or `compose`, whose work no container or
  descendant of the stage shows.
A hung stage whose containers use CPU while idle is therefore not ended until they stop.
"""
import argparse
import os
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import uuid

CPU_SHARE = 0.005
# An idle daemon uses CPU too, so only a rate above this counts as work for a build or pull.
DAEMON_CPU_SHARE = 0.05
TERM_GRACE_SECONDS = 10
RUN_VARIABLE = "VERIFY_PREPUSH_STAGE_RUN"
CONTAINER_LABEL = "frameworks.verify-prepush.stage"
DAEMON_COMMANDS = {"build", "buildx", "builder", "pull", "push", "compose"}
DAEMONS = re.compile(r"^(dockerd|buildkitd|containerd|com\.docker\..*)$")

# Labels every container of `docker run` and `docker create`, and leaves other docker commands as they are.
DOCKER_SHIM = r"""
arguments=("$@")
index=0
while (( index < ${#arguments[@]} )); do
  case ${arguments[index]} in
    --config|--context|-c|--host|-H|--log-level|-l|--tlscacert|--tlscert|--tlskey) index=$((index + 2)) ;;
    -*) index=$((index + 1)) ;;
    *) break ;;
  esac
done
[[ ${arguments[index]:-} != container ]] || index=$((index + 1))
case ${arguments[index]:-} in
  run|create)
    arguments=("${arguments[@]:0:index+1}" --label "$label" "${arguments[@]:index+1}")
    ;;
esac
if (( ${#arguments[@]} == 0 )); then exec "$docker"; fi
exec "$docker" "${arguments[@]}"
"""


class Process:
    def __init__(self, pid, ppid, uid, started, state, elapsed, cpu, command):
        self.pid, self.ppid, self.uid, self.started = pid, ppid, uid, started
        self.state, self.elapsed, self.cpu, self.command = state, elapsed, cpu, command

    @property
    def key(self):
        return self.pid, self.started

    @property
    def words(self):
        return self.command.split()

    @property
    def program(self):
        return os.path.basename(self.words[0]) if self.words else ""

    @property
    def docker_command(self):
        """Whether it is a docker client that has the daemon build or transfer an image."""
        names = [os.path.basename(word) for word in self.words[:2]]  # A wrapper script has its interpreter first.
        return "docker" in names and bool(DAEMON_COMMANDS.intersection(self.words))


def cpu_seconds(text):
    """[[DD-]HH:]MM:SS[.cc] of ps"""
    days, _, clock = text.rpartition("-")
    seconds = 0.0
    for part in clock.split(":"):
        seconds = seconds * 60 + float(part)
    return seconds + 86400 * int(days or 0)


def linux_cpu_seconds(pid):
    """CPU of a process and of its children that have exited, at a finer resolution than the whole seconds of ps."""
    with open(f"/proc/{pid}/stat", encoding="utf-8", errors="replace") as stat:
        fields = stat.read().rpartition(")")[2].split()
    return sum(int(ticks) for ticks in fields[11:15]) / os.sysconf("SC_CLK_TCK")


def processes():
    """pid -> Process, for every process of the machine"""
    listing = subprocess.run(
        ["ps", "-axww", "-o", "pid=,ppid=,uid=,lstart=,stat=,etime=,time=,command="],
        env={**os.environ, "LC_ALL": "C"}, stdout=subprocess.PIPE, encoding="utf-8", errors="replace", check=True,
    ).stdout
    found = {}
    for line in listing.splitlines():
        fields = line.split(None, 11)
        if len(fields) < 11:
            continue
        pid, ppid, uid = (int(field) for field in fields[:3])
        cpu = cpu_seconds(fields[10])
        if sys.platform == "linux":
            try:
                cpu = linux_cpu_seconds(pid)
            except (OSError, ValueError, IndexError):
                continue  # It exited after ps listed it.
        command = fields[11] if len(fields) > 11 else ""
        found[pid] = Process(pid, ppid, uid, " ".join(fields[3:8]), fields[8], fields[9], cpu, command)
    return found


def descendants(found, roots):
    children = {}
    for process in found.values():
        children.setdefault(process.ppid, []).append(process)
    tree, queue = {}, list(roots)
    while queue:
        process = queue.pop()
        if process.pid not in tree:
            tree[process.pid] = process
            queue.extend(children.get(process.pid, []))
    return tree


class Stage:
    def __init__(self, options):
        self.name = options.name
        self.run = f"{os.getpid()}-{uuid.uuid4().hex}"
        self.known = set()
        self.cpu_by_process = {}
        self.daemon_cpu = None
        self.container_sample = time.monotonic()
        self.last_output = time.monotonic()
        self.output_ended = threading.Event()
        self.bin = None
        self.docker = shutil.which("docker")
        environment = {**os.environ, RUN_VARIABLE: self.run}
        if self.docker:
            self.bin = tempfile.mkdtemp(prefix="verify-prepush-docker-")
            shim = os.path.join(self.bin, "docker")
            with open(shim, "w", encoding="utf-8") as script:
                script.write("#!/usr/bin/env bash\n")
                script.write(f"docker={shlex.quote(self.docker)}\nlabel={CONTAINER_LABEL}={self.run}\n{DOCKER_SHIM}")
            os.chmod(shim, 0o755)
            environment["PATH"] = self.bin + os.pathsep + environment["PATH"]
        self.child = subprocess.Popen(
            options.command, env=environment, stdout=subprocess.PIPE, stderr=subprocess.STDOUT
        )
        self.reader = threading.Thread(target=self.pass_output, daemon=True)
        self.reader.start()

    def pass_output(self):
        while chunk := os.read(self.child.stdout.fileno(), 65536):
            self.last_output = time.monotonic()
            write(chunk)
        self.output_ended.set()

    def carrying_run(self, found):
        """The processes with this stage's environment, which finds one that left the tree between two looks.
        macOS shows no environment of the programs it ships."""
        marker = f"{RUN_VARIABLE}={self.run}"
        if sys.platform != "linux":
            shown = subprocess.run(
                ["ps", "-xwwE", "-o", "pid=,command="], stdout=subprocess.PIPE, encoding="utf-8", errors="replace"
            ).stdout
            return {int(line.split(None, 1)[0]) for line in shown.splitlines() if marker in line}
        carrying = set()
        for process in found.values():
            if process.uid == os.getuid():
                try:
                    with open(f"/proc/{process.pid}/environ", "rb") as environment:
                        if marker.encode() in environment.read().split(b"\0"):
                            carrying.add(process.pid)
                except OSError:
                    pass  # It exited, or it is not ours to read.
        return carrying

    def members(self, found):
        """The stage's live processes. One seen in the tree stays a member after its parent exits."""
        carrying = self.carrying_run(found)
        roots = [
            process for process in found.values()
            if process.pid == self.child.pid and self.child.returncode is None
            or process.key in self.known
            or process.pid in carrying
        ]
        tree = descendants(found, roots)
        self.known = {process.key for process in tree.values()}
        return {pid: process for pid, process in tree.items() if not process.state.startswith("Z")}

    def cpu_used(self, members):
        """CPU the processes used since the last call; all of it for one not seen before."""
        used = sum(max(0.0, p.cpu - self.cpu_by_process.get(p.key, 0.0)) for p in members.values())
        self.cpu_by_process = {p.key: p.cpu for p in members.values()}
        return used

    def daemon_cpu_used(self, found, members, interval):
        """CPU the Docker daemon used since the last call, when the stage has it build or pull."""
        if not any(p.docker_command for p in members.values()):
            self.daemon_cpu = None
            return 0.0
        daemons = [p for p in found.values() if DAEMONS.match(p.program) and p.pid not in members]
        total = sum(p.cpu for p in descendants(found, daemons).values())
        used = 0.0 if self.daemon_cpu is None else total - self.daemon_cpu
        self.daemon_cpu = total
        return used if used >= DAEMON_CPU_SHARE * interval else 0.0

    def docker_output(self, *arguments, timeout=30):
        """What a docker command printed, or nothing when the daemon does not answer."""
        if not self.docker:
            return ""
        try:
            return subprocess.run(
                [self.docker, *arguments], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL, timeout=timeout, encoding="utf-8", errors="replace",
            ).stdout
        except (OSError, subprocess.TimeoutExpired):
            return ""

    def containers(self, *flags):
        return self.docker_output("ps", "-q", *flags, "--filter", f"label={CONTAINER_LABEL}={self.run}").split()

    def container_cpu_used(self):
        """CPU of the stage's containers since the last call, from the share of a core they use now."""
        since, self.container_sample = self.container_sample, time.monotonic()
        running = self.containers()
        if not running:
            return 0.0
        shares = self.docker_output("stats", "--no-stream", "--format", "{{.CPUPerc}}", *running)
        percent = sum(float(share) for share in re.findall(r"([0-9.]+)%", shares))
        return percent / 100 * (self.container_sample - since)

    def wait(self, seconds):
        """Waits for the command to exit, or once it has, for the end of its output."""
        if self.child.poll() is not None:
            self.output_ended.wait(seconds)
            return
        try:
            self.child.wait(seconds)
        except subprocess.TimeoutExpired:
            pass

    def finished(self):
        return self.child.poll() is not None and self.output_ended.is_set()

    def end(self):
        """Ends every process and container of the stage; a process that ignores SIGTERM gets SIGKILL."""
        deadline = time.monotonic() + TERM_GRACE_SECONDS
        self.signal_members(signal.SIGTERM)
        while self.alive() and time.monotonic() < deadline:
            time.sleep(0.2)
        deadline = time.monotonic() + TERM_GRACE_SECONDS
        while self.signal_members(signal.SIGKILL) and time.monotonic() < deadline:
            time.sleep(0.2)
        left = self.alive()
        if left:
            say(f"these processes survived SIGKILL:\n{listing(left)}")
        started = self.containers("-a")
        if started:
            self.docker_output("rm", "-fv", *started, timeout=120)
            say(f"removed the stage's containers: {' '.join(started)}")

    def alive(self):
        self.child.poll()
        return self.members(processes())

    def signal_members(self, number):
        members = self.alive()
        for pid in members:
            try:
                os.kill(pid, number)
            except (ProcessLookupError, PermissionError):
                pass
        return members

    def close(self):
        if self.bin:
            shutil.rmtree(self.bin, ignore_errors=True)


def say(message):
    write(f"stage-watchdog: {message}\n".encode("utf-8", "replace"))


def write(data):
    try:
        sys.stdout.buffer.write(data)
        sys.stdout.buffer.flush()
    except OSError:
        pass  # Nobody reads the output any more, after an interrupt; the stage still runs to its end.


def listing(members):
    """The process tree, children indented below their parent."""
    lines = [f"{'PID':>8} {'PPID':>8} {'STATE':<5} {'ELAPSED':>12} {'CPU s':>8}  COMMAND"]

    def add(process, depth):
        lines.append(
            f"{process.pid:>8} {process.ppid:>8} {process.state:<5} {process.elapsed:>12} {process.cpu:>8.2f}  "
            f"{'  ' * depth}{process.command[:400]}"
        )
        for child in sorted(members.values(), key=lambda p: p.pid):
            if child.ppid == process.pid:
                add(child, depth + 1)

    for process in sorted(members.values(), key=lambda p: p.pid):
        if process.ppid not in members:
            add(process, 0)
    return "\n".join(lines)


def supervise(stage, options):
    """Whether the stage ended by itself."""
    idle = options.idle_seconds
    poll = min(5, idle / 20)
    active_since, cpu = time.monotonic(), 0.0
    sampled = active_since
    while not stage.finished():
        stage.wait(poll)
        if stage.finished():
            break
        found = processes()
        members = stage.members(found)
        now = time.monotonic()
        cpu += stage.cpu_used(members) + stage.daemon_cpu_used(found, members, now - sampled)
        sampled = now
        waiting = options.waiting and os.path.exists(options.waiting)
        # Containers are sampled only while nothing else shows the stage working; the sample takes two seconds.
        if not waiting and stage.last_output <= active_since and cpu < CPU_SHARE * idle:
            cpu += stage.container_cpu_used()
        else:
            stage.container_sample = now
        if stage.last_output > active_since or cpu >= CPU_SHARE * idle or waiting:
            active_since, cpu = now, 0.0
        elif now - active_since >= idle:
            say(f"{stage.name} hangs: no output and {cpu:.2f} s of CPU in {now - active_since:.0f} s. Its processes:")
            say(listing(members) if members else "none; its output is held open by a process outside its tree")
            running = stage.docker_output(
                "ps", "--filter", f"label={CONTAINER_LABEL}={stage.run}", "--format", "{{.ID}} {{.Image}} {{.Names}}"
            )
            if running.strip():
                say(f"its containers:\n{running.rstrip()}")
            stage.end()
            return False
    return True


def main():
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument("--name", required=True)
    parser.add_argument("--idle-seconds", type=float, default=600)
    parser.add_argument("--waiting")
    parser.add_argument("command", nargs="+")
    options = parser.parse_args()

    # An interrupt reaches the whole process group; the stage ends on it, and this process then reports its status.
    for number in (signal.SIGINT, signal.SIGTERM):
        signal.signal(number, lambda *_: None)
    stage = Stage(options)
    try:
        if not supervise(stage, options):
            stage.output_ended.wait(5)
            say(f"ended {stage.name} because it hung")
            return 124
        stage.reader.join()
        status = stage.child.returncode
        return status if status >= 0 else 128 - status
    finally:
        stage.close()


if __name__ == "__main__":
    status = main()
    # The reader thread may still hold a pipe that a process outside the tree keeps open.
    os._exit(status)
