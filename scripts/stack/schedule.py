#!/usr/bin/env python3
"""Runs the selected scenarios in two phases (scripts/stack/verify.sh,
verify-target.sh).

Phase A runs every scenario whose header declares
  # concurrency: parallel [lock:<name>[,<name>]] [heavy]
on N workers, longest first by the previous run's durations. Two scenarios
holding the same lock never overlap, at most one heavy scenario runs at a
time, and two runs of one scenario never overlap. Phase B then runs every
scenario declared (or left undeclared as)
  # concurrency: exclusive
one at a time on worker 1, with nothing beside it.

  schedule.py --jobs <tsv> --workers N [--durations <tsv>] [--phases <file>]
              [--logs <dir>] [--load-max <percent>] -- <command...>

The jobs file holds "<label>\\t<path>" lines in run order; a job runs as
`<command...> <worker> <label> <path>`, and its exit status is only reported.
With more than one worker a Phase A job's output is held in --logs and
printed whole when it ends. --load-max holds the next Phase A start while the
host's CPU (/proc/stat) is busier than that, up to two minutes; the phases
file records each phase's start and end epoch and the peak busy percent seen.
"""
import argparse
import os
import re
import subprocess
import sys
import threading
import time

HEADER = re.compile(r"^# concurrency: *(.*)$")
DEFAULT_SECONDS = 300
LOAD_WAIT_SECONDS = 120


def parse_concurrency(text):
    """(exclusive, locks, heavy) from a header's value; None when malformed."""
    words = text.split()
    if words == ["exclusive"]:
        return True, (), False
    if not words or words[0] != "parallel":
        return None
    locks, heavy = [], False
    for w in words[1:]:
        if w == "heavy" and not heavy:
            heavy = True
        elif w.startswith("lock:") and re.fullmatch(r"lock:[a-z0-9-]+(,[a-z0-9-]+)*", w):
            locks.extend(w[5:].split(","))
        else:
            return None
    return False, tuple(sorted(set(locks))), heavy


def scenario_concurrency(path):
    """The scenario file's declaration; a missing or malformed one is exclusive."""
    try:
        with open(path) as f:
            for line in f:
                m = HEADER.match(line.rstrip("\n"))
                if m:
                    return parse_concurrency(m.group(1)) or (True, (), False)
    except OSError:
        pass
    return True, (), False


def name_of(path):
    return os.path.basename(path).rsplit(".sh", 1)[0]


class Job:
    def __init__(self, label, path, exclusive, locks, heavy, seconds):
        self.label, self.path = label, path
        self.name = name_of(path)
        self.exclusive, self.locks, self.heavy = exclusive, locks, heavy
        self.seconds = seconds


def load_durations(path):
    out = {}
    if path and os.path.exists(path):
        with open(path) as f:
            for line in f:
                parts = line.rstrip("\n").split("\t")
                if len(parts) == 2 and parts[1].isdigit():
                    out[parts[0]] = int(parts[1])
    return out


def save_durations(path, durations):
    if not path:
        return
    tmp = path + ".new"
    with open(tmp, "w") as f:
        for name in sorted(durations):
            f.write(f"{name}\t{durations[name]}\n")
    os.replace(tmp, path)


def cpu_sample():
    try:
        with open("/proc/stat") as f:
            fields = [int(v) for v in f.readline().split()[1:]]
    except (OSError, ValueError):
        return None
    idle = fields[3] + (fields[4] if len(fields) > 4 else 0)
    return sum(fields), idle


class Load:
    """Host CPU busy percent from /proc/stat, sampled between calls."""

    def __init__(self):
        self.last = cpu_sample()
        self.peak = 0.0
        self.lock = threading.Lock()

    def busy(self):
        with self.lock:
            now = cpu_sample()
            if now is None or self.last is None:
                return None
            total, idle = now[0] - self.last[0], now[1] - self.last[1]
            if total <= 0:
                return None
            self.last = now
            pct = 100.0 * (total - idle) / total
            self.peak = max(self.peak, pct)
            return pct


