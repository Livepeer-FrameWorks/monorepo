#!/usr/bin/python
# SPDX-License-Identifier: AGPL-3.0-or-later

DOCUMENTATION = r"""
---
module: edge_link_dns
short_description: Configure recursive DNS on a dedicated networkd link
description:
  - Probes each upstream before changing the link, then verifies uncached
    resolution through systemd-resolved. Does not reload the network.
options:
  interface:
    type: str
    required: true
    description: Interface matched by name in a dedicated networkd profile.
  servers:
    type: list
    elements: str
    required: true
    description: Ordered recursive server addresses for this link.
author: FrameWorks Infra
"""
EXAMPLES = r"""
- name: Configure the public edge link
  frameworks.infra.edge_link_dns:
    interface: eth0
    servers: [9.9.9.9, 1.1.1.1]
"""

import ipaddress
import os
from pathlib import Path
import re
import socket
import struct
import subprocess
import tempfile


def run(*args):
    result = subprocess.run(args, text=True, capture_output=True, timeout=15,
                            env=dict(os.environ, LC_ALL="C", SYSTEMD_COLORS="0"))
    if result.returncode:
        raise ValueError(f"{' '.join(args)}: {result.stderr.strip() or result.stdout.strip()}")
    return result.stdout


def probe(server):
    # A root NS lookup needs no tenant name, host search suffix or local cache.
    ident = os.urandom(2)
    question = b"\x00\x00\x02\x00\x01"
    query = ident + struct.pack("!5H", 0x0100, 1, 0, 0, 0) + question
    family = socket.AF_INET6 if ":" in server else socket.AF_INET
    with socket.socket(family, socket.SOCK_DGRAM) as sock:
        sock.settimeout(3)
        sock.connect((server, 53))
        sock.send(query)
        reply = sock.recv(4096)
    if len(reply) < 17 or reply[:2] != ident or reply[12:17] != question:
        raise ValueError("invalid DNS response")
    flags, questions, answers = struct.unpack("!3H", reply[2:8])
    if flags & 0xFA8F != 0x8080 or questions != 1 or not answers:
        raise ValueError("no recursive answer for root NS")


def profile(link):
    status = run("networkctl", "status", "--no-pager", "--lines=0", link)
    match = re.search(r"^\s*Network File: /(?:etc|run|usr/lib)/systemd/network/([\w.-]+\.network)$", status, re.M)
    if not match:
        raise ValueError(f"no active networkd profile for {link}")
    name = match[1]
    config = run("systemd-analyze", "cat-config", "systemd/network/" + name)
    names = re.findall(r"^\s*Name\s*=\s*(.*?)\s*$", config, re.M)
    if names != [link]:
        raise ValueError(f"{name} must match only Name={link}")
    return Path("/etc/systemd/network") / (name + ".d") / "95-frameworks-dns.conf"


def active(link):
    return run("resolvectl", "dns", link).split(":", 1)[1].split()


def save(path, content):
    path.parent.mkdir(mode=0o755, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, mode="w", delete=False) as tmp:
        try:
            tmp.write(content)
            tmp.flush()
            os.fchmod(tmp.fileno(), 0o644)
            os.replace(tmp.name, path)
        finally:
            Path(tmp.name).unlink(missing_ok=True)


def configure(link, servers, check):
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}", link) or link == "lo":
        raise ValueError("invalid public interface")
    addresses = [ipaddress.ip_address(s) for s in servers]
    if len(set(addresses)) != len(servers) or len(servers) < 2 or any(
        a.is_loopback or a.is_multicast or a.is_unspecified or a.is_link_local
        or getattr(a, "scope_id", None) or getattr(a, "ipv4_mapped", None) for a in addresses
    ):
        raise ValueError("expected at least two distinct unicast DNS addresses")
    servers = [str(a) for a in addresses]
    path = profile(link)
    if path.is_symlink() or path.parent.is_symlink():
        raise ValueError(f"refusing symlink at {path} or its parent")
    before = path.read_text() if path.exists() else ""
    after = "[Network]\nDNS=\n" + "".join(f"DNS={s}\n" for s in servers)
    previous = active(link)
    failed = []
    for server in servers:
        try:
            probe(server)
        except (OSError, ValueError) as err:
            failed.append(f"{server}: {err}")
    if failed:
        raise ValueError("DNS upstream probe failed: " + ", ".join(failed))

    change = previous != servers
    result = dict(changed=change or before != after, path=str(path),
                  diff=dict(before=before, after=after, before_header=str(path), after_header=str(path)))
    if check:
        return result

    # Keep the working link in place until the probes pass. Only persist
    # after resolved has answered an uncached query through this link.
    try:
        if change:
            run("resolvectl", "dns", link, *servers)
        if active(link) != servers:
            raise ValueError(f"unexpected DNS servers on {link}")
        run("resolvectl", "query", "--cache=no", "-i", link, "--type=NS", ".")
        if before != after:
            save(path, after)
    except (OSError, ValueError, subprocess.TimeoutExpired):
        if change:
            run("resolvectl", "dns", link, *(previous or [""]))
        raise
    return result


def main():
    from ansible.module_utils.basic import AnsibleModule
    module = AnsibleModule(argument_spec=dict(
        interface=dict(type="str", required=True),
        servers=dict(type="list", elements="str", required=True),
    ), supports_check_mode=True)
    try:
        result = configure(module.params["interface"], module.params["servers"], module.check_mode)
    except (OSError, ValueError, subprocess.TimeoutExpired) as err:
        module.fail_json(msg=str(err))
    module.exit_json(**result)


if __name__ == "__main__":
    main()
