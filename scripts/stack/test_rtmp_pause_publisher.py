#!/usr/bin/env python3
"""Check rtmp_pause_publisher.py against an in-process RTMP server.

During a pause the publisher sends data tags and no audio or video; on resume it
sends the sequence headers again, then video from a keyframe.
"""
import importlib.util
import pathlib
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = pathlib.Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("rtmp_pause_publisher", HERE / "rtmp_pause_publisher.py")
pub = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(pub)


def flv_file(path, gops=8):
    """An FLV of 1 s GOPs at 10 fps: AVC and AAC headers, then video and audio tags."""
    def tag(kind, stamp, payload):
        head = bytes([kind]) + len(payload).to_bytes(3, "big") + (stamp & 0xFFFFFF).to_bytes(3, "big") + bytes([stamp >> 24]) + b"\0\0\0"
        return head + payload + struct.pack(">I", 11 + len(payload))
    out = b"FLV\x01\x05\x00\x00\x00\x09" + b"\0\0\0\0"
    out += tag(9, 0, b"\x17\x00\0\0\0" + b"avcC") + tag(8, 0, b"\xaf\x00\x12\x10")
    for frame in range(gops * 10):
        stamp = frame * 100
        out += tag(9, stamp, (b"\x17" if frame % 10 == 0 else b"\x27") + b"\x01\0\0\0" + b"x" * 300)
        out += tag(8, stamp, b"\xaf\x01" + b"a" * 50)
    pathlib.Path(path).write_bytes(out)


class Server(pub.Connection):
    """Accepts one publish and records (time, kind, first payload bytes) of every message."""

    def __init__(self, sock):
        super().__init__("rtmp://127.0.0.1/live/key", sock)
        self.received = []

    def accept(self):
        self.recv_exact(1537)
        self.sock.sendall(b"\x03" + bytes(1536) + bytes(1536))
        self.recv_exact(1536)
        self.send(2, 1, 0, struct.pack(">I", pub.CHUNK))
        self.read_loop()

    def handle(self, kind, body):
        self.received.append((time.monotonic(), kind, body[:2]))
        if kind != 20:
            return
        command = pub.amf_decode(body)
        if command[0] == "connect":
            self.send(3, 20, 0, pub.amf_encode("_result") + pub.amf_encode(command[1]) + pub.amf_encode(None) +
                      pub.amf_encode({"code": "NetConnection.Connect.Success"}))
        elif command[0] == "createStream":
            self.send(3, 20, 0, pub.amf_encode("_result") + pub.amf_encode(command[1]) + pub.amf_encode(None) + pub.amf_encode(1))
        elif command[0] == "publish":
            self.send(4, 20, 0, pub.amf_encode("onStatus") + pub.amf_encode(0) + pub.amf_encode(None) +
                      pub.amf_encode({"code": "NetStream.Publish.Start"}), 1)


class PausePublisherTest(unittest.TestCase):
    def test_pause_sends_data_only_and_resume_starts_with_headers_and_keyframe(self):
        listener = socket.socket()
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        port = listener.getsockname()[1]
        servers = []

        def serve():
            conn, _ = listener.accept()
            server = Server(conn)
            servers.append(server)
            server.accept()

        thread = threading.Thread(target=serve, daemon=True)
        thread.start()
        with tempfile.TemporaryDirectory() as tmp:
            clip = pathlib.Path(tmp) / "clip.flv"
            flv_file(clip)
            proc = subprocess.Popen([sys.executable, "-I", str(HERE / "rtmp_pause_publisher.py"),
                                     f"rtmp://127.0.0.1:{port}/live/key", str(clip), "30"])
            try:
                time.sleep(3)
                proc.send_signal(signal.SIGUSR1)
                paused = time.monotonic()
                time.sleep(3.5)
                proc.send_signal(signal.SIGUSR2)
                resumed = time.monotonic()
                time.sleep(2)
                proc.send_signal(signal.SIGTERM)
                self.assertEqual(proc.wait(timeout=10), 0)
            finally:
                proc.kill()
        thread.join(timeout=5)
        listener.close()
        servers[0].sock.close()
        received = servers[0].received
        # A signal takes effect within the publisher's 50 ms loop.
        during = [m for m in received if paused + 0.2 < m[0] < resumed]
        self.assertFalse([m for m in during if m[1] in (8, 9)], "audio or video sent during the pause")
        self.assertGreaterEqual(len([m for m in during if m[1] == 18]), 3, "too few data tags during the pause")
        after = [m for m in received if m[0] > resumed and m[1] in (8, 9)]
        self.assertGreaterEqual(len(after), 4, "no audio or video after the resume")
        self.assertEqual([m[2] for m in after[:2]], [b"\x17\x00", b"\xaf\x00"], "resume does not start with the sequence headers")
        self.assertEqual(after[2][1:], (9, b"\x17\x01"), "resumed video does not start at a keyframe")


if __name__ == "__main__":
    unittest.main()
