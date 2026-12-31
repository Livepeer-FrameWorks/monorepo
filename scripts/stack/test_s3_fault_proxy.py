#!/usr/bin/env python3
"""Verify forwarding and the scope of the thumbnail fault fixture."""
import http.client
import http.server
import importlib.util
import pathlib
import socket
import threading
import time
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location("s3_proxy", pathlib.Path(__file__).with_name("s3-fault-proxy.py"))
proxy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(proxy)


MEDIA = bytes(i % 251 for i in range(512 * 1024))


class Backend(proxy.QuietHandler):
    def respond(self):
        if "/too-large/" in self.path:
            # A store refuses an oversized upload from its headers and closes.
            self.send_response(400)
            self.send_header("Content-Length", "14")
            self.end_headers()
            self.wfile.write(b"EntityTooLarge")
            self.wfile.flush()
            # Closing with unread data would reset the connection and lose the refusal.
            proxy.linger(self.connection)
            self.close_connection = True
            return
        if self.headers.get("Expect", "").lower() == "100-continue":
            self.wfile.write(b"HTTP/1.1 100 Continue\r\n\r\n")
            self.wfile.flush()
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        self.server.seen.append((self.command, self.path, dict(self.headers), body))
        if "/media/" in self.path and self.headers.get("Range"):
            start, end = (int(v) for v in self.headers["Range"].removeprefix("bytes=").split("-"))
            self.send_response(206)
            self.send_header("Content-Range", f"bytes {start}-{end}/{len(MEDIA)}")
            self.send_header("Content-Length", str(end - start + 1))
            self.end_headers()
            self.wfile.write(MEDIA[start:end + 1])
            return
        self.send_response(200)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"ok")

    do_GET = do_PUT = respond


class ProxyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.backend = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Backend)
        cls.backend.seen = []
        proxy.UPSTREAM = "127.0.0.1:" + str(cls.backend.server_port)
        cls.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), proxy.Proxy)
        for server in (cls.backend, cls.server):
            threading.Thread(target=server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        for server in (cls.server, cls.backend):
            server.shutdown()
            server.server_close()

    def setUp(self):
        proxy.FAULT.reset()
        proxy.EXPIRY.arm("")
        proxy.STALL.arm("")
        proxy.OUTAGE.arm("")
        proxy.KEY_ORDER.arm("")
        self.backend.seen.clear()

    def ranged(self, path, start, end, timeout=3, read=None):
        """Status and body bytes of a ranged GET; read caps how much is read
        before the connection is closed."""
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=timeout)
        try:
            connection.request("GET", path, headers={"Range": f"bytes={start}-{end}"})
            response = connection.getresponse()
            got = b""
            try:
                while not read or len(got) < read:
                    chunk = response.read1(read - len(got) if read else 65536)
                    if not chunk:
                        break
                    got += chunk
            except TimeoutError:
                pass
            return response.status, got
        finally:
            connection.close()

    def test_stall_holds_one_live_ranged_read_mid_body_and_records_its_resume(self):
        proxy.STALL.arm("abc123")
        path = "/bucket/vod/abc123/media/abc123.mkv?X-Amz-Signature=s"
        end = len(MEDIA) - 1
        # A reader that stops after 4 KiB on its own does not use the stall up.
        status, got = self.ranged(path, 0, end, read=4096)
        self.assertEqual((status, got), (206, MEDIA[:4096]))
        time.sleep(0.5)
        self.assertIsNone(proxy.STALL.snapshot()["stalled"])
        # Probes, sidecars and other artifacts pass untouched.
        self.assertEqual(self.ranged(path, 0, 0)[1], MEDIA[:1])
        self.assertEqual(self.ranged("/bucket/vod/abc123/media/abc123.dtsh", 0, end)[1], MEDIA)
        self.assertEqual(self.ranged("/bucket/vod/other/media/other.mkv", 0, end)[1], MEDIA)
        # A live reader gets STALL_AFTER bytes and then nothing.
        began = time.monotonic()
        status, got = self.ranged(path, 0, end, timeout=1)
        self.assertEqual(status, 206)
        self.assertEqual(got, MEDIA[:proxy.STALL_AFTER])
        self.assertGreaterEqual(time.monotonic() - began, 1)
        self.assertEqual(proxy.STALL.snapshot()["stalled"]["start"], 0)
        # The resume from inside the stalled range, and every later read, is served.
        self.assertEqual(self.ranged(path, 100_000, end)[1], MEDIA[100_000:])
        self.assertEqual(self.ranged(path, 0, end)[1], MEDIA)
        self.assertEqual(proxy.STALL.snapshot()["resumes"], [{"start": 100_000, "end": end}])

    def test_resume_delay_holds_resumes_and_stalls_fresh_reads_again(self):
        proxy.STALL.arm("abc123", 0.5)
        path = "/bucket/vod/abc123/media/abc123.mkv?X-Amz-Signature=s"
        end = len(MEDIA) - 1
        status, got = self.ranged(path, 0, end, timeout=1)
        self.assertEqual((status, got), (206, MEDIA[:proxy.STALL_AFTER]))
        # A resume is answered in full, after the delay.
        began = time.monotonic()
        self.assertEqual(self.ranged(path, 100_000, end)[1], MEDIA[100_000:])
        self.assertGreaterEqual(time.monotonic() - began, 0.5)
        # A fresh read of the range stalls at the same byte and counts as a
        # restart; one that leaves on its own does not.
        self.assertEqual(self.ranged(path, 0, end, read=4096)[1], MEDIA[:4096])
        time.sleep(0.5)
        self.assertEqual(proxy.STALL.snapshot()["restarts"], 0)
        self.assertEqual(self.ranged(path, 0, end, timeout=1)[1], MEDIA[:proxy.STALL_AFTER])
        snapshot = proxy.STALL.snapshot()
        self.assertEqual(snapshot["restarts"], 1)
        self.assertEqual(snapshot["resumes"], [{"start": 100_000, "end": end}])

    def get(self, path):
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=2)
        try:
            connection.request("GET", path)
            response = connection.getresponse()
            return response.status, response.read()
        finally:
            connection.close()

    def test_outage_holds_every_read_of_the_armed_byte_until_disarmed(self):
        proxy.OUTAGE.arm("artifacthash", at=100_000)

        def read(path, rng):
            connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=1)
            try:
                connection.request("GET", path, headers={"Range": rng})
                response = connection.getresponse()
                got = b""
                while chunk := response.read1(65536):
                    got += chunk
                return got, True
            except TimeoutError:
                return locals().get("got", b""), False
            finally:
                connection.close()

        path = "/media/artifacthash/artifacthash.mp4"
        for _ in range(3):
            self.assertEqual(read(path, "bytes=0-200000"), (MEDIA[:100_000], False))
            self.assertEqual(read(path, "bytes=100000-200000"), (b"", False))
        self.assertEqual(read(path, "bytes=0-99999"), (MEDIA[:100_000], True))
        self.assertEqual(read(path, "bytes=100001-200000"), (MEDIA[100_001:200_001], True))
        self.assertEqual(read("/media/other/other.mp4", "bytes=0-200000"), (MEDIA[:200_001], True))
        self.assertEqual(proxy.OUTAGE.snapshot()["held"], 6)
        proxy.OUTAGE.arm("")
        self.assertEqual(read(path, "bytes=0-200000"), (MEDIA[:200_001], True))

    def test_expiry_refuses_only_the_armed_artifacts_older_presigned_gets(self):
        proxy.EXPIRY.arm("abc123", before=1_760_259_600)  # 2025-10-12T09:00:00Z
        old = "X-Amz-Date=20251012T085959Z&X-Amz-Expires=900&X-Amz-Signature=s"
        new = "X-Amz-Date=20251012T090000Z&X-Amz-Expires=900&X-Amz-Signature=s"
        status, body = self.get("/bucket/vod/abc123/abc123.mkv?" + old)
        self.assertEqual(status, 403)
        self.assertIn(b"Request has expired", body)
        self.assertEqual(self.get("/bucket/vod/abc123/abc123.mkv?" + new)[0], 200)
        self.assertEqual(self.get("/bucket/vod/other/other.mkv?" + old)[0], 200)
        self.assertEqual(self.get("/bucket/vod/abc123/abc123.mkv")[0], 200)
        self.assertEqual(proxy.EXPIRY.snapshot()["refused"], 1)
        self.assertEqual(len(self.backend.seen), 3)
        proxy.EXPIRY.arm("")
        self.assertEqual(self.get("/bucket/vod/abc123/abc123.mkv?" + old)[0], 200)

    def request(self, path, timeout=2, headers=None, body=b"thumbnail"):
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=timeout)
        try:
            connection.request("PUT", path, body=body, headers=headers or {})
            response = connection.getresponse()
            self.assertEqual(response.status, 200)
            self.assertEqual(response.read(), b"ok")
        finally:
            connection.close()

    def test_signed_url_host_headers_and_body_are_preserved(self):
        path = "/bucket/thumbnails/a%20b/sprite.jpg?X-Amz-Signature=signature&partNumber=1"
        headers = {"Host": "s3:8080", "Authorization": "signed-header",
                   "x-amz-content-sha256": "digest", "Content-Type": "image/jpeg"}
        self.request(path, headers=headers)
        method, seen_path, seen_headers, body = self.backend.seen[0]
        self.assertEqual((method, seen_path, body), ("PUT", path, b"thumbnail"))
        for key, value in headers.items():
            self.assertEqual(seen_headers[key], value)

    def test_a_refusal_reaches_a_client_that_is_still_uploading(self):
        for sent in (0, 1 << 20):
            with self.subTest(sent=sent), \
                    socket.create_connection(("127.0.0.1", self.server.server_port), timeout=3) as client:
                client.sendall(b"PUT /bucket/too-large/object HTTP/1.1\r\nHost: s3:8080\r\n"
                               b"Content-Length: 67108864\r\n\r\n" + b"x" * sent)
                answer = b""
                while chunk := client.recv(65536):
                    answer += chunk
                    if answer.endswith(b"EntityTooLarge"):
                        break
                self.assertIn(b" 400 ", answer.split(b"\r\n", 1)[0])
                self.assertTrue(answer.endswith(b"EntityTooLarge"), answer[-200:])

    def test_a_large_body_is_forwarded_unchanged(self):
        body = MEDIA * 24 + b"end"
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=20)
        connection.request("PUT", "/bucket/large", body=body)
        self.assertEqual(connection.getresponse().status, 200)
        connection.close()
        self.assertEqual(self.backend.seen[0][3], body)

    def test_an_upload_that_expects_100_continue_is_forwarded(self):
        body = MEDIA * 4
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=5)
        connection.putrequest("PUT", "/bucket/expect")
        connection.putheader("Expect", "100-continue")
        connection.putheader("Content-Length", str(len(body)))
        connection.endheaders()
        # A client that gets no 100 Continue sends its body after a short wait.
        time.sleep(0.3)
        connection.send(body)
        self.assertEqual(connection.getresponse().status, 200)
        connection.close()
        self.assertEqual(self.backend.seen[0][3], body)

    def test_an_upload_the_client_abandons_gets_no_answer(self):
        with socket.create_connection(("127.0.0.1", self.server.server_port), timeout=3) as client:
            client.sendall(b"PUT /bucket/abandoned HTTP/1.1\r\nHost: s3:8080\r\n"
                           b"Content-Length: 1000\r\n\r\npartial")
            client.shutdown(socket.SHUT_WR)
            self.assertEqual(client.recv(65536), b"")

    def test_acceptance_is_recorded_before_forwarding_acknowledgement(self):
        proxy.FAULT.reset("artifact")
        observed = []
        send_response = proxy.Proxy.send_response_only

        def observe_response(handler, *args, **kwargs):
            observed.append([event["file"] for event in proxy.FAULT.snapshot()["events"]
                             if event["event"] == "accepted"])
            return send_response(handler, *args, **kwargs)

        with mock.patch.object(proxy.Proxy, "send_response_only", observe_response):
            self.request("/bucket/thumbnails/artifact/.staging/attempt/poster.jpg")
        self.assertEqual(observed, [["poster.jpg"]])

    def test_only_two_attempts_of_one_artifact_stall(self):
        proxy.FAULT.reset("artifact")
        path = "/bucket/thumbnails/artifact/.staging/attempt/"
        for _ in range(2):
            with self.assertRaises(TimeoutError):
                self.request(path + "sprite.jpg", timeout=0.1)
        self.request(path + "poster.jpg")
        self.request(path + "sprite.vtt")
        self.request("/bucket/thumbnails/other/.staging/attempt/sprite.jpg")
        self.request("/bucket/thumbnails/artifact/.staging/different/sprite.jpg")
        self.request(path + "sprite.jpg")
        self.assertEqual(len(self.backend.seen), 5)
        snapshot = proxy.FAULT.snapshot()
        self.assertEqual(snapshot["attempts"], 3)
        self.assertEqual(snapshot["attempt"], "attempt")
        self.assertEqual([e["file"] for e in snapshot["events"] if e["event"] == "accepted"],
                         ["poster.jpg", "sprite.vtt", "sprite.jpg"])
        proxy.FAULT.reset()
        self.request(path + "sprite.jpg")
        self.assertEqual(proxy.FAULT.snapshot()["events"], [])

    def test_copies_to_the_armed_key_apply_in_order_past_their_clients(self):
        proxy.KEY_ORDER.arm("4f0c-asset", "sprite.jpg", hold=0.6, service=0.05)
        copy = {"x-amz-copy-source": "/bucket/thumbnails/4f0c-asset/v/tok/sprite.jpg"}
        served = "/bucket/thumbnails/4f0c-asset/sprite.jpg"
        with self.assertRaises(TimeoutError):
            self.request(served, timeout=0.2, headers=copy, body=b"")
        started = time.monotonic()
        self.request(served, timeout=3, headers=copy, body=b"")
        self.assertGreater(time.monotonic() - started, 0.3)
        self.request("/bucket/thumbnails/4f0c-asset/poster.jpg", headers=copy, body=b"")
        self.request(served, body=b"thumbnail")
        snapshot = proxy.KEY_ORDER.snapshot()
        self.assertEqual(snapshot["max_queued"], 2)
        self.assertEqual(snapshot["queued"], 0)
        self.assertEqual(len(snapshot["copies"]), 2)
        self.assertTrue(all("landed" in c for c in snapshot["copies"]))
        self.assertEqual(sum(1 for m, p, _, _ in self.backend.seen if p == served and m == "PUT"), 3)



