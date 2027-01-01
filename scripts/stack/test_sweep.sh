#!/usr/bin/env bash
# Unit checks for the post-run sweep's evaluators (scripts/stack/sweep.py)
# against fixtures shaped like what the stack and staging produced, so they need
# no stack. Each defect fixture is the shape a real defect left behind.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-stack-sweep-test.XXXXXX")
trap 'rm -rf "$work"' EXIT

failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}
sweep() { python3 "$here/sweep.py" "$@" >"$work/out" 2>&1; }
passes() { sweep "$@"; }
fails() { ! sweep "$@"; }
said() { grep -qE "$1" "$work/out"; }

# vtt <file> <first start> <last start> <step> [skip from] [skip to]: cues of
# <step> seconds from first to last start, leaving out starts in [skip from, skip to).
vtt() {
  python3 - "$@" <<'PY'
import sys
path, first, last, step = sys.argv[1], float(sys.argv[2]), float(sys.argv[3]), float(sys.argv[4])
skip = (float(sys.argv[5]), float(sys.argv[6])) if len(sys.argv) > 6 else (-1, -1)
def ts(s):
    return f"{int(s // 3600):02d}:{int(s % 3600 // 60):02d}:{s % 60:06.3f}"
out, t = ["WEBVTT", ""], first
while t <= last + 1e-6:
    if not (skip[0] <= t < skip[1]):
        out += [f"{ts(t)} --> {ts(t + step)}", f"sprite.jpg#xywh=0,0,160,90", ""]
    t += step
open(path, "w").write("\n".join(out))
PY
}

# ---- thumbnails -------------------------------------------------------------
vtt "$work/full.vtt" 0.08 43.08 2
expect "a sprite covering a 45 s VOD from its start passes" passes vtt 45.013 "$work/full.vtt"
# Mist process_thumbs pruned a processed VOD's cache to the buffer window: the
# 180 s staging VOD's sprite started at 126 s.
vtt "$work/pruned.vtt" 126.066 176.1 2
expect "a sprite of a 180 s VOD starting at 126 s fails (process_thumbs prune)" fails vtt 180.013 "$work/pruned.vtt"
expect "  ...naming the late first cue" said 'first cue starts at 126'
# The 65 s staging DVR chapter's sprite started at 8.1 s with 2 s cues.
vtt "$work/chapter.vtt" 8.139 61.866 2
expect "a 65 s chapter sprite starting at 8.1 s fails" fails vtt 65.301 "$work/chapter.vtt"
vtt "$work/short.vtt" 0.1 40 2
expect "a sprite ending 25 s before the end fails" fails vtt 65 "$work/short.vtt"
vtt "$work/hole.vtt" 0 118 2 40 60
expect "a sprite with a 20 s hole fails" fails vtt 120 "$work/hole.vtt"
expect "  ...naming the hole" said 'hole between cues'
# A known publisher pause must not hide a second loss in the same chapter.
vtt "$work/tail.vtt" 132 150 2
{ cat "$work/hole.vtt"; echo; tail -n +3 "$work/tail.vtt"; } >"$work/two-holes.vtt"
expect "a sprite with two holes fails" fails vtt 152 "$work/two-holes.vtt"
expect "  ...naming the first gap" said 'hole between cues at 38[.]0s and 60[.]0s'
expect "  ...naming the later gap" said 'hole between cues at 118[.]0s and 132[.]0s'
vtt "$work/long.vtt" 0 1472 28
expect "a 1500 s chapter sprite with 28 s cues from 0 passes" passes vtt 1499.8 "$work/long.vtt"
printf 'WEBVTT\n\n' >"$work/empty.vtt"
expect "a sprite without cues fails" fails vtt 30 "$work/empty.vtt"

# ---- DVR chapters -------------------------------------------------------------
chapter() { # chapter <id> <start s> <end s> <state> [failure reason] [segments]
  jq -cn --arg id "$1" --argjson s "$2" --argjson e "$3" --arg st "$4" --arg why "${5:-}" --argjson n "${6:-10}" \
    '{chapterId:$id, startMs:($s*1000), endMs:($e*1000), state:$st, segmentCount:$n, hasGaps:false,
      playbackId:(if ($st|startswith("FAILED")) then null else "pb\($id)" end),
      lastFailureReason:(if $why == "" then null else $why end)}'
}
chapters() { # chapters <file> <recording start s> <recording end s> <chapter json...>
  local f=$1 start=$2 end=$3
  shift 3
  printf '%s\n' "$@" | jq -s --argjson s "$start" --argjson e "$end" '{recording:{startMs:($s*1000), endMs:($e*1000)}, chapters:.}' >"$f"
}
chapters "$work/ok.json" 1000 1210 "$(chapter a 1000 1120 FROZEN)" "$(chapter b 1120 1210 RECLAIMED)"
expect "two contiguous frozen chapters covering the recording pass" passes chapters "$work/ok.json"
# The staging recording's tail: the writer outlived the publisher past a
# boundary and the empty chapter after it failed as source-missing.
chapters "$work/trailing.json" 1000 1250 "$(chapter a 1000 1120 FROZEN)" "$(chapter b 1120 1240 FROZEN)" \
  "$(chapter c 1240 1250 FAILED_SOURCE_MISSING 'chapter range has no segments' 0)"
expect "an empty trailing chapter FAILED_SOURCE_MISSING fails" fails chapters "$work/trailing.json"
expect "  ...naming the state and reason" said 'FAILED_SOURCE_MISSING: chapter range has no segments'
chapters "$work/gap.json" 1000 1240 "$(chapter a 1000 1120 FROZEN)" "$(chapter b 1130 1240 FROZEN)"
expect "a 10 s gap between chapters fails" fails chapters "$work/gap.json"
chapters "$work/late.json" 1000 1240 "$(chapter a 1060 1120 FROZEN)" "$(chapter b 1120 1240 FROZEN)"
expect "chapters starting 60 s after the recording fail" fails chapters "$work/late.json"
chapters "$work/short.json" 1000 1400 "$(chapter a 1000 1120 FROZEN)" "$(chapter b 1120 1240 FROZEN)"
expect "chapters ending 160 s before the recording fail" fails chapters "$work/short.json"
chapters "$work/stuck.json" 1000 1240 "$(chapter a 1000 1120 FROZEN)" "$(chapter b 1120 1240 FINALIZING)"
expect "a chapter still FINALIZING after the wait fails" fails chapters "$work/stuck.json"
chapters "$work/none.json" 1000 1240
expect "an ended recording without chapters fails" fails chapters "$work/none.json"

# A chapter is fetched with the range its list reports. The production API
# listed a finalized chapter with its media range and answered that range with
# "not found".
lookups() { # lookups <file> <listed chapter json> <fetched chapter json | null> [error]
  jq -cn --argjson c "$2" --argjson f "$3" --arg e "${4:-}" '{lookups:[{listed:$c, fetched:$f, error:(if $e == "" then null else $e end)}]}' >"$1"
}
lookups "$work/lookup-ok.json" "$(chapter a 1000 1120 FROZEN)" "$(chapter a 1000 1120 FROZEN)"
expect "a listed chapter fetched by its listed range passes" passes lookups "$work/lookup-ok.json"
lookups "$work/lookup-missing.json" "$(chapter a 1000 1120 FROZEN)" null
expect "a listed chapter that cannot be fetched fails" fails lookups "$work/lookup-missing.json"
expect "  ...naming the range" said 'cannot be fetched with its listed range'
lookups "$work/lookup-error.json" "$(chapter a 1000 1120 FROZEN)" null "chapter lookup failed"
expect "a lookup that errors fails" fails lookups "$work/lookup-error.json"
expect "  ...naming the error" said 'chapter lookup failed'
lookups "$work/lookup-other.json" "$(chapter a 1000 1120 FROZEN)" "$(chapter b 1000 1120 FROZEN)"
expect "a lookup that returns another chapter fails" fails lookups "$work/lookup-other.json"
# A missed lookup is listed again before it is reported: a chapter reclaimed or
# expired between the list and the fetch is gone from the second list.
relisted() { # relisted <file> <listed chapter json> <relisted chapter json | null>
  jq -cn --argjson c "$2" --argjson r "$3" '{lookups:[{listed:$c, fetched:null, error:null, relisted:$r}]}' >"$1"
}
relisted "$work/lookup-gone.json" "$(chapter a 1000 1120 FROZEN)" null
expect "a missed chapter no longer listed passes" passes lookups "$work/lookup-gone.json"
relisted "$work/lookup-moved.json" "$(chapter a 1000 1120 FROZEN)" "$(chapter a 1000 1130 FROZEN)"
expect "a missed chapter listed again with another range passes" passes lookups "$work/lookup-moved.json"
relisted "$work/lookup-still.json" "$(chapter a 1000 1120 FROZEN)" "$(chapter a 1000 1120 FROZEN)"
expect "a missed chapter still listed with the same range fails" fails lookups "$work/lookup-still.json"
# A chapter listed with an empty range is a defect in the list itself, and
# the fetch refusing it says nothing more.
lookups "$work/lookup-empty.json" "$(chapter a 1120 1120 FROZEN)" null "invalid chapter range"
expect "a chapter listed with an empty range fails" fails lookups "$work/lookup-empty.json"
expect "  ...as its own finding" said 'listed with an empty range'
expect "  ...not as a failed fetch" bash -c '! grep -q "cannot be fetched" "$1"' _ "$work/out"

