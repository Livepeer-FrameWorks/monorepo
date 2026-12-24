# shellcheck shell=bash
# The free space of a staging host's database disk, for the health gate
# (run-disruptive.sh), the start of a run (verify-target.sh) and the sweep
# (sweep.sh).
#
# A YugabyteDB tserver refuses every write once its disk has less free than the
# larger of 3000 MiB (--max_disk_throughput_mbps, 300, times the 10 s it checks
# at when space is short) and 5% of the disk (--reject_writes_min_disk_space_pct).
# These are its defaults, which the yugabyte role leaves alone. A test run
# writes, so it needs STAGING_DISK_HEADROOM_MB more than that.
STAGING_DISK_HEADROOM_MB=1024
# shellcheck source=scripts/stack/staging-faults.sh
declare -F shell_quote >/dev/null || . "${STACK_LIB_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}/staging-faults.sh"

# Runs on the host as root. Prints "disk <free MiB> <limit MiB>" on a database
# host with too little free, "disk unreadable" when that cannot be told, and
# nothing on any other host.
# shellcheck disable=SC2016,SC2034 # the host's shell expands it
STAGING_DISK_SCRIPT='conf=/opt/yugabyte/conf/tserver.conf
if dir=$(sed -n "s/^--fs_data_dirs=//p" "$conf" 2>/dev/null) && [ -n "$dir" ]; then
  df -P -B 1048576 "$dir" 2>/dev/null | awk -v more='$STAGING_DISK_HEADROOM_MB' "
    NR == 2 { seen = 1; limit = int(\$2 * 5 / 100); if (limit < 3000) limit = 3000; if (\$4 < limit + more) print \"disk\", \$4, limit }
    END { if (!seen) print \"disk unreadable\" }"
fi'

# staging_disk_finding <host> <free MiB or "unreadable"> [limit MiB]
staging_disk_finding() {
  if [ "$2" = unreadable ]; then
    printf '%s: the free space of the database disk cannot be read\n' "$1"
  else
    printf '%s: %s MiB free on the database disk; YugabyteDB refuses writes below %s MiB. Free space on it, or wait for old data to expire\n' "$1" "$2" "$3"
  fi
}

# staging_disk_check: a finding for every host of the service map whose
# database disk is short of space or that cannot be read. 1 when there is one.
staging_disk_check() {
  local host out what status=0
  while IFS= read -r host; do
    out=$(ssh -n -o BatchMode=yes -o ConnectTimeout=10 "$host" "sudo -n sh -c $(shell_quote "$STAGING_DISK_SCRIPT"$'\necho checked')" 2>/dev/null)
    case "$out" in
      checked) continue ;;
      disk*checked) what=${out%$'\n'checked}
        # shellcheck disable=SC2086 # a word or two numbers
        staging_disk_finding "$host" ${what#disk } ;;
      *) printf '%s cannot be read over SSH\n' "$host" ;;
    esac
    status=1
  done < <(awk -F '|' 'NF == 3 && $1 !~ /^#/ && !seen[$2]++ { print $2 }' "$STAGING_SERVICE_MAP_FILE")
  return "$status"
}
