#!/usr/bin/env python3
"""Publish an FLV file over RTMP whose audio and video can pause while data keeps flowing.

usage: rtmp_pause_publisher.py <rtmp://host:port/app/key> <file.flv> <seconds>

Sends onMetaData once, the file's audio and video tags in real time (looped), and an
onTextData data tag every second. SIGUSR1 stops the audio and video while the data tags go
on over the same connection; SIGUSR2 resumes them from the next video keyframe, after the
sequence headers again. FFmpeg cannot do this: its muxer holds a data stream back while its
other streams send nothing. Exits 0 after <seconds> or on SIGTERM, and 1 when the server
closes the connection or refuses the publish.
"""

import os
import random
import signal
import socket
import struct
import sys
import threading
import time
import urllib.parse

CHUNK = 4096
PUBLISH_WAIT = 30


def amf_encode(value):
    if value is None:
        return b"\x05"
    if isinstance(value, bool):
        return b"\x01" + (b"\x01" if value else b"\x00")
    if isinstance(value, (int, float)):
        return b"\x00" + struct.pack(">d", float(value))
    if isinstance(value, str):
        data = value.encode()
        return b"\x02" + struct.pack(">H", len(data)) + data
    if isinstance(value, dict):
        out = b"\x03"
        for key, item in value.items():
            name = key.encode()
            out += struct.pack(">H", len(name)) + name + amf_encode(item)
        return out + b"\x00\x00\x09"
    raise TypeError(type(value))


def amf_decode(data):
    """The AMF0 values of a message, as far as they parse."""
    values, pos = [], 0

    def one(pos):
        marker = data[pos]
        pos += 1
        if marker == 0x00:
            return struct.unpack(">d", data[pos:pos + 8])[0], pos + 8
        if marker == 0x01:
            return data[pos] != 0, pos + 1
        if marker == 0x02:
            size = struct.unpack(">H", data[pos:pos + 2])[0]
            return data[pos + 2:pos + 2 + size].decode(errors="replace"), pos + 2 + size
        if marker in (0x03, 0x08):
            if marker == 0x08:
                pos += 4
            obj = {}
            while data[pos:pos + 3] != b"\x00\x00\x09":
                size = struct.unpack(">H", data[pos:pos + 2])[0]
                key = data[pos + 2:pos + 2 + size].decode(errors="replace")
                obj[key], pos = one(pos + 2 + size)
            return obj, pos + 3
        if marker in (0x05, 0x06):
            return None, pos
        raise ValueError(marker)

    try:
        while pos < len(data):
            value, pos = one(pos)
            values.append(value)
    except (ValueError, IndexError, struct.error):
        pass
    return values


def flv_tags(path):
    """The (type, timestamp, payload) tags of an FLV file."""
    with open(path, "rb") as handle:
        data = handle.read()
    pos = struct.unpack(">I", data[5:9])[0] + 4
    tags = []
    while pos + 11 <= len(data):
        kind = data[pos]
        size = int.from_bytes(data[pos + 1:pos + 4], "big")
        stamp = int.from_bytes(data[pos + 4:pos + 7], "big") | (data[pos + 7] << 24)
        payload = data[pos + 11:pos + 11 + size]
        pos += 11 + size + 4
        if kind in (8, 9) and payload:
            tags.append((kind, stamp, payload))
    return tags


def is_header(kind, payload):
    return len(payload) > 1 and payload[1] == 0 and ((kind == 9 and payload[0] & 0x0F == 7) or (kind == 8 and payload[0] >> 4 == 10))


def is_keyframe(kind, payload):
    return kind == 9 and payload[0] >> 4 == 1 and not is_header(kind, payload)