# ---- analytics completeness -------------------------------------------------
cat >"$work/analytics-ok.json" <<'JSON'
{"events": [
  {"stream": "s1", "name": "live+one", "type": "stream_start", "ts": 100},
  {"stream": "s1", "name": "live+one", "type": "stream_end", "ts": 400},
  {"stream": "s2", "name": "two", "type": "stream_start", "ts": 100},
  {"stream": "s2", "name": "two", "type": "stream_end", "ts": 200},
  {"stream": "s2", "name": "two", "type": "stream_start", "ts": 210},
  {"stream": "s2", "name": "two", "type": "stream_end", "ts": 300}],
 "finals": [{"stream": "s1", "started_ms": 100000, "ended_ms": 400000},
            {"stream": "s2", "started_ms": 210000, "ended_ms": 300000}],
 "sessions": [{"name": "live+one", "started": 100, "ended": 395}, {"name": "two", "started": 210, "ended": 299}]}
JSON
expect "streams with an end and a final row after their last start pass" passes analytics "$work/analytics-ok.json"
# The staging race: the offline effect lost the revision CAS to the vanish and
# its STREAM_END never reached Decklog (1 start, 0 ends, no final row).
jq '.events |= map(select(.stream != "s1" or .type != "stream_end")) | .finals |= map(select(.stream != "s1"))' \
  "$work/analytics-ok.json" >"$work/analytics-noend.json"
expect "a stream without stream_end or final row fails" fails analytics "$work/analytics-noend.json"
expect "  ...naming both missing facts" bash -c "grep -q 'no stream_end' '$work/out' && grep -q 'no stream_sessions_final' '$work/out'"
jq '.events |= map(select(.stream != "s2" or .ts != 300))' "$work/analytics-ok.json" >"$work/analytics-republish.json"
expect "a republished stream whose second generation has no end fails" fails analytics "$work/analytics-republish.json"
jq '.sessions[0].ended = 0 | .events |= map(select(.stream != "s1" or .type != "stream_end")) | .finals |= map(select(.stream != "s1"))' \
  "$work/analytics-ok.json" >"$work/analytics-live.json"
expect "a stream whose generation is still open is not judged" passes analytics "$work/analytics-live.json"
jq '.sessions += [{"name": "live+three", "started": 150, "ended": 160}]' "$work/analytics-ok.json" >"$work/analytics-nostart.json"
expect "a generation Foghorn admitted without stream_start in ClickHouse fails" fails analytics "$work/analytics-nostart.json"
jq '.sessions = null' "$work/analytics-noend.json" >"$work/analytics-chonly.json"
expect "without Foghorn sessions the ClickHouse-only check still fails a missing end" fails analytics "$work/analytics-chonly.json"

# ---- stream runtime ledger ----------------------------------------------------
cat >"$work/runtime-ok.json" <<'JSON'
{"finals": [{"stream": "s1", "started_ms": 1000000, "ended_ms": 1934000, "projected_ms": 1935000},
            {"stream": "s2", "started_ms": 1000000, "ended_ms": 1133400, "projected_ms": 1134000},
            {"stream": "s3", "started_ms": 1000000, "ended_ms": 1100000, "projected_ms": 9000000}],
 "runtime": {"s1": {"seconds": 934, "windows": 5, "keys": 1},
             "s2": {"seconds": 132, "windows": 2, "keys": 1},
             "s3": {"seconds": 0, "windows": 0, "keys": 0}},
 "processed_ms": 5000000, "live": []}
JSON
expect "ended streams whose ledger runtime matches their final sessions pass" passes runtime "$work/runtime-ok.json"
# The staging defect: the live branch keyed the session from Mist's started_at,
# one second off the final row's event-log start, so both sets of rows summed.
jq '.runtime.s1 = {"seconds": 1418, "windows": 5, "keys": 2}' "$work/runtime-ok.json" >"$work/runtime-double.json"
expect "a session counted under two keys fails" fails runtime "$work/runtime-double.json"
expect "  ...naming both keys and both durations" said 's1: .*1418s under 2 session key.*ran 934s'
jq '.runtime.s1.seconds = 600' "$work/runtime-ok.json" >"$work/runtime-short.json"
expect "a ledger missing part of a session fails" fails runtime "$work/runtime-short.json"
jq '.runtime.s2.seconds = 900 | .live = ["s2"]' "$work/runtime-ok.json" >"$work/runtime-live.json"
expect "a stream live again is not judged" passes runtime "$work/runtime-live.json"

# ---- duplicate final rows -------------------------------------------------------
# Scenario 33 reused one playback URL 20 s apart: Mist ended the viewer session
# after 15 s without requests and the second fetch started a new one under the
# same session id on the same node, each with its own USER_END.
cat >"$work/dup-lifecycles.json" <<'JSON'
{"table": "viewer_sessions_final",
 "columns": ["tenant_id", "node_id", "session_id", "source_event_id", "duration_seconds"],
 "rows": [["t1", "edge-node-1", "ccffd1ca", "1f795557", 1],
          ["t1", "edge-node-1", "ccffd1ca", "466e9215", 1],
          ["t1", "edge-node-b", "b53203a8", "20509808", 1],
          ["t1", "edge-node-b", "b53203a8", "9eea83d7", 1]]}
JSON
expect "two lifecycles of one Mist session id are not duplicates" passes duplicates "$work/dup-lifecycles.json"
jq '.rows += [["t1", "edge-node-1", "ccffd1ca", "466e9215", 1]]' "$work/dup-lifecycles.json" >"$work/dup-replay.json"
expect "a lifecycle's final written twice is a duplicate" fails duplicates "$work/dup-replay.json"
expect "  ...counting the one extra row" said 'viewer_sessions_final: 1 duplicate row\(s\) of 5'
expect "  ...naming the duplicated key, identical rows" said 'node_id=edge-node-1, session_id=ccffd1ca, source_event_id=466e9215: 2 rows, identical'
expect "  ...and no key written once" bash -c "! grep -q '1f795557' '$work/out'"
# The 322dbadf97 stack run: one USER_END written by two Periscope ingest
# replicas, each flush stamping its own projection time.
cat >"$work/dup-replicas.json" <<'JSON'
{"table": "viewer_sessions_final",
 "columns": ["tenant_id", "node_id", "session_id", "source_event_id", "projection_version_ms", "ingest_id"],
 "rows": [["t1", "edge-node-1", "ccffd1ca", "466e9215", 1765766192120, "8e0c"],
          ["t1", "edge-node-1", "ccffd1ca", "466e9215", 1765766455031, "8e0c"]]}
JSON
expect "a final written by two replicas fails" fails duplicates "$work/dup-replicas.json"
expect "  ...naming the columns that differ and their values" said 'source_event_id=466e9215: 2 rows, differing in projection_version_ms=\[1765766192120 \| 1765766455031\]$'
jq '.rows = [range(7) as $i | ["t1", "edge-node-1", "s\($i)", "e\($i)", 1, "x"], ["t1", "edge-node-1", "s\($i)", "e\($i)", 2, "x"]]' \
  "$work/dup-replicas.json" >"$work/dup-many.json"
expect "many duplicated keys fail" fails duplicates "$work/dup-many.json"
expect "  ...listing the first five keys" said 'session_id=s4, source_event_id=e4: 2 rows'
expect "  ...and counting the rest" said '\.\.\. and 2 more duplicated key\(s\)'
expect "  ...without listing the sixth" bash -c "! grep -q 'session_id=s5' '$work/out'"
cat >"$work/dup-events.json" <<'JSON'
{"table": "viewer_connection_events", "columns": ["event_id", "session_id"],
 "rows": [["e1", "s1"], ["e2", "s1"], ["e2", "s1"]]}
JSON
expect "other tables keep their event_id record key" fails duplicates "$work/dup-events.json"

# ---- renditions -----------------------------------------------------------------
renditions() { # renditions <file> <source WxH...>: the stack's Livepeer ladder over the given video tracks
  local f=$1
  shift
  printf '%s\n' "$@" | jq -R 'split("x") | {type:"video", codec:"H264", width:(.[0]|tonumber), height:(.[1]|tonumber)}' |
    jq -s '{processes:[{process:"Livepeer", target_profiles:[{height:360},{height:480},{height:720},{height:1080}]},
                       {process:"Thumbs"}],
            tracks:(. + [{type:"video", codec:"JPEG", width:160, height:90}, {type:"audio", codec:"AAC"}])}' >"$f"
}
renditions "$work/r-ok.json" 854x480 642x360
expect "a 480p upload with its 360p rendition passes" passes renditions "$work/r-ok.json"
renditions "$work/r-missing.json" 854x480
expect "a 480p upload that owed a 360p rendition and has none fails" fails renditions "$work/r-missing.json"
expect "  ...naming the owed rendition" said 'owed renditions at 360p below the 480p source'
renditions "$work/r-360.json" 640x360
expect "a 360p upload owes no rendition (no upscale) and passes alone" passes renditions "$work/r-360.json"

# ---- doctor -------------------------------------------------------------------
cat >"$work/doctor.log" <<'LOG'
[OK] ClickHouse          : Local ClickHouse query OK (latency: 819.457ms)
[FAIL] Host crashes        : 1 finding(s) since 24 hours ago: fw-stg-edge-eu: core dumps: MistInBuffer x1
[FAIL] Listeners on fw-stg-edge-eu (edge): 1 listener(s) bind every interface outside the edge's public set: udp [::ffff:0.0.0.0]:8888 (MistInTSSRT)
[WARN] Edge config version : 2/2 edge(s) run config older than this CLI
  infrastructure + services:  [FAIL] 129/134 healthy
