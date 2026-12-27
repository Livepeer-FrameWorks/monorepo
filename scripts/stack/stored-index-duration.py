#!/usr/bin/env python3
"""Print the media duration, in milliseconds, that a stored .dtsh index
describes: the largest lastms of its tracks. The index is read from the stack
S3 store by its s3://bucket/key URL, or from a local file path."""

import importlib.util
import os
import struct
import sys

LASTMS = struct.pack(">H", len(b"lastms")) + b"lastms"
DTSC_INT = 1


def index_duration_ms(data):
    """The largest lastms integer in a DTSC header, or None without one."""
    if not data.startswith(b"DTSC"):
        return None
    best = None
    at = data.find(LASTMS)
    while at >= 0:
        value_at = at + len(LASTMS)
        if value_at + 9 <= len(data) and data[value_at] == DTSC_INT:
            value = struct.unpack(">Q", data[value_at + 1 : value_at + 9])[0]
            best = value if best is None else max(best, value)
        at = data.find(LASTMS, value_at)
    return best


def read_index(source):
    if not source.startswith("s3://"):
        with open(source, "rb") as f:
            return f.read()
    bucket, _, key = source[len("s3://") :].partition("/")
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "s3-prefix-empty.py")
    spec = importlib.util.spec_from_file_location("s3_prefix_empty", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module.signed_get(bucket, key)


def main():
    if len(sys.argv) != 2:
        sys.exit("usage: stored-index-duration.py <s3://bucket/key | path>")
    duration = index_duration_ms(read_index(sys.argv[1]))
    if duration is None:
        sys.exit("not a DTSC index with track durations")
    print(duration)


if __name__ == "__main__":
    main()
