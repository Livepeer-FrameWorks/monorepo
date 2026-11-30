#!/usr/bin/env python3
"""One HLS viewer that stays on its playback session while its edge updates.

watch:      opens a playback session from a master playlist, follows its media
            playlist and prints one JSON sample per segment, playlist read or
            failure.
continuity: checks that the viewer's media advanced across the update.
accounting: checks the final session rows (JSONEachRow on stdin) against what
            the viewer received.
"""

import argparse
import json
import sys
import time
import urllib.parse
import urllib.request
import uuid

# A player holding a few 2 s segments plays through a gap of this length.
MAX_GAP_SECONDS = 15
# Segments the viewer must read once the update has finished.
MIN_SEGMENTS_AFTER = 3
# A session counts a second per loop while a connection reported within the
# last 10 s, and it closes up to 15 s after its last report.
DURATION_SHORT = 0.10
DURATION_LONG_SECONDS = 30
# A session's end is when it closed. Its duration leaves out the idle time
# before that, so its end minus its duration is later than its start.
CLOSE_IDLE_SECONDS = 30
# Mist counts headers as well as bodies, and samples a connection's counters.
BYTES_SHORT = 0.05
BYTES_LONG = 0.10


class Viewer:
    """A viewer with its own Mist session. Mist derives the token of a viewer
    that brings none from its User-Agent and the serving process, and the edge's
    Caddy shares those processes between viewers. So the viewer opens its
    session itself, with a User-Agent no other viewer on its address sends."""

    def __init__(self, url):
        self.url = url
        self.last = None
        self.agent = f"fw-stack-update-viewer/{uuid.uuid4()}"

    def get(self, url):
        with urllib.request.urlopen(urllib.request.Request(url, headers={"User-Agent": self.agent}), timeout=8) as r:
            return r.read()

    def poll(self):
        """Reads the playlist and every segment newer than the last one read,
        or only the newest segment on the first read."""
        out = []
        try:
            body = self.get(self.url)
            out.append({"t": time.time(), "bytes": len(body)})
            if b"#EXT-X-STREAM-INF" in body:
                variant = next(line.strip() for line in body.decode("utf-8", "replace").splitlines()
                               if line.strip() and not line.startswith("#"))
                self.url = urllib.parse.urljoin(self.url, variant)
                body = self.get(self.url)
                out.append({"t": time.time(), "bytes": len(body)})
            first, segments = 0, []
            for line in body.decode("utf-8", "replace").splitlines():
                if line.startswith("#EXT-X-MEDIA-SEQUENCE:"):
                    first = int(line.split(":")[1])
                elif line.strip() and not line.startswith("#"):
                    segments.append(line.strip())
            listed = list(enumerate(segments, first))
            if self.last is None:
                wanted = listed[-1:]
            elif listed and listed[-1][0] < self.last:
                # The playlist restarted; reading it again shows the restart.
                wanted = listed
            else:
                wanted = [(seq, uri) for seq, uri in listed if seq > self.last]
            for seq, uri in wanted:
                data = self.get(urllib.parse.urljoin(self.url, uri))
                if len(data) < 3 * 188 or any(data[i] != 0x47 for i in (0, 188, 376)):
                    out.append({"t": time.time(), "bytes": len(data), "error": f"segment {seq} is not TS"})
                    break
                out.append({"t": time.time(), "bytes": len(data), "seq": seq})
                self.last = seq
        except Exception as e:  # any failure is a sample; the viewer retries like a player
            out.append({"t": time.time(), "error": f"{type(e).__name__}: {str(e)[:120]}"})
        return out


def continuity(samples, update_from, update_to, now):
    """What broke the viewer's playback, or an empty list."""
    media = [s for s in samples if "seq" in s]
    if not media:
        return ["the viewer received no media"]
    problems = []
    if media[0]["t"] >= update_from:
        problems.append("the viewer received no media before the update started")
    if sum(s["t"] > update_to for s in media) < MIN_SEGMENTS_AFTER:
        problems.append(f"the viewer received fewer than {MIN_SEGMENTS_AFTER} segments after the update")
    for a, b in zip(media, media[1:]):
        if b["seq"] != a["seq"] + 1:
            problems.append(f"segment {a['seq']} was followed by {b['seq']}")
    times = [s["t"] for s in media] + [now]
    for a, b in zip(times, times[1:]):
        if b - a > MAX_GAP_SECONDS:
            problems.append(f"no new media for {b - a:.0f} s")
    return problems


def accounting(samples, rows, node, update_from, update_to):
    """How the final session rows differ from the viewer's playback, or an
    empty list. The stream's other viewers never span the whole update."""
    received = [s for s in samples if s.get("bytes")]
    if not received:
        return ["the viewer received nothing"]
    spanning = [r for r in rows
                if int(r["ended"]) >= update_to
                and int(r["ended"]) - int(r["duration_seconds"]) - CLOSE_IDLE_SECONDS <= update_from]
    if not spanning:
        return [f"no session spans the update ({len(rows)} closed sessions on the stream)"]
    if len(spanning) > 1:
        return [f"{len(spanning)} sessions span the update, want the viewer's one"]
    row, problems = spanning[0], []
    if row["node_id"] != node:
        problems.append(f"the session closed on node {row['node_id']}, want {node}")
    watched = received[-1]["t"] - received[0]["t"]
    seconds = int(row["duration_seconds"])
    if not watched * (1 - DURATION_SHORT) <= seconds <= watched + DURATION_LONG_SECONDS:
        problems.append(f"the session has {seconds} seconds, the viewer watched {watched:.0f}")
    size, counted = sum(s["bytes"] for s in received), int(row["downloaded_bytes"])
    if not size * (1 - BYTES_SHORT) <= counted <= size * (1 + BYTES_LONG):
        problems.append(f"the session has {counted} bytes, the viewer received {size}")
    return problems


def read_samples(path):
    out = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            try:
                out.append(json.loads(line))
            except ValueError:
                continue  # the line the viewer was writing when it stopped
    return out


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    p = sub.add_parser("watch")
    p.add_argument("url", help="master playlist")
    for name in ("continuity", "accounting"):
        p = sub.add_parser(name)
        p.add_argument("samples")
        p.add_argument("--from", dest="update_from", type=float, required=True)
        p.add_argument("--to", dest="update_to", type=float, required=True)
        if name == "accounting":
            p.add_argument("--node", required=True)
    args = parser.parse_args()
    if args.command == "watch":
        viewer = Viewer(args.url)
        while True:
            for sample in viewer.poll():
                print(json.dumps(sample), flush=True)
            time.sleep(1)
    samples = read_samples(args.samples)
    if args.command == "continuity":
        problems = continuity(samples, args.update_from, args.update_to, time.time())
    else:
        rows = [json.loads(line) for line in sys.stdin if line.strip()]
        problems = accounting(samples, rows, args.node, args.update_from, args.update_to)
    for problem in problems:
        print(f"    {problem}")
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