LOG
: >"$work/doctor-none.tsv"
expect "doctor FAIL lines fail without an allowlist" fails doctor "$work/doctor.log" "$work/doctor-none.tsv"
expect "  ...and the summary line is not counted as a check" bash -c "[ \"\$(grep -c '^FAIL' '$work/out')\" = 2 ]"
printf '%s\t%s\n' '^Listeners on fw-stg-edge-eu .*:8888 \(MistInTSSRT\)$' 'test reason' >"$work/doctor-one.tsv"
expect "one allowlisted FAIL leaves the other failing" fails doctor "$work/doctor.log" "$work/doctor-one.tsv"
printf '%s\t%s\n' '^Host crashes .*MistInBuffer' 'test reason' >>"$work/doctor-one.tsv"
expect "every FAIL allowlisted passes" passes doctor "$work/doctor.log" "$work/doctor-one.tsv"

# A scenario's own SIGKILL (staging-faults.sh records it) explains that unit's
# failure on that host, and nothing else.
crash_line() { printf '[FAIL] Host crashes        : %s finding(s) since @1000: %s\n' "$1" "$2" >"$work/doctor-kill.log"; }
kills() { printf '%s\n' "$@" >"$work/kills.tsv"; }
killed() { "$@" doctor "$work/doctor-kill.log" "$work/doctor-none.tsv" --kills "$work/kills.tsv" --since 1000; }
foghorn='fw-stg-eu-3: frameworks-foghorn.service: failed 1 time(s) (signal x1)'
kills $'1200\tfw-stg-eu-3\tframeworks-foghorn.service'
crash_line 1 "$foghorn"
expect "a recorded kill explains its unit's one failure" killed passes
crash_line 1 "$foghorn, restarted automatically 1 time(s)"
expect "  ...with the restart systemd did after it" killed passes
crash_line 1 "${foghorn//1 time(s) (signal x1)/2 time(s) (signal x2)}"
expect "a second failure of that unit is not explained" killed fails
crash_line 1 "${foghorn//signal/core-dump}"
expect "a core dump of that unit is not explained" killed fails
crash_line 1 "${foghorn//eu-3/eu-2}"
expect "the same unit on another host is not explained" killed fails
crash_line 2 "$foghorn; fw-stg-eu-3: core dumps: MistInBuffer x1"
expect "another crash beside the kill still fails" killed fails
kills $'900\tfw-stg-eu-3\tframeworks-foghorn.service'
crash_line 1 "$foghorn"
expect "a kill before the window explains nothing" killed fails

# ---- doctor after a Kafka controller restart ----------------------------------
# A planned controller restart that the doctor reports as an unplanned leader
# change.
now=1793628000
printf 'ops@10.0.0.11\tframeworks-kafka-controller.service\t%s\n' "$((now - 900))" >"$work/kafka-restarts.tsv"
cat >"$work/doctor-kafka-red.log" <<'LOG'
[OK] Kafka Broker 1 (eu-west): Broker answers on 10.88.0.11:9092
[FAIL] Kafka KRaft quorum (eu-west): controller 101 on regional-eu-1 lost leadership in 1 unplanned leader change(s) since 1 hour ago, each followed by a new leader
LOG
expect "a quorum FAIL after a controller restart in the window fails" fails kafka-restarts "$work/doctor-kafka-red.log" "$work/kafka-restarts.tsv" --now "$now" --window 3600
expect "  ...naming the restarted controller" said 'after frameworks-kafka-controller.service on ops@10.0.0.11 at '
cat >"$work/doctor-kafka-ok.log" <<'LOG'
[OK] Kafka KRaft quorum (eu-west): leader 102, 3/3 voters, no leadership loss since 1 hour ago
LOG
expect "a passing quorum check after the restart passes" passes kafka-restarts "$work/doctor-kafka-ok.log" "$work/kafka-restarts.tsv" --now "$now" --window 3600
expect "a restart without any quorum check in the doctor log fails" fails kafka-restarts "$work/doctor.log" "$work/kafka-restarts.tsv" --now "$now" --window 3600
expect "a restart before the window leaves the check vacuous" passes kafka-restarts "$work/doctor-kafka-red.log" "$work/kafka-restarts.tsv" --now "$((now + 3600))" --window 3600
expect "  ...and says so" said '^NOTE  no Kafka controller restarted'

# ---- edge listeners -------------------------------------------------------------
# /proc/net rows: wildcard RTMP 1935 and the stack's Helmsman 18007 listening;
# an SRT UDP socket on 8888 bound to every interface (the staging finding); a
# loopback-only Mist HTTP 4242; a WHIP push out's UDP socket in the ephemeral
# range; the WebRTC listener's STUN relay on 0.0.0.0:18463 (staging doctor on
# edge-eu, MistServer before a16851c86). owners maps socket inodes to processes.
cat >"$work/listeners.json" <<'JSON'
{"proc": {
  "tcp": "  sl  local_address rem_address   st\n   0: 00000000:078F 00000000:0000 0A\n   1: 0100007F:1092 00000000:0000 0A\n   2: 00000000:4667 00000000:0000 0A\n   3: 0A000002:078F 0A000003:D431 01\n",
  "udp": "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 00000000:22B8 00000000:0000 07 00000000:00000000 00:00000000 00000000  1001        0 101\n   1: 00000000:A000 00000000:0000 07 00000000:00000000 00:00000000 00000000  1001        0 102\n   2: 00000000:481F 00000000:0000 07 00000000:00000000 00:00000000 00000000  1001        0 103\n",
  "tcp6": "", "udp6": ""},
 "public": {"tcp": [22, 80, 443, 1935], "udp": [443, 8889], "udp_range": [10000, 60999]},
 "owners": {"101": {"comm": "MistOutTSSRT", "whip": false}, "102": {"comm": "MistOutWebRTC", "whip": true},
            "103": {"comm": "MistOutWebRTC", "whip": false}}}
JSON
expect "a wildcard SRT socket on 8888, the wildcard STUN relay and an internal TCP port outside the public set fail" fails listeners "$work/listeners.json"
expect "  ...naming exactly those three and their processes" bash -c "[ \"\$(sort '$work/out' | tr '\n' ' ')\" = 'tcp 18023 udp 18463 MistOutWebRTC udp 8888 MistOutTSSRT ' ]"
# MistServer a16851c86 connects the relay to 224.0.0.224:18203: ESTABLISHED, no listener.
jq '.public.tcp += [18023] | .public.udp += [8888]
  | .proc.udp |= sub("00000000:481F 00000000:0000 07"; "0A000002:481F E00000E0:471B 01")' "$work/listeners.json" >"$work/listeners-ok.json"
expect "the same listeners inside the public set, with the relay connected, pass" passes listeners "$work/listeners-ok.json"
jq '.owners["102"].whip = false' "$work/listeners-ok.json" >"$work/listeners-session.json"
expect "an ephemeral wildcard socket of a MistOutWebRTC that is not a WHIP push out fails" fails listeners "$work/listeners-session.json"
expect "  ...naming it" bash -c "[ \"\$(cat '$work/out')\" = 'udp 40960 MistOutWebRTC' ]"
jq 'del(.owners)' "$work/listeners-ok.json" >"$work/listeners-unowned.json"
expect "an ephemeral wildcard socket whose owner is unknown fails" fails listeners "$work/listeners-unowned.json"
expect "  ...naming it without an owner" bash -c "[ \"\$(cat '$work/out')\" = 'udp 40960' ]"
jq '.public.udp_range = [32768, 39999]' "$work/listeners-ok.json" >"$work/listeners-range.json"
expect "a WHIP push out's wildcard socket outside the ephemeral range fails" fails listeners "$work/listeners-range.json"

# The owner listing reads socket inodes from /proc/<pid>/fd (Linux only).
if [ -d /proc/self/fd ] && [ -r /proc/self/cmdline ]; then
  python3 - "$here" >"$work/owners.out" 2>&1 <<'PY'
import os, socket, subprocess, sys
sys.path.insert(0, sys.argv[1])
import sweep
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("0.0.0.0", 0))
inode = os.stat(f"/proc/self/fd/{s.fileno()}").st_ino
owners = sweep.parse_socket_owners(subprocess.run(["sh", "-c", sweep.SOCKET_OWNERS_SH], capture_output=True, text=True).stdout)
print("ok" if owners.get(str(inode), {}).get("comm") else f"missing inode {inode}")
PY
  expect "the owner listing names the process of a socket this test opens" grep -qx ok "$work/owners.out"
fi

