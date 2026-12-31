#!/usr/bin/env python3
"""Forward real S3 traffic; stall two PUTs for one explicitly armed artifact;
expire one armed artifact's presigned GETs signed before the arming instant;
stall one armed artifact's ranged media GET mid-body, optionally holding every
resume of it back and stalling every fresh read of the same range again; keep
one armed artifact's media from being read past a byte until disarmed; apply
copies to one armed served thumbnail key in order, slowly, past their clients;
report the objects under armed key prefixes in bucket listings as written a set
number of seconds ago, as objects left behind long before.

Only the private control port can arm the fixtures. Paths, queries, Host and
signed headers reach the real backend unchanged. Neither presigned URLs nor
credentials are logged.
"""
import calendar
import hmac
import http.client
import http.server
import json
import os
import re
import select
import socket
import threading
import time
import urllib.parse


class Fault:
    def __init__(self):
        self.lock = threading.Lock()
        self.reset()

    def reset(self, artifact=""):
        with self.lock:
            self.artifact = artifact
            self.attempt = ""
            self.attempts = 0
            self.events = []
            self.epoch = time.monotonic()

    def begin(self, method, path):
        key = urllib.parse.unquote(urllib.parse.urlsplit(path).path)
        with self.lock:
            matched = (method == "PUT" and self.artifact
                       and f"/{self.artifact}/.staging/" in key)
            if not matched:
                return None, False
            attempt = key.split("/.staging/", 1)[1].split("/", 1)[0]
            if self.attempt and attempt != self.attempt:
                return None, False
            self.attempt = attempt
            name = key.rsplit("/", 1)[-1]
            stall = False
            if name == "sprite.jpg":
                self.attempts += 1
                stall = self.attempts <= 2
            self.events.append({"file": name, "event": "stalled" if stall else "started",
                                "at": time.monotonic() - self.epoch})
            return name, stall

    def accepted(self, name):
        if name is not None:
            with self.lock:
                self.events.append({"file": name, "event": "accepted",
                                    "at": time.monotonic() - self.epoch})

    def snapshot(self):
        with self.lock:
            return {"artifact": self.artifact, "attempt": self.attempt, "attempts": self.attempts,
                    "events": list(self.events)}


class Expiry:
    """Answers a presigned GET/HEAD for the armed artifact the way S3 answers
    an expired signature when its X-Amz-Date is before the arming second, as if
    every URL minted before then had reached its X-Amz-Expires."""

    def __init__(self):
        self.lock = threading.Lock()
        self.arm("")

    def arm(self, artifact, before=0):
        with self.lock:
            self.artifact = artifact
            self.before = before
            self.refused = 0
            self.passed = 0

    def refuses(self, method, path):
        if method not in ("GET", "HEAD"):
            return False
        parts = urllib.parse.urlsplit(path)
        query = urllib.parse.parse_qs(parts.query)
        if "X-Amz-Signature" not in query:
            return False
        with self.lock:
            if not self.artifact or self.artifact not in urllib.parse.unquote(parts.path):
                return False
            try:
                signed = calendar.timegm(time.strptime(query["X-Amz-Date"][0], "%Y%m%dT%H%M%SZ"))
            except (KeyError, ValueError):
                return False
            if signed < self.before:
                self.refused += 1
                return True
            self.passed += 1
            return False

    def snapshot(self):
        with self.lock:
            return {"artifact": self.artifact, "before": self.before,
                    "refused": self.refused, "passed": self.passed}


