"""Receive one tenant media export over stdin, without persisting download grants."""

import concurrent.futures
import contextlib
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import time
import urllib.error
import urllib.request


BLOCK_SIZE = 1024 * 1024
OBJECT_PATH = re.compile(r"objects/[0-9a-f]{64}\Z")


class ExportError(Exception):
    pass


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def open_private(path, flags):
    return os.open(path, flags | os.O_NOFOLLOW, 0o600)


def atomic_write(path, data):
    descriptor, temporary = tempfile.mkstemp(dir=path.parent, prefix=".export-")
    try:
        with os.fdopen(descriptor, "wb") as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temporary)


def read_private(path):
    with os.fdopen(open_private(path, os.O_RDONLY), "rb") as stream:
        return stream.read(1024)


def checksum(path):
    digest = hashlib.sha256()
    with os.fdopen(open_private(path, os.O_RDONLY), "rb") as stream:
        for data in iter(lambda: stream.read(BLOCK_SIZE), b""):
            digest.update(data)
    return digest.hexdigest()


def fetch(download, partial):
    size = download["size_bytes"]
    etag = download.get("etag", "")
    with os.fdopen(open_private(partial, os.O_CREAT | os.O_RDWR), "r+b") as stream:
        offset = stream.seek(0, os.SEEK_END)
        if offset > size or not etag:
            stream.seek(0)
            stream.truncate()
            offset = 0
        if offset == size and offset > 0:
            return
        headers = {"If-Match": etag} if etag else {}
        if offset > 0:
            headers["Range"] = f"bytes={offset}-"
        request = urllib.request.Request(download["download_url"], headers=headers)
        opener = urllib.request.build_opener(NoRedirect())
        with opener.open(request, timeout=60) as response:
            if etag and response.headers.get("ETag", "").strip('"') != etag.strip('"'):
                raise ExportError("storage returned a different object revision")
            if offset > 0:
                expected_range = f"bytes {offset}-{size - 1}/{size}"
                if response.status != 206 or response.headers.get("Content-Range") != expected_range:
                    raise ExportError("storage did not honor the resume range")
            elif response.status != 200:
                raise ExportError("storage returned an unexpected download status")
            remaining = size - offset
            while remaining:
                block = response.read(min(BLOCK_SIZE, remaining))
                if not block:
                    raise ExportError("storage returned fewer bytes than listed")
                stream.write(block)
                remaining -= len(block)
            if response.read(1):
                stream.truncate(offset)
                raise ExportError("storage returned more bytes than listed")
        stream.flush()
        os.fsync(stream.fileno())


def download_object(root, download):
    relative = download["path"]
    if not OBJECT_PATH.fullmatch(relative):
        raise ExportError("invalid export object path")
    destination = root / relative
    partial = destination.with_suffix(".part")
    receipt = destination.with_suffix(".sha256")
    if destination.exists() and receipt.exists() and destination.stat().st_size == download["size_bytes"]:
        actual = checksum(destination)
        if actual.encode("ascii") == read_private(receipt):
            return relative, actual

    failure = "interrupted download"
    for attempt in range(3):
        try:
            fetch(download, partial)
            break
        except urllib.error.HTTPError as error:
            failure = f"storage returned HTTP {error.code}"
            if error.code not in (408, 429, 500, 502, 503, 504):
                raise ExportError(f"{relative}: {failure}") from None
        except (urllib.error.URLError, TimeoutError, ConnectionError, http.client.HTTPException):
            pass
        except ExportError as error:
            failure = str(error)
        if attempt == 2:
            raise ExportError(f"{relative}: {failure}")
        time.sleep(2 ** attempt)
    actual = checksum(partial)
    atomic_write(receipt, actual.encode("ascii"))
    os.replace(partial, destination)
    return relative, actual


def reply(**fields):
    print(json.dumps(fields, separators=(",", ":")), flush=True)


def receive(root, tenant):
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    with os.fdopen(open_private(root / ".export.lock", os.O_CREAT | os.O_RDWR), "r+b") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ExportError("another export is using this directory") from None
        marker = root / ".tenant"
        if marker.exists():
            if read_private(marker) != tenant.encode("ascii"):
                raise ExportError("destination is reserved for a different tenant")
        else:
            atomic_write(marker, tenant.encode("ascii"))
        objects = root / "objects"
        objects.mkdir(mode=0o700, exist_ok=True)
        if objects.is_symlink():
            raise ExportError("destination objects directory is a symbolic link")
        reply()
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            for line in sys.stdin:
                request = json.loads(line)
                if "downloads" in request:
                    checksums = dict(pool.map(lambda item: download_object(root, item), request["downloads"]))
                    reply(checksums=checksums)
                elif "manifest" in request:
                    manifest = request["manifest"]
                    sums = "".join(f"{obj['sha256']}  {obj['path']}\n" for obj in manifest["objects"])
                    atomic_write(root / "SHA256SUMS", sums.encode("ascii"))
                    atomic_write(root / "manifest.json", (json.dumps(manifest, indent=2) + "\n").encode("utf-8"))
                    reply()
                    return


try:
    receive(Path(sys.argv[1]).expanduser(), sys.argv[2])
except ExportError as error:
    reply(error=str(error))
    sys.exit(1)
except Exception:
    # urllib exceptions can include a signed URL. Never return their text or traceback.
    reply(error="destination could not write or verify the export")
    sys.exit(1)