# ---- edge process privileges -----------------------------------------------------
# The edge image before the caddy group left the frameworks account: every
# MistController and output held the caddy group (999) that opens Caddy's admin
# socket, and Helmsman, dumpable, left its environ to its account (1001).
printf 'caddy 999\n1\ts6-svscan\t0\t0\t\n212\tMistController\t1001\t1001\t1001 999\n230\tMistOutHTTP\t1001\t1001\t1001 999\n241\thelmsman\t1001\t1001\t1001 999\n255\tcaddy\t999\t999\t999\n' >"$work/privileges.txt"
expect "Mist processes with the caddy group and a dumpable Helmsman fail" fails privileges "$work/privileges.txt"
expect "  ...naming each of them" bash -c "[ \"\$(grep -c . '$work/out')\" = 3 ] && grep -q 'MistController (pid 212) holds the caddy group 999' '$work/out' && grep -q 'helmsman (pid 241) is dumpable' '$work/out'"
printf 'caddy 999\n1\ts6-svscan\t0\t0\t\n212\tMistController\t1001\t1001\t1001\n230\tMistOutHTTP\t1001\t1001\t1001\n241\thelmsman\t1001\t0\t1001 999\n255\tcaddy\t999\t999\t999\n' >"$work/privileges-ok.txt"
expect "Mist processes without the caddy group and an undumpable Helmsman pass" passes privileges "$work/privileges-ok.txt"

# ---- deleted artifacts' edge files ---------------------------------------------
# Staging 2026-10-21: deleting a VOD removed vod/<hash>.mkv(.dtsh) on the edge
# that cataloged it and left its upload/ relay cache there and the .mkv/.mp4
# relay caches on the other edge.
H=20261021093000a1b2c3d4
cat >"$work/leftovers.json" <<JSON
{"deleted": [{"kind": "vod", "hash": "$H"}, {"kind": "dvr", "hash": "20261021094500d4c3b2a1"}],
 "edges": {
  "edge": ["/data/storage/vod", "/data/storage/vod/${H}0.mkv", "/data/storage/upload/$H.mp4.blocks", "/data/storage/upload/$H.mp4.dtsh"],
  "edge-b": ["/data/storage/vod/$H.mkv.blocks", "/data/storage/vod/$H.mkv.blocks/0000000000.blk", "/data/storage/upload/$H.mp4.dtsh",
             "/data/storage/dvr/stream-a/20261021094500d4c3b2a1x/seg.ts"]}}
JSON
expect "relay caches of a deleted VOD left on both edges fail" fails leftovers "$work/leftovers.json"
expect "  ...naming each edge's paths of that VOD only" bash -c "[ \"\$(cut -d: -f1 '$work/out' | sort | uniq -c | awk '{print \$1}' | tr '\n' ' ')\" = '2 ' ] && grep -q 'edge keeps 2 path' '$work/out' && grep -q 'edge-b keeps 2 path' '$work/out'"
jq '.edges.edge |= map(select(test("upload") | not)) | .edges["edge-b"] |= map(select(test("'"$H"'\\.") | not))' "$work/leftovers.json" >"$work/leftovers-ok.json"
expect "no file of a deleted artifact on any edge passes" passes leftovers "$work/leftovers-ok.json"
cat >"$work/leftovers-dvr.json" <<JSON
{"deleted": [{"kind": "dvr", "hash": "20261021094500d4c3b2a1"}],
 "edges": {"edge": ["/data/storage/dvr/stream-a/20261021094500d4c3b2a1"]}}
JSON
expect "a deleted recording's tree left on an edge fails" fails leftovers "$work/leftovers-dvr.json"

# ---- media and its .dtsh index ----------------------------------------------------
# A chapter finalized again: an edge that missed the previous version's drop
# keeps that version's .mkv (1000 bytes, the artifact is now 2000) and an edge
# whose file was swapped keeps the index written before the swap. A synced VOD
# never got its index into storage. Mist reads media through the relay, so its
# own header-age check never catches either pair.
C=20261221120000c4a97e01
V=20261221120500b7d31f02
cat >"$work/index.json" <<JSON
{"now": 1797900000,
 "artifacts": [
  {"kind": "vod", "hash": "$C", "sizeBytes": 2000, "syncStatus": "synced", "indexStored": true, "changedAt": 1797890000},
  {"kind": "vod", "hash": "$V", "sizeBytes": 500, "syncStatus": "synced", "indexStored": false, "changedAt": 1797890000}],
 "edges": {
  "edge": [{"path": "/data/storage/vod/$C.mkv", "size": 1000, "mtime": 1797880000.0},
           {"path": "/data/storage/vod/$C.mkv.dtsh", "size": 300, "mtime": 1797880010.0}],
  "edge-b": [{"path": "/data/storage/vod/$C.mkv", "size": 2000, "mtime": 1797890000.0},
             {"path": "/data/storage/vod/$C.mkv.dtsh", "size": 300, "mtime": 1797880010.0},
             {"path": "/data/storage/vod/$C.mkv.blocks/meta.json", "size": 90, "mtime": 1797880000.0}]}}
JSON
expect "a previous version's copy, a stale index and a stored media without index fail" fails media-index "$work/index.json"
expect "  ...naming the other version on edge" said "edge holds /data/storage/vod/$C.mkv of 1000 bytes, the artifact is 2000 bytes"
expect "  ...naming the index older than its media on edge-b" said "edge-b keeps /data/storage/vod/$C.mkv.dtsh written 9990s before its media"
expect "  ...naming the VOD stored without its index" said "vod $V: media stored 10000s ago without its .dtsh index"
expect "  ...and nothing about the matching pair or sidecar files" bash -c "[ \"\$(wc -l <'$work/out')\" -le 4 ] && ! grep -q 'meta.json' '$work/out'"
jq '.artifacts[1].indexStored = true
    | .edges.edge = [{"path": "/data/storage/vod/'"$C"'.mkv", "size": 2000, "mtime": 1797890000.0},
                     {"path": "/data/storage/vod/'"$C"'.mkv.dtsh", "size": 300, "mtime": 1797890005.0}]
    | .edges["edge-b"][1].mtime = 1797890005.0' "$work/index.json" >"$work/index-ok.json"
expect "stored indexes and edge copies of the current version with newer indexes pass" passes media-index "$work/index-ok.json"
jq '.edges.edge += [{"path": "/data/storage/upload/'"$C"'.mp4", "size": 7000, "mtime": 1797870000.0}]' "$work/index-ok.json" >"$work/index-upload.json"
expect "the uploaded source a VOD was processed from is not a version of its media" passes media-index "$work/index-upload.json"
jq '.artifacts[1].changedAt = 1797899500' "$work/index.json" | jq '.edges = {}' >"$work/index-settling.json"
expect "an index still within its settle window passes" passes media-index "$work/index-settling.json"
# The cell that played another cell's VOD holds a reference to it: synced, no
# size and no index of its own. The home cell's row alone describes the media.
jq '.artifacts += [.artifacts[] | .reference = true | .indexStored = false | .sizeBytes = 0]' "$work/index-ok.json" >"$work/index-reference.json"
expect "another cell's reference to a VOD whose home stored the index passes" passes media-index "$work/index-reference.json"
jq '.artifacts += [.artifacts[] | .reference = true | .indexStored = false | .sizeBytes = 0]' "$work/index.json" >"$work/index-reference-bad.json"
expect "a reference does not hide its home's missing index or an edge's other version" fails media-index "$work/index-reference-bad.json"
expect "  ...naming the other version on edge" said "edge holds /data/storage/vod/$C.mkv of 1000 bytes, the artifact is 2000 bytes"
expect "  ...naming the VOD stored without its index once" bash -c "[ \"\$(grep -c 'without its .dtsh index' '$work/out')\" = 1 ]"

# ---- reclaimed DVR segments ---------------------------------------------------------
# Production 2026-12-05: a recording's one chapter finalized with the segments
# uploaded by then (media 15:02:29-16:51:08); reclaim then deleted all 2,035
# segments, including the 959 after 16:51 no artifact held.
D=20261205160229a0d52785d53cb70f
cat >"$work/reclaimed.json" <<JSON
{"segments": [
 {"dvr": "$D", "name": "1076.ts", "sequence": 1075, "startMs": 1764950462000, "endMs": 1764950468649,
  "ownerState": "reclaimed", "mediaStartMs": 1764943349995, "mediaEndMs": 1764950468649, "sourceMaxSequence": 1075},
 {"dvr": "$D", "name": "1077.ts", "sequence": 1076, "startMs": 1764950468649, "endMs": 1764950475000,
  "ownerState": "reclaimed", "mediaStartMs": 1764943349995, "mediaEndMs": 1764950468649, "sourceMaxSequence": 1075}]}
