#!/usr/bin/env python3
"""HTTP fixture for the stack's pull source boundary scenario.

Appends one JSON line to --log for every accepted connection and every request,
so an empty log means nothing connected. The log may be truncated while serving.

With --root it serves the files below that directory, and:
  <path>            answers 302 when <path>.redirect exists; its text is the target
  <dir>/live.m3u8   a live playlist of <root>/media/<n>.ts, one segment per
                    SEGMENT_SECONDS from its first request
  <dir>/hop/<n>.ts  answers 302 to /media/<n>.ts
Without --root every path answers plain text.
"""

import argparse
import http.server
import json
import pathlib
import re
import signal
import sys
import threading
import time
import urllib.parse

SEGMENT_SECONDS = 2
WINDOW = 6
TYPES = {".m3u8": "application/vnd.apple.mpegurl", ".ts": "video/mp2t", ".txt": "text/plain"}
HOP = re.compile(r"^/.*/hop/(\d+)\.ts$")


def live_playlist(elapsed, total):
    """The playlist after elapsed seconds: at most WINDOW of the total segments."""
    end = min(total, WINDOW + int(elapsed // SEGMENT_SECONDS))
    start = max(0, end - WINDOW)
    lines = ["#EXTM3U", "#EXT-X-VERSION:3", f"#EXT-X-TARGETDURATION:{SEGMENT_SECONDS}", f"#EXT-X-MEDIA-SEQUENCE:{start}"]
    for number in range(start, end):
        lines += [f"#EXTINF:{SEGMENT_SECONDS}.0,", f"hop/{number}.ts"]
    return "\n".join(lines) + "\n"


class Server(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, address, log, root=None):
        self.log = pathlib.Path(log)
        self.root = pathlib.Path(root).resolve() if root else None
        self.total = len(list((self.root / "media").glob("*.ts"))) if self.root else 0
        self.lock = threading.Lock()
        self.started = {}
        self.log.touch()
        super().__init__(address, Handler)

    def record(self, **event):
        # Opened for each line, so a truncated log starts again at its beginning.
        with self.lock, self.log.open("a") as out:
            out.write(json.dumps(event) + "\n")

    def get_request(self):
        connection, address = super().get_request()
        self.record(event="connection", peer=address[0])
        return connection, address

    def live(self, path):
        with self.lock:
            first = self.started.setdefault(path, time.monotonic())
        return live_playlist(time.monotonic() - first, self.total)


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def answer(self, status, body=b"", kind="text/plain", location=None):
        self.send_response(status)
        if location:
            self.send_header("Location", location)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        server = self.server
        path = urllib.parse.unquote(urllib.parse.urlsplit(self.path).path)
        server.record(event="request", method=self.command, path=path, peer=self.client_address[0])
        if server.root is None:
            return self.answer(200, b"stack pull source canary\n")
        target = (server.root / path.lstrip("/")).resolve()
        if not target.is_relative_to(server.root):
            return self.answer(404)
        redirect = target.with_name(target.name + ".redirect")
        if redirect.is_file():
            return self.answer(302, location=redirect.read_text().strip())
        hop = HOP.match(path)
        if hop:
            return self.answer(302, location=f"/media/{hop[1]}.ts")
        if target.name == "live.m3u8":
            return self.answer(200, server.live(path).encode(), TYPES[".m3u8"])
        if target.is_file() and target.suffix in TYPES:
            return self.answer(200, target.read_bytes(), TYPES[target.suffix])
        return self.answer(404)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--bind", required=True)
    parser.add_argument("--port-file", required=True, help="where to write the free port the server took")
    parser.add_argument("--log", required=True)
    parser.add_argument("--root")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, lambda *_args: sys.exit(0))
    with Server((args.bind, 0), args.log, args.root) as server:
        pathlib.Path(args.port_file).write_text(str(server.server_port))
        server.serve_forever()


if __name__ == "__main__":
    main()
