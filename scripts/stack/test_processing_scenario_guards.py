#!/usr/bin/env python3
"""Exercise scenario predicates without starting the stack."""
from pathlib import Path
import re
import json
import os
import subprocess
import shlex
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent

def function(scenario, name):
    source = (ROOT / "scenarios" / scenario).read_text()
    match = re.search(r"^" + re.escape(name) + r"\(\) \{\n.*?^\}", source, re.M | re.S)
    assert match, name
    return match.group(0)

class ProcessingScenarioGuards(unittest.TestCase):
    def test_setup_keeps_scenario_after_sourcing_helpers(self):
        source = (ROOT / "verify-target.sh").read_text()
        include = next(line for line in source.splitlines() if '. "$here/lib.sh"' in line)
        with tempfile.TemporaryDirectory() as tmp:
            probe = Path(tmp) / "verify-target.sh"
            probe.write_text('set -eu\nhere="$1"\n' + include + '\nledger_own_response "{}"\ntest "$STACK_SCENARIO" = verify-target\n')
            subprocess.run(["bash", str(probe), str(ROOT)], check=True,
                           env=dict(os.environ, STACK_TARGET="staging", STACK_ADAPTER_FILE="", STACK_STATE_DIR=tmp))

    def test_json_window_includes_sparse_thumbnail_metadata(self):
        body = function("73-progressive-playback.sh", "body_plays")
        query = 'with_query() { printf "%s?%s" "$1" "$2"; }'
        with tempfile.TemporaryDirectory() as tmp:
            script = query + "\n" + body + """
fetch_body() { printf '%s' "$1"; return 1; }
body_plays json https://edge/live.json 1 || :
"""
            result = subprocess.run(["bash", "-c", script], env=dict(os.environ, STACK_STATE_DIR=tmp),
                                    capture_output=True, text=True, check=True)
            # A four-second range can fall entirely between two five-second updates.
            duration = int(re.search(r'duration=(\d+)', result.stdout).group(1))
            self.assertGreater(duration, 5)

    def test_short_wsmp4_stops_at_mist_end_of_playback(self):
        source = (ROOT / "scenarios/73-progressive-playback.sh").read_text()
        probe = source[source.index("import asyncio, json, os, ssl, sys"):].split("\nPY\n", 1)[0]
        setup = """
import sys, types
class Socket:
    async def __aenter__(self):
        self.frames = iter([b'fragment', '{"type":"on_stop"}'])
        return self
    async def __aexit__(self, *args): pass
    async def send(self, data): pass
    async def recv(self):
        return next(self.frames)
sys.modules['websockets'] = types.SimpleNamespace(connect=lambda *args, **kwargs: Socket())
"""
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "clip.mp4"
            result = subprocess.run(["python3", "-c", setup + probe, "wsmp4", "ws://edge/clip.mp4", str(path)],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(path.read_bytes(), b"fragment")

    def test_video_matrix_encodes_webrtc_compatible_h264(self):
        source = (ROOT / "scenarios/73-progressive-playback.sh").read_text()
        publish = function("../lib.sh", "publish")
        admitted = function("../lib.sh", "publish_until_admitted")
        call = re.search(r'PUB=\$\((publish_until_admitted [^)]+)\)', source).group(1)
        command = re.search(r'pid=\$\((publish [^)]+)\)', admitted).group(1)
        with tempfile.TemporaryDirectory() as tmp:
            script = """
need() { :; }
ffmpeg() { printf '%s\\n' "$@" > "$STACK_STATE_DIR/args"; }
ingest=local KEY=stream
""" + publish + "\npublish_until_admitted() { " + command + "; wait; }\n" + call
            subprocess.run(["bash", "-ec", script], env=dict(os.environ, STACK_STATE_DIR=tmp), check=True)
            args = (Path(tmp) / "args").read_text().splitlines()
            self.assertIn("-bf", args)
            self.assertEqual(args[args.index("-bf") + 1], "0")
        self.assertIn("-bf 0", source[source.index("VOD_FILE="):].split("then", 1)[0])

    def test_media_manifest_references_preserve_session(self):
        source = (ROOT / "scenarios/73-progressive-playback.sh").read_text()
        probe = source[source.index("import base64, re, ssl"):].split("\nPY\n", 1)[0]
        for fmt, manifest, relative, data in [
            ("hds", '<manifest><bootstrapInfo url="1.abst"/><media/></manifest>', "1.abst", b"\x00\x00\x00\x08abst"),
            ("mss", '<SmoothStreamingMedia><StreamIndex Type="video" Url="Q({bitrate})/chunk_{start_time}.m4s">'
                    '<QualityLevel Bitrate="800"/><c t="42"/></StreamIndex></SmoothStreamingMedia>',
             "Q(800)/chunk_42.m4s", b"0000moof0000mdat"),
        ]:
            with self.subTest(fmt=fmt), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / "manifest"
                path.write_text(manifest)
                Path(str(path) + ".headers").write_text("")
                setup = f"""import urllib.request, io
def fetch(url, timeout):
    assert url == 'https://edge.example/view/{relative}?tkn=session', url
    return io.BytesIO({data!r})
urllib.request.urlopen = fetch
"""
                result = subprocess.run(["python3", "-c", setup + probe, fmt,
                                         "https://edge.example/view/manifest?tkn=session", str(path)],
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_deleted_stream_first_503_is_terminal(self):
        predicate = function("96-playback-refusal-reasons.sh", "refused_with_reason")
        result = subprocess.run(["bash", "-c", "edge_status() { echo 503; }\n" + predicate + "\nrefused_with_reason"])
        self.assertEqual(result.returncode, 2, "eventually must fail on the first retryable response")

    def test_whep_source_on_mist_webrtc_path(self):
        source = (ROOT / "scenarios/73-progressive-playback.sh").read_text()
        helpers = source[source.index("FORMAT_JQ='"):source.index("# expected_formats")]
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "sources.json"
            path.write_text(json.dumps({"source": [
                {"type": "whep", "url": "https://example.test/view/webrtc/live%2bname"},
                {"type": "webrtc", "url": "wss://example.test/view/webrtc/live%2bname"}]}))
            result = subprocess.run(["bash", "-c", helpers + '\nmist_source_formats "$1"', "_", str(path)],
                                    env=dict(os.environ, FORMATS_JSON=str(ROOT.parent.parent / "pkg/mist/formats.json")),
                                    capture_output=True, text=True)
            self.assertEqual(result.stdout.splitlines(), ["whep", "webrtc"], result.stderr)

    def test_chapter_clip_accepts_exponent_notation_in_millisecond_bounds(self):
        source = (ROOT / "scenarios/114-chapter-clip.sh").read_text()
        bounds = source[source.index("START_MS=$(jq"):source.index("# The chapter is cut")]
        script = """
C='{"startMs":1.79728645871E+12,"endMs":1.79728657871E+12}'
CLIP_OFFSET=20
CLIP=10
fail() { printf '%s\\n' "$*" >&2; }
finish() { exit 1; }
""" + bounds + '\nprintf "%s %s %s\\n" "$START_MS" "$END_MS" "$CLIP_START"\n'
        result = subprocess.run(["bash", "-eu", "-c", script], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), "1797286458710 1797286578710 1797286479")

    def test_reconnected_clip_decodes_frames_despite_misleading_playlist_duration(self):
        source = (ROOT / "scenarios/85-pinned-clip-reconnect.sh").read_text()
        predicate = re.search(r"^clip_decodes\(\) \{[^\n]*\}$|^clip_decodes\(\) \{\n.*?^\}", source, re.M | re.S)
        self.assertIsNotNone(predicate)
        with tempfile.TemporaryDirectory(prefix="fw-clip-decode-") as directory:
            root = Path(directory)
            valid, short, corrupt = root / "valid.mp4", root / "short.mp4", root / "corrupt.mp4"
            subprocess.run(["ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=15:duration=4",
                            "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", str(valid)],
                           check=True, capture_output=True, timeout=20)
            subprocess.run(["ffmpeg", "-v", "error", "-i", str(valid), "-frames:v", "15", "-c", "copy", str(short)],
                           check=True, capture_output=True, timeout=20)
            corrupt.write_bytes(b"not a media file")
            for name, path, expected in (("complete", valid, True), ("truncated", short, False), ("corrupt", corrupt, False)):
                with self.subTest(case=name):
                    script = "STACK_STATE_DIR=" + shlex.quote(directory) + "\nSTACK_LIB_DIR=" + shlex.quote(str(ROOT)) + "\n"
                    script += "full_length() { return 0; }\n"
                    script += "location_at() { printf '%s\\n' " + shlex.quote(str(path)) + "; }\n"
                    script += predicate.group(0) + "\nclip_decodes http://fixture fixture\n"
                    result = subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=20)
                    self.assertEqual(result.returncode == 0, expected, result.stdout + result.stderr)

    def test_audience_handoff_waits_for_projected_attribution(self):
        source = (ROOT / "scenarios/71-audience-reconciliation.sh").read_text()
        start = source.index("for round in 1 2; do")
        handoffs = source[start:source.index("RESTART_AT=", start)]
        with tempfile.TemporaryDirectory() as directory:
            script = "work=" + shlex.quote(directory) + "\n"
            script += '''echo 0 >"$work/fence"
echo 0 >"$work/metrics"
owner() { n=$(cat "$work/fence"); printf 'owner-%s|foghorn-b:18029|%s\\n' "$n" "$n"; }
stack_ctl() {
  if [ "$1" = stop ]; then echo $(($(cat "$work/fence")+1)) >"$work/fence"; echo 0 >"$work/metrics"; fi
}
counts_match() { return 0; }
network_matches() { n=$(cat "$work/metrics"); echo $((n+1)) >"$work/metrics"; [ "$n" -gt 0 ]; }
check() { shift; "$@" || touch "$work/failed"; }
eventually() { shift 2; for n in 1 2 3; do "$@" && return 0; done; return 1; }
fail() { touch "$work/failed"; }
finish() { exit 1; }
'''
            result = subprocess.run(["bash", "-c", script + handoffs + '\n[ ! -f "$work/failed" ]\n'],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 0,
                             "native and replica census can be current before the asynchronous Periscope projection: " + result.stderr)

    def test_hls_restart_requires_zero_failures_and_fresh_media(self):
        source = (ROOT / "lib.sh").read_text()
        predicate = re.search(r"^hls_restart_continuity_state\(\) \{\n.*?^\}", source, re.M | re.S).group(0)
        cases = [
            ("continuous", "100 ok\n102 ok\n106 ok\n108 ok\n", "ok"),
            ("scoped-503", "100 ok\n102 fail HTTPError:HTTP_Error_503:_Service_Unavailable\n106 ok\n108 ok\n", "fail"),
            ("authoritative-denial", "100 ok\n102 fail HTTPError:HTTP_Error_404:_Error_opening_stream\n108 ok\n", "fail"),
            ("unrelated-error", "100 ok\n102 fail HTTPError:HTTP_Error_500:_Server_Error\n108 ok\n", "fail"),
            ("before-outage", "100 fail HTTPError:HTTP_Error_503:_Service_Unavailable\n108 ok\n", "fail"),
            ("after-outage", "106 fail HTTPError:HTTP_Error_503:_Service_Unavailable\n108 ok\n", "fail"),
            ("no-recovery", "100 ok\n102 fail HTTPError:HTTP_Error_503:_Service_Unavailable\n", "fail"),
            ("stale-recovery", "106 ok\n", "pending"),
            ("empty", "", "pending"),
        ]
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "viewer.log"
            for name, rows, expected in cases:
                with self.subTest(case=name):
                    path.write_text(rows)
                    now = 200 if name == "stale-recovery" else 110
                    script = 'date() { printf "' + str(now) + '\\n"; }\n' + predicate
                    script += '\nhls_restart_continuity_state ' + shlex.quote(str(path)) + ' 100 101 105\n'
                    result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.strip(), expected)

    def test_local_recording_measures_increment_above_rtmp_ack_traffic(self):
        # The real CBR trace has 0.83-0.88 Mb/s of outgoing TCP ACKs before S3.
        baseline = [dict(lastHeartbeat=str(i), observedSource="OBSERVED_SOURCE_NIC",
                         bandwidthDownMbps=4.73, bandwidthUpMbps=up)
                    for i, up in enumerate((0.83, 0.87))]
        recording = [dict(baseline[0], lastHeartbeat=str(i + 2), bandwidthUpMbps=up)
                     for i, up in enumerate((0.863592, 0.858264, 0.886896, 0.864752))]
        predicates = "\n".join(function("70-node-capacity.sh", name) for name in
                               ("dvr_network_baseline", "local_recording_network_matches", "upload_network_matches"))
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp) / "baseline.jsonl"
            samples = Path(tmp) / "recording.jsonl"
            def write(path, rows):
                path.write_text("".join(json.dumps(row) + "\n" for row in rows))
            write(base, baseline)
            cases = [("ack-only", recording, True),
                     ("real-egress", [dict(row, bandwidthUpMbps=1.5) for row in recording], False),
                     ("missing-rate", [dict(row, bandwidthUpMbps=None) for row in recording], False),
                     ("missing-sample", recording[:3], False),
                     ("repeated-heartbeat", [recording[0]] * 4, False),
                     ("non-NIC", [dict(row, observedSource="UNKNOWN") for row in recording], False)]
            for name, rows, expected in cases:
                with self.subTest(case=name):
                    write(samples, rows)
                    script = 'set -euo pipefail\n' + predicates
                    script += '\nbaseline_up=$(dvr_network_baseline ' + shlex.quote(str(base)) + ')\n'
                    script += 'local_recording_network_matches ' + shlex.quote(str(samples))
                    result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
                    self.assertEqual(result.returncode == 0, expected, result.stdout + result.stderr)
            for up, expected in ((0.87, False), (1.5, True)):
                script = 'set -euo pipefail\n' + predicates + '\nbaseline_up=0.85\nupload_network_matches'
                result = subprocess.run(["bash", "-c", script], input=json.dumps(dict(baseline[0], bandwidthUpMbps=up)), capture_output=True, text=True)
                self.assertEqual(result.returncode == 0, expected, result.stdout + result.stderr)
            for bad in (baseline[:1], [dict(row, bandwidthUpMbps=None) for row in baseline], [baseline[0]] * 2):
                write(base, bad)
                result = subprocess.run(["bash", "-c", predicates + '\ndvr_network_baseline ' + shlex.quote(str(base))], capture_output=True, text=True)
                self.assertNotEqual(result.returncode, 0, "invalid baseline cannot prove disk-only recording")

    def test_local_ladders_may_run_concurrently_only_within_reserved_memory(self):
        predicate = function("66-transcode-ladders.sh", "local_jobs_have_reserved_capacity")
        row = {"artifact_hash": "first", "status": "processing", "retry_count": 0,
               "processing_node_id": "edge", "memory_reserved_bytes": 1187428044}
        second = dict(row, artifact_hash="second")
        for mode, budget, expected in (("running", 2684354560, True), ("queued", 2684354560, True),
                                       ("running", 2000000000, False), ("retry", 2684354560, False),
                                       ("unreserved", 2684354560, False), ("missing", 2684354560, False)):
            with self.subTest(mode=mode):
                current = dict(second)
                if mode == "queued":
                    current.update(status="queued", wait_reason="memory", memory_reserved_bytes=0)
                if mode == "retry": current["retry_count"] = 1
                if mode == "unreserved": current["memory_reserved_bytes"] = 0
                rows = [row] if mode == "missing" else [row, current]
                script = 'set -uo pipefail\nFOGHORN_A_DB=cell STACK_TENANT_ID=tenant CELL_A_CLUSTER=cell\nlocal_hashes=(first second)\n'
                script += 'pg() { case "$2" in *jsonb_agg*) printf "%s\\n" ' + shlex.quote(json.dumps(rows)) + ' ;; *) printf "f\\n" ;; esac; }\n'
                script += 'stack_exec() { printf "%s\\n" ' + shlex.quote(json.dumps({"processing_memory_budget_bytes": budget})) + '; }\n'
                result = subprocess.run(["bash", "-c", script + predicate + '\nlocal_jobs_have_reserved_capacity'],
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode == 0, expected, result.stdout + result.stderr)

    def test_pull_public_session_uses_the_cell_identity(self):
        session = function("58-pull-stream-lifecycle.sh", "session_live")
        script = 'set -uo pipefail\nFOGHORN_B_DB=cell STACK_TENANT_ID=tenant UUID=stream\n'
        script += '''pg() {
          case "$2" in
            *"SELECT cell_session_id::text"*) printf '3585365d-90ef-4bbb-ba17-5bc3709c9685|4222\\n' ;;
            *) printf 'c0c57492-3bbf-495f-8546-7bded75d6603|4222\\n' ;;
          esac
        }
        '''
        script += session + '\nsession_live && printf "%s\\n" "$ROW"\n'
        result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), "3585365d-90ef-4bbb-ba17-5bc3709c9685|4222",
                         "the public pull session identifies the cell lifecycle, not an individual buffer row")

    def test_network_segments_follow_the_admitted_runtime(self):
        source = (ROOT / "scenarios" / "35-network-observations.sh").read_text()
        start = source.index('INTERNAL=$(internal_name_of "$UUID")')
        end = source.index('\nwait_publisher', start)
        setup = source[start:end]
        for runtime in ("live+logical_fw1p_generation", "live+logical", ""):
            with self.subTest(runtime=runtime):
                script = 'set -uo pipefail\nUUID=stream FOGHORN_A_DB=cell STACK_TENANT_ID=tenant\n'
                script += 'internal_name_of() { printf "logical\\n"; }\n'
                script += 'video_heights() { printf "360\\n"; }; eventually() { shift 2; "$@"; }\n'
                script += 'pg() { printf "%s\\n" ' + shlex.quote(runtime) + '; }\n'
                script += 'fail() { printf "%s\\n" "$*" >&2; }; finish() { exit 1; }\n'
                script += setup + '\nprintf "%s\\n" "$DELIVERY_PREFIX"\n'
                result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
                if not runtime:
                    self.assertNotEqual(result.returncode, 0, "missing admission cannot prove gateway settlement")
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), runtime + "-",
                                 "gateway observations must follow the admitted fenced runtime, not the logical stream")

    def test_producer_swap_preserves_pipes_in_job_json(self):
        source = (ROOT / "scenarios" / "12-producer-swap.sh").read_text()
        row_function = re.search(r"^job_row\(\) \{[^\n]*\n.*?^\}", source, re.M | re.S).group(0)
        first = next(line for line in source.splitlines() if line.startswith('P=$(job_row'))
        final = source[source.index('ROW=$(job_row'):source.index('check "the job finished')]
        final = "\n".join(line for line in final.splitlines() if line.startswith(("ROW=", "P=", "ERR=")))
        error = "PROCESS_TRACKS_CHANGED: old|new producer"
        for phase, processes in (("initial", [{"process": "Livepeer", "track_select": "video=1|audio=none"}]),
                                 ("final", [{"process": "AV", "track_select": "video=1|audio=none"}])):
            with self.subTest(phase=phase):
                record = {"status": "completed", "retry_count": 1, "processes": processes, "error": error}
                legacy = "completed|1|" + json.dumps(processes) + "|" + error
                # psql's default unaligned format uses pipes. The JSON query
                # keeps the entire row in one field, including selector pipes.
                pg = 'pg() { case "$2" in *jsonb_build_object*) printf "%s\\n" ' + shlex.quote(json.dumps(record))
                pg += ' ;; *) printf "%s\\n" ' + shlex.quote(legacy) + ' ;; esac; }\n'
                script = 'set -uo pipefail\nFOGHORN_A_DB=foghorn STACK_TENANT_ID=fixture VHASH=artifact\n'
                script += row_function + '\n' + pg + (first if phase == "initial" else final)
                script += '\nprintf "%s\\n" "$P"\n'
                if phase == "final":
                    script += 'printf "%s\\n" "$ERR"\n'
                result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                rows = result.stdout.splitlines()
                try:
                    actual = json.loads(rows[0])
                except (ValueError, IndexError) as exc:
                    self.fail("producer-swap assertion truncated selector JSON at a pipe: " + result.stdout + str(exc))
                self.assertEqual(actual, processes, "producer types and selectors must survive the DB row parser")
                if phase == "final":
                    self.assertEqual(rows[1], error, "failure details must preserve pipes too")

    def test_vod_multipart_upload_sends_each_source_byte_once(self):
        lib = (ROOT / "lib.sh").read_text()
        upload = "\n".join(re.search(r"^" + name + r"\(\) \{.*?^\}", lib, re.M | re.S).group(0)
                           for name in ("vod_part_size", "upload_vod"))
        for size in (4, 8, 16, 20):
            with self.subTest(size=size), tempfile.TemporaryDirectory() as tmp:
                directory = Path(tmp)
                source = bytes(range(size))
                (directory / "source.mp4").write_bytes(source)
                count = (size + 7) // 8
                response = {"data": {"createVodUpload": {"id": "upload", "partSize": 8,
                            "parts": [{"partNumber": i, "presignedUrl": "mock://parts/" + str(i)}
                                      for i in range(1, count + 1)]}}}
                script = "set -uo pipefail\n" + upload + '\nFIXTURE_DIR=' + shlex.quote(tmp) + '\n'
                script += '''
gql() {
  case "$1" in
    *createVodUpload*)
      printf '%s' "$1" > "$FIXTURE_DIR/create-query"
      printf '%s\\n' ''' + shlex.quote(json.dumps(response)) + ''' ;;
    *) printf '%s\\n' '{"data":{"completeVodUpload":{"id":"asset"}}}' ;;
  esac
}
curl() {
  local body='' url="${!#}"
  while [ "$#" -gt 0 ]; do
    if [ "$1" = --data-binary ]; then body=$2; shift; fi
    shift
  done
  if [ "$body" = @- ]; then cat > "$FIXTURE_DIR/part-${url##*/}"
  else cat "${body#@}" > "$FIXTURE_DIR/part-${url##*/}"; fi
  printf 'HTTP/1.1 200 OK\\r\\nETag: "%s"\\r\\n\\r\\n' "${url##*/}"
}
upload_vod "$FIXTURE_DIR/source.mp4" fixture
'''
                result = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                bodies = [(directory / ("part-" + str(i))).read_bytes() for i in range(1, count + 1)]
                self.assertEqual(b"".join(bodies), source,
                                 "multipart upload repeats the whole source for every presigned part")
                self.assertEqual([len(body) for body in bodies], [min(8, size - i * 8) for i in range(count)])
                self.assertRegex((directory / "create-query").read_text(), r"\bpartSize\b")

    def vod_webhook_result(self, event, artifact):
        source = (ROOT / "scenarios" / "03-livepeer-vod.sh").read_text()
        invocation = next(line.strip() for line in source.replace("\\\n", "").splitlines()
                          if ' saw_event "$SINCE" ' + event in line)
        lib = (ROOT / "lib.sh").read_text()
        predicate = re.search(r"^saw_event\(\) \{\n.*?^\}", lib, re.M | re.S).group(0)
        payload = json.dumps({"artifact": {"artifactId": artifact},
                              "reason": "MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE"})
        delivery = shlex.quote(event + " fixture valid " + payload)
        script = predicate + '\n' + '''
eventually() { shift 2; "$@"; }
SINCE=0
VHASH=expected
MHASH=expected
''' + 'webhook_events() { printf "%s\\n" ' + delivery + '; }\n' + invocation
        return subprocess.run(["bash", "-c", script], capture_output=True, text=True)

    def test_vod_ready_webhook_belongs_to_the_livepeer_upload(self):
        unrelated = self.vod_webhook_result("upload.ready", "fallback-upload")
        self.assertNotEqual(unrelated.returncode, 0,
                            "the fallback upload's ready event falsely proves the Livepeer upload succeeded")
        matching = self.vod_webhook_result("upload.ready", "expected")
        self.assertEqual(matching.returncode, 0, matching.stderr)

    def test_missing_source_webhook_belongs_to_the_import(self):
        unrelated = self.vod_webhook_result("upload.failed", "other-upload")
        self.assertNotEqual(unrelated.returncode, 0,
                            "another upload's failure falsely proves the missing-source import emitted its event")
        matching = self.vod_webhook_result("upload.failed", "expected")
        self.assertEqual(matching.returncode, 0, matching.stderr)

    def test_rotation_absence_requires_positive_job_logs(self):
        predicate = function("79-rotated-upload.sh", "no_upload_degradation")
        result = subprocess.run(["bash", "-c", predicate + '\nlog_json() { return 0; }; no_upload_degradation fixture now'])
        self.assertNotEqual(result.returncode, 0, "empty logs falsely prove no degradation")

    def test_rotation_absence_rejects_unrelated_job_logs(self):
        predicate = function("79-rotated-upload.sh", "no_upload_degradation")
        script = predicate + r'''
log_json() { printf '%s\n' '{"artifact_hash":"other","stream":"processing+other","msg":"ordinary processing event"}' | jq -c "$2"; }
no_upload_degradation fixture now
'''
        result = subprocess.run(["bash", "-c", script])
        self.assertNotEqual(result.returncode, 0, "another job's logs falsely proved no degradation")

    def test_rotation_rejects_deferred_and_refused_fallbacks_with_positive_logs(self):
        predicate = function("79-rotated-upload.sh", "no_upload_degradation")
        script = predicate + r'''
FIXTURE_LOGS=$1
log_json() { printf '%s\n' "$FIXTURE_LOGS" | jq -c "$2"; }
no_upload_degradation fixture now
'''
        for message in ("Stream transcode degraded to local processing", "Stream transcode failed; local replacement awaits job admission", "Stream transcode failed; no local replacement was admitted"):
            row = {"artifact_hash": "fixture", "stream": "processing+fixture", "msg": message}
            result = subprocess.run(["bash", "-c", script, "guard", json.dumps(row)])
            self.assertNotEqual(result.returncode, 0, "positive job evidence hid failure: " + message)
        ordinary = {"artifact_hash": "fixture", "stream": "processing+fixture", "msg": "ordinary processing event"}
        result = subprocess.run(["bash", "-c", script, "guard", json.dumps(ordinary)])
        self.assertEqual(result.returncode, 0, "ordinary job activity was refused")

    def test_livepeer_policy_does_not_prove_transcoded_output(self):
        predicate = function("66-transcode-ladders.sh", "livepeer_produced")
        script = predicate + r'''
FIXTURE_LOGS=$1
pg() { printf '%s\n' '[{"process":"Livepeer"}]'; }
json_has() { printf '%s\n' "$1" | jq -e "$2" >/dev/null; }
log_json() { printf '%s\n' "$FIXTURE_LOGS" | jq -c "$2"; }
livepeer_produced fixture now
'''
        cases = [
            ("", False),
            (json.dumps({"trigger_type": "LIVEPEER_SEGMENT_COMPLETE", "stream_name": "processing+fixture", "rendition_count": "0"}), False),
            (json.dumps({"trigger_type": "LIVEPEER_SEGMENT_COMPLETE", "stream_name": "processing+other", "rendition_count": "2"}), False),
            (json.dumps({"trigger_type": "LIVEPEER_SEGMENT_COMPLETE", "stream_name": "processing+fixture", "rendition_count": "2"}), True),
        ]
        for logs, expected in cases:
            with self.subTest(logs=logs):
                result = subprocess.run(["bash", "-c", script, "guard", logs], capture_output=True, text=True)
                self.assertEqual(result.returncode == 0, expected, "process policy falsely proves Livepeer produced a rendition: " + logs)

    def test_gateway_wait_requires_positive_selection_pool(self):
        predicates = "\n".join(function("69-vod-ladder-geometry.sh", name) for name in ("gateway_state", "gateway_present"))
        script = predicates + r'''
GATEWAY=fixture-gateway
STATE=$1 HEALTH=$2 HTTP_EXIT=$3
pg() { printf '%s' "$STATE"; }
curl() {
  [ "${!#}" = http://fixture-gateway:8935/healthz ] || return 22
  printf '%s' "$HEALTH"
  return "$HTTP_EXIT"
}
gateway_present
'''
        cases = [("healthy", '{"orchestrators":1}', 0, True),
                 ("unhealthy", '{"orchestrators":1}', 0, False),
                 ("healthy", '{"orchestrators":0}', 0, False),
                 ("healthy", '{"orchestrators":true}', 0, False),
                 ("healthy", '{}', 0, False),
                 ("healthy", 'unreadable', 0, False),
                 ("healthy", '', 0, False),
                 ("healthy", '   ', 0, False),
                 ("healthy", '{"orchestrators":1}', 22, False),
                 ("healthy", '{"orchestrators":1}\n{"orchestrators":1}', 0, False),
                 ("healthy", '', 22, False)]
        for state, health, code, expected in cases:
            with self.subTest(state=state, health=health, code=code):
                result = subprocess.run(["bash", "-c", script, "fixture", state, health, str(code)], capture_output=True, text=True)
                self.assertEqual(result.returncode == 0, expected, result.stdout + result.stderr)

    def test_recording_accepts_reclaimed_chapters_after_stop(self):
        source = (ROOT / "scenarios/04-recording.sh").read_text()
        setup = re.search(r"^PLAYABLE_CHAPTER=.*$", (ROOT / "lib.sh").read_text(), re.M).group(0)
        checks = source[source.index("if chapters | jq -e"):source.index('eventually "$FINALIZE_BOUND"')]
        script = setup + """
chapters() { echo "$ROWS_JSON"; }
check() { echo early; }
play_status() { echo "$PLAY_CODE"; }
FOGHORN_A_URLS=replica
FOGHORN_B_URLS=
""" + checks + """
if all_final >/dev/null; then echo ready; fi
probe_finalizing_play '[{"state":"FINALIZING","playbackId":"pb"}]'
if [ -n "$FINALIZING_PLAY_BAD" ]; then echo bad; fi
"""
        for states, code, expected in [
                (["RECLAIMED"], 307, ["ready"]),
                (["FINALIZED", "FROZEN", "RECLAIMED"], 307, ["ready"]),
                (["FINALIZING", "RECLAIMED"], 307, ["bad"]),
                (["FINALIZING"], 503, ["early"]),
                (["RECLAIMED"], 500, ["ready", "bad"]),
                ([], 307, ["early", "bad"])]:
            with self.subTest(states=states, code=code):
                rows = [{"state": state, "playbackId": "pb" if i == 0 else str(i)}
                        for i, state in enumerate(states)]
                result = subprocess.run(["bash", "-c", script], capture_output=True, text=True,
                                        env=dict(os.environ, ROWS_JSON=json.dumps(rows), PLAY_CODE=str(code)), check=True)
                self.assertEqual(result.stdout.splitlines(), expected, result.stderr)

    def test_recording_proves_a_boundary_closed_fixed_chapter_and_a_stop_closed_tail(self):
        source = (ROOT / "scenarios/04-recording.sh").read_text()
        lib = (ROOT / "lib.sh").read_text()
        json_has = re.search(r"^json_has\(\) \{.*\}$", lib, re.M).group(0)
        setup = "\n".join((re.search(r"^SEGMENT_SLACK=.*$", source, re.M).group(0),
                           re.search(r"^PLAYABLE_CHAPTER=.*$", lib, re.M).group(0)))
        predicates = function("04-recording.sh", "boundary_closed_chapter") + "\n" + \
            function("04-recording.sh", "stop_closed_tail")

        def chapter(start, end, state="FINALIZED", mode="FIXED_INTERVAL", interval=120):
            return {"mode": mode, "intervalSeconds": interval, "state": state,
                    "startMs": start * 1000, "endMs": end * 1000}

        def holds(name, chapters, interval=120):
            script = "\n".join((json_has, setup, predicates,
                                name + " " + shlex.quote(json.dumps(chapters)) + " " + str(interval)))
            return subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=20).returncode == 0

        partial, whole, tail = chapter(1000, 1078), chapter(1080, 1199), chapter(1200, 1288)
        self.assertTrue(holds("boundary_closed_chapter", [tail, whole, partial]))
        self.assertTrue(holds("stop_closed_tail", [partial, whole, tail]))
        self.assertTrue(holds("boundary_closed_chapter", [chapter(1800, 3600, interval=1800), chapter(3600, 3690, interval=1800)], 1800))
        # Staging met the old window check with the stop-closed chapter of a
        # window-sized recording on a 4 h plan window: no fixed chapter closed.
        stop_only = [chapter(1000, 1210, mode="WINDOW_SIZED", interval=None)]
        self.assertFalse(holds("boundary_closed_chapter", stop_only))
        self.assertFalse(holds("stop_closed_tail", stop_only))
        # The whole chapter is the last one: the stop, not its boundary, closed it.
        self.assertFalse(holds("boundary_closed_chapter", [partial, whole]))
        # A chapter of another interval, a short one, or one still finalizing.
        self.assertFalse(holds("boundary_closed_chapter", [chapter(0, 3600, interval=3600), tail]))
        self.assertFalse(holds("boundary_closed_chapter", [partial, chapter(1080, 1150), tail]))
        self.assertFalse(holds("boundary_closed_chapter", [partial, chapter(1080, 1199, state="FINALIZING"), tail]))
        self.assertFalse(holds("stop_closed_tail", [partial, whole, chapter(1200, 1288, state="FAILED_SOURCE_MISSING")]))

    def test_recording_chapter_length_never_depends_on_the_plan_window(self):
        recording = (ROOT / "scenarios/04-recording.sh").read_text()
        long_chapter = (ROOT / "scenarios/39-long-chapter-finalize.sh").read_text()
        for name, source in (("04", recording), ("39", long_chapter)):
            self.assertNotIn("STACK_DVR_WINDOW_SECONDS", source, name)
        self.assertRegex(recording, r'set_fixed_chapters "\$SID" "\$CHAPTER"')
        self.assertRegex(long_chapter, r'(?m)^CHAPTER_SECONDS=1800 bash "\$\(dirname "\$0"\)/04-recording\.sh"$')
        lib = (ROOT / "lib.sh").read_text()
        boundary = re.search(r"^next_chapter_boundary\(\) \{.*\}$", lib, re.M).group(0)
        for interval, epoch, want in ((120, 1000, 1080), (120, 1080, 1080), (1800, 1801, 3600)):
            out = subprocess.run(["bash", "-c", boundary + f"\nnext_chapter_boundary {interval} {epoch}"],
                                 capture_output=True, text=True, timeout=10).stdout.strip()
            self.assertEqual(out, str(want), (interval, epoch))

if __name__ == "__main__":
    unittest.main()