JSON
expect "a reclaimed segment after its chapter's media fails" fails reclaimed "$work/reclaimed.json"
expect "  ...naming that segment only" bash -c "grep -q 'segment 1077.ts' '$work/out' && ! grep -q 'segment 1076.ts' '$work/out'"
jq '.segments[1] |= (.startMs = 1764946000000 | .endMs = 1764946006000)' "$work/reclaimed.json" >"$work/reclaimed-gap.json"
expect "a reclaimed segment recorded after the dispatch fails" fails reclaimed "$work/reclaimed-gap.json"
expect "  ...naming its sequence" said 'sequence 1076 > 1075'
jq '.segments |= [.[0]]' "$work/reclaimed.json" >"$work/reclaimed-ok.json"
expect "reclaimed segments inside their chapter artifact pass" passes reclaimed "$work/reclaimed-ok.json"
jq '.segments[0].ownerState = ""' "$work/reclaimed-ok.json" >"$work/reclaimed-missing.json"
expect "a reclaimed segment of a retained DVR still requires its owning chapter" fails reclaimed "$work/reclaimed-missing.json"
expect "  ...naming the missing chapter" said 'owning chapter is missing'
# Production 2026-12-22: DVR 20261210153911076e9fc4489e7ff9 had all 77 rows
# reclaimed while 73 of their objects were still in S3 and edge-us-1 held the
# files: rows presumed lost (upload_unfinished) were reclaimed without a local
# delete, and their uploads arrived afterwards.
jq '.segments[0].sourceMaxSequence = null' "$work/reclaimed-ok.json" >"$work/reclaimed-legacy.json"
expect "a reclaimed segment of a chapter without dispatch provenance fails" fails reclaimed "$work/reclaimed-legacy.json"
expect "  ...naming the missing provenance" said 'records no dispatch provenance'
jq '.segments[0].omittedSequences = [1075]' "$work/reclaimed-ok.json" >"$work/reclaimed-omitted.json"
expect "a reclaimed segment the dispatch left out fails" fails reclaimed "$work/reclaimed-omitted.json"
expect "  ...naming the left-out sequence" said 'dispatch left it out \(sequence 1075\)'
jq '.segments[0].dropReason = "upload_unfinished"' "$work/reclaimed-ok.json" >"$work/reclaimed-presumed.json"
expect "a reclaimed segment whose node never deleted it fails" fails reclaimed "$work/reclaimed-presumed.json"
expect "  ...naming the presumed loss" said 'never acknowledged a local delete \(drop reason upload_unfinished\)'
jq '.segments[0].objectListed = true' "$work/reclaimed-ok.json" >"$work/reclaimed-object.json"
expect "a reclaimed segment whose S3 object is listed fails" fails reclaimed "$work/reclaimed-object.json"
expect "  ...naming the object" said 'S3 recovery object still exists'
jq '.segments[0] += {"dropReason": "chapter_reclaim", "objectListed": false, "omittedSequences": [3]}' "$work/reclaimed-ok.json" >"$work/reclaimed-deleted.json"
expect "a reclaimed segment deleted on its node and in S3 that the artifact holds passes" passes reclaimed "$work/reclaimed-deleted.json"

# ---- recording status agrees with its media -----------------------------------
# rec <status> <error> <segments json> <chapters json> [awaited json]: one ended
# recording, ended 10 minutes before nowMs.
NOW=1766300000000
rec() {
  jq -n --arg s "$1" --arg e "$2" --argjson g "$3" --argjson c "$4" --argjson a "${5:-[]}" --argjson now "$NOW" \
    '{nowMs: $now, recordings: [{dvr: "20261221dvrstatusfixture000001", status: $s, error: $e, endedMs: ($now - 600000),
      segments: $g, chapters: $c, awaited: $a}]}'
}
ch() { # ch <state> <playback status> <stored> [reason]
  jq -nc --arg s "$1" --arg p "$2" --argjson n "$3" --arg r "${4:-}" \
    '{chapterId: "c0ffee0000000001", state: $s, reason: $r, startMs: 1766299000000, endMs: 1766299400000, playback: $p, stored: $n}'
}
recording() { rec "$@" >"$work/recording.json"; sweep recordings "$work/recording.json"; }
rec_passes() { recording "$@"; }
rec_fails() { ! recording "$@"; }

# Production 2026-12-21: a recording failed with no playable segments while its
# segments were pending; they then uploaded, its chapter finalized, froze and was
# reclaimed, and the settled repair skipped it because no segment was 'uploaded'.
expect "a failed recording whose segments were reclaimed into a ready chapter fails" \
  rec_fails failed "no playable segments" '{"reclaimed":3}' "[$(ch reclaimed ready 0)]"
expect "  ...naming its stored media" said 'is failed \(no playable segments\) but holds stored media: 3 reclaimed, 1 chapter'
expect "a failed recording with only a ready chapter fails" \
  rec_fails failed "no playable segments" '{}' "[$(ch frozen ready 0)]"
expect "a failed recording with an uploaded segment fails" \
  rec_fails failed "no playable segments" '{"uploaded":1,"lost_local":4}' '[]'
expect "a failed recording without segments, its chapter failed for that, passes" \
  rec_passes failed "no playable segments" '{}' "[$(ch failed_source_missing '' 0 'no segments in range')]"
expect "  ...reporting the failed chapter's reason" said 'NOTE .*failed_source_missing: no segments in range'
expect "a failed recording whose segments were all lost passes" \
  rec_passes failed "no playable segments" '{"lost_local":5}' '[]'

expect "a completed recording of uploaded and reclaimed segments passes" \
  rec_passes completed "" '{"uploaded":2,"reclaimed":8}' "[$(ch reclaimed ready 0),$(ch frozen ready 2)]"
expect "a completed recording whose segments were all reclaimed passes" \
  rec_passes completed "" '{"reclaimed":10}' "[$(ch reclaimed ready 0)]"
expect "a completed recording with a lost segment fails" \
  rec_fails completed "" '{"uploaded":9,"lost_local":1}' "[$(ch frozen ready 9)]"
expect "  ...naming the missing segment" said 'is completed but misses segments: 1 lost_local'
expect "a completed recording with a pending segment fails" \
  rec_fails completed "" '{"uploaded":9,"pending":1}' "[$(ch frozen ready 9)]"
expect "a completed recording with a chapter still finalizing fails" \
  rec_fails completed "" '{"uploaded":9}' "[$(ch finalizing finalizing 9)]"
expect "  ...naming the chapter state" said 'is still finalizing'
expect "a completed recording with a failed chapter fails" \
  rec_fails completed "" '{"uploaded":9}' "[$(ch failed_permanent failed 9 'remux verification failed')]"
expect "  ...naming the reason" said 'failed_permanent in a completed recording: remux verification failed'
expect "a completed recording without stored media fails" \
  rec_fails completed "" '{"lost_local":3}' '[]'
expect "  ...naming its ledger" said 'is completed but holds no stored media \(3 lost_local\)'

expect "a partial recording with a lost segment and a failed empty chapter passes" \
  rec_passes completed_partial "" '{"uploaded":6,"lost_local":3}' \
  "[$(ch frozen ready 6),$(ch failed_source_missing '' 0 'segments missing from local and S3')]"
expect "a partial recording that misses no segment fails" \
  rec_fails completed_partial "" '{"uploaded":6,"reclaimed":3}' "[$(ch frozen ready 6)]"
expect "  ...naming its ledger" said 'is completed_partial but misses no segment \(3 reclaimed, 6 uploaded\)'
expect "a partial recording left so for an interrupted writer handoff passes" \
  rec_passes completed_partial recording_source_handoff_interrupted '{"uploaded":6}' "[$(ch frozen ready 6)]"
expect "a failed chapter that owns segments in S3 fails" \
  rec_fails completed_partial "" '{"uploaded":6,"lost_local":1}' "[$(ch failed_source_missing '' 4 'segment 7 missing')]"
expect "  ...naming them" said 'owns 4 segment\(s\) in S3: segment 7 missing'
expect "a failed chapter without a reason fails" \
  rec_fails completed_partial "" '{"uploaded":6,"lost_local":1}' "[$(ch failed_source_missing '' 0)]"
expect "  ...saying so" said 'records no failure reason'

aw() { # aw <status> <drop reason> <connected>
  jq -nc --arg s "$1" --arg d "$2" --argjson c "$3" '[{status: $s, dropReason: $d, node: "edge-node-1", connected: $c, count: 2}]'
}
expect "a pending segment on a connected node 10 minutes after the end fails" \
  rec_fails completed_partial "" '{"uploaded":6,"pending":2}' "[$(ch frozen ready 6)]" "$(aw pending '' true)"
expect "  ...naming the node" said '2 pending segment\(s\) on connected node edge-node-1 still unstored 600s'
expect "a presumed-lost segment on a connected node fails" \
  rec_fails completed_partial "" '{"uploaded":6,"lost_local":2}' "[$(ch frozen ready 6)]" "$(aw lost_local upload_unfinished true)"
expect "a pending segment on a disconnected node passes" \
  rec_passes completed_partial "" '{"uploaded":6,"pending":2}' "[$(ch frozen ready 6)]" "$(aw pending '' false)"
expect "a segment the node proved lost passes" \
  rec_passes completed_partial "" '{"uploaded":6,"lost_local":2}' "[$(ch frozen ready 6)]" "$(aw lost_local disk_pressure true)"
recent() {
  rec completed_partial "" '{"uploaded":6,"pending":2}' "[$(ch frozen ready 6)]" "$(aw pending '' true)" |
    jq '.recordings[0].endedMs = (.nowMs - 60000)' >"$work/recording.json"
  sweep recordings "$work/recording.json"
}
expect "a pending segment a minute after the end passes" recent

