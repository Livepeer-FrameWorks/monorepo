#!/usr/bin/env python3
"""Checks update_viewer.py: what it records of a served live playlist, and the
verdicts scenario 09 takes from its samples."""

import http.server
import os
import sys
import threading
import unittest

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
