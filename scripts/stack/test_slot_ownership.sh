#!/usr/bin/env bash
# Unit checks for stack slot ownership (scripts/stack/common.sh) against a
# stubbed docker CLI, so they need no stack. Two checkouts A and B ask for the
# same STACK_SLOT: while A's stack is coming up or up, B's up.sh and down.sh
# refuse naming A and never reach compose; A keeps full control of its slot.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-slot-test.XXXXXX")" && pwd)
slot=200
engine="slot-test-$$-$RANDOM"
holder=""
cleanup() {
  [ -n "$holder" ] && kill "$holder" 2>/dev/null
  rm -rf "$work" "/tmp/frameworks-stack-slots/$engine"
}
trap cleanup EXIT

mkdir -p "$work/bin"
cat >"$work/bin/docker" <<'EOF'
#!/usr/bin/env bash
# Stub. `ps` lists the working_dir label of each container of the test slot's
# project from $FIXTURE_DIR/containers; every other compose call is recorded in
# $FIXTURE_DIR/calls as "<project> <cwd> <args> [profiles=<COMPOSE_PROFILES>]".
case "$1" in
version) echo amd64; exit 0 ;;
info) echo "$FIXTURE_ENGINE"; exit 0 ;;
ps)
  case " $* " in
  *"label=com.docker.compose.project=fw-stack-$FIXTURE_SLOT "*) cat "$FIXTURE_DIR/containers" 2>/dev/null ;;
  esac
  exit 0
  ;;
compose)
  case " $* " in
  *" config --services "*)
    # Like compose, a profiled service is listed only with its profile enabled.
    echo edge
    [ "${COMPOSE_PROFILES:-}" = '*' ] && echo listmonk
    exit 0
    ;;
  esac
  echo "$COMPOSE_PROJECT_NAME $PWD ${*:2} [profiles=${COMPOSE_PROFILES:-}]" >>"$FIXTURE_DIR/calls"
  exit 0
  ;;
image)
  echo "$COMPOSE_PROJECT_NAME $PWD $*" >>"$FIXTURE_DIR/calls"
  if [ "$2" = rm ] && [ "${FIXTURE_IMAGE_BUSY:-0}" = 1 ]; then exit 1; fi
  exit 0
  ;;
esac
exit 0
EOF
chmod +x "$work/bin/docker"
cat >"$work/bin/go" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "${GOCACHE-unset}" >"$STACK_CACHE_CAPTURE"
EOF
chmod +x "$work/bin/go"
export PATH="$work/bin:$PATH" FIXTURE_DIR="$work" FIXTURE_ENGINE="$engine" FIXTURE_SLOT="$slot" STACK_SLOT="$slot"

checkout() { # checkout <name>: a checkout carrying this tree's stack scripts
  mkdir -p "$work/$1/monorepo/scripts/stack" "$work/$1/monorepo/cli"
  cp "$here/common.sh" "$here/up.sh" "$here/down.sh" "$work/$1/monorepo/scripts/stack/"
  printf '%s\n' "$work/$1/monorepo"
}
a=$(checkout ws-a)
b=$(checkout ws-b)

failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}
run() { # run <checkout> <up|down>: the script's exit status, output in $work/out
  : >"$work/calls"
  bash "$1/scripts/stack/$2.sh" >"$work/out" 2>&1
}
refused_naming_a() { # refused_naming_a <checkout> <up|down>
  ! run "$1" "$2" && grep -qF "belongs to the checkout at $a" "$work/out" && [ ! -s "$work/calls" ]
}
proceeds() { # proceeds <checkout> <down>
  run "$1" "$2" && grep -qF "fw-stack-$slot $1 --project-directory $1 down -v --remove-orphans" "$work/calls"
}
claims() { bash -c '. "$1/scripts/stack/common.sh" && stack_claim_slot' _ "$1" >"$work/out" 2>&1; }

# Both checkouts address the same compose project for the same slot number.
project_of() { bash -c '. "$1/scripts/stack/common.sh" && echo "$COMPOSE_PROJECT_NAME"' _ "$1" 2>/dev/null; }
same_project() { [ "$(project_of "$a")" = "fw-stack-$slot" ] && [ "$(project_of "$b")" = "fw-stack-$slot" ]; }
expect "both checkouts map slot $slot to fw-stack-$slot" same_project

uses_shared_cache() {
  GOCACHE="$work/shared-cache" STACK_CACHE_CAPTURE="$work/cache" bash -c '. "$1/scripts/stack/common.sh" && stack_generate_shared_secrets "$2"' _ "$a" "$work/secrets" || return 1
  [ "$(cat "$work/cache")" = "$work/shared-cache" ]
}
uses_default_cache() {
  env -u GOCACHE STACK_CACHE_CAPTURE="$work/cache" bash -c '. "$1/scripts/stack/common.sh" && stack_generate_shared_secrets "$2"' _ "$a" "$work/secrets" || return 1
  [ "$(cat "$work/cache")" = unset ]
}
expect "secret generation reuses the caller's shared Go cache" uses_shared_cache
expect "secret generation leaves Go's default cache in place when none was provided" uses_default_cache

# A is bringing its stack up: claimed, no container yet.
bash -c '. "$1/scripts/stack/common.sh" && stack_claim_slot && exec sleep 300' _ "$a" >/dev/null 2>&1 &
holder=$!
slot_dir="/tmp/frameworks-stack-slots/$engine"
own_claim="$slot_dir/slot-$slot.user-$(id -u)"
for _ in $(seq 1 50); do
  grep -q "^pid=$holder\$" "$own_claim" 2>/dev/null && break
  sleep 0.2
