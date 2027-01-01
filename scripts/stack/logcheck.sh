#!/usr/bin/env bash
# Fails when any container of the slot logged a defect signature during the
# run: every staging defect that reached the logs before anyone noticed it
# (22P02 persistence errors, Mist core dumps, "completed" then "exhausted",
# refusals of an unmappable state page) matches one of these.
#
#   logcheck.sh [since] [scenario]   since: docker logs --since value
#
# Mist FAIL lines are defects unless allowlisted below with the reason.
#
# STACK_LOGCHECK_OWNERS=<file> ("<id>\t<scenario>" lines, owners.py map): the
# scenario ran beside others, so its window holds their lines too. A
# defect line counts against the scenario only when it names one of its own
# ids; a line naming another scenario's id is that scenario's. A run-wide
# signature line naming no owned id is left to the run's own log check (which
# reads the whole run and fails it); a scenario signature line naming no owned
# id still fails the scenario, since nothing else would judge it.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [ "${STACK_TARGET:-stack}" = staging ]; then
  # shellcheck source=scripts/stack/lib.sh
  . "$here/lib.sh"
  stack_repo_root=${STACK_REPO:-"$(cd "$here/../.." && pwd)"}
else
  # shellcheck source=scripts/stack/common.sh
  . "$here/common.sh"
  stack_services() { stack_compose ps --services 2>/dev/null; }
  stack_logs() { stack_compose logs --no-color --no-log-prefix "$@" 2>/dev/null; }
fi
cd "$stack_repo_root" || exit 1

since="${1:-}"
scenario="${2:-}"
since_args=()
[ -n "$since" ] && since_args=(--since "$since")

# "Address already in use": a connector replacement raced the listener it
# replaces, which leaves the node without that protocol.
# Periscope-ingest logs one line per event it counts as skipped-unknown,
# dropped, or errored (analytics_events_total{status="skipped"|"dropped"|"error"}),
# so these signatures stand in for a zero check on those counters: Decklog
# publishes only types ingest handles, and Foghorn forwards only events that
# name their content.
analytics_signatures='Unknown event type|Dropping analytics event|Dropping (malformed )?push_rewrite|Failed to process event'
# "is not a remote cluster": a Foghorn asked its own cluster for an artifact
# through federation, which can never succeed and answers the reader 404.
# "placement authority is inconsistent": a Foghorn refused an ingest or viewer
# resolution because the tenant and object authorities it holds disagree on the
# placement revision, which a placement change in flight must never cause.
# "No gateway can authorize this cell's transcode job": Foghorn sent a job to
# local AV although Quartermaster answered. Every cell runs a Livepeer gateway,
# so unless that gateway was down in the window (drop_designed_refusals),
# discovery dropped a gateway that can authorize the job.
# Exit status 127 (in Helmsman's PROCESS_EXIT line) and the loader's "error
# while loading shared libraries": a Mist process or a command it runs could
# not start at all, such as a MistProcAV that cannot load its bundled
# libraries, so every live rendition and thumbnail of the stream is missing.
# "source preparation returned an invalid path" and "the address of another
# stream name": a cell answered a pull of a publisher with another stream name
# than the publisher's own, so viewers in the other cell were refused.
signatures="source preparation returned an invalid path|the address of another stream name|core dumped|dumped core|SIGSEGV|SIGABRT|terminate called|^panic:|goroutine [0-9]+ \\[running\\]|SQLSTATE|exhausted retries|Could not map process-controlled|unrecoverable error|Address already in use|is not a remote cluster|placement authority is inconsistent|No gateway can authorize this cell's transcode job|\"exit_code\":127[,}]|error while loading shared libraries|$analytics_signatures"
case "$scenario" in
  # Thumbs giving up on a processing feed's data ends its sprite early and pins the recording.
  # A refused freeze of a node's own processing output means a freeze was asked before Foghorn
  # recorded the copy; Foghorn starts the first freeze only after the completion commit.
  03-* | 04-* | 05-* | 24-* | 29-* | 39-* | 123-*) scenario_signatures='PROCESS_TRACKS_CHANGED|Failed to load page|header.*not declared|Failed to claim thumbnail attempt|Thumbnail upload denied|freeze failed|freeze not approved|Denying freeze permission|MistProcThumbs.*EOP: data wait timeout' ;;
  25-*) scenario_signatures='PROCESS_TRACKS_CHANGED|Failed to load page|header.*not declared|Failed to claim thumbnail attempt|freeze failed|Freeze request: local path not found' ;;
  26-*) scenario_signatures='DUPLICATE_INGEST|duplicate ingest|admission.*abandoned.*active' ;;
  # The network-observation pipeline's degraded paths log at warning level.
  35-*) scenario_signatures='Catalog refresh failed|Telemetry outbox delivery failed|Assignment scheduling failed|Network rollup rebuild failed|Network rollup lease unavailable|Network history unavailable' ;;
  *) scenario_signatures='' ;;
