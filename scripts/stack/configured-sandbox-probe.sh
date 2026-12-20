#!/bin/sh
# Runs inside an edge container (sh -s): reports, as key=value lines, how the
# sandbox Mist puts its configured commands in behaves there. Each probe runs
# as Mist's account with the sandbox settings of Mist's own environment, once
# through MistUtilSandbox and once without it, so a refusal is shown to come
# from the sandbox. A probe that the policy grants must work through the
# helper too, which shows the helper applied the policy instead of refusing.
set -u
set -f
helper=/opt/frameworks/mistserver/bin/MistUtilSandbox
mist=$(pgrep -o -x MistController) || { echo mist=missing; exit 0; }
# The curl process itself: MistInTS carries the same source string in its
# arguments, so a match on the command line can find the input instead.
source=""
for pid in $(pgrep -u frameworks -x curl); do
  if tr '\0' ' ' <"/proc/$pid/cmdline" 2>/dev/null | grep -q 'http://stack-runner:18948/loop.ts'; then source=$pid; fi
done
echo "helper=$([ -x "$helper" ] && echo yes || echo no)"
echo "mist_no_new_privs=$(awk '/^NoNewPrivs:/ {print $2}' "/proc/$mist/status")"
echo "source_no_new_privs=$(awk '/^NoNewPrivs:/ {print $2}' "/proc/${source:-none}/status" 2>/dev/null)"
# A loader path into Mist's bundle would make a system binary the source runs load
# the bundle's libraries in place of its own.
bundle_loader=no
if [ -n "$source" ] && /command/s6-setuidgid frameworks cat "/proc/$source/environ" 2>/dev/null | tr '\0' '\n' |
  grep -E '^(LD_LIBRARY_PATH|DYLD_LIBRARY_PATH|DYLD_FALLBACK_LIBRARY_PATH)=' | grep -qE '(=|:)(/opt/frameworks/mistserver|/opt/mist-onnx)'; then
  bundle_loader=yes
fi
echo "source_bundle_loader_path=$([ -n "$source" ] && echo "$bundle_loader" || echo unknown)"
# Only Mist's account may read its environment: root in the container lacks
# CAP_SYS_PTRACE, which reading another account's environ takes.
policy=$(/command/s6-setuidgid frameworks cat "/proc/$mist/environ" | tr '\0' '\n' | grep -E '^(MIST_CONFIGURED_[A-Z_]+|PATH|LD_LIBRARY_PATH)=')
echo "policy_read_paths=$(printf '%s\n' "$policy" | grep -q '^MIST_CONFIGURED_READ_PATHS=.' && echo yes || echo no)"
# probe <sandbox|bare> <extra environment> <command...>: yes when the command
# succeeds as Mist's account.
probe() {
  how=$1 extra=$2
  shift 2
  [ "$how" = bare ] || set -- "$helper" --policy-version 1 -- "$@"
  # $policy and $extra split into one assignment per line; globbing is off.
  # shellcheck disable=SC2086
  env -i $policy $extra /command/s6-setuidgid frameworks "$@" >/dev/null 2>&1 && echo yes || echo no
}
granted='cat /etc/ssl/certs/ca-certificates.crt'
config='cat /etc/frameworks/mistserver.conf'
storage='touch /data/storage/.sandbox-probe && rm /data/storage/.sandbox-probe'
network='curl -sS -o /dev/null -m 5 http://stack-runner:18948/'
echo "granted_read=$(probe sandbox '' sh -c "$granted")"
echo "config_bare=$(probe bare '' sh -c "$config")"
echo "config_sandbox=$(probe sandbox '' sh -c "$config")"
echo "storage_bare=$(probe bare '' sh -c "$storage")"
echo "storage_sandbox=$(probe sandbox '' sh -c "$storage")"
echo "net_bare=$(probe bare '' sh -c "$network")"
echo "net_policy_sandbox=$(probe sandbox '' sh -c "$network")"
# The edge image's own setting, which the stack overrides for its curl source.
echo "net_none_granted=$(probe sandbox MIST_CONFIGURED_NET=none sh -c "$granted")"
echo "net_none_sandbox=$(probe sandbox MIST_CONFIGURED_NET=none sh -c "$network")"
