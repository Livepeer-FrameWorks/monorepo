#!/usr/bin/env python3
"""Cause a kernel OOM of an owned, running media processor in an isolated edge.

Pressure built by allocating inside the edge is not deterministic: the memory
cgroup retries a charge for as long as reclaim frees anything, and an edge that
keeps rereading its page cache gives reclaim something to free indefinitely, so
the cgroup can sit at its limit without an OOM. Once a victim is killed, any
other task charging before the victim's memory is uncharged invokes the OOM
killer again and kills a second task.

The fixture removes both races. It freezes the edge (docker pause), makes every
edge process except the selected processor unkillable, and lowers the edge's
memory limit below what the edge holds. Frozen tasks cannot refault, so reclaim
runs out and the kernel's own OOM killer kills the processor, the only
candidate. The limit, every saved oom_score_adj and the edge's execution are
restored before the processor's exit is checked.
"""
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def docker(*args, timeout=30):
    return subprocess.check_output(["docker", *args], text=True, timeout=timeout)


PROBE = r'''
import json, pathlib, sys, time
def birth(path): return path.joinpath("stat").read_text().rsplit(")",1)[1].split()[19]
deadline=time.monotonic()+30
while time.monotonic()<deadline:
 candidates=[]; services={}
 for path in pathlib.Path("/proc").iterdir():
  if not path.name.isdigit(): continue
  try:
   name=path.joinpath("comm").read_text().strip()
   if name in ("MistController","helmsman"):
    services[path.name]={"comm":name,"birth":birth(path)}
   if name!="MistProcAV": continue
   own=False
   for argument in path.joinpath("cmdline").read_bytes().split(b"\0"):
    try: own=own or json.loads(argument).get("source")==sys.argv[1]
    except (ValueError,AttributeError,UnicodeError): pass
   if not own: continue
   status=dict(line.split(":",1) for line in path.joinpath("status").read_text().splitlines() if ":" in line)
   anonymous=int(status.get("RssAnon","0").split()[0])*1024
   if anonymous>=16*1024*1024:
    candidates.append({"pid":int(path.name),"birth":birth(path),"anonymous_bytes":anonymous})
  except (OSError,IndexError,ValueError): continue
 if candidates:
  selected=max(candidates,key=lambda row:row["anonymous_bytes"])
  time.sleep(1)
  path=pathlib.Path("/proc",str(selected["pid"]))
  try:
   if birth(path)!=selected["birth"]: continue
   print(json.dumps({"processor":selected,"services":services}));sys.exit(0)
  except OSError: continue
 time.sleep(.1)
raise SystemExit("no stable owned native AV processor became resident")
'''

# Runs beside the frozen edge in its PID namespace, outside its cgroup. One JSON
# reply per command line on stdin:
#   pin <pid> <birth>  save every edge process's oom_score_adj, then make the
#                      processor the only OOM candidate
#   measure <step>     the edge's oom_kill count and the next limit to try
#   restore            put back every saved oom_score_adj
HELPER = r'''
import json, pathlib, sys
proc = pathlib.Path(sys.argv[1]); cgroup = pathlib.Path(sys.argv[2])
saved = {}
def birth(pid):
 return (proc/str(pid)/"stat").read_text().rsplit(")", 1)[1].split()[19]
def state(pid):
 return (proc/str(pid)/"stat").read_text().rsplit(")", 1)[1].split()[0]
def members():
 pids = set()
 for procs in [cgroup/"cgroup.procs", *cgroup.glob("**/cgroup.procs")]:
  pids.update(int(line) for line in procs.read_text().split())
 return sorted(pids)
def flat(name):
 return dict((key, int(value)) for key, value in (line.split() for line in (cgroup/name).read_text().splitlines()))
def adjust(pid, value):
 (proc/str(pid)/"oom_score_adj").write_text(str(value))
def restore():
 restored, failed = 0, []
 for pid, (stamp, value) in saved.items():
  try:
   if birth(pid) != stamp: continue
   adjust(pid, value); restored += 1
  except OSError as error:
   if (proc/str(pid)).exists(): failed.append([pid, str(error)])
 saved.clear()
 return {"restored": restored, "restore_failures": failed}
def pin(victim, stamp):
 if birth(victim) != stamp: raise SystemExit("selected processor exited before the edge was frozen")
 others = 0
 for pid in members():
  try:
   saved[pid] = (birth(pid), int((proc/str(pid)/"oom_score_adj").read_text()))
   if pid == victim:
    adjust(pid, 1000)
   else:
    adjust(pid, -1000); others += 1
  except OSError as error:
   saved.pop(pid, None)
   # A zombie has no memory to kill; any other process left killable could
   # become a second victim.
   try: zombie = state(pid) == "Z"
   except OSError: zombie = True
   if not zombie:
    result = restore()
    raise SystemExit("could not make edge process %d unkillable (%s); restored %s" % (pid, error, json.dumps(result)))
 if victim not in saved: raise SystemExit("selected processor is not in the edge cgroup")
 return {"oom_kills": flat("memory.events")["oom_kill"], "unkillable_processes": others}
def measure(step):
 stat = flat("memory.stat")
 current = int((cgroup/"memory.current").read_text())
 # Frozen tasks cannot refault page cache, so the file LRU is what reclaim
 # can still take. Each further step asks for more than the last one freed.
 held = current - stat["inactive_file"] - stat["active_file"]
 return {"oom_kills": flat("memory.events")["oom_kill"], "current": current, "held": held,
         "target": max(16 << 20, held - (4 << 20 << step))}
print(json.dumps({"ready": True}), flush=True)
for line in sys.stdin:
 command = line.split()
 if command[0] == "pin": reply = pin(int(command[1]), command[2])
 elif command[0] == "measure": reply = measure(int(command[1]))
 elif command[0] == "restore": reply = restore()
 else: raise SystemExit("unknown command " + command[0])
 print(json.dumps(reply), flush=True)
'''

