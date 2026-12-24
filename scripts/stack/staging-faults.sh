#!/usr/bin/env bash
# Faults that disruptive scenarios put on staging hosts, and their restore.
# staging-adapter.sh sources this for the scenarios, run-disruptive.sh for the
# health gate between them.
#
# Every fault that has to be lifted again (a stopped, killed or paused unit,
# firewall rules) is opened with staging_fault_open, which in this order
#   1. checks that the target is the staging cluster (staging_guard.py),
#   2. records the fault and its restore in STACK_FAULT_DIR,
#   3. arms a dead-man restore on the host: a transient systemd timer that runs
#      the restore after STACK_DEADMAN_SECONDS even if this runner is gone,
#   4. causes the fault.
# staging_fault_close restores, verifies, disarms the timer and removes the
# record. A record that is still there is a fault that is still there.
#
# Units are stopped and started, never masked, disabled or edited, so the CLI's
# and Helmsman's own management of them keeps working while a fault is open.

: "${STACK_DEADMAN_SECONDS:=900}"
staging_fault_dir() { printf '%s' "${STACK_FAULT_DIR:-${STACK_RUN_STATE_DIR:-$STACK_STATE_DIR}/faults}"; }

# staging_disruption_allowed: this run may disturb its target. Asked once per
# process; a refusal is asked again.
staging_disruption_allowed() {
  [ "${STAGING_DISRUPTION_CHECKED:-}" = "$$" ] && return 0
  python3 "$STACK_LIB_DIR/staging_guard.py" target || {
    echo 'refused: disruptive actions run only on the staging cluster' >&2
    return 1
  }
  STAGING_DISRUPTION_CHECKED=$$
}

# shell_quote <text>: one POSIX shell word, whatever shell the host logs in to.
shell_quote() { printf '%s' "$1" | sed -e "s/'/'\\\\''/g" -e "1s/^/'/" -e "\$s/\$/'/"; }

# staging_root <host> <script> [arg...]: the script as root, by sh. Its
# arguments are the host's own shell words, so they may name $SSH_CONNECTION.
staging_root() {
  local host=$1 script=$2
  shift 2
  ssh -n -o BatchMode=yes -o ConnectTimeout=10 "$host" "sudo -n sh -c $(shell_quote "$script") sh $*"
}
# The command an operator runs to do the same by hand.
staging_root_command() { printf 'ssh %s %s' "$1" "$(shell_quote "sudo -n sh -c $(shell_quote "$2")")"; }

staging_deadman_unit() { printf 'fw-stack-deadman-%s' "$1"; }
# staging_deadman_arm <host> <id> <restore>: the restore holds no "$", which
# systemd-run would expand.
staging_deadman_arm() {
  local unit
  unit=$(staging_deadman_unit "$2")
  case "$3" in *'$'*) echo "dead-man restore for $2 holds a variable" >&2; return 2 ;; esac
  staging_root "$1" "command -v systemd-run >/dev/null || { echo 'no systemd-run' >&2; exit 1; }
systemctl stop $unit.timer 2>/dev/null
systemctl reset-failed $unit.service 2>/dev/null
systemd-run --quiet --collect --unit=$unit --on-active=${STACK_DEADMAN_SECONDS}s --timer-property=AccuracySec=1s /bin/sh -c $(shell_quote "$3")"
}
# staging_deadman_disarm <host> <id>: 3 when the timer is not armed any more,
# which means its restore already ran.
staging_deadman_disarm() {
  local unit
  unit=$(staging_deadman_unit "$2")
  staging_root "$1" "systemctl is-active --quiet $unit.timer || exit 3
systemctl stop $unit.timer"
}

staging_fault_file() { printf '%s/%s@%s' "$(staging_fault_dir)" "$2" "$(printf '%s' "$1" | tr -c 'A-Za-z0-9.@-' _)"; }
staging_fault_is_open() { [ -f "$(staging_fault_file "$1" "$2")" ]; }
staging_fault_field() { sed -n "$2p" "$1"; }

