#!/usr/bin/env python3
"""Checks update_viewer.py: what it records of a served live playlist, and the
verdicts scenario 09 takes from its samples."""

import http.server
import os
import ssl
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.request
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import update_viewer as uv  # noqa: E402

TS = (b"\x47" + b"\x00" * 187) * 4


def samples(*segments, size=1000):
    return [{"t": t, "seq": seq, "bytes": size} for t, seq in segments]


class Watch(unittest.TestCase):
    def serve(self, playlists, segment=TS):
        state = {"n": 0}

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path.startswith("/live.m3u8"):
                    body = playlists[min(state["n"], len(playlists) - 1)].encode()
                    state["n"] += 1
                else:
                    body = segment
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return f"http://127.0.0.1:{server.server_address[1]}/live.m3u8"

    @staticmethod
    def playlist(first, count):
        return f"#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:{first}\n" + "".join(
            f"#EXTINF:2,\nseg{n}.ts\n" for n in range(first, first + count))

    def test_reads_each_new_segment_once(self):
        url = self.serve([self.playlist(5, 3), self.playlist(5, 3), self.playlist(6, 4)])
        viewer, out = uv.Viewer(url), []
        for _ in range(3):
            out += viewer.poll()
        # A player starts at the live edge, then reads every segment in order.
        self.assertEqual([s["seq"] for s in out if "seq" in s], [7, 8, 9])
        self.assertGreater(sum(s["bytes"] for s in out), 3 * len(TS), "playlists are delivered bytes too")

    def test_a_segment_that_is_not_ts_is_a_failure(self):
        viewer = uv.Viewer(self.serve([self.playlist(1, 2)], segment=b"refused"))
        self.assertTrue(any("error" in s for s in viewer.poll()))
        self.assertIsNone(viewer.last)

    def test_an_unreachable_edge_is_recorded_and_retried(self):
        viewer = uv.Viewer("http://127.0.0.1:1/live.m3u8")
        self.assertIn("error", viewer.poll()[0])
        self.assertIsNone(viewer.last)


class EdgeSession(unittest.TestCase):
    """An edge's Caddy serves Mist under https://<node domain>/view. It keeps
    its connections to Mist open, so viewers share Mist processes, and Mist
    derives the token of a viewer without one from its User-Agent and process."""

    def setUp(self):
        # urllib reads the CA bundle when it builds its opener, once a process.
        urllib.request.install_opener(None)
        self.addCleanup(urllib.request.install_opener, None)

    def edge(self, tls=False):
        agents = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                agents.append(self.headers["User-Agent"])
                path, _, query = self.path.partition("?")
                if path == "/view/hls/live/index.m3u8":
                    token = "tkn-of-" + self.headers["User-Agent"].replace("/", "-")
                    body = f"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n1/index.m3u8?tkn={token}\n".encode()
                elif path == "/view/hls/live/1/index.m3u8" and query.startswith("tkn="):
                    body = b"#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:4\n#EXTINF:2,\n4.ts?" + query.encode() + b"\n"
                elif path == "/view/hls/live/1/4.ts" and query.startswith("tkn="):
                    body = TS
                else:
                    self.send_error(404)
                    return
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        server.handle_error = lambda *args: None
        scheme = "http"
        if tls:
            scheme, certs = "https", tempfile.TemporaryDirectory()
            self.addCleanup(certs.cleanup)
            self.ca = os.path.join(certs.name, "edge.crt")
            key = os.path.join(certs.name, "edge.key")
            subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=localhost",
                            "-addext", "subjectAltName=DNS:localhost", "-keyout", key, "-out", self.ca],
                           check=True, capture_output=True)
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(self.ca, key)
            server.socket = context.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return f"{scheme}://localhost:{server.server_address[1]}/view/hls/live/index.m3u8", agents

    def test_opens_its_own_session_from_the_master_playlist(self):
        master, agents = self.edge()
        viewer = uv.Viewer(master)
        out = viewer.poll()
        self.assertEqual([s["seq"] for s in out if "seq" in s], [4], out)
        self.assertEqual(len(set(agents)), 1, "one viewer is one User-Agent")
        self.assertIn("/view/hls/live/1/index.m3u8?tkn=", viewer.url)
        master_reads = len([s for s in out if s.get("bytes") and "seq" not in s])
        self.assertEqual(master_reads, 2, "the master and the media playlist are both delivered bytes")
        viewer.poll()
        self.assertEqual(len(agents), 4, "later reads stay on the media playlist")

    def test_never_shares_a_session_token_with_another_viewer(self):
        master, agents = self.edge()
        first, second = uv.Viewer(master), uv.Viewer(master)
        first.poll()
        second.poll()
        self.assertNotEqual(first.url, second.url)
        self.assertFalse([a for a in agents if a.startswith("Python-urllib")], "that is every other stack probe")

    def test_trusts_an_edge_through_the_system_ca_bundle(self):
        master, _ = self.edge(tls=True)
        with mock.patch.dict(os.environ, {"SSL_CERT_FILE": self.ca}):
            out = uv.Viewer(master).poll()
        self.assertEqual([s["seq"] for s in out if "seq" in s], [4], out)

    def test_refuses_an_edge_the_bundle_does_not_trust(self):
        master, _ = self.edge(tls=True)
        out = uv.Viewer(master).poll()
        self.assertIn("CERTIFICATE_VERIFY_FAILED", out[-1]["error"])
        self.assertFalse([s for s in out if "seq" in s])