CHECK = r'''
import json,pathlib,sys,time
before=json.loads(sys.argv[1]);pid=sys.argv[2];stamp=sys.argv[3]
def birth(path): return path.joinpath("stat").read_text().rsplit(")",1)[1].split()[19]
for _ in range(50):
 path=pathlib.Path("/proc",pid)
 if not path.exists() or birth(path)!=stamp: break
 time.sleep(.1)
else: raise SystemExit("selected processor survived the claimed OOM")
for number,row in before.items():
 path=pathlib.Path("/proc",number)
 assert path.exists() and birth(path)==row["birth"],("service restarted during child OOM",number,row)
print("native processor killed; controller and sidecar stayed alive")
'''

LIMIT_STEPS = 8


class Helper:
    def __init__(self, container, image):
        self.process = subprocess.Popen(
            ["docker", "run", "--rm", "-i", "--network", "none", "--cpus", "1", "--memory", "128m",
             "--cap-add", "SYS_RESOURCE", "--pid", "container:" + container, "--entrypoint", "python3", image,
             "-c", HELPER, "/proc", "/proc/1/root/sys/fs/cgroup"],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        # The edge is paused only once the helper is running beside it.
        self.read()

    def read(self):
        line = self.process.stdout.readline()
        if not line:
            self.process.wait(timeout=10)
            raise RuntimeError("oom fixture helper exited: " + self.process.stderr.read().strip())
        return json.loads(line)

    def ask(self, *command):
        self.process.stdin.write(" ".join(str(part) for part in command) + "\n")
        self.process.stdin.flush()
        return self.read()

    def close(self):
        if self.process.poll() is None:
            try:
                self.process.stdin.close()
            except BrokenPipeError:
                pass
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(timeout=10)


def force(container, stream, destination):
    project = os.environ.get("COMPOSE_PROJECT_NAME", "")
    assert os.environ.get("STACK_TARGET", "stack") != "staging", "isolated stack only"
    assert re.fullmatch(r"fw-stack-\d+", project), "missing isolated stack project"
    assert re.fullmatch(r"processing\+[A-Za-z0-9_-]{16,128}", stream), "invalid owned stream"
    owner = json.loads(docker("inspect", container))[0]
    assert owner["Config"]["Labels"].get("com.docker.compose.project") == project, "foreign edge"
    assert owner["HostConfig"]["Memory"] == 1024**3, "fixture must bound this edge to 1 GiB first"
    memory, memory_swap = owner["HostConfig"]["Memory"], owner["HostConfig"]["MemorySwap"]
    runner = docker("ps", "-q", "--filter", "label=com.docker.compose.project=" + project,
                    "--filter", "label=com.docker.compose.service=stack-runner").strip()
    assert runner and "\n" not in runner, "resolve this stack's runner image"
    image = docker("inspect", "--format", "{{.Image}}", runner).strip()
    evidence = json.loads(docker("run", "--rm", "--network", "none", "--cpus", "1", "--memory", "128m",
                                 "--pid", "container:" + container, "--entrypoint", "python3", image,
                                 "-c", PROBE, stream, timeout=40))
    assert any(row["comm"] == "helmsman" for row in evidence["services"].values()), "sidecar identity missing"
    assert any(row["comm"] == "MistController" for row in evidence["services"].values()), "controller identity missing"
    processor = evidence["processor"]
    helper = Helper(container, image)
    paused = pinned = False
    limits = []
    try:
        docker("pause", container)
        paused = True
        pin = helper.ask("pin", processor["pid"], processor["birth"])
        pinned = True
        before = pin["oom_kills"]
        for step in range(LIMIT_STEPS):
            sample = helper.ask("measure", step)
            if sample["oom_kills"] != before:
                break
            limits.append(sample)
            # The kernel applies a lower memory.max by reclaiming, then by
            # invoking the OOM killer; the write returns once that is done.
            docker("update", "--memory", str(sample["target"]), "--memory-swap", str(sample["target"]), container,
                   timeout=60)
        else:
            sample = helper.ask("measure", LIMIT_STEPS)
        final = sample["oom_kills"]
        if final != before + 1:
            raise SystemExit("frozen edge did not take exactly one kernel kill: " +
                             json.dumps({"initial_oom_kills": before, "final_oom_kills": final, "limits": limits}))
    finally:
        restored = {}
        try:
            docker("update", "--memory", str(memory), "--memory-swap", str(memory_swap), container, timeout=60)
        finally:
            try:
                if pinned:
                    restored = helper.ask("restore")
                helper.close()
            finally:
                if paused:
                    docker("unpause", container)
        if restored.get("restore_failures"):
            raise SystemExit("could not restore edge oom_score_adj: " + json.dumps(restored))
    evidence.update({"initial_oom_kills": before, "final_oom_kills": final,
                     "pressure_kind": "frozen_edge_limit_below_resident",
                     "unkillable_processes": pin["unkillable_processes"], "limits": limits})
    print(docker("run", "--rm", "--network", "none", "--cpus", "1", "--memory", "128m",
                 "--pid", "container:" + container, "--entrypoint", "python3", image, "-c", CHECK,
                 json.dumps(evidence["services"]), str(processor["pid"]), processor["birth"]).strip())
    Path(destination).write_text(json.dumps(evidence, indent=2) + "\n")


if __name__ == "__main__":
    force(*sys.argv[1:])