class Connection:
    def __init__(self, url, sock=None):
        parsed = urllib.parse.urlparse(url)
        path = parsed.path.lstrip("/").split("/", 1)
        self.app, self.key = path[0], path[1] if len(path) > 1 else ""
        self.tc_url = f"rtmp://{parsed.hostname}:{parsed.port or 1935}/{self.app}"
        self.sock = sock or socket.create_connection((parsed.hostname, parsed.port or 1935), timeout=PUBLISH_WAIT)
        self.lock = threading.Lock()
        self.messages = []
        self.closed = threading.Event()
        self.arrived = threading.Condition()

    def handshake(self):
        c1 = struct.pack(">II", int(time.time()) & 0xFFFFFFFF, 0) + random.randbytes(1528)
        self.sock.sendall(b"\x03" + c1)
        s0s1s2 = self.recv_exact(1 + 1536 + 1536)
        self.sock.sendall(s0s1s2[1:1537])

    def recv_exact(self, size):
        out = b""
        while len(out) < size:
            part = self.sock.recv(size - len(out))
            if not part:
                raise ConnectionError("the server closed the connection")
            out += part
        return out

    def send(self, csid, kind, stamp, payload, stream=0):
        """One message as a type 0 chunk and type 3 continuations."""
        extended = stamp >= 0xFFFFFF
        head = struct.pack(">B", csid) + (min(stamp, 0xFFFFFF)).to_bytes(3, "big") + len(payload).to_bytes(3, "big")
        head += bytes([kind]) + struct.pack("<I", stream)
        ext = struct.pack(">I", stamp) if extended else b""
        out = head + ext + payload[:CHUNK]
        for offset in range(CHUNK, len(payload), CHUNK):
            out += bytes([0xC0 | csid]) + ext + payload[offset:offset + CHUNK]
        with self.lock:
            self.sock.sendall(out)

    def read_loop(self):
        """Reads the server's messages; a closed connection ends the publisher."""
        chunk_size, states = 128, {}
        try:
            while True:
                first = self.recv_exact(1)[0]
                fmt, csid = first >> 6, first & 0x3F
                if csid == 0:
                    csid = 64 + self.recv_exact(1)[0]
                elif csid == 1:
                    low, high = self.recv_exact(2)
                    csid = 64 + low + high * 256
                state = states.setdefault(csid, {"stamp": 0, "length": 0, "kind": 0, "stream": 0, "body": b"", "ext": False})
                if fmt < 3:
                    header = self.recv_exact((11, 7, 3)[fmt])
                    stamp = int.from_bytes(header[0:3], "big")
                    if fmt < 2:
                        state["length"] = int.from_bytes(header[3:6], "big")
                        state["kind"] = header[6]
                    if fmt == 0:
                        state["stream"] = struct.unpack("<I", header[7:11])[0]
                    state["ext"] = stamp == 0xFFFFFF
                if state["ext"]:
                    self.recv_exact(4)
                take = min(chunk_size, state["length"] - len(state["body"]))
                state["body"] += self.recv_exact(take)
                if len(state["body"]) < state["length"]:
                    continue
                body, state["body"] = state["body"], b""
                if state["kind"] == 1 and len(body) >= 4:
                    chunk_size = struct.unpack(">I", body[:4])[0] & 0x7FFFFFFF
                else:
                    self.handle(state["kind"], body)
        except (OSError, ConnectionError):
            pass
        self.closed.set()
        with self.arrived:
            self.arrived.notify_all()

    def handle(self, kind, body):
        if kind in (18, 20):
            with self.arrived:
                self.messages.append(amf_decode(body))
                self.arrived.notify_all()

    def wait_for(self, match):
        deadline = time.monotonic() + PUBLISH_WAIT
        with self.arrived:
            while True:
                for message in self.messages:
                    if match(message):
                        return message
                left = deadline - time.monotonic()
                if left <= 0 or self.closed.is_set():
                    return None
                self.arrived.wait(left)


def status_code(message):
    return next((value.get("code") for value in message if isinstance(value, dict) and "code" in value), None)


