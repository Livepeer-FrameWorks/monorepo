#!/usr/bin/env python3
"""Play a stream over DTSC and print how many media packets arrive.

Usage: dtsc_play.py <host> <port> <stream> <seconds> [name=value ...]

Sends one play command, with the given arguments as Mist reads them into the
request URL, and counts DTP2 packets until the time is up, 25 packets arrived
or the server closed the connection.
"""
import socket
import struct
import sys
import time


def text(value: str) -> bytes:
    raw = value.encode()
    return b"\x02" + struct.pack(">I", len(raw)) + raw


def command(fields: dict[str, str]) -> bytes:
    body = b"\xe0" + b"".join(struct.pack(">H", len(k)) + k.encode() + text(v) for k, v in fields.items()) + b"\x00\x00\xee"
    return b"DTCM" + struct.pack(">I", len(body)) + body


def main() -> int:
    host, port, stream, seconds = sys.argv[1], int(sys.argv[2]), sys.argv[3], float(sys.argv[4])
    fields = {"cmd": "play", "stream": stream, **dict(a.split("=", 1) for a in sys.argv[5:])}
    media, buffered, deadline = 0, b"", time.monotonic() + seconds
    with socket.create_connection((host, port), timeout=10) as conn:
        conn.sendall(command(fields))
        while media < 25 and time.monotonic() < deadline:
            conn.settimeout(max(0.1, deadline - time.monotonic()))
            try:
                chunk = conn.recv(65536)
            except (TimeoutError, ConnectionResetError):
                break
            if not chunk:
                break
            buffered += chunk
            while len(buffered) >= 8:
                magic, size = buffered[:4], struct.unpack(">I", buffered[4:8])[0]
                if magic not in (b"DTCM", b"DTSC", b"DTP2"):
                    print(f"not DTSC: {magic!r}", file=sys.stderr)
                    return 1
                if len(buffered) < 8 + size:
                    break
                media += magic == b"DTP2"
                buffered = buffered[8 + size:]
    print(media)
    return 0


if __name__ == "__main__":
    sys.exit(main())
