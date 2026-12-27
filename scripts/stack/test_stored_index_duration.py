import importlib.util
import os
import struct
import unittest

spec = importlib.util.spec_from_file_location(
    "stored_index_duration", os.path.join(os.path.dirname(os.path.abspath(__file__)), "stored-index-duration.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)


def entry(name, value):
    return struct.pack(">H", len(name)) + name + b"\x01" + struct.pack(">Q", value)


class IndexDurationTest(unittest.TestCase):
    def test_largest_track_end(self):
        data = b"DTSC\x00\x00\x00\x40\xe0" + entry(b"firstms", 0) + entry(b"lastms", 12766) + entry(b"lastms", 12778) + entry(b"lastms", 9600)
        self.assertEqual(mod.index_duration_ms(data), 12778)

    def test_not_an_index(self):
        self.assertIsNone(mod.index_duration_ms(b"\x1aE\xdf\xa3 matroska"))
        self.assertIsNone(mod.index_duration_ms(b"DTSC\x00\x00\x00\x00"))


if __name__ == "__main__":
    unittest.main()