class Stall:
    """Stalls one ranged GET of the armed artifact's media mid-body: after
    STALL_AFTER bytes of the response it sends nothing more until the client
    gives up, the way a cold object-store read hangs. Only a response whose
    client is still reading at that point counts, so a reader that stops on its
    own (the relay's 4 KiB preflight) does not use the stall up. Requests that
    start inside the stalled range afterwards are recorded: only a resume of
    the stalled read starts there, block fetches start on block boundaries.

    With a resume delay the object store behaves like a cold read that is slow
    at one byte: every resume of the stalled read waits resume_delay seconds
    before it is answered, and every fresh read of the stalled range from its
    first byte stalls at the same byte again. Those fresh reads that a client
    kept reading are counted as restarts."""

    def __init__(self):
        self.lock = threading.Lock()
        self.arm("")

    def arm(self, artifact, resume_delay=0):
        with self.lock:
            self.artifact = artifact
            self.resume_delay = resume_delay
            self.stalled = None
            self.skipped = 0
            self.restarts = 0
            self.resumes = []

    def candidate(self, method, path, headers):
        """(stall range, delay): the requested (start, end) when this GET may
        stall, and the seconds to hold it back before forwarding it."""
        if method != "GET":
            return None, 0
        key = urllib.parse.unquote(urllib.parse.urlsplit(path).path)
        rng = headers.get("Range", "")
        with self.lock:
            if not self.artifact or self.artifact not in key or key.endswith(".dtsh"):
                return None, 0
            try:
                start, end = (int(v) for v in rng.removeprefix("bytes=").split("-", 1))
            except ValueError:
                return None, 0
            if self.stalled is not None:
                if self.stalled["start"] < start <= self.stalled["end"]:
                    self.resumes.append({"start": start, "end": end})
                    return None, self.resume_delay
                if self.resume_delay and start == self.stalled["start"]:
                    return (start, end), 0
                return None, 0
            if end - start + 1 <= 2 * STALL_AFTER:
                return None, 0
            return (start, end), 0

    def take(self, start, end, connection):
        """Claims the stall for this response unless its client already left."""
        time.sleep(0.3)
        if client_gone(connection):
            with self.lock:
                self.skipped += 1
            return False
        with self.lock:
            if self.stalled is None:
                self.stalled = {"start": start, "end": end, "sent": STALL_AFTER}
                return True
            if self.resume_delay and start == self.stalled["start"]:
                self.restarts += 1
                return True
            return False

    def snapshot(self):
        with self.lock:
            return {"artifact": self.artifact, "resume_delay": self.resume_delay,
                    "stalled": self.stalled, "skipped": self.skipped,
                    "restarts": self.restarts, "resumes": list(self.resumes)}


class Outage:
    """Keeps one armed artifact's media unreadable from byte `at` on, for as
    long as it is armed: a GET whose range holds that byte gets the bytes before
    it and then nothing, and one that starts there gets no answer at all."""

    def __init__(self):
        self.lock = threading.Lock()
        self.arm("")

    def arm(self, artifact, at=0):
        with self.lock:
            self.artifact = artifact
            self.at = at
            self.held = 0

    def limit(self, method, path, headers):
        """The number of body bytes this GET gets before it is held, or None."""
        key = urllib.parse.unquote(urllib.parse.urlsplit(path).path)
        with self.lock:
            if method != "GET" or not self.artifact or self.artifact not in key or key.endswith(".dtsh"):
                return None
            start, _, end = headers.get("Range", "bytes=0-").removeprefix("bytes=").partition("-")
            if not start.isdigit() or int(start) > self.at or (end.isdigit() and int(end) < self.at):
                return None
            self.held += 1
            return self.at - int(start)

    def snapshot(self):
        with self.lock:
            return {"artifact": self.artifact, "at": self.at, "held": self.held}


class KeyOrder:
    """Applies CopyObject requests to one armed served thumbnail key
    (thumbnails/<asset>/<file>) the way an object store does: one at a time in
    arrival order, each taking `service` seconds, the first one `hold` seconds,
    and each one finishing even after its client gave up on it. Records how
    many copies were queued on the key at once and when each one landed."""

    def __init__(self):
        self.lock = threading.Lock()
        self.order = threading.Lock()
        self.arm("")

    def arm(self, asset, file="sprite.jpg", hold=0, service=0):
        with self.lock:
            self.key = f"thumbnails/{asset}/{file}" if asset else ""
            self.hold = hold
            self.service = service
            self.held = False
            self.queued = 0
            self.max_queued = 0
            self.copies = []
            self.epoch = time.monotonic()

    def matches(self, method, path, headers):
        if method != "PUT" or not headers.get("x-amz-copy-source"):
            return False
        key = urllib.parse.unquote(urllib.parse.urlsplit(path).path).split("/", 2)[-1]
        with self.lock:
            return bool(self.key) and key == self.key

    def apply(self, forward):
        """Runs forward() in the key's order after the store's service time;
        returns forward()'s result."""
        with self.lock:
            self.queued += 1
            self.max_queued = max(self.max_queued, self.queued)
            copy = {"queued": time.monotonic() - self.epoch}
            self.copies.append(copy)
        with self.order:
            with self.lock:
                wait = self.service
                if not self.held:
                    self.held = True
                    wait = self.hold
                copy["started"] = time.monotonic() - self.epoch
            time.sleep(wait)
            try:
                return forward()
            finally:
                with self.lock:
                    self.queued -= 1
                    copy["landed"] = time.monotonic() - self.epoch

    def snapshot(self):
        with self.lock:
            return {"key": self.key, "hold": self.hold, "service": self.service,
                    "queued": self.queued, "max_queued": self.max_queued,
                    "now": time.monotonic() - self.epoch, "copies": [dict(c) for c in self.copies]}