def main():
    url, path, seconds = sys.argv[1], sys.argv[2], float(sys.argv[3])
    tags = flv_tags(path)
    headers = [tag for tag in tags if is_header(tag[0], tag[2])]
    media = [tag for tag in tags if not is_header(tag[0], tag[2])]
    if not headers or not media:
        print("the FLV file holds no audio or video", file=sys.stderr)
        return 1
    loop_ms = media[-1][1] + 100

    conn = Connection(url)
    conn.handshake()
    conn.sock.settimeout(None)
    threading.Thread(target=conn.read_loop, daemon=True).start()
    conn.send(2, 1, 0, struct.pack(">I", CHUNK))
    conn.send(3, 20, 0, amf_encode("connect") + amf_encode(1) + amf_encode(
        {"app": conn.app, "type": "nonprivate", "flashVer": "FMLE/3.0 (compatible; FrameWorks stack)", "tcUrl": conn.tc_url}))
    if not conn.wait_for(lambda m: m[:2] == ["_result", 1.0]):
        print("the server did not accept the connect", file=sys.stderr)
        return 1
    conn.send(3, 20, 0, amf_encode("releaseStream") + amf_encode(2) + amf_encode(None) + amf_encode(conn.key))
    conn.send(3, 20, 0, amf_encode("FCPublish") + amf_encode(3) + amf_encode(None) + amf_encode(conn.key))
    conn.send(3, 20, 0, amf_encode("createStream") + amf_encode(4) + amf_encode(None))
    created = conn.wait_for(lambda m: m[:2] == ["_result", 4.0])
    if not created or not isinstance(created[-1], float):
        print("the server did not create a stream", file=sys.stderr)
        return 1
    stream = int(created[-1])
    conn.send(4, 20, 0, amf_encode("publish") + amf_encode(5) + amf_encode(None) + amf_encode(conn.key) + amf_encode("live"), stream)
    started = conn.wait_for(lambda m: m[:1] == ["onStatus"] and status_code(m) and "Publish" in status_code(m))
    if not started or status_code(started) != "NetStream.Publish.Start":
        print(f"the server refused the publish: {started}", file=sys.stderr)
        return 1

    paused = threading.Event()
    resumed = threading.Event()
    stop = threading.Event()
    signal.signal(signal.SIGUSR1, lambda *_: paused.set())
    signal.signal(signal.SIGUSR2, lambda *_: (paused.clear(), resumed.set()))
    signal.signal(signal.SIGTERM, lambda *_: stop.set())

    begin = time.monotonic()

    def now_ms():
        return int((time.monotonic() - begin) * 1000)

    def send_data(kind_name, value):
        conn.send(5, 18, now_ms(), amf_encode(kind_name) + amf_encode(value), stream)

    conn.send(5, 18, 0, amf_encode("@setDataFrame") + amf_encode("onMetaData") + amf_encode(
        {"width": 640.0, "height": 360.0, "videocodecid": 7.0, "audiocodecid": 10.0}), stream)

    def media_csid(kind):
        return 6 if kind == 9 else 7

    def send_headers(at):
        for kind, _, payload in headers:
            conn.send(media_csid(kind), kind, at, payload, stream)

    # base maps a tag's file time to its send time in ms since begin.
    send_headers(0)
    base, index, loops, next_data = 0, 0, 0, 1000
    while not stop.is_set() and not conn.closed.is_set() and now_ms() < seconds * 1000:
        current = now_ms()
        if current >= next_data:
            send_data("onTextData", {"text": f"{current // 1000}"})
            next_data += 1000
        if paused.is_set():
            time.sleep(0.05)
            continue
        if resumed.is_set():
            resumed.clear()
            # The source erased the tracks: they come back from a keyframe with their headers.
            while not is_keyframe(*media[index][0::2]):
                index = (index + 1) % len(media)
                if index == 0:
                    loops += 1
            base = current - (media[index][1] + loops * loop_ms)
            send_headers(current)
        kind, stamp, payload = media[index]
        due = base + stamp + loops * loop_ms
        if due > current:
            time.sleep(min(0.05, (due - current) / 1000))
            continue
        conn.send(media_csid(kind), kind, due, payload, stream)
        index += 1
        if index == len(media):
            index, loops = 0, loops + 1
    if conn.closed.is_set():
        print("the server closed the connection", file=sys.stderr)
        return 1
    conn.sock.close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