class AgeTest(unittest.TestCase):
    LISTING = (b"<ListBucketResult><Contents><Key>vod/t/orphan/orphan.mov.dtsh</Key>"
               b"<LastModified>2026-12-28T10:00:00.000Z</LastModified><Size>5</Size></Contents>"
               b"<Contents><Key>vod/t/fresh/fresh.mov.dtsh</Key>"
               b"<LastModified>2026-12-28T10:00:00.000Z</LastModified><Size>6</Size></Contents></ListBucketResult>")

    def tearDown(self):
        proxy.AGE.arm([], 0)

    def test_listing_time_stays_fixed_until_rearmed(self):
        with mock.patch.object(proxy.time, "time", return_value=1800000000) as clock:
            proxy.AGE.arm(["vod/t/orphan/"], 3 * 86400)
            listed = proxy.AGE.rewrite(self.LISTING)
            clock.return_value += 2
            self.assertEqual(listed, proxy.AGE.rewrite(self.LISTING))
            proxy.AGE.arm([], 0)
            self.assertEqual(self.LISTING, proxy.AGE.rewrite(self.LISTING))
            proxy.AGE.arm(["vod/t/orphan/"], 3 * 86400)
            self.assertNotEqual(listed, proxy.AGE.rewrite(self.LISTING))

    @mock.patch.object(proxy.time, "time", return_value=1800000000)
    def test_only_listed_objects_under_armed_prefixes_are_aged(self, _clock):
        proxy.AGE.arm(["vod/t/orphan/"], 3 * 86400)
        self.assertTrue(proxy.AGE.applies("GET", "/bucket?list-type=2&prefix=vod%2F"))
        self.assertFalse(proxy.AGE.applies("GET", "/bucket/vod/t/orphan/orphan.mov.dtsh"))
        self.assertFalse(proxy.AGE.applies("PUT", "/bucket?list-type=2"))
        body = proxy.AGE.rewrite(self.LISTING)
        orphan, fresh = body.split(b"</Contents>")[:2]
        self.assertNotIn(b"2026-12-28T10:00:00.000Z", orphan)
        stamp = time.strftime("%Y-%m-%d", time.gmtime(time.time() - 3 * 86400)).encode()
        self.assertIn(b"<LastModified>" + stamp, orphan)
        self.assertIn(b"2026-12-28T10:00:00.000Z", fresh)

    def test_a_disarmed_fixture_changes_no_listing(self):
        self.assertFalse(proxy.AGE.applies("GET", "/bucket?list-type=2"))


if __name__ == "__main__":
    unittest.main()
