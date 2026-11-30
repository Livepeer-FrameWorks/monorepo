#!/usr/bin/env python3
"""Check the pull source fixture's answers and its connection log."""
import http.client
import json
import pathlib
import socket
import tempfile
import threading
import time
import unittest

import pull_source_server


class PullSourceServerTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="fw-pull-source-")
        self.addCleanup(directory.cleanup)
        self.work = pathlib.Path(directory.name)
        self.root = self.work / "root"
        (self.root / "media").mkdir(parents=True)
        for number in range(10):
            (self.root / "media" / f"{number}.ts").write_bytes(b"segment %d" % number)
        self.log = self.work / "log"

    def start(self, root=None):
        server = pull_source_server.Server(("127.0.0.1", 0), self.log, root)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return server.server_port

    def get(self, port, path, method="GET"):
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
        self.addCleanup(connection.close)
        connection.request(method, path)
        response = connection.getresponse()
        return response.status, response.read(), response.getheader("Location")

    def events(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()]

    def test_without_a_root_every_path_is_answered_and_logged(self):
        port = self.start()
        self.assertEqual(self.get(port, "/case/key.bin?x=1")[:2], (200, b"stack pull source canary\n"))
        self.assertEqual([event["event"] for event in self.events()], ["connection", "request"])
        self.assertEqual(self.events()[1]["path"], "/case/key.bin")

    def test_a_connection_without_a_request_is_logged(self):
        port = self.start()
        socket.create_connection(("127.0.0.1", port), timeout=5).close()
        deadline = time.monotonic() + 5
        while not self.events() and time.monotonic() < deadline:
            time.sleep(0.02)
        self.assertEqual(self.events(), [{"event": "connection", "peer": "127.0.0.1"}])

    def test_a_truncated_log_only_has_later_events(self):
        port = self.start()
        self.get(port, "/before")
        self.log.write_text("")
        self.get(port, "/after")
        self.assertEqual([event.get("path") for event in self.events()], [None, "/after"])

    def test_redirects_hops_and_files(self):
        (self.root / "start.m3u8.redirect").write_text("http://127.0.0.1:1/away\n")
        port = self.start(self.root)
        self.assertEqual(self.get(port, "/start.m3u8")[::2], (302, "http://127.0.0.1:1/away"))
        self.assertEqual(self.get(port, "/a/hop/7.ts")[::2], (302, "/media/7.ts"))
        self.assertEqual(self.get(port, "/media/7.ts")[:2], (200, b"segment 7"))
        self.assertEqual(self.get(port, "/media/7.ts", "HEAD")[:2], (200, b""))
        self.assertEqual(self.get(port, "/missing.ts")[0], 404)

    def test_files_outside_the_root_are_not_served(self):
        (self.work / "outside.txt").write_text("outside")
        port = self.start(self.root)
        for path in ("/../outside.txt", "/%2e%2e/outside.txt"):
            with self.subTest(path=path):
                self.assertEqual(self.get(port, path)[:2], (404, b""))

    def test_live_playlist_slides_and_stops_at_the_last_segment(self):
        def window(elapsed):
            lines = pull_source_server.live_playlist(elapsed, 10).splitlines()
            return lines[3], [line for line in lines if not line.startswith("#")]

        self.assertEqual(window(0), ("#EXT-X-MEDIA-SEQUENCE:0", [f"hop/{n}.ts" for n in range(6)]))
        self.assertEqual(window(4), ("#EXT-X-MEDIA-SEQUENCE:2", [f"hop/{n}.ts" for n in range(2, 8)]))
        self.assertEqual(window(1000), ("#EXT-X-MEDIA-SEQUENCE:4", [f"hop/{n}.ts" for n in range(4, 10)]))
        self.assertNotIn("ENDLIST", pull_source_server.live_playlist(1000, 10))

    def test_each_live_path_starts_at_its_first_request(self):
        port = self.start(self.root)
        for path in ("/one/live.m3u8", "/two/live.m3u8"):
            with self.subTest(path=path):
                self.assertIn(b"#EXT-X-MEDIA-SEQUENCE:0\n", self.get(port, path)[1])


if __name__ == "__main__":
    unittest.main()