done
expect "A's bring-up claims the slot" grep -q "^pid=$holder\$" "$own_claim"
expect "B's up.sh refuses a slot A is bringing up" refused_naming_a "$b" up
expect "B's down.sh refuses a slot A is bringing up" refused_naming_a "$b" down
kill "$holder" 2>/dev/null
wait "$holder" 2>/dev/null
holder=""

# A's stack is up: its containers carry A's working_dir label.
printf '%s\n' "$a" >"$work/containers"
expect "B's up.sh refuses a slot A's stack runs in" refused_naming_a "$b" up
expect "B's down.sh leaves A's project alone" refused_naming_a "$b" down
expect "A's own up claims its running slot" claims "$a"
expect "A's down.sh removes A's project" proceeds "$a" down
removes_slot_images() {
  run "$a" down &&
    grep -qF 'down -v --remove-orphans --rmi local' "$work/calls" &&
    grep -qF "image rm --no-prune frameworks-edge:stack-$slot" "$work/calls" &&
    ! grep -Eq 'image rm .*--force|image rm .* -f' "$work/calls"
}
preserves_busy_image() {
  FIXTURE_IMAGE_BUSY=1 run "$a" down && grep -qF 'retained' "$work/out"
}
expect "owned teardown removes local service images and its edge tag without force" removes_slot_images
expect "teardown retains an edge image Docker refuses to remove" preserves_busy_image
# Profiled services a slot starts by name (listmonk) are part of its project too.
removes_profiled_services() {
  run "$a" down && grep -qF 'down -v --remove-orphans --rmi local [profiles=*]' "$work/calls"
}
expect "teardown also removes services outside the slot's profiles" removes_profiled_services

# A's stack is gone and its claim's process exited: the slot is free.
: >"$work/containers"
expect "B claims the slot A freed" claims "$b"
expect "B's down.sh removes B's project" proceeds "$b" down

# Every user of a host shares the sticky slot directory, and Linux
# protected_regular refuses an O_CREAT open of another user's file there. A file
# this user may not write stands in for one: another user's lock, and another
# user's stale claim of another checkout, must not stop B from claiming.
sleep 0 &
dead_pid=$!
wait "$dead_pid"
claims_past_foreign_files() {
  rm -f "$slot_dir/slot-$slot.lock" "$slot_dir/slot-$slot"
  : >"$slot_dir/slot-$slot.lock"
  printf 'checkout=%s\npid=%s\n' "$work/gone/monorepo" "$dead_pid" >"$slot_dir/slot-$slot"
  chmod 444 "$slot_dir/slot-$slot.lock" "$slot_dir/slot-$slot"
  claims "$b" && grep -q "^checkout=$b\$" "$own_claim"
}
expect "another user's slot lock and stale claim do not block a claim" claims_past_foreign_files
refused_by_foreign_user_claim() {
  local live rc=0
  mkdir -p "$work/other/monorepo"
  sleep 300 &
  live=$!
  printf 'checkout=%s\npid=%s\n' "$work/other/monorepo" "$live" >"$slot_dir/slot-$slot.user-4242"
  chmod 444 "$slot_dir/slot-$slot.user-4242"
  ! claims "$b" && grep -qF "belongs to the checkout at $work/other/monorepo" "$work/out" || rc=1
  kill "$live" 2>/dev/null
  wait "$live" 2>/dev/null
  rm -f "$slot_dir/slot-$slot.user-4242"
  return "$rc"
}
expect "another user's live claim refuses the slot" refused_by_foreign_user_claim

# claimed_by <checkout> <pid> <start>: another user's claim, as stack_claim_slot writes it.
claimed_by() {
  printf 'checkout=%s\npid=%s\nstart=%s\n' "$1" "$2" "$3" >"$slot_dir/slot-$slot.user-4242"
}
# The bring-up that claimed the slot exited, and its PID now belongs to an
# unrelated process: only the PID's start time tells them apart.
frees_claim_of_reused_pid() {
  local live rc=0
  mkdir -p "$work/other/monorepo"
  sleep 300 &
  live=$!
  claimed_by "$work/other/monorepo" "$live" 'an earlier process'
  claims "$b" || rc=1
  # The same claim with the live process's own start time still holds.
  claimed_by "$work/other/monorepo" "$live" "$(bash -c '. "$1/scripts/stack/common.sh" && stack_process_start "$2"' _ "$a" "$live")"
  ! claims "$b" || rc=1
  kill "$live" 2>/dev/null
  wait "$live" 2>/dev/null
  rm -f "$slot_dir/slot-$slot.user-4242"
  return "$rc"
}
expect "a claim whose PID now belongs to another process frees the slot" frees_claim_of_reused_pid
# The claimed checkout was deleted (a removed job tree or workspace) while its
# PID lives on in an unrelated process.
frees_claim_of_missing_checkout() {
  local live rc=0
  sleep 300 &
  live=$!
  claimed_by "$work/deleted/monorepo" "$live" ''
  claims "$b" || rc=1
  kill "$live" 2>/dev/null
  wait "$live" 2>/dev/null
  rm -f "$slot_dir/slot-$slot.user-4242"
  return "$rc"
}
expect "a claim whose checkout no longer exists frees the slot" frees_claim_of_missing_checkout

# A slot starts some profiled services by name; they must not keep the fixed
# container name and host port of the dev stack either.
resets_profiled_services() {
  bash -c '. "$1/scripts/stack/common.sh"' _ "$a" >/dev/null 2>&1 &&
    grep -qF 'container_name: !reset null' <<<"$(grep -A2 '^  listmonk:$' "$a/.stack/slot-$slot/reset.yml")"
}
expect "the reset overlay covers services outside the slot's profiles" resets_profiled_services

if [ "$failures" -gt 0 ]; then
  echo "slot ownership checks: $failures failed"
  exit 1
fi
echo "slot ownership checks: ok"
