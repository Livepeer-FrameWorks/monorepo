"""Measures the joints of a chapter rebuilt by `asset restore-segments`.

usage: splice_joints.py <report.json> <packets.csv>

report.json is the command's --output json report; packets.csv is ffprobe's
`packet=pts_time,duration_time` of the rebuilt file's main video, in file
order. For each joint between adjacent pieces of the report's last chapter
(pieces more than a second apart on the wall clock are a hole, not a joint)
it prints "<joint ms> <overlap ms> <frame ms> <out of order>": how far the
pictures before the joint end past the next piece's first picture (negative:
a gap), the duration of the last picture before it, and how many pictures
before it play at or after that first picture.
"""

import json
import sys


def main(report_path: str, packets_path: str) -> int:
    report = json.load(open(report_path))["chapters"][-1]
    packets = []
    for line in open(packets_path):
        fields = line.strip().rstrip(",").split(",")
        try:
            pts = float(fields[0]) * 1000
        except ValueError:
            continue
        duration = 0.0
        if len(fields) > 1 and fields[1] not in ("", "N/A"):
            duration = float(fields[1]) * 1000
        packets.append((pts, duration))
    pieces = report["pieces"]
    for before, after in zip(pieces, pieces[1:]):
        if after["wall_start_ms"] - before["wall_end_ms"] > 1000:
            continue
        joint = after.get("picture_start_ms", after["file_start_ms"])
        k = min(range(len(packets)), key=lambda i: abs(packets[i][0] - joint))
        if k == 0:
            print(f"{joint} no pictures before the joint", file=sys.stderr)
            return 1
        first = packets[k][0]
        end = max(p + d for p, d in packets[:k])
        late = sum(1 for p, _ in packets[:k] if p >= first)
        print(f"{joint} {end - first:.1f} {packets[k - 1][1]:.1f} {late}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1], sys.argv[2]))
