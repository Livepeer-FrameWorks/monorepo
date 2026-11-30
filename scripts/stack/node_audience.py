#!/usr/bin/env python3
"""Read Mist's audience census inside one disposable stack edge."""

import argparse
import json
import re
import sys

import mist_api


def census(response):
    clients = response.get("clients")
    if not isinstance(clients, dict) or not isinstance(clients.get("fields"), list):
        raise ValueError("Mist clients field list is unavailable")
    if not all(isinstance(name, str) for name in clients["fields"]):
        raise ValueError("Mist clients field names are invalid")
    columns = {name: index for index, name in enumerate(clients["fields"])}
    if not {"stream", "sessid", "tags"}.issubset(columns):
        raise ValueError("Mist clients census lacks stream, sessid or tags")
    rows = clients.get("data")
    if rows is None:
        rows = []
    if not isinstance(rows, list):
        raise ValueError("Mist clients census rows are invalid")
    streams = {}
    sessions = set()
    for row in rows:
        if not isinstance(row, list) or any(columns[key] >= len(row) for key in ("stream", "sessid", "tags")):
            raise ValueError("Mist clients census row is truncated")
        stream, session, tags = (row[columns[key]] for key in ("stream", "sessid", "tags"))
        if not isinstance(stream, str) or not isinstance(session, str) or not session:
            raise ValueError("Mist clients census identity is invalid")
        if tags is not None and not isinstance(tags, list):
            raise ValueError("Mist clients census tags are invalid")
        if session[0] in "IOU" or "fwproc" in (tags or []) or stream.startswith("processing+"):
            continue
        if session in sessions:
            continue
        sessions.add(session)
        bound = re.fullmatch(r"live\+([A-Za-z0-9_-]+)_fw1[pr]_[0-9a-f]{32}", stream)
        if bound:
            stream = bound.group(1)
        else:
            for prefix in ("live+", "pull+", "vod+", "dvr+", "clip+"):
                if stream.startswith(prefix):
                    stream = stream[len(prefix):]
                    break
        streams[stream] = streams.get(stream, 0) + 1
    return {"audience": sum(streams.values()), "streams": streams}


def read_edge(container):
    return census(mist_api.call(container, {"clients": {"time": -5, "fields": ["stream", "sessid", "tags"]}}, timeout=5))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("container")
    args = parser.parse_args()
    try:
        print(json.dumps(read_edge(args.container)))
    except ValueError as error:
        print(f"Mist audience census is unavailable: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