# ---- retention against the customer's choice -----------------------------------------
# kept <choice days|null> <recording kept days|null> <chapter kept days|null> [jq edit]:
# a recording that ended at 1766300000 with one chapter.
kept() {
  jq -n --argjson days "$1" --argjson rec "$2" --argjson chapter "$3" 'def at: if . == null then null else 1766300000 + . * 86400 end;
    {recordings: [{dvr: "20261228retentionfixture0000001", endedS: 1766300000, unresolved: false, choiceDays: $days, override: false,
      overrideUntilS: null, media: [{hash: "20261228retentionfixture0000001", untilS: ($rec|at)}, {hash: "c0ffee0000000001", untilS: ($chapter|at)}]}]}' |
    jq "${4:-.}" >"$work/kept.json"
  sweep retention "$work/kept.json"
}
kept_short() { ! kept "$@"; }
expect "a recording kept forever as chosen passes" kept 0 null null
expect "a keep-forever recording with the 30-day substitute fails" kept_short 0 30 30
expect "  ...naming the choice" said '^dvr 20261228retentionfixture0000001: it is kept until .*, but the customer chose forever'
expect "a chapter that would go before its keep-forever recording fails" kept_short 0 null 30
expect "  ...naming the chapter" said 'its chapter c0ffee000000 is kept until'
expect "a recording kept its chosen days passes" kept 14 14 14
expect "a recording kept shorter than its chosen days fails" kept_short 90 30 30
expect "a recording kept longer than chosen passes" kept 14 30 null
expect "a recording whose choice was never settled fails" kept_short null 30 30 '.recordings[0].unresolved = true'
expect "a recording without a recorded choice is not judged" kept null 30 30
expect "a retention set on the recording itself comes before the choice" kept 0 7 7 \
  '.recordings[0] |= (.override = true | .overrideUntilS = 1766300000 + 7 * 86400)'
expect "keep forever set on the recording itself is held to" kept_short 14 14 14 '.recordings[0].override = true'

reclaim_scope() {
  python3 - "$here" <<'PY'
import sys
sys.path.insert(0, sys.argv[1])
import sweep

class Src:
    tenant = "7a1f40f0-cb02-4a03-97e5-f5de1d641383"
    def pg(self, db, sql):
        assert self.tenant in sql and "s.status = 'reclaimed'" in sql
        # A concurrent delete removes the chapter rows but leaves the segment history.
        where = sql.split("WHERE s.status", 1)[1]
        assert "a.status <> 'deleted'" in where, "deleted DVRs still require their removed chapters"
        return []

sweep.dvr_reclaim_checks(sweep.Report([], []), Src(), ["foghorn"], 100)
PY
}
expect "the reclaim sweep excludes explicitly deleted parent DVRs" reclaim_scope

# ---- uncollected thumbnail attempts ---------------------------------------------------
thumbnail_leftovers() { # <rows as python> <failures> <blocked>
  python3 - "$here" "$@" >"$work/out" 2>&1 <<'PY'
import sys
sys.path.insert(0, sys.argv[1])
import sweep

class Src:
    def pg(self, db, sql):
        assert "status = 'published' AND superseded_at IS NOT NULL" in sql and "status = 'failed'" in sql
        return eval(sys.argv[2])

report = sweep.Report([], [])
sweep.thumbnail_leftover_checks(report, Src(), ["foghorn", "foghorn_b"])
sys.exit((report.fail, report.blocked) != (int(sys.argv[3]), int(sys.argv[4])))
PY
}
expect "displaced versions and failed attempts past their window fail in the cell that keeps them" \
  thumbnail_leftovers '[["displaced version", "4000", "86400"], ["failed attempt", "12", "900"]] if db == "foghorn_b" else []' 2 0
expect "  ...with their number and lateness" said 'foghorn_b.*4000 displaced version\(s\) not collected, the oldest due 86400s ago'
expect "cells without leftovers pass" thumbnail_leftovers '[]' 0 0
expect "an unreadable cell blocks" thumbnail_leftovers 'None' 0 2

# ---- trigger tenant conflicts ---------------------------------------------------------
# Helmsman named its node tenant on transcode billing events, so Foghorn dropped
# every non-seed tenant's Livepeer and AV segment usage (slot 7, 714 drops).
cat >"$work/foghorn-drops.log" <<'LOG'
{"level":"warning","msg":"Dropping process_billing trigger: asserted tenant conflicts with resolved stream owner","asserted_tenant":"5eed517e-0000-0000-0000-000000000001"}
{"level":"warning","msg":"Dropping process_billing trigger: asserted tenant conflicts with resolved stream owner","asserted_tenant":"5eed517e-0000-0000-0000-000000000001"}
{"level":"warning","msg":"Dropping DVR lifecycle trigger: asserted tenant conflicts with resolved resource owner"}
LOG
expect "Foghorn dropping triggers on a tenant conflict fails" fails trigger-drops "$work/foghorn-drops.log"
expect "  ...counting the process_billing drops" said 'dropped 2 process_billing trigger event'
expect "  ...and the DVR lifecycle drop" said 'dropped 1 DVR lifecycle trigger event'
printf '%s\n' '{"level":"info","msg":"Process billing recorded"}' >"$work/foghorn-quiet.log"
expect "a Foghorn log without tenant-conflict drops passes" passes trigger-drops "$work/foghorn-quiet.log"

# ---- lifecycle alerts ---------------------------------------------------------------
# lifecycle <file> <first purser> <first commodore> <last purser> <last commodore>:
# a two-replica scrape pair, each argument a file of exposition lines.
lifecycle() {
  jq -n --rawfile fp "$2" --rawfile fc "$3" --rawfile lp "$4" --rawfile lc "$5" '{first:[$fp,$fc], last:[$lp,$lc]}' >"$1"
}
cat >"$work/purser-quiet.prom" <<'PROM'
# HELP purser_tier_downgrades_held_items Confirmed downgrades held past their effective time
# TYPE purser_tier_downgrades_held_items gauge
purser_tier_downgrades_held_items 0
purser_free_fallback_repeatedly_failed_items{stage="move"} 0
purser_free_fallback_repeatedly_failed_items{stage="notice"} 0
purser_free_fallback_read_failures_total 3
purser_operator_grant_expiry_repeatedly_failed_items 0
purser_operator_grant_notice_repeatedly_failed_items 0
purser_operator_grant_notice_read_failures_total 0
purser_tier_downgrades_held_read_failures_total 0
purser_provider_webhook_inbox_repeatedly_failed_items 0
PROM
cat >"$work/commodore-quiet.prom" <<'PROM'
commodore_tenant_account_closure_repeatedly_failed_items 0
commodore_tenant_account_closure_read_failures_total 0
commodore_tenant_erasures_stalled_items 0
commodore_tenant_erasure_read_failures_total 0
commodore_tenant_suspension_sync_repeatedly_failed_items 0
commodore_tenant_suspension_sync_read_failures_total 0
PROM
lifecycle "$work/lifecycle-quiet.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-quiet.prom" "$work/commodore-quiet.prom"
expect "a quiet Purser and Commodore pass, earlier read failures included" passes lifecycle "$work/lifecycle-quiet.json"
# Scenario 49 leaves a confirmed downgrade the provider already charges unflipped.
sed 's/^purser_tier_downgrades_held_items 0/purser_tier_downgrades_held_items 1/' "$work/purser-quiet.prom" >"$work/purser-held.prom"
lifecycle "$work/lifecycle-held.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-held.prom" "$work/commodore-quiet.prom"
expect "a held downgrade fails" fails lifecycle "$work/lifecycle-held.json"
expect "  ...naming the alert" said '^PurserTierDowngradeHeld: purser_tier_downgrades_held_items = 1'
sed 's/stage="notice"} 0/stage="notice"} 2/' "$work/purser-quiet.prom" >"$work/purser-notice.prom"
lifecycle "$work/lifecycle-notice.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-notice.prom" "$work/commodore-quiet.prom"
expect "a failing move-to-Free notice fails by stage" fails lifecycle "$work/lifecycle-notice.json"
expect "  ...naming the stage" said 'PurserFreeFallbackStuck: purser_free_fallback_repeatedly_failed_items\{stage=notice\} = 2'
sed 's/^purser_operator_grant_notice_repeatedly_failed_items 0/purser_operator_grant_notice_repeatedly_failed_items 1/' "$work/purser-quiet.prom" >"$work/purser-grant-notice.prom"
lifecycle "$work/lifecycle-grant-notice.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-grant-notice.prom" "$work/commodore-quiet.prom"
expect "a repeatedly failing grant notice fails" fails lifecycle "$work/lifecycle-grant-notice.json"
expect "  ...naming the alert" said '^PurserOperatorGrantNoticeStuck: purser_operator_grant_notice_repeatedly_failed_items = 1'
sed 's/^purser_tier_downgrades_held_read_failures_total 0/purser_tier_downgrades_held_read_failures_total 3/' "$work/purser-quiet.prom" >"$work/purser-held-reads.prom"
lifecycle "$work/lifecycle-held-reads.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-held-reads.prom" "$work/commodore-quiet.prom"
expect "held downgrade reads failing during the run fail" fails lifecycle "$work/lifecycle-held-reads.json"
expect "  ...naming the counter" said 'PurserTierDowngradeHeld: purser_tier_downgrades_held_read_failures_total rose by 3'
printf '%s\n' 'commodore_account_ingest_stop_oldest_pending_seconds{cell="eu"} 120' \
  'commodore_account_ingest_stop_oldest_pending_seconds{cell="us"} 900' >>"$work/commodore-stops.prom"
