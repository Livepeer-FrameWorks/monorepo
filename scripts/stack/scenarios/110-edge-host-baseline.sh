#!/usr/bin/env bash
# stack-scenario: default
# staging: safe
# tenant: qa
# concurrency: parallel
# services: edge
# Every provisioned edge runs the host baseline node_tuning's defaults declare,
# which `edge provision` applies through the edge role. Per edge, read-only:
#   1. each baseline sysctl's running value (/proc/sys) equals node_tuning's;
#   2. no obsolete host file of an earlier release (node_tuning_obsolete_files)
#      exists;
#   3. no systemd-resolved LLMNR (5355) or mDNS (5353) listener is open;
#   4. no boot unit the role's boot policies own (networkd wait-online,
#      cloud-init hotplug) is failed;
#   5. Mist can resolve both cells' edge names through the host resolver.
# Catches: an edge whose drop-in is stale or was never loaded (production edges
# ran ip_local_port_range 10000 65535 against a 32768 60999 baseline), a
# leftover `edge tune` frameworks-edge.conf overriding the baseline at boot,
# a resolver answering multicast name queries on a public interface, and a
# wait-online left failed since boot by a managed link without carrier.
# Stack edges are containers that `edge provision` never touches, so on the
# stack the scenario reports blocked.
. "$(dirname "$0")/../lib.sh"

if [ "${STACK_TARGET:-stack}" != staging ]; then
  blocked 'stack edges are containers that edge provision never provisions; the host baseline is checked on provisioned edges (STACK_TARGET=staging)'
  finish
fi
need awk || finish

DEFAULTS="${STACK_REPO:-$STACK_LIB_DIR/../..}/ansible/collections/ansible_collections/frameworks/infra/roles/node_tuning/defaults/main.yml"
[ -r "$DEFAULTS" ] || { blocked "node_tuning defaults not readable at $DEFAULTS"; finish; }

# yaml_map <key>: the "name value" pairs of a flat mapping in the defaults.
yaml_map() {
  awk -v key="$1:" '
    $0 == key { on = 1; next }
    on && /^[^ #]/ { on = 0 }
    on && /^  [a-z]/ { k = $1; sub(/:$/, "", k); v = $0; sub(/^[^:]*:[ ]*/, "", v); gsub(/"/, "", v); print k " " v }
  ' "$DEFAULTS"
}
# yaml_list <key>: the items of a flat list in the defaults.
yaml_list() {
  awk -v key="$1:" '
    $0 == key { on = 1; next }
    on && /^[^ #]/ { on = 0 }
    on && /^  - / { sub(/^  - /, ""); print }
  ' "$DEFAULTS"
}

baseline=$( { yaml_map node_tuning_sysctl_core; yaml_map node_tuning_sysctl_edge; })
obsolete=$(yaml_list node_tuning_obsolete_files)
[ -n "$baseline" ] && [ -n "$obsolete" ] || { fail 'read the baseline and the obsolete files from node_tuning defaults'; finish; }

# drifted_sysctls <edge>: "key running want" for every baseline key whose
# running value differs; a key the kernel does not expose is skipped.
drifted_sysctls() {
  local script="" key want
  while read -r key want; do
    script+="f=/proc/sys/${key//.//}; if [ -r \"\$f\" ]; then cur=\$(tr -s ' \\t' '  ' < \"\$f\"); [ \"\$cur\" = '$want' ] || echo \"$key \$cur (want $want)\"; fi;"
  done <<<"$baseline"
  stack_exec "$1" sh -c "$script"
}
present_obsolete() {
  local script="" path
  while read -r path; do
    script+="for f in ${path%/*}/${path##*/}; do if [ -e \"\$f\" ]; then echo \"\$f\"; fi; done;"
  done <<<"$obsolete"
  stack_exec "$1" sh -c "$script"
}
# multicast_listeners <edge>: sockets on the mDNS (UDP 5353) and LLMNR (UDP
# and TCP 5355) ports; an edge serves neither, so any one is systemd-resolved
# (or another responder) answering on the host's interfaces.
multicast_listeners() {
  stack_exec "$1" sh -c "ss -Hlnu '( sport = :5353 or sport = :5355 )'; ss -Hlnt '( sport = :5355 )'"
}
# failed_boot_units <edge>: the failed units among those node_tuning's
# network_wait_online.yml and cloud_init_hotplug.yml repair. list-units exits
# non-zero when systemd cannot be reached, so an unreadable host is not a pass.
failed_boot_units() {
  stack_exec "$1" systemctl list-units --state=failed --plain --no-legend --no-pager \
    systemd-networkd-wait-online.service cloud-init-hotplugd.service
}

edges=$(stack_services | grep -E '^edge(-[a-z0-9]+)?$' || true)
[ -n "$edges" ] || { blocked 'the staging service map lists no edge'; finish; }
for edge in $edges; do
  log "$edge"
  # A viewer redirect can succeed even when Mist cannot resolve the DTSC
  # source in the other cell. Exercise libc's resolver on the pulling host.
  for host in "$EDGE_A_HOST" "$EDGE_B_HOST"; do
    check "$edge: resolve media host $host" stack_exec "$edge" sh -c 'getent ahosts "$1" >/dev/null' sh "$host"
  done
  if ! drift=$(drifted_sysctls "$edge"); then
    fail "$edge: read the running sysctls"
  elif [ -n "$drift" ]; then
    printf '    %s\n' "$drift"
    fail "$edge: running sysctls differ from node_tuning's baseline"
  else
    pass "$edge: every running baseline sysctl equals node_tuning's"
  fi
  if ! found=$(present_obsolete "$edge"); then
    fail "$edge: list obsolete host files"
  elif [ -n "$found" ]; then
    printf '    %s\n' "$found"
    fail "$edge: obsolete host files of earlier releases remain"
  else
    pass "$edge: no obsolete host file remains"
  fi
  if ! listeners=$(multicast_listeners "$edge"); then
    fail "$edge: list the multicast name listeners"
  elif [ -n "$listeners" ]; then
    printf '    %s\n' "$listeners"
    fail "$edge: LLMNR or mDNS listener open"
  else
    pass "$edge: no LLMNR or mDNS listener"
  fi
  if ! failed_units=$(failed_boot_units "$edge"); then
    fail "$edge: list failed boot units"
  elif [ -n "$failed_units" ]; then
    printf '    %s\n' "$failed_units"
    fail "$edge: boot unit failed"
  else
    pass "$edge: no network wait-online or cloud-init hotplug unit failed"
  fi
done
finish