# staging_fault_open <host> <id> <what is broken> <restore> <verify> <action> [arg...]
# The restore and verify scripts are one line each and may run at any time.
staging_fault_open() {
  local host=$1 id=$2 what=$3 restore=$4 verify=$5 action=$6 file status
  shift 6
  staging_disruption_allowed || return 1
  file=$(staging_fault_file "$host" "$id")
  mkdir -p "$(staging_fault_dir)" || return 1
  if [ ! -f "$file" ]; then
    printf '%s\n' "$host" "$id" "$what" "$restore" "$verify" >"$file.new" && mv "$file.new" "$file" || return 1
  fi
  if ! staging_deadman_arm "$host" "$id" "$restore"; then
    echo "no dead-man restore on $host for: $what; the fault was not caused" >&2
    staging_fault_restore "$file" >/dev/null 2>&1 || true
    return 1
  fi
  staging_root "$host" "$action" "$@"
  status=$?
  [ "$status" = 0 ] || echo "$host: could not cause the fault: $what" >&2
  return "$status"
}

# staging_fault_restore <record>: restores, verifies and disarms, over up to
# STACK_RESTORE_TRIES connections. Returns 3 when everything is back but the
# dead-man restore ran first: the fault ended early, and what the scenario
# measured under it does not count.
staging_fault_restore() {
  local file=$1 host id what restore verify try disarm=0
  host=$(staging_fault_field "$file" 1) id=$(staging_fault_field "$file" 2) what=$(staging_fault_field "$file" 3)
  restore=$(staging_fault_field "$file" 4) verify=$(staging_fault_field "$file" 5)
  for try in $(seq "${STACK_RESTORE_TRIES:-5}"); do
    [ "$try" = 1 ] || sleep "${STACK_RESTORE_DELAY:-5}"
    staging_root "$host" "$restore" >/dev/null 2>&1
    staging_root "$host" "$verify" >/dev/null 2>&1 || continue
    staging_deadman_disarm "$host" "$id" >/dev/null 2>&1 || disarm=$?
    case "$disarm" in
      0) rm -f "$file"; return 0 ;;
      3)
        rm -f "$file"
        echo "$host: the dead-man restore ended this fault before the scenario did: $what" >&2
        return 3
        ;;
    esac
    disarm=0
  done
  echo "$host: NOT RESTORED: $what. Repair it with: $(staging_root_command "$host" "$restore")" >&2
  return 1
}
staging_fault_close() { # staging_fault_close <host> <id>
  local file
  file=$(staging_fault_file "$1" "$2")
  [ -f "$file" ] || return 0
  staging_fault_restore "$file"
}
# staging_faults_restore_all: every fault a scenario left open; 1 when one stays.
staging_faults_restore_all() {
  local file status=0
  for file in "$(staging_fault_dir)"/*@*; do
    [ -f "$file" ] || continue
    case "$file" in *.new) rm -f "$file"; continue ;; esac
    echo "restoring what the scenario left broken: $(staging_fault_field "$file" 3)" >&2
    staging_fault_restore "$file"
    [ "$?" = 1 ] && status=1
  done
  return "$status"
}

# ---- systemd units ---------------------------------------------------------------

# A process stopped by SIGSTOP leaves its unit "active", so the check reads its state too.
staging_unit_restore() { printf 'systemctl kill --signal=SIGCONT %s 2>/dev/null; systemctl start %s' "$1" "$1"; }
staging_unit_verify() {
  # shellcheck disable=SC2016 # the host's shell expands it
  printf 'systemctl is-active --quiet %s && ! ps -o stat= -p "$(systemctl show --property=MainPID --value %s)" | grep -q "^T"' "$1" "$1"
}
# Kills a scenario caused, as "<epoch>\t<host>\t<unit>" with the manifest's host
# name, as the doctor reports it: the hosts' journals keep them as crashes, and
# the sweep's doctor check tells them from real ones.
staging_kill_log() { printf '%s/harness-kills.tsv' "${STACK_RUN_STATE_DIR:-$STACK_STATE_DIR}"; }
staging_host_name() { # staging_host_name <ssh target>: the target itself when the manifest names none
  awk -F '|' -v target="$1" '$2 == target { print $1; found = 1; exit } END { if (!found) print target }' "${STACK_HOSTS_FILE:-/dev/null}"
}
staging_unit_fault() { # staging_unit_fault <stop|kill|pause> <host> <unit>
  local action what
  case "$1" in
    stop) action="systemctl stop $3" what="$3 is stopped" ;;
    # In one connection: the unit restarts itself a few seconds after a kill, so
    # the stop follows whatever the kill reported. systemd ends the unit's other
    # processes itself; signalling them too can fail although the kill landed.
    kill) action="systemctl kill --kill-who=main --signal=SIGKILL $3; killed=\$?; systemctl stop $3 && [ \"\$killed\" = 0 ]" what="$3 is killed" ;;
    pause) action="systemctl kill --kill-who=main --signal=SIGSTOP $3" what="$3 is paused (SIGSTOP)" ;;
    *) return 2 ;;
  esac
  staging_fault_open "$2" "unit-${3%.service}" "$what" "$(staging_unit_restore "$3")" "$(staging_unit_verify "$3")" "$action" || return
  [ "$1" != kill ] || printf '%s\t%s\t%s\n' "$(date +%s)" "$(staging_host_name "$2")" "$3" >>"$(staging_kill_log)"
}
staging_unit_start() { # staging_unit_start <start|unpause|restart> <host> <unit>
  staging_disruption_allowed || return 1
  if [ "$1" = restart ]; then
    staging_root "$2" "systemctl restart $3" || return 1
  fi
  if staging_fault_is_open "$2" "unit-${3%.service}"; then
    staging_fault_close "$2" "unit-${3%.service}"
  else
    [ "$1" = restart ] || staging_root "$2" "$(staging_unit_restore "$3")" || return 1
    staging_root "$2" "$(staging_unit_verify "$3")"
  fi
}

# ---- firewall rules --------------------------------------------------------------

# INPUT and OUTPUT jump to FW_FAULT_GATE_*, which lets the runner's SSH port and
# the mesh tunnel's own datagrams past and hands the rest to FW_FAULT_*, where
# the scenarios put their rules. Traffic inside the tunnel passes the chains
# again, so only its carrier is exempt.
staging_net_restore() {
  local tool dir
  for tool in iptables ip6tables; do
    for dir in "INPUT IN" "OUTPUT OUT"; do
      printf '%s -w -D %s -j FW_FAULT_GATE_%s 2>/dev/null; ' "$tool" "${dir% *}" "${dir#* }"
    done
    for dir in IN OUT; do
      printf '%s -w -F FW_FAULT_GATE_%s 2>/dev/null; %s -w -X FW_FAULT_GATE_%s 2>/dev/null; ' "$tool" "$dir" "$tool" "$dir"
      printf '%s -w -F FW_FAULT_%s 2>/dev/null; %s -w -X FW_FAULT_%s 2>/dev/null; ' "$tool" "$dir" "$tool" "$dir"
    done
  done
  printf 'true'
}
STAGING_NET_VERIFY='rules=$(iptables -w -S) && ! printf %s "$rules" | grep -q FW_FAULT_ && ! ip6tables -w -S 2>/dev/null | grep -q FW_FAULT_'
# $1 is the runner's SSH port on this host.
# shellcheck disable=SC2016 # the host's shell expands it
STAGING_NET_ACTION='set -e
case "$1" in ""|*[!0-9]*) echo "no SSH port to keep open" >&2; exit 1;; esac
mesh=$(wg show all listen-port 2>/dev/null | cut -f2 | grep -E "^[1-9][0-9]*$" || true)
for tool in iptables ip6tables; do
  "$tool" -w -S >/dev/null 2>&1 || { [ "$tool" = ip6tables ] && continue; exit 1; }
  for dir in IN OUT; do
    "$tool" -w -N "FW_FAULT_$dir"
    "$tool" -w -N "FW_FAULT_GATE_$dir"
  done
  "$tool" -w -A FW_FAULT_GATE_IN -p tcp --dport "$1" -j RETURN
  "$tool" -w -A FW_FAULT_GATE_OUT -p tcp --sport "$1" -j RETURN
  for port in $mesh; do
    "$tool" -w -A FW_FAULT_GATE_IN -p udp --dport "$port" -j RETURN
    "$tool" -w -A FW_FAULT_GATE_OUT -p udp --sport "$port" -j RETURN
  done
  "$tool" -w -A FW_FAULT_GATE_IN -j FW_FAULT_IN
  "$tool" -w -A FW_FAULT_GATE_OUT -j FW_FAULT_OUT
  "$tool" -w -I INPUT -j FW_FAULT_GATE_IN
  "$tool" -w -I OUTPUT -j FW_FAULT_GATE_OUT
done'
staging_net_open() { # staging_net_open <host> <what>: the chains, still empty
  # shellcheck disable=SC2016 # the host's login shell expands it
  staging_fault_open "$1" net "$2" "$(staging_net_restore)" "$STAGING_NET_VERIFY" "$(staging_net_restore)
$STAGING_NET_ACTION" '"${SSH_CONNECTION##* }"'
}