class Continuity(unittest.TestCase):
    def test_advancing_across_the_update(self):
        got = samples(*((100 + 2 * n, n) for n in range(40)))
        self.assertEqual(uv.continuity(got, 120, 150, 180), [])

    def test_retried_failure_is_allowed(self):
        got = samples(*((100 + 2 * n, n) for n in range(40))) + [{"t": 131, "error": "URLError"}]
        self.assertEqual(uv.continuity(got, 120, 150, 180), [])

    def test_stall_fails(self):
        got = samples((100, 1), (110, 2), (140, 3), (142, 4), (144, 5), (146, 6))
        self.assertIn("no new media for 30 s", " ".join(uv.continuity(got, 105, 141, 148)))

    def test_viewer_that_stops_after_the_update_fails(self):
        got = samples(*((100 + 2 * n, n) for n in range(20)))
        self.assertIn("no new media for", " ".join(uv.continuity(got, 110, 130, 190)))

    def test_lost_segment_fails(self):
        got = samples((100, 1), (102, 2), (104, 4), (106, 5), (108, 6), (110, 7))
        self.assertIn("segment 2 was followed by 4", " ".join(uv.continuity(got, 101, 103, 111)))

    def test_restarted_playlist_fails(self):
        got = samples((100, 50), (102, 51), (104, 0), (106, 1), (108, 2))
        self.assertIn("segment 51 was followed by 0", " ".join(uv.continuity(got, 101, 103, 109)))

    def test_needs_media_on_both_sides_of_the_update(self):
        self.assertIn("before the update", " ".join(uv.continuity(samples((100, 1), (102, 2), (104, 3)), 99, 100, 105)))
        self.assertIn("after the update", " ".join(uv.continuity(samples((100, 1), (102, 2)), 101, 103, 104)))
        self.assertEqual(uv.continuity([], 1, 2, 3), ["the viewer received no media"])


class Accounting(unittest.TestCase):
    def setUp(self):
        self.samples = samples(*((1000 + 2 * n, n) for n in range(101)), size=10_000)
        self.row = {"session_id": "s1", "node_id": "edge-a", "duration_seconds": 205, "downloaded_bytes": 1_030_000,
                    "ended": 1210}

    def verdict(self, rows):
        return " ".join(uv.accounting(self.samples, rows, "edge-a", 1050, 1150))

    def test_one_session_with_the_viewers_time_and_bytes(self):
        # Other viewers of the stream resolved once and left.
        short = dict(self.row, session_id="probe", duration_seconds=11, downloaded_bytes=900, ended=1100)
        self.assertEqual(self.verdict([self.row, short]), "")

    def test_idle_time_before_the_close_is_not_watch_time(self):
        # Times from a v0.3.40 to v0.3.44 update. The session closed 19 s after
        # its last segment, so its end minus its duration falls after the start
        # of an update that began 5 s into the playback.
        viewer = samples(*((1000 + n, n) for n in range(176)), size=96_500)
        session = {"session_id": "s1", "node_id": "edge-a", "duration_seconds": 177,
                   "downloaded_bytes": 17_117_935, "ended": 1194}
        probes = [dict(session, session_id="p1", duration_seconds=6, downloaded_bytes=177_580, ended=1017),
                  dict(session, session_id="p2", duration_seconds=1, downloaded_bytes=196_545, ended=1172)]
        self.assertEqual(uv.accounting(viewer, [session, *probes], "edge-a", 1005, 1145), [])

    def test_session_that_restarts_early_in_the_update_fails(self):
        # The close allowance can still admit it; its missing time cannot pass.
        restarted = dict(self.row, duration_seconds=150, downloaded_bytes=750_000)
        self.assertIn("seconds", self.verdict([restarted]))

    def test_session_not_closed(self):
        self.assertIn("no session", self.verdict([]))

    def test_session_split_at_the_update(self):
        first = dict(self.row, duration_seconds=100, ended=1100, downloaded_bytes=500_000)
        second = dict(self.row, session_id="s2", duration_seconds=105, downloaded_bytes=530_000)
        self.assertIn("no session", self.verdict([first, second]))

    def test_session_counted_twice(self):
        self.assertIn("2 sessions", self.verdict([self.row, dict(self.row, session_id="s2")]))

    def test_wrong_node_time_and_bytes(self):
        self.assertIn("node", self.verdict([dict(self.row, node_id="edge-b")]))
        self.assertIn("seconds", self.verdict([dict(self.row, duration_seconds=400)]))
        self.assertIn("bytes", self.verdict([dict(self.row, downloaded_bytes=500_000)]))
        self.assertIn("bytes", self.verdict([dict(self.row, downloaded_bytes=2_000_000)]))


if __name__ == "__main__":
    unittest.main()
