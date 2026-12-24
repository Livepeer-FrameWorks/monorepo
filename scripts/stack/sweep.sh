#!/usr/bin/env bash
# Post-run invariant sweep: generic properties of every entity the run created
# (streams, VODs, DVR recordings and their chapter VODs, clips), whichever
# scenario created it, plus host health. The checks are in sweep.py; this
# wrapper supplies the endpoint map lib.sh resolves (the stack runner's, or the
# staging adapter's) and, on staging, the operator CLI's cluster doctor.
#
#   sweep.sh <since epoch> [scenario windows file] [restart baseline file]
#
#   STACK_SWEEP_WAIT=N       seconds eventual states may take to settle (default 240)
#   STACK_SWEEP_THUMB_MIN=N  ready artifacts at least this long need thumbnails (default 10)
#
# Exit status: 0 all held; 1 an invariant failed; 2 a source was unreadable.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
since=${1:?usage: sweep.sh <since epoch> [windows file] [restart baseline file]}
windows=${2:-}
baseline=${3:-}
STACK_SCENARIO=sweep
# shellcheck source=scripts/stack/lib.sh
. "$here/lib.sh"
STACK_SCENARIO=sweep

export BRIDGE_URL STACK_API_TOKEN STACK_TENANT_ID CLICKHOUSE_URL CHANDLER_URL PG_HOST PG_PORT \
  FOGHORN_A_DB FOGHORN_B_DB STACK_TARGET="${STACK_TARGET:-stack}"
export POSTGRES_PASSWORD="${POSTGRES_PASSWORD:-}" COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-}"

rc=0
# Doctor FAIL lines that are expected on the target, as "<regex>\t<reason>".
# Keep each entry to one check and one cause.
doctor_allow="$STACK_STATE_DIR/sweep-doctor-allow.tsv"
cat >"$doctor_allow" <<'ALLOW'
ALLOW
# STACK_SWEEP_DOCTOR=0: a second pass over another tenant's entities in the
# same run (verify-target.sh's test tenant); host health was already judged.
if [ "${STACK_SWEEP_DOCTOR:-1}" = 0 ]; then
  :
elif [ "$STACK_TARGET" = staging ]; then
  printf '\n-- sweep[doctor]\n'
  # shellcheck source=scripts/stack/staging-cli.sh
  . "$here/staging-cli.sh"
  STACK_VERIFY_CLI=${STACK_VERIFY_CLI:-"${STACK_REPO:-}/bin/cli"}
  if [ -x "$STACK_VERIFY_CLI" ] && [ -f "${STACK_CLI_MANIFEST:-}" ] && [ -n "${STACK_CLI_CONTEXT:-}" ]; then
    staging_doctor --context "$STACK_CLI_CONTEXT" cluster doctor --deep --manifest "$STACK_CLI_MANIFEST" \
      --crashes-since "$since" \
      >"$STACK_STATE_DIR/sweep-doctor.log" 2>&1
    doctor_rc=$?
    if [ "$doctor_rc" -ne 0 ] && ! grep '^\[FAIL\]' "$STACK_STATE_DIR/sweep-doctor.log" >/dev/null; then
      echo "BLOCKED  sweep[doctor]: doctor exited $doctor_rc without health findings ($STACK_STATE_DIR/sweep-doctor.log)"
      rc=2
    elif python3 "$here/sweep.py" doctor "$STACK_STATE_DIR/sweep-doctor.log" "$doctor_allow" \
      --kills "$STACK_STATE_DIR/harness-kills.tsv" --since "$since" |
      sed 's/^FAIL  /FAIL  sweep[doctor]: /; s/^ALLOW /ALLOW sweep[doctor]: /'; [ "${PIPESTATUS[0]}" = 0 ]; then
      echo "PASS  sweep[doctor]: no unexplained FAIL ($STACK_STATE_DIR/sweep-doctor.log)"
    else
      rc=1
    fi
    # A planned Kafka controller restart (release apply, cluster restart) hands
    # leadership over; the doctor's quorum check reads the controller logs of
    # the last hour (doctorKafkaQuorumWindow) and must pass after one.
    restarts="$STACK_STATE_DIR/sweep-kafka-restarts.tsv"
    : >"$restarts"
    kafka_unreadable=0
    while IFS='|' read -r target unit; do
      [ -n "$target" ] || continue
      if started=$(ssh -n -o BatchMode=yes "$target" \
        "ts=\$(systemctl show -p ActiveEnterTimestamp --value $unit) && [ -n \"\$ts\" ] && date -d \"\$ts\" +%s" 2>/dev/null) &&
        [ -n "$started" ]; then
        printf '%s\t%s\t%s\n' "$target" "$unit" "$started" >>"$restarts"
      else
        echo "BLOCKED  sweep[doctor]: cannot read the start time of $unit on $target"
        kafka_unreadable=1
      fi
    done < <(cat "${STACK_KAFKA_CONTROLLERS_FILE:-/dev/null}" 2>/dev/null)
    if python3 "$here/sweep.py" kafka-restarts "$STACK_STATE_DIR/sweep-doctor.log" "$restarts" \
      --now "$(date +%s)" --window 3600 | sed -E 's/^(NOTE|PASS|FAIL)  /\1  sweep[doctor]: /'; [ "${PIPESTATUS[0]}" = 0 ]; then
      :
    else
      rc=1
    fi
    [ "$kafka_unreadable" = 1 ] && [ "$rc" = 0 ] && rc=2
  else
    echo 'BLOCKED  sweep[doctor]: staging needs bin/cli (make build-bin-cli), STACK_CLI_MANIFEST and STACK_CLI_CONTEXT'
    rc=2
  fi
  printf '\n-- sweep[disk]\n'
  # shellcheck source=scripts/stack/staging-disk.sh
  . "$here/staging-disk.sh"
  if short=$(staging_disk_check); then
    echo 'PASS  sweep[disk]: every database disk has room for writes'
  else
    printf '%s\n' "$short" | sed 's/^/FAIL  sweep[disk]: /'
    rc=1
  fi
else
  # The compose stack has no SSH hosts for the doctor to read; scenario 28 runs
  # the CLI doctor against the stack's Foghorns, and sweep.py reads the
  # containers' restarts, core dumps and listeners directly.
  printf '\nNOTE  sweep[doctor]: the compose stack has no doctor hosts; container health is checked by sweep[host]\n'
fi

printf '\n-- sweep[analytics, api, artifacts, dvr, host]\n'
python3 "$here/sweep.py" run --since "$since" ${windows:+--windows "$windows"} ${baseline:+--baseline "$baseline"} \
  --allow "$STACK_STATE_DIR/sweep-allow.tsv" --ledger "$STACK_STATE_DIR/sweep-ledger.jsonl" \
  --wait "${STACK_SWEEP_WAIT:-240}" --thumb-min "${STACK_SWEEP_THUMB_MIN:-10}"
run_rc=$?
if [ "$run_rc" = 1 ] || [ "$rc" = 1 ]; then exit 1; fi
if [ "$run_rc" != 0 ] || [ "$rc" != 0 ]; then exit 2; fi
exit 0