class Age:
    """Bucket listings report the objects under the armed key prefixes as last
    modified `seconds` ago. Only ListObjects answers change; the objects do not."""

    LAST_MODIFIED = re.compile(rb"<LastModified>[^<]*</LastModified>")
    CONTENTS = re.compile(rb"<Contents>.*?</Contents>", re.S)
    KEY = re.compile(rb"<Key>([^<]*)</Key>")

    def __init__(self):
        self.lock = threading.Lock()
        self.arm([], 0)

    def arm(self, prefixes, seconds):
        with self.lock:
            self.prefixes = [p.encode() for p in prefixes]
            self.seconds = seconds
            # The dry run and its confirmation must see the same object versions.
            self.stamp = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime(time.time() - seconds)).encode()

    def applies(self, method, path):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(path).query)
        with self.lock:
            return method == "GET" and bool(self.prefixes) and query.get("list-type") == ["2"]

    def rewrite(self, body):
        with self.lock:
            prefixes, stamp = self.prefixes, self.stamp

        def entry(match):
            block = match.group(0)
            key = self.KEY.search(block)
            if key is None or not any(key.group(1).startswith(p) for p in prefixes):
                return block
            return self.LAST_MODIFIED.sub(b"<LastModified>" + stamp + b"</LastModified>", block)

        return self.CONTENTS.sub(entry, body)

    def snapshot(self):
        with self.lock:
            return {"prefixes": [p.decode() for p in self.prefixes], "seconds": self.seconds}


def client_gone(connection):
    readable, _, _ = select.select([connection], [], [], 0)
    if not readable:
        return False
    try:
        return not connection.recv(1, socket.MSG_PEEK)
    except OSError:
        return True


def linger(connection, limit=5):
    """Closing while the client is still uploading would reset the connection
    and could lose the response, so discard its upload until it stops."""
    deadline = time.monotonic() + limit
    try:
        connection.shutdown(socket.SHUT_WR)
        while (left := deadline - time.monotonic()) > 0:
            connection.settimeout(left)
            if not connection.recv(1 << 20):
                return
    except OSError:
        pass


def hold_until_client_leaves(connection, limit=90):
    deadline = time.monotonic() + limit
    while time.monotonic() < deadline:
        readable, _, _ = select.select([connection], [], [], 0.25)
        if readable and client_gone(connection):
            return


STALL_AFTER = 64 * 1024
FAULT = Fault()
EXPIRY = Expiry()
STALL = Stall()
OUTAGE = Outage()
KEY_ORDER = KeyOrder()
AGE = Age()
EXPIRED_BODY = (b'<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>'
                b'<Message>Request has expired</Message></Error>')
UPSTREAM = os.environ.get("STACK_S3_UPSTREAM", "s3-ceph:8080")
TOKEN = os.environ.get("SERVICE_TOKEN", "")
# Expect stays here too: the store's 100 Continue would look like an early answer.
HOP_HEADERS = {"connection", "expect", "keep-alive", "proxy-authenticate", "proxy-authorization",
               "te", "trailer", "transfer-encoding", "upgrade"}


class QuietHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass


class Control(QuietHandler):
    def handle_control(self):
        if not TOKEN or not hmac.compare_digest(self.headers.get("Authorization", ""), f"Bearer {TOKEN}"):
            self.send_error(403)
            return
        if self.command == "POST":
            try:
                payload = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
                for field in ("artifact", "expire_artifact", "stall_artifact", "outage_artifact"):
                    value = payload.get(field, "")
                    if not isinstance(value, str) or (value and not value.isalnum()):
                        raise ValueError("invalid artifact hash")
                resume_delay = payload.get("stall_resume_delay", 0)
                if isinstance(resume_delay, bool) or not isinstance(resume_delay, (int, float)) \
                        or not 0 <= resume_delay <= 30:
                    raise ValueError("invalid resume delay")
                outage_at = payload.get("outage_at", 0)
                if isinstance(outage_at, bool) or not isinstance(outage_at, int) or outage_at < 0:
                    raise ValueError("invalid outage position")
                order = payload.get("copy_order")
                age = payload.get("age")
                if age is not None:
                    prefixes, seconds = age.get("prefixes", []), age.get("seconds", 0)
                    if not isinstance(prefixes, list) or len(prefixes) > 64 \
                            or any(not isinstance(p, str) or not p or len(p) > 512 for p in prefixes) \
                            or isinstance(seconds, bool) or not isinstance(seconds, int) or not 0 <= seconds <= 400 * 86400:
                        raise ValueError("invalid age fixture")
                if order is not None:
                    asset, file = order.get("asset", ""), order.get("file", "sprite.jpg")
                    hold, service = order.get("hold", 0), order.get("service", 0)
                    if not isinstance(asset, str) or (asset and not asset.replace("-", "").isalnum()) \
                            or file not in ("poster.jpg", "sprite.jpg", "sprite.vtt") \
                            or any(isinstance(v, bool) or not isinstance(v, (int, float)) for v in (hold, service)) \
                            or not 0 <= hold <= 120 or not 0 <= service <= 10:
                        raise ValueError("invalid copy order")
                if "artifact" in payload:
                    FAULT.reset(payload["artifact"])
                if "expire_artifact" in payload:
                    EXPIRY.arm(payload["expire_artifact"], int(time.time()))
                if "stall_artifact" in payload:
                    STALL.arm(payload["stall_artifact"], resume_delay)
                if "outage_artifact" in payload:
                    OUTAGE.arm(payload["outage_artifact"], outage_at)
                if order is not None:
                    KEY_ORDER.arm(asset, file, hold, service)
                if age is not None:
                    AGE.arm(prefixes, seconds)
            except (ValueError, TypeError, AttributeError):
                self.send_error(400)
                return
        body = json.dumps({**FAULT.snapshot(), "expiry": EXPIRY.snapshot(),
                           "stall": STALL.snapshot(), "outage": OUTAGE.snapshot(), "copy_order": KEY_ORDER.snapshot(),
                           "age": AGE.snapshot()}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_GET = do_POST = handle_control


class Proxy(QuietHandler):
    def body(self):
        if self.headers.get("Transfer-Encoding", "").lower() != "chunked":
            return self.rfile.read(int(self.headers.get("Content-Length", "0")))
        chunks = []
        while True:
            size = int(self.rfile.readline().split(b";", 1)[0], 16)
            if size == 0:
                while self.rfile.readline() not in (b"\r\n", b"\n", b""):
                    pass
                return b"".join(chunks)
            chunks.append(self.rfile.read(size))
            self.rfile.read(2)

    def send_body(self, upstream):
        """Passes the body on as it arrives. Stops at an early answer, which a
        store gives when it refuses an upload from its headers. Returns whether
        the whole body was passed on."""
        left = int(self.headers.get("Content-Length", "0"))
        # Reading the headers may have buffered the start of the body. The
        # connection closes after this request, so the rest bypasses rfile.
        self.connection.setblocking(False)
        pending = memoryview(self.rfile.read(min(left, len(self.rfile.peek(1) or b""))) or b"")
        self.connection.setblocking(True)
        left -= len(pending)
        while pending or left:
            sources = [upstream] if pending else [upstream, self.connection]
            readable, writable, _ = select.select(sources, [upstream] if pending else [], [], 120)
            if upstream in readable:
                return False
            if writable:
                pending = pending[upstream.send(pending):]
            elif readable:
                chunk = self.connection.recv(min(left, 1 << 20))
                if not chunk:
                    raise ConnectionAbortedError("the client abandoned its upload")
                pending, left = memoryview(chunk), left - len(chunk)
            else:
                raise TimeoutError("the upload made no progress")
        return True

    def forward(self):
        # A chunked body has no length to send ahead, so it is read in full.
        chunked = bool(self.headers.get("Transfer-Encoding"))
        data = self.body() if chunked else None
        if EXPIRY.refuses(self.command, self.path):
            self.send_response_only(403, "Forbidden")
            self.send_header("Content-Type", "application/xml")
            self.send_header("Content-Length", str(len(EXPIRED_BODY)))
            self.send_header("Connection", "close")
            self.end_headers()
            if self.command != "HEAD":
                self.wfile.write(EXPIRED_BODY)
            self.close_connection = True
            return
        name, stall = FAULT.begin(self.command, self.path)
        if stall:
            if data is None:
                self.body()
            # Do not commit the PUT. Wait until the client's own per-attempt
            # deadline closes its connection, allowing sibling requests to run.
            deadline = time.monotonic() + 90
            while time.monotonic() < deadline:
                readable, _, _ = select.select([self.connection], [], [], 0.25)
                if readable:
                    try:
                        if not self.connection.recv(1, socket.MSG_PEEK):
                            break
                    except OSError:
                        break
            self.close_connection = True
            return
        if KEY_ORDER.matches(self.command, self.path, self.headers):
            self.forward_ordered_copy(self.body() if data is None else data)
            return
        outage = OUTAGE.limit(self.command, self.path, self.headers)
        if outage == 0:
            hold_until_client_leaves(self.connection)
            self.close_connection = True
            return
        stall_range, delay = STALL.candidate(self.command, self.path, self.headers)
        if delay:
            time.sleep(delay)
        connection = http.client.HTTPConnection(UPSTREAM, timeout=120)
        try:
            headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP_HEADERS}
            if chunked:
                headers["Content-Length"] = str(len(data))
            connection.request(self.command, self.path, body=data, headers=headers)
            complete = chunked or self.send_body(connection.sock)
            response = connection.getresponse()
            if 200 <= response.status < 300:
                FAULT.accepted(name)
            if response.status == 200 and AGE.applies(self.command, self.path):
                listing = AGE.rewrite(response.read())
                self.send_response_only(response.status, response.reason)
                for key, value in response.getheaders():
                    if key.lower() not in HOP_HEADERS and key.lower() not in ("content-length", "transfer-encoding"):
                        self.send_header(key, value)
                self.send_header("Content-Length", str(len(listing)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(listing)
                return
            self.send_response_only(response.status, response.reason)
            for key, value in response.getheaders():
                if key.lower() not in HOP_HEADERS:
                    self.send_header(key, value)
            self.send_header("Connection", "close")
            self.end_headers()
            if self.command != "HEAD":
                if outage and response.status in (200, 206):
                    while outage and (chunk := response.read(min(outage, 65536))):
                        self.wfile.write(chunk)
                        outage -= len(chunk)
                    self.wfile.flush()
                    hold_until_client_leaves(self.connection)
                    return
                if stall_range is not None and response.status == 206:
                    self.wfile.write(response.read(STALL_AFTER))
                    self.wfile.flush()
                    if STALL.take(*stall_range, self.connection):
                        hold_until_client_leaves(self.connection)
                        return
                while chunk := response.read(65536):
                    self.wfile.write(chunk)
            if not complete:
                self.wfile.flush()
                linger(self.connection)
        except (OSError, http.client.HTTPException):
            self.close_connection = True
        finally:
            connection.close()
            self.close_connection = True

    def forward_ordered_copy(self, data):
        """A copy to the armed key reaches the backend in the key's order and
        completes there whether or not this client is still waiting."""
        headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP_HEADERS}

        def upstream():
            connection = http.client.HTTPConnection(UPSTREAM, timeout=120)
            try:
                connection.request(self.command, self.path, body=data, headers=headers)
                response = connection.getresponse()
                return response.status, response.reason, response.getheaders(), response.read()
            except (OSError, http.client.HTTPException):
                return None
            finally:
                connection.close()

        result = KEY_ORDER.apply(upstream)
        self.close_connection = True
        if result is None:
            return
        status, reason, response_headers, body = result
        try:
            self.send_response_only(status, reason)
            for key, value in response_headers:
                if key.lower() not in HOP_HEADERS:
                    self.send_header(key, value)
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(body)
        except OSError:
            pass

    do_GET = do_HEAD = do_PUT = do_POST = do_DELETE = do_OPTIONS = forward


def main():
    if not TOKEN:
        raise SystemExit("s3-fault-proxy needs SERVICE_TOKEN for its private control port")
    control = http.server.ThreadingHTTPServer(("0.0.0.0", 18881), Control)
    threading.Thread(target=control.serve_forever, daemon=True).start()
    http.server.ThreadingHTTPServer(("0.0.0.0", 8080), Proxy).serve_forever()


if __name__ == "__main__":
    main()