cat "$work/commodore-quiet.prom" >>"$work/commodore-stops.prom"
lifecycle "$work/lifecycle-stops.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-quiet.prom" "$work/commodore-stops.prom"
expect "a session stop over 300s on one cell fails for that cell only" fails lifecycle "$work/lifecycle-stops.json"
expect "  ...naming the cell" said 'cell=us\} = 900' && expect "  ...and not the cell under the threshold" bash -c "! grep -q 'cell=eu' '$work/out'"
sed 's/read_failures_total 0/read_failures_total 4/' "$work/commodore-quiet.prom" >"$work/commodore-reads.prom"
lifecycle "$work/lifecycle-reads.json" "$work/purser-quiet.prom" "$work/commodore-quiet.prom" "$work/purser-quiet.prom" "$work/commodore-reads.prom"
expect "closure queue reads failing during the run fail" fails lifecycle "$work/lifecycle-reads.json"
expect "  ...naming the counter" said 'CommodoreTenantAccountClosureStuck: commodore_tenant_account_closure_read_failures_total rose by 4'
expect "the lifecycle alert table matches the alert rules" passes lifecycle-rules "$here/../../pkg/grafana/rules/frameworks.yml"
sed 's/max(purser_tier_downgrades_held_items) > 0/max(purser_tier_downgrades_held_items) > 1/' "$here/../../pkg/grafana/rules/frameworks.yml" >"$work/rules-drift.yml"
expect "a rule whose threshold moved is reported as drift" fails lifecycle-rules "$work/rules-drift.yml"

# ---- allowlist narrowness (Report) ------------------------------------------------
narrow() {
  python3 - "$here" <<'PY'
import io, sys, contextlib
sys.path.insert(0, sys.argv[1])
import sweep
allow = [("03-livepeer-vod", "artifacts", "vod abc", "^status failed", "missing source")]
r = sweep.Report(allow, [("03-livepeer-vod", 100, 200), ("04-recording", 200, 300)])
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    ok1 = r.check("artifacts", "vod abc", ["status failed (source unavailable)"], at=150)
    ok2 = r.check("artifacts", "vod abd", ["status failed"], at=250)
    ok3 = r.check("api", "vod abc", ["node(id) -> null"], at=150)
    ok4 = r.check("artifacts", "vod abc", ["first cue starts at 12.0s"], at=150)
out = buf.getvalue()
assert ok1 and not ok2 and not ok3 and not ok4, out
assert "(04-recording)" in out and "allowlisted by 03-livepeer-vod: missing source" in out, out
assert r.scenario_of(350) == "after 04-recording" and r.scenario_of(50) == "bring-up"
PY
}
expect "an allowlist entry explains only its invariant, entity and detail; failures name the scenario" narrow

# ---- attribution by owner (owners.py) -------------------------------------------
# Scenarios running side by side share time windows: a finding names the
# scenario whose ledger owns one of its ids, never merely the window it fell in.
owner_attribution() {
  python3 - "$here" "$work/owner-ledger.jsonl" <<'PY'
import io, json, sys, contextlib
sys.path.insert(0, sys.argv[1])
import owners, sweep
ledger = sys.argv[2]
with open(ledger, "w") as f:
    for e in [
        {"t": 100, "scenario": "05-clip", "kind": "created", "id": "Stream:a", "stream_uuid": "uuid-a"},
        {"t": 150, "scenario": "24-clip-burst", "kind": "owned", "type": "clipHash", "id": "clipb"},
        {"t": 150, "scenario": "24-clip-burst", "kind": "owned", "type": "internal", "id": "internalb"},
        {"t": 160, "scenario": "_", "kind": "owned", "type": "clipHash", "id": "helper"},
        {"t": 50, "scenario": "11-republish", "kind": "owned", "type": "clipHash", "id": "earlier-run"},
    ]:
        f.write(json.dumps(e) + "\n")
own = owners.load([ledger], 100)
assert own == {"Stream:a": "05-clip", "uuid-a": "05-clip", "clipb": "24-clip-burst", "internalb": "24-clip-burst"}, own
r = sweep.Report([], [("05-clip", 100, 300), ("24-clip-burst", 140, 260)], own)
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    r.check("artifacts", "clip clipb", ["status failed"], at=200, ids=("clipb", None, "uuid-x"))
    r.check("analytics", "live+internalb", ["no stream_end"], at=120, ids=("live+internalb", "internalb"))
    r.check("artifacts", "clip unowned", ["status failed"], at=200, ids=("unowned",))
    r.check("artifacts", "clip early", ["status failed"], at=120, ids=())
out = buf.getvalue()
assert "clip clipb (24-clip-burst)" in out, out
assert "live+internalb (24-clip-burst)" in out, out
assert "clip unowned (unknown, concurrent: 05-clip, 24-clip-burst)" in out, out
assert "clip early (05-clip)" in out, out
PY
}
expect "a finding names the scenario owning its id, and every concurrent scenario when no id is owned" owner_attribution
owner_ids_cli() {
  [ "$(python3 "$here/owners.py" ids 24-clip-burst 100 "$work/owner-ledger.jsonl" | tr '\n' ' ')" = 'clipb internalb ' ] &&
    python3 "$here/owners.py" map 100 "$work/owner-ledger.jsonl" | grep -qx $'uuid-a\t05-clip'
}
expect "owners.py lists one scenario's ids and the whole map" owner_ids_cli
shared_id_is_nobodys() {
  python3 - "$here" <<'PY'
import json, sys, tempfile
sys.path.insert(0, sys.argv[1])
import owners
with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False) as f:
    for s in ("05-clip", "24-clip-burst"):
        f.write(json.dumps({"t": 1, "scenario": s, "kind": "owned", "type": "streamId", "id": "shared"}) + "\n")
assert owners.load([f.name], 0) == {}, owners.load([f.name], 0)
PY
}
expect "an id two scenarios name is attributed to neither" shared_id_is_nobodys
# A tenant other runs use at the same time (staging's QA customer, shared by
# the scheduler's workers): STACK_SWEEP_SCOPE=ledger judges only the artifacts
# its own ledger names, by hash, playback id or stream.
ledger_scope() {
  python3 - "$here" "$work/owner-ledger.jsonl" <<'PY'
import sys
sys.path.insert(0, sys.argv[1])
import sweep
ids = sweep.ledger_ids(sys.argv[2], 100)
assert {"clipb", "uuid-a", "Stream:a", "helper", "internalb"} <= ids and "earlier-run" not in ids, ids
arts = [{"hash": "clipb"}, {"hash": "x", "streamId": "uuid-a"}, {"hash": "other-worker", "streamId": "uuid-z", "playbackId": "pz"}]
assert [a["hash"] for a in sweep.ledger_scoped(arts, ids)] == ["clipb", "x"]
PY
}
expect "a ledger-scoped sweep judges only the artifacts its ledger names" ledger_scope

parallel_sweep_scope() {
  python3 - "$here" <<'PY'
import contextlib, io, itertools, json, os, sys, tempfile
from types import SimpleNamespace
sys.path.insert(0, sys.argv[1])
import sweep

class SharedTenant:
    tenant = "7a1f40f0-cb02-4a03-97e5-f5de1d641383"
    def __init__(self, env):
        pass
    def ch(self, sql):
        if "stream_event_log" in sql:
            return [["other-id", "other", "stream_start", "101"]]
        if "stream_sessions_final" in sql:
            return [["other-id", "101000", "102000"]]
        return []
    def pg(self, db, sql):
        if "string_agg" in sql:
            assert self.tenant in sql
            return [["badrec", "failed", "100000", "101", "live+other", "", "reclaimed=3", "no playable segments"]]
        if "node_lifecycle" in sql or "playback_artifact_hash" in sql:
            return []
        if "FROM foghorn.dvr_segments" in sql:
            return [["reclaim", "part.ts", "1", "100", "110", "", "", "", "", "101", "live+other", "", "", "", "", ""]]
        if "stop_pending" in sql:
            return [["owed", "deleted", "101", "", "stream-id"]]
        if "status = 'deleted'" in sql:
            assert self.tenant in sql
            return [["clip", "left", "101", "", ""]]
        return []
    def edge_listing(self, *args):
        return ["/data/storage/left.mkv"]
    def edge_files(self, *args):
        return []
    def gql(self, query, variables):
        return {"data": {"streamsConnection": {"nodes": []}, "storageArtifactsConnection": {"nodes": []}}}

class Pending(SharedTenant):
    def gql(self, query, variables):
        return {"data": {"storageArtifactsConnection": {"nodes": [
            {"hash":"other", "status":"recording", "createdAt":"2026-01-01T00:00:00Z"}]}}}

assert sweep.list_artifacts(Pending({}), 100, {"mine"}) == ([], None)
assert sweep.collect_analytics(SharedTenant({}), 100, [], set()) == {"events":[], "finals":[], "sessions":None}
sweep.Sources = SharedTenant
sweep.time.time = itertools.count(100, 600).__next__
os.environ.update(STACK_TARGET="staging", STACK_SWEEP_SCOPE="ledger", FOGHORN_B_DB="")
with tempfile.NamedTemporaryFile(mode="w") as ledger:
    args = SimpleNamespace(ledger=ledger.name, since=100, allow=[], windows=None, wait=0)
    def run():
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            rc = sweep.run(args)
        return rc, buf.getvalue()
    def own(value):
        print(json.dumps({"t":101, "kind":"owned", "scenario":"47-tenant-streaming", "id":value}), file=ledger, flush=True)
    assert run()[0] == 2, "a missing scenario ledger must not pass"
    own("mine")
    print(json.dumps({"t":101, "kind":"created", "id":"mine", "stream_uuid":"my-id"}), file=ledger, flush=True)
    rc, out = run()
    assert rc == 0, out
    for mode in ("", "ledger"):
        if mode == "ledger":
            own("other")
            own("stream-id")
            own("left")
        os.environ["STACK_SWEEP_SCOPE"] = mode
        rc, out = run()
        assert rc == 1 and all(k in out for k in ("clip left", "dvr reclaim", "dvr owed", "dvr badrec")), out
PY
}
expect "parallel sweeps isolate deletion, reclaim, stop and recording status checks while the final sweep covers all four" parallel_sweep_scope

