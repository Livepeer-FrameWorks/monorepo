#!/usr/bin/env bash
# Install (or remove) the two remote-dev lane slices on the remote-dev host.
#
# Usage, as root on the remote-dev host, from a synced slot:
#   scripts/remote-dev-install-lanes.sh            install or update both slices
#   scripts/remote-dev-install-lanes.sh --remove   remove them again
#
# The queue (scripts/remote-dev-jobs.sh) places each job in lane A or B. Once
# these slices exist, a job's commands are pinned to its lane's CPUs and every
# container it starts through docker run/create joins the lane's slice, which
# caps the lane at 12 cores and 28 GiB. Without them the queue still admits jobs
# lane by lane, but nothing bounds a lane's CPU or memory.
set -euo pipefail

units=(fw-lane-a.slice fw-lane-b.slice)
source_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/remote-dev-lanes" && pwd)
target_dir=/etc/systemd/system

[[ $(id -u) == 0 ]] || {
  echo 'remote-dev-install-lanes: run as root, e.g. sudo scripts/remote-dev-install-lanes.sh' >&2
  exit 1
}

if [[ ${1:-} == --remove ]]; then
  for unit in "${units[@]}"; do
    systemctl stop "$unit" 2>/dev/null || true
    rm -f "$target_dir/$unit"
  done
  systemctl daemon-reload
  echo 'remote-dev-install-lanes: removed both lane slices'
  exit 0
fi
[[ $# == 0 ]] || {
  echo 'usage: remote-dev-install-lanes.sh [--remove]' >&2
  exit 2
}

# The units split exactly this host's 24 cores and leave about 6 GiB of its
# 62 GiB outside both lanes; another machine needs its own split.
cpus=$(nproc --all)
memory_kib=$(awk '$1 == "MemTotal:" {print $2}' /proc/meminfo)
if [[ $cpus != 24 ]] || ((memory_kib < 60 * 1024 * 1024)); then
  echo "remote-dev-install-lanes: the lanes are sized for 24 CPUs and at least 60 GiB; this host has $cpus CPUs and $((memory_kib / 1024 / 1024)) GiB" >&2
  exit 1
fi
[[ $(stat -fc %T /sys/fs/cgroup) == cgroup2fs ]] || {
  echo 'remote-dev-install-lanes: the host does not run the unified cgroup v2 hierarchy' >&2
  exit 1
}
[[ $(docker info --format '{{.CgroupDriver}}' 2>/dev/null) == systemd ]] || {
  echo 'remote-dev-install-lanes: Docker must use the systemd cgroup driver for --cgroup-parent=<slice>' >&2
  exit 1
}

for unit in "${units[@]}"; do
  systemd-analyze verify "$source_dir/$unit"
  install -m 0644 "$source_dir/$unit" "$target_dir/$unit"
done
systemctl daemon-reload
for unit in "${units[@]}"; do
  systemctl start "$unit"
  printf '%s: %s\n' "$unit" "$(systemctl show -p ActiveState -p AllowedCPUs -p MemoryHigh -p MemoryMax --value "$unit" | paste -sd ' ')"
done