class Scheduler:
    def __init__(self, jobs, workers, command, logs=None, load_max=None, out=sys.stdout):
        self.jobs, self.workers, self.command = jobs, max(1, workers), command
        self.logs, self.load_max, self.out = logs, load_max, out
        self.cond = threading.Condition()
        self.held_locks, self.running_names = set(), set()
        self.heavy_running = 0
        self.results = []
        self.load = Load()
        self.phases = {}

    def run_job(self, job, worker, buffered):
        start = time.time()
        argv = list(self.command) + [str(worker), job.label, job.path]
        if buffered:
            log = os.path.join(self.logs, f"{job.name}.{int(start)}.{worker}.log")
            with open(log, "wb") as f:
                rc = subprocess.call(argv, stdout=f, stderr=subprocess.STDOUT)
            with self.cond, open(log, "rb") as f:
                self.out.flush()
                sys.stdout.buffer.write(f.read())
                sys.stdout.flush()
        else:
            self.out.flush()
            rc = subprocess.call(argv)
        end = time.time()
        with self.cond:
            self.results.append((job.label, job.path, rc, int(start), int(end), worker))
        return rc

    def eligible(self, job):
        if job.name in self.running_names:
            return False
        if any(lock in self.held_locks for lock in job.locks):
            return False
        return not (job.heavy and self.heavy_running >= 1)

    def wait_for_load(self):
        if self.load_max is None:
            return
        deadline = time.time() + LOAD_WAIT_SECONDS
        while time.time() < deadline:
            time.sleep(2)
            busy = self.load.busy()
            if busy is None or busy <= self.load_max:
                return
            print(f"schedule: host CPU {busy:.0f}% busy, above {self.load_max:.0f}%; holding the next start", flush=True)

    def phase_a_worker(self, worker, queue, concurrent):
        buffered = concurrent and bool(self.logs)
        while True:
            with self.cond:
                while True:
                    if not queue:
                        return
                    job = next((j for j in queue if self.eligible(j)), None)
                    if job:
                        break
                    self.cond.wait()
                queue.remove(job)
                self.running_names.add(job.name)
                self.held_locks.update(job.locks)
                if job.heavy:
                    self.heavy_running += 1
            if concurrent:
                self.wait_for_load()
            try:
                self.run_job(job, worker, buffered)
            finally:
                with self.cond:
                    self.running_names.discard(job.name)
                    self.held_locks.difference_update(job.locks)
                    if job.heavy:
                        self.heavy_running -= 1
                    self.cond.notify_all()

    def run(self):
        parallel = sorted((j for j in self.jobs if not j.exclusive), key=lambda j: -j.seconds)
        exclusive = [j for j in self.jobs if j.exclusive]
        if parallel:
            n = min(self.workers, len(parallel))
            started = time.time()
            threads = [threading.Thread(target=self.phase_a_worker, args=(w, parallel, n > 1)) for w in range(1, n + 1)]
            for t in threads:
                t.start()
            for t in threads:
                t.join()
            self.load.busy()
            self.phases["A"] = (int(started), int(time.time()), n)
        if exclusive:
            started = time.time()
            for job in exclusive:
                self.run_job(job, 1, False)
            self.phases["B"] = (int(started), int(time.time()), 1)
        return self.results


def read_jobs(path, durations):
    jobs = []
    with open(path) as f:
        for line in f:
            parts = line.rstrip("\n").split("\t")
            if len(parts) != 2:
                continue
            label, job_path = parts
            exclusive, locks, heavy = scenario_concurrency(job_path)
            jobs.append(Job(label, job_path, exclusive, locks, heavy, durations.get(name_of(job_path), DEFAULT_SECONDS)))
    return jobs


def main(argv):
    if "--" not in argv:
        print(__doc__, file=sys.stderr)
        return 2
    split = argv.index("--")
    p = argparse.ArgumentParser()
    p.add_argument("--jobs", required=True)
    p.add_argument("--workers", type=int, default=1)
    p.add_argument("--durations")
    p.add_argument("--phases")
    p.add_argument("--logs")
    p.add_argument("--load-max", type=float)
    args = p.parse_args(argv[:split])
    command = argv[split + 1:]
    durations = load_durations(args.durations)
    if args.logs:
        os.makedirs(args.logs, exist_ok=True)
    s = Scheduler(read_jobs(args.jobs, durations), args.workers, command, args.logs, args.load_max)
    results = s.run()
    for label, path, rc, start, end, worker in results:
        durations[name_of(path)] = end - start
    save_durations(args.durations, durations)
    if args.phases:
        with open(args.phases, "w") as f:
            for phase, (start, end, workers) in sorted(s.phases.items()):
                f.write(f"{phase}\t{start}\t{end}\t{workers}\n")
            f.write(f"peak_cpu\t{s.load.peak:.0f}\n")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