# The runner's state directory outlives a run (STACK_REUSE=1). Scenario 86
# allowlists the edge's OOM kill it causes; a later run that does not cause one
# must still fail a real edge OOM.
allow_scope() { # allow_scope <seconds the sweep's run began after the entry> <want: allowed|fails>
  python3 - "$here" "$work/allow-state/sweep-allow.tsv" "$1" "$2" <<'PY'
import io, sys, contextlib
sys.path.insert(0, sys.argv[1])
import sweep
path, offset, want = sys.argv[2], int(sys.argv[3]), sys.argv[4]
written = max(int(line.rstrip("\n").split("\t")[-1]) for line in open(path))
r = sweep.Report(sweep.load_allow([path], written + offset), [])
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    ok = r.check("host", "container edge", ["OOM-killed"], scenario="run")
assert ok == (want == "allowed"), buf.getvalue()
PY
}
rm -rf "$work/allow-state"
(
  STACK_STATE_DIR="$work/allow-state" STACK_ENDPOINTS_FILE=/dev/null
  # shellcheck source=scripts/stack/lib.sh
  . "$here/lib.sh"
  STACK_SCENARIO=86-processing-kernel-oom
  sweep_allow host 'container edge' '^OOM-killed$' 'owned native processor kernel kill'
)
expect "an allowlist entry of this run explains the edge OOM it caused" allow_scope 0 allowed
expect "an allowlist entry of an earlier run on a reused slot does not explain a new edge OOM" allow_scope 1 fails
printf '86-processing-kernel-oom\thost\tcontainer edge\t^OOM-killed$\tunstamped\n' >"$work/allow-state/sweep-allow.tsv"
printf '86-processing-kernel-oom\thost\tcontainer edge\t^OOM-killed$\tstamped\t%s\n' "$(date +%s)" >>"$work/allow-state/sweep-allow.tsv"
unstamped_ignored() {
  python3 - "$here" "$work/allow-state/sweep-allow.tsv" <<'PY'
import sys
sys.path.insert(0, sys.argv[1])
import sweep
got = sweep.load_allow([sys.argv[2]], 0)
assert [e[4] for e in got] == ["stamped"], got
PY
}
expect "an allowlist entry without its write time is never honoured" unstamped_ignored

# Docker keeps OOMKilled set until the container restarts, so on a reused slot
# an earlier run's kill shows again; only an unchanged oom_kill count proves it stale.
oom_flag() { # oom_flag <baseline line> <oom_kill count now or -> <want: stale|new>
  printf '%s\n' "$1" >"$work/baseline.txt"
  python3 - "$here" "$work/baseline.txt" "$2" "$3" <<'PY'
import sys
sys.path.insert(0, sys.argv[1])
import sweep
before = sweep.load_host_baseline(sys.argv[2]).get("edge", sweep.HostBaseline())
now = None if sys.argv[3] == "-" else int(sys.argv[3])
assert sweep.stale_oom_flag(before, now) == (sys.argv[4] == "stale"), (vars(before), now)
PY
}
expect "a flag set before the run with an unchanged oom_kill count is stale" oom_flag 'edge 0 true 3' 3 stale
expect "a flag set before the run with a higher oom_kill count is a new kill" oom_flag 'edge 0 true 3' 4 new
expect "a flag not set before the run is a new kill" oom_flag 'edge 0 false -' 3 new
expect "a flag whose count was unread before the run is a new kill" oom_flag 'edge 0 true -' 3 new
expect "a flag whose count is unread now is a new kill" oom_flag 'edge 0 true 3' - new
expect "a baseline without OOM fields (restarts only) treats the flag as a new kill" oom_flag 'edge 2' 0 new

# ---- dvr stop obligations -------------------------------------------------------
# Staging's shape: a recording deleted while starting kept stop_pending for hours
# because every "no writer" answer from its edge was refused.
stop_obligations() { # stop_obligations <rows-json>
  python3 - "$here" "$1" <<'PY'
import io, json, sys, contextlib
sys.path.insert(0, sys.argv[1])
import sweep
rows = json.loads(sys.argv[2])
class Src:
    tenant = "7a1f40f0-cb02-4a03-97e5-f5de1d641383"
    sql = []
    def pg(self, db, q):
        self.sql.append(q)
        return [list(r) for r in rows]
src = Src()
r = sweep.Report([], [("04-recording", 100, 200)])
buf = io.StringIO()
with contextlib.redirect_stdout(buf):
    sweep.dvr_stop_obligation_checks(r, src, ["foghorn"], 100, 0, poll=0)
out = buf.getvalue()
assert all("stop_pending" in q and src.tenant in q for q in src.sql), src.sql
if rows:
    assert r.fail == 1 and "dvr 20261127015307ed20ef08c1a7ee59" in out and "status deleted" in out and "(04-recording)" in out, out
else:
    assert r.fail == 0, out
PY
}
expect "a recording still owed a stop at the deadline fails, naming it and its scenario" \
  stop_obligations '[["20261127015307ed20ef08c1a7ee59", "deleted", "150", "live+0b5c1e", ""]]'
expect "no owed stop passes" stop_obligations '[]'

# ---- API reads under the rate limit -----------------------------------------
# api <responses JSON> <expected calls> <python assertion over r, said, slept> [query]:
# runs Sources.gql against a server that answers with each [status, headers,
# body] in turn, the last one repeatedly. Waits are recorded, not slept.
api() {
  python3 - "$here" "$@" <<'PY'
import http.server, json, sys, threading
sys.path.insert(0, sys.argv[1])
import sweep
answers, want_calls, assertion = json.loads(sys.argv[2]), int(sys.argv[3]), sys.argv[4]
query = sys.argv[5] if len(sys.argv) > 5 else "query($id:ID!){node(id:$id){id}}"
calls = []


class Bridge(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        status, headers, body = answers[min(len(calls), len(answers) - 1)]
        calls.append(status)
        data = (body if isinstance(body, str) else json.dumps(body)).encode()
        self.send_response(status)
        for name, value in headers.items():
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Bridge)
threading.Thread(target=server.serve_forever, daemon=True).start()
slept = []
sweep.time.sleep = slept.append
r = sweep.Sources({"BRIDGE_URL": f"http://127.0.0.1:{server.server_address[1]}"}).gql(query, {"id": "x"})
said = sweep.gql_errors(r)
assert len(calls) == want_calls, f"{len(calls)} calls, want {want_calls}; response {r}"
assert eval(assertion), f"response {r}, said {said!r}, slept {slept}"
PY
}
limited='{"error":"rate_limit_exceeded","message":"Too many requests.","limit":100,"retry_after":7}'
found='[200,{},{"data":{"node":{"id":"x"}}}]'
expect "a rate-limited read waits its Retry-After and succeeds" \
  api "[[429,{\"Retry-After\":\"3\"},$limited],$found]" 2 'r["data"]["node"]["id"] == "x" and slept == [3]'
expect "without the header it waits the body's retry_after" \
  api "[[429,{},$limited],$found]" 2 'r["data"]["node"]["id"] == "x" and slept == [7]'
expect "without either it waits the default" \
  api "[[429,{},\"slow down\"],$found]" 2 'r["data"]["node"]["id"] == "x" and slept == [sweep.RATE_LIMIT_DEFAULT_WAIT]'
expect "a read that stays rate-limited stops after its attempts and says so" \
  api "[[429,{\"Retry-After\":\"1\"},$limited]]" 5 '"HTTP 429" in said and "rate_limit_exceeded" in said and "Too many requests." in said and len(slept) == 4'
expect "a wait beyond the total limit is not taken" \
  api "[[429,{\"Retry-After\":\"3600\"},$limited]]" 1 '"HTTP 429" in said and slept == []'
expect "waits together stay within the total limit" \
  api "[[429,{\"Retry-After\":\"60\"},$limited]]" 3 '"HTTP 429" in said and sum(slept) <= sweep.RATE_LIMIT_MAX_WAIT'
expect "a rate-limited mutation is never sent again" \
  api "[[429,{\"Retry-After\":\"1\"},$limited],$found]" 1 '"HTTP 429" in said and slept == []' ' mutation($id:ID!){deleteStream(id:$id){__typename}}'
expect "another error is not retried, and its own error is reported" \
  api '[[503,{"Retry-After":"1"},{"error":"unavailable","message":"Try later."}]]' 1 '"HTTP 503" in said and "unavailable" in said and "Try later." in said and slept == []'
expect "a GraphQL error is reported unchanged" \
  api '[[200,{},{"errors":[{"message":"not found"}],"data":null}]]' 1 'said == "not found" and slept == []'
# An answer recorded before a stream was deleted holds the limiter's body itself.
recorded_error() {
  python3 - "$here" "$limited" <<'PY'
import json, sys
sys.path.insert(0, sys.argv[1])
import sweep
said = sweep.gql_errors(json.loads(sys.argv[2]))
assert said == "rate_limit_exceeded: Too many requests.", said
PY
}
expect "a recorded rate-limit answer is named, not reported as null" recorded_error

if [ "$failures" -gt 0 ]; then
  echo "sweep checks: $failures failed"
  exit 1
fi
echo "sweep checks: ok"