esac
# Mist FAIL| lines that are expected in the stack, with why:
#   the Livepeer fallback scenarios kill the gateway on purpose, which surfaces
#   only as connection-level failures (a refused or reset connection, and the
#   process shutting down its sink); an HTTP status from the gateway, such as
#   the staging 403, is not allowlisted here (see drop_designed_refusals for the
#   refusals that are by design);
#   a publisher ending its push closes the connection under Mist.
mist_fail_allow='Could not connect to|Connection refused|Connection reset|Broken pipe|Sink thread failed|Logging unclean exit reason: set inactive'
# Signature hits that are expected, with why: the same gateway kill ends the
# Livepeer process with its designed give-up exit, which is what hands the
# stream to the CPU fallback. Scenarios 02 and 03 assert that fallback happens
# only while the gateway is down, so an unexpected give-up still fails there.
# shellcheck disable=SC2016 # the backticks are literal Mist log text
signature_allow='Process `Livepeer` \(PID [0-9]+\) exited with unrecoverable error \(code 2: too many upload failures\)'
# "no persisted sync_object_key descriptor": Foghorn triggered an incremental
# .dtsh sync for an artifact it never froze under a descriptor, so the index
# has no key to go to. The heartbeat check selects only frozen ready artifacts.
signatures="$signatures|Cannot dispatch (clip|vod) \\.dtsh sync: no persisted sync_object_key descriptor"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Two Livepeer HTTP refusals are designed outcomes, each allowlisted only for a stream the
# refusing side names in its own log; the same status for any other stream, such as the staging
# 403 refused while its session was open, still fails:
#   403: Foghorn refused the transcode because its ingest session had ended (session_ended, e.g.
#   node_lost while the edge was cut off; scenario 14 case B). The generation is over, the node is
#   told to stop it, and Mist hands the stream to local renditions.
#   503: the gateway had no orchestrator session for the stream (ErrNoOrchs: its orchestrator
#   declined under dynamic capacity management while the host was loaded). Mist gives up on the
#   gateway and Foghorn records the stream as degraded to local renditions. A gateway that keeps
#   declining while segments wait gives the same give-up as a spent segment budget ("no result for
#   segment N within its budget"), allowed for the same streams only.
# A VOD job's segment budget is the time the job's minimum speed allows, so when its orchestrator
# keeps a segment past that, the gateway's own deadline ends the segment ("Not retrying current
# segment due to context cancellation") and Mist gives the job to local renditions, naming that
# speed. That give-up is allowed for the streams whose deadline the gateway spent this way; the
# stack's orchestrators run on two CPUs, below that speed for long DCI 4K segments.
# The refusing side logs before it answers, so its line is read after every
# service's candidate hits: a refusal that lands while the check runs, as a
# scenario's teardown settles, is then never missing from its allowlist.
stream_names_logged_by() { # stream_names_logged_by <service regex> <fixed text> <stream regex> [additional fixed text]
  stack_services | grep -E "$1" | while IFS= read -r svc; do
    stack_logs ${since_args[@]+"${since_args[@]}"} "$svc"
  done | grep -F "$2" | { if [ -n "${4:-}" ]; then grep -F "$4"; else cat; fi; } | grep -oE "$3" | sort -u
}
drop_designed_refusals() { # stdin: log lines; drops each allowlisted refusal of the streams named below
  ENDED_SESSION_STREAMS="$ended_session_streams" NO_ORCHESTRATOR_STREAMS="$no_orchestrator_streams" \
    DEADLINE_SPENT_STREAMS="$deadline_spent_streams" \
    ROUTED_ROTATION_STREAMS="$routed_rotation_streams" REPLACED_CODEC_STREAMS="$replaced_codec_streams" \
    REPLACED_REFUSED_STREAMS="$replaced_refused_streams" GATEWAY_HEALTH_CHANGED="$gateway_health_changed" \
    BOUNDARY_STREAMS="$boundary_streams" awk '
    BEGIN {
      nboundary = split(ENVIRON["BOUNDARY_STREAMS"], sboundary, "\n")
      n403 = split(ENVIRON["ENDED_SESSION_STREAMS"], s403, "\n")
      n503 = split(ENVIRON["NO_ORCHESTRATOR_STREAMS"], s503, "\n")
      nslow = split(ENVIRON["DEADLINE_SPENT_STREAMS"], sslow, "\n")
      nrot = split(ENVIRON["ROUTED_ROTATION_STREAMS"], srot, "\n")
      ncodec = split(ENVIRON["REPLACED_CODEC_STREAMS"], scodec, "\n")
      nrefused = split(ENVIRON["REPLACED_REFUSED_STREAMS"], srefused, "\n")
      # The Mist ER_SOURCE_ROTATED exit reads "rotation[ and a mirror]; local AV must rotate it" on the
      # release line, "rotation or reflection; local AV must rotate or reflect it" on Mist master.
      rotation = "Source requires (0|90|180|270) degree display rotation( and a mirror| or reflection)?; local AV must rotate( or reflect)? it([)]|$)"
      codec = "SOURCE_CODEC_UNSUPPORTED: Livepeer transport cannot carry [A-Za-z0-9_]+; local AV must decode this source([)]|$)"
    }
    function names(line, list, n,    i) {
      for (i = 1; i <= n; i++) if (list[i] != "" && index(line, list[i] "→") + index(line, list[i] " (") + index(line, "|" list[i] "|") > 0) return 1
      return 0
    }
    /No gateway can authorize this cell.s transcode job/ &&
      (/"discovery_unreachable":true/ || ENVIRON["GATEWAY_HEALTH_CHANGED"] != "") { next }
    /Livepeer upload fatal HTTP status 403 Forbidden/ && names($0, s403, n403) { next }
    /Livepeer upload fatal HTTP status 503 Service Unavailable/ && names($0, s503, n503) { next }
    /Process `Livepeer` [(]PID [0-9]+[)] exited with unrecoverable error [(]code 2: Livepeer gateway had no result for segment [0-9]+ within its [0-9]+ ms budget/ &&
      names($0, s503, n503) { next }
    /Process `Livepeer` [(]PID [0-9]+[)] exited with unrecoverable error [(]code 2: Livepeer gateway had no result for segment [0-9]+ within its [0-9]+ ms budget [(][0-9]+ consecutive[)]: the time the job.s minimum speed of [0-9.]+x allows[)]/ &&
      names($0, sslow, nslow) { next }
    $0 ~ rotation && names($0, srot, nrot) &&
      (/Process `Livepeer` \(PID [0-9]+\) exited with unrecoverable error \(code 2:/ ||
       /FAIL[|]MistProcLivepeer[|].*Logging unclean exit reason:/) { next }
    $0 ~ codec && names($0, scodec, ncodec) &&
      (/Process `Livepeer` \(PID [0-9]+\) exited with unrecoverable error \(code 2:/ ||
       /FAIL[|]MistProcLivepeer[|].*Logging unclean exit reason:/) { next }
    /Livepeer rejected segment [0-9]+ [(]422[)]; stopping so the local fallback transcodes the whole source/ &&
      names($0, srefused, nrefused) && /Process `Livepeer` [(]PID [0-9]+[)] exited with unrecoverable error [(]code 2:/ { next }
    /FAIL[|]MistInHLS[|]/ && names($0, sboundary, nboundary) { next }
    { print }'
}

found=0
sources=$(stack_services)
if [ -z "$sources" ]; then
  echo 'logcheck: FAIL (no log sources)' >&2
  exit 1
fi
read_services=()
while IFS= read -r svc; do
  [ -n "$svc" ] || continue
  if ! stack_logs ${since_args[@]+"${since_args[@]}"} "$svc" >"$work/log"; then
    printf 'logcheck: cannot read %s logs\n' "$svc" >&2
    found=1
    continue
  fi
  read_services+=("$svc")
  grep -E "$signatures" "$work/log" | grep -vE "$signature_allow" >"$work/$svc.hits"
  if [ -n "$scenario_signatures" ]; then
    grep -iE "$scenario_signatures" "$work/log" >"$work/$svc.scenario"
  else
    : >"$work/$svc.scenario"
  fi
  grep -E 'FAIL\|' "$work/log" | grep -vE "$mist_fail_allow" >"$work/$svc.mist"
  # Safe scenarios inject no faults, so a deployed target's check over their
  # whole window also fails on any service line logged at error level or above.
  # Fault scenarios log those on purpose: on the stack, and in the window of a
  # target's disruptive scenarios (STACK_LOGCHECK_FAULTS=1).
  if [ "${STACK_TARGET:-stack}" = staging ] && [ -z "$scenario" ] && [ "${STACK_LOGCHECK_FAULTS:-0}" = 0 ]; then
    grep -E '"level":"(error|fatal|panic)"|level=(error|fatal|panic)' "$work/log" |
      grep -oE '"msg":"[^"]{0,160}|msg="[^"]{0,160}' | sed -E 's/^"?msg"?[:=]"/error-level: /' >"$work/$svc.errors"
  else
    : >"$work/$svc.errors"
  fi
done <<<"$sources"

ended_session_streams="$(stream_names_logged_by '^foghorn' 'livepeer auth: refused a transcode of an ended ingest session' \
  '"stream":"live\+[A-Za-z0-9_-]+"' | cut -d'"' -f4)"
# The gateway's manifest ID is the stream name plus a per-process suffix after the last '-'.
no_orchestrator_streams="$(stream_names_logged_by '^livepeer-gateway' 'err="ErrNoOrchs"' \
  'manifestID=[A-Za-z0-9_+]+-[A-Za-z0-9]+' | sed -E 's/^manifestID=//; s/-[A-Za-z0-9]+$//' | sort -u)"
deadline_spent_streams="$(stream_names_logged_by '^livepeer-gateway' 'Not retrying current segment due to context cancellation' \
  'manifestID=[A-Za-z0-9_+]+-[A-Za-z0-9]+' | sed -E 's/^manifestID=//; s/-[A-Za-z0-9]+$//' | sort -u)"
# A rotation refusal is normal only when Helmsman actually routed the same source to local AV.
routed_rotation_streams="$(stream_names_logged_by '^edge' '"routing":"source_rotated"' \
  '"(stream(_name)?|artifact_hash)":"[A-Za-z0-9_+.-]+"' |
  awk -F'"' '{if ($2 == "artifact_hash") print "processing+" $4; else print $4}' | sort -u)"
# A transport codec refusal is expected only after the same source gets local replacements.
replaced_codec_streams="$(
  {
    stream_names_logged_by '^edge' 'SOURCE_CODEC_UNSUPPORTED:' \
      '"stream(_name)?":"[A-Za-z0-9_+.-]+"' 'PROCESS_REPLACE: local MistProcAV decodes the source codec'
    stream_names_logged_by '^edge' 'SOURCE_CODEC_UNSUPPORTED:' \
      '"stream(_name)?":"[A-Za-z0-9_+.-]+"' 'Source codec routed to local MistProcAV for decoding'
  } | cut -d'"' -f4 | sort -u)"

# A decoder's 422 refusal is recovered only if Helmsman confirms the same source's local replacement.
replaced_refused_streams="$(stream_names_logged_by '^edge' 'Livepeer rejected segment' \
  '"stream":"[A-Za-z0-9_+.-]+"' \
  'PROCESS_REPLACE: replacing failed Livepeer transcode with local MistProcAV renditions' | cut -d'"' -f4)"

# Scenario 92's blocked sources have this path, which only its fixture serves. Their HLS input
# must refuse what they lead to, and logs each refusal and its result as FAIL. Any other failure
# of these streams, and the same failure of another stream, is still a defect.
boundary_streams="$(stream_names_logged_by '^edge' '/stack-pull-boundary/blocked/' \
  '\|pull\+[A-Za-z0-9_-]+\|' 'Downloading main playlist file from' | tr -d '|')"

# A local-AV fallback with no authorizing gateway is expected only while a gateway
# was down: Quartermaster saw one turn unhealthy or recover in the window.
gateway_health_changed="$(
  {
    stream_names_logged_by '^quartermaster' 'Service instance became unhealthy' '"instance_id":"[^"]+"' '"service":"livepeer-gateway'
    stream_names_logged_by '^quartermaster' 'Service instance recovered' '"instance_id":"[^"]+"' '"service":"livepeer-gateway'
    stream_names_logged_by '^quartermaster' 'Livepeer gateway healthy again on discovery probe' '"instance_id":"[^"]+"'
  } | sort -u)"

# attribute <run-wide|scenario>: stdin hit lines, stdout those that count
# against $scenario under STACK_LOGCHECK_OWNERS; the others are named on stderr.
attribute() {
  if [ -z "${STACK_LOGCHECK_OWNERS:-}" ] || [ -z "$scenario" ]; then
    cat
    return
  fi
  awk -v mine="$scenario" -v kind="$1" -v owners="$STACK_LOGCHECK_OWNERS" '
    BEGIN {
      FS = "\t"
      while ((getline row < owners) > 0) {
        split(row, f, "\t")
        if (f[1] == "") continue
        if (f[2] == mine) own[f[1]] = 1; else other[f[1]] = f[2]
      }
      FS = " "
    }
    {
      for (id in own) if (index($0, id)) { print; next }
      for (id in other) if (index($0, id)) {
        printf "logcheck NOTE: %s line of %s, not %s: %s\n", kind, other[id], mine, substr($0, 1, 300) > "/dev/stderr"
        next
      }
      if (kind == "scenario") { print; next }
      printf "logcheck NOTE: run-wide line naming no owned id, left to the run log check: %s\n", substr($0, 1, 300) > "/dev/stderr"
    }'
}

for svc in ${read_services[@]+"${read_services[@]}"}; do
  hits="$(drop_designed_refusals <"$work/$svc.hits" | attribute run-wide)"
  scenario_hits="$(attribute scenario <"$work/$svc.scenario")"
  [ -n "$scenario_hits" ] && hits="${hits}${hits:+$'\n'}${scenario_hits}"
  mist_fails="$(drop_designed_refusals <"$work/$svc.mist" | attribute run-wide)"
  error_levels="$(cat "$work/$svc.errors")"
  if [ -n "$hits" ] || [ -n "$mist_fails" ] || [ -n "$error_levels" ]; then
    found=1
    printf '\n== %s\n' "$svc"
    printf '%s\n' "$hits" "$mist_fails" "$error_levels" | sed '/^$/d' | sort | uniq -c | sort -rn | head -20
  fi
done

if [ "$found" -ne 0 ]; then
  echo
  echo "logcheck: FAIL (defect signatures or error-level lines above)"
  exit 1
fi
echo "logcheck: PASS"
