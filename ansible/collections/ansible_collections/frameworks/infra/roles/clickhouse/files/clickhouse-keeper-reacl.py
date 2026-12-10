#!/usr/bin/env python3
"""Restrict every open ClickHouse Keeper node to the servers' identity.

ClickHouse creates a Keeper node with the ACL of its session: world-open
without an identity, readable and writable only by that identity with one.
A cluster that ran without an identity keeps its earlier nodes world-open,
so any mesh peer could read or rewrite replication logs and the distributed
DDL queue. Keeper treats an empty ACL as open to everyone, and its root
node has one, so anyone could create nodes beside /clickhouse. This walks
the tree and gives every node whose ACL is empty or admits world:anyone the
identity's digest ACL instead; nodes with any other ACL are left alone.
Keeper's own /keeper subtree is skipped.

Speaks the ZooKeeper wire protocol directly, so the host needs nothing but
python3. The identity password is read from stdin, never argv.

Prints "changed=<n> visited=<m>" and exits 0, or exits 1 on any error.
"""

import argparse
import base64
import hashlib
import socket
import struct
import sys
import time

OP_GET_ACL = 6
OP_SET_ACL = 7
OP_GET_CHILDREN = 8
OP_AUTH = 100
XID_AUTH = -4
ZNONODE = -101
ZNOAUTH = -102
PERM_ALL = 31


class KeeperError(Exception):
    def __init__(self, code, op, path):
        super().__init__("Keeper error %d on op %d for %s" % (code, op, path))
        self.code = code


def pack_string(value):
    data = value.encode()
    return struct.pack(">i", len(data)) + data


def pack_acls(acls):
    out = struct.pack(">i", len(acls))
    for perms, scheme, ident in acls:
        out += struct.pack(">i", perms) + pack_string(scheme) + pack_string(ident)
    return out


class Reader:
    def __init__(self, data):
        self.data = data
        self.pos = 0

    def int32(self):
        (value,) = struct.unpack_from(">i", self.data, self.pos)
        self.pos += 4
        return value

    def int64(self):
        (value,) = struct.unpack_from(">q", self.data, self.pos)
        self.pos += 8
        return value

    def string(self):
        length = self.int32()
        if length < 0:
            return ""
        value = self.data[self.pos : self.pos + length].decode()
        self.pos += length
        return value


class Keeper:
    def __init__(self, host, port, timeout):
        self.sock = socket.create_connection((host, port), timeout=timeout)
        self.xid = 0
        passwd = b"\0" * 16
        body = struct.pack(">iqiq", 0, 0, 30000, 0) + struct.pack(">i", 16) + passwd + b"\0"
        self._send(body)
        self._recv()

    def _send(self, body):
        self.sock.sendall(struct.pack(">i", len(body)) + body)

    def _read_exact(self, size):
        buf = b""
        while len(buf) < size:
            chunk = self.sock.recv(size - len(buf))
            if not chunk:
                raise ConnectionError("Keeper closed the connection")
            buf += chunk
        return buf

    def _recv(self):
        (length,) = struct.unpack(">i", self._read_exact(4))
        return self._read_exact(length)

    def call(self, op, body, path, xid=None):
        if xid is None:
            self.xid += 1
            xid = self.xid
        self._send(struct.pack(">ii", xid, op) + body)
        while True:
            reply = Reader(self._recv())
            reply_xid = reply.int32()
            reply.int64()
            err = reply.int32()
            if reply_xid == xid:
                break
        if err != 0:
            raise KeeperError(err, op, path)
        return reply

    def auth(self, user, password):
        body = struct.pack(">i", 0) + pack_string("digest") + pack_string(user + ":" + password)
        self.call(OP_AUTH, body, "auth", xid=XID_AUTH)

    def get_acl(self, path):
        reply = self.call(OP_GET_ACL, pack_string(path), path)
        acls = []
        for _ in range(reply.int32()):
            perms = reply.int32()
            acls.append((perms, reply.string(), reply.string()))
        return acls

    def set_acl(self, path, acls):
        self.call(OP_SET_ACL, pack_string(path) + pack_acls(acls) + struct.pack(">i", -1), path)

    def children(self, path):
        reply = self.call(OP_GET_CHILDREN, pack_string(path) + b"\0", path)
        return [reply.string() for _ in range(reply.int32())]


def connect(host, port, deadline):
    while True:
        try:
            return Keeper(host, port, 10)
        except (OSError, ConnectionError):
            if time.monotonic() > deadline:
                raise
            time.sleep(2)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=9181)
    parser.add_argument("--user", required=True)
    parser.add_argument("--wait-seconds", type=int, default=120)
    args = parser.parse_args()
    password = sys.stdin.readline().rstrip("\n")
    if not password:
        print("no identity password on stdin", file=sys.stderr)
        return 1

    digest = base64.b64encode(hashlib.sha1((args.user + ":" + password).encode()).digest()).decode()
    target = [(PERM_ALL, "digest", args.user + ":" + digest)]

    keeper = connect(args.host, args.port, time.monotonic() + args.wait_seconds)
    keeper.auth(args.user, password)

    changed = 0
    visited = 0
    queue = ["/"]
    while queue:
        path = queue.pop()
        if path == "/keeper" or path.startswith("/keeper/"):
            continue
        visited += 1
        try:
            acls = keeper.get_acl(path)
            if not acls or any(scheme == "world" and ident == "anyone" for _, scheme, ident in acls):
                keeper.set_acl(path, target)
                changed += 1
            names = keeper.children(path)
        except KeeperError as exc:
            # Deleted while walking, or held under an ACL this identity is
            # not in: neither is world-open.
            if exc.code in (ZNONODE, ZNOAUTH):
                continue
            raise
        prefix = "" if path == "/" else path
        queue.extend(prefix + "/" + name for name in names)
    print("changed=%d visited=%d" % (changed, visited))
    return 0


if __name__ == "__main__":
    sys.exit(main())
