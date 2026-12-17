#!/usr/bin/python
# SPDX-License-Identifier: AGPL-3.0-or-later

DOCUMENTATION = r"""
---
module: host_dns
short_description: Configure recursive DNS for systemd-resolved or a dedicated networkd link
description:
  - Probes explicit upstreams before changing policy, then verifies uncached
    resolution through systemd-resolved. Does not reload the network.
options:
  interface:
    type: str
    default: ""
    description: Interface matched by name in a dedicated networkd profile.
  servers:
    type: list
    elements: str
    required: true
    description: Ordered recursive server addresses.
  fallback_servers:
    type: list
    elements: str
    default: []
    description: Fallback servers for the global resolver.
  restart:
    type: bool
    default: false
    description: Activate a pending multicast listener change in the same restart.
  explicit:
    type: bool
    default: false
    description: Use the specified resolvers as primary servers instead of defaults for hosts without DNS.
author: FrameWorks Infra
"""
EXAMPLES = r"""
- name: Configure the public edge link
  frameworks.infra.host_dns:
    interface: eth0
    servers: [9.9.9.9, 1.1.1.1]
"""

import ipaddress
import json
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


def validate_servers(servers, fallback):
    addresses = [ipaddress.ip_address(s) for s in servers + fallback]
    if len(set(addresses)) != len(addresses) or len(servers) < 2 or any(
        a.is_loopback or a.is_multicast or a.is_unspecified or a.is_link_local
        or str(a) == "255.255.255.255" or getattr(a, "scope_id", None) or getattr(a, "ipv4_mapped", None) for a in addresses
    ):
        raise ValueError("expected at least two distinct unicast DNS addresses")
    return [str(a) for a in addresses]


def probe_all(servers):
    failed = []
    for server in servers:
        try:
            probe(server)
        except (OSError, ValueError) as err:
            failed.append(f"{server}: {err}")
    if failed:
        raise ValueError("DNS upstream probe failed: " + ", ".join(failed))


def configure(link, servers, check):
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}", link) or link in ("lo", "wg0"):
        raise ValueError("invalid public interface")
    servers = validate_servers(servers, [])
    path = profile(link)
    if path.is_symlink() or path.parent.is_symlink():
        raise ValueError(f"refusing symlink at {path} or its parent")
    before = path.read_text() if path.exists() else ""
    after = "[Network]\nDNS=\n" + "".join(f"DNS={s}\n" for s in servers)
    previous = active(link)
    probe_all(servers)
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


GLOBAL = Path("/etc/systemd/resolved.conf.d/95-frameworks-dns.conf")
NETWORK = Path("/etc/systemd/network")
PRIVATEER = "frameworks-privateer-resolved.service"


def restart_resolver(privateer):
    # Ubuntu 24.04's resolved cannot reload. Its runtime wg0 settings belong
    # to Privateer's oneshot unit, not to the WireGuard network profile.
    run("systemctl", "restart", "systemd-resolved.service")
    if privateer:
        run("systemctl", "restart", PRIVATEER)
        if ("~internal" not in run("resolvectl", "domain", "wg0").split()
                or "127.0.0.1" not in run("resolvectl", "dns", "wg0").split()
                or not run("resolvectl", "default-route", "wg0").strip().endswith(": no")):
            raise ValueError("Privateer DNS route on wg0 was not restored")


def global_active(servers, fallback):
    # resolvectl can print link-scoped loopback servers as "Global".
    # Only interface index zero belongs to resolved's global scope.
    def values(field):
        data = run("busctl", "--json=short", "get-property", "org.freedesktop.resolve1",
                   "/org/freedesktop/resolve1", "org.freedesktop.resolve1.Manager", field)
        return json.loads(data)["data"]

    if not servers:
        actual = [str(ipaddress.ip_address(bytes(raw)))
                  for _, _, raw, _, _ in values("FallbackDNSEx")]
        return actual == fallback
    actual = [str(ipaddress.ip_address(bytes(raw)))
              for index, _, raw, _, _ in values("DNSEx") if index == 0]
    return actual == servers and [0, ".", True] in values("Domains")


def configure_global(path, servers, fallback, check, link="", restart=False):
    if servers:
        addresses = validate_servers(servers, fallback)
        probe_all(addresses)
        primary = addresses[:len(servers)]
        fallback = addresses[len(servers):]
    else:
        # A LAN resolver may be the only reachable upstream. Check the
        # active path after convergence without requiring direct public DNS.
        primary = []
        fallback = validate_servers(fallback, [])
    if path.is_symlink() or path.parent.is_symlink():
        raise ValueError(f"refusing symlink at {path} or its parent")
    before = path.read_text() if path.exists() else None
    # A global root route shadows the default link, including any private
    # zones served by DHCP nameservers. Only explicit overrides take it over.
    after = "[Resolve]\n"
    if primary:
        after += "DNS=\nDNS=" + " ".join(primary) + "\nDomains=~.\n"
    after += "FallbackDNS=\nFallbackDNS=" + " ".join(fallback) + "\n"
    change = restart or before != after or not global_active(primary, fallback)
    result = dict(changed=change, path=str(path),
                  diff=dict(before=before or "", after=after, before_header=str(path), after_header=str(path)))
    if change and not check:
        privateer = run("systemctl", "show", "-p", "ActiveState", "--value", PRIVATEER).strip() == "active"
        if before != after:
            save(path, after)
    try:
        if not check:
            if change:
                restart_resolver(privateer)
                if not global_active(primary, fallback):
                    raise ValueError("unexpected resolver policy after restart")
            run("resolvectl", "query", "--cache=no", "--type=NS", ".")
        if link:
            dedicated = configure(link, primary, check)
            result["changed"] |= dedicated["changed"]
            result["diff"] = [result["diff"], dedicated["diff"]]
    except (OSError, ValueError, subprocess.TimeoutExpired) as err:
        if check or not change:
            raise
        try:
            if before is None:
                path.unlink()
            elif before != after:
                save(path, before)
            restart_resolver(privateer)
        except (OSError, ValueError, subprocess.TimeoutExpired) as restore:
            raise ValueError(f"{err}; resolver rollback failed: {restore}") from err
        raise
    return result


def inherited_link(directory):
    # Adopt only a drop-in created by the per-link role. Never infer a
    # public interface from the first route or rewrite a shared profile.
    files = list(directory.glob("*.network.d/95-frameworks-dns.conf"))
    if not files:
        return None
    if len(files) != 1 or files[0].is_symlink() or files[0].parent.is_symlink():
        raise ValueError("ambiguous managed networkd resolver policy")
    path = files[0]
    name = path.parent.name[:-2]
    config = run("systemd-analyze", "cat-config", "systemd/network/" + name)
    names = re.findall(r"^\s*Name\s*=\s*([a-zA-Z0-9_.-]+)\s*$", config, re.M)
    if len(names) != 1 or profile(names[0]) != path:
        raise ValueError(f"{name} is not a dedicated active profile")
    servers = re.findall(r"^DNS=(\S+)$", path.read_text(), re.M)
    return names[0], validate_servers(servers, [])


def configure_host(link, servers, fallback, explicit, check, restart=False):
    inherited = inherited_link(NETWORK)
    if inherited:
        if link and link != inherited[0]:
            raise ValueError("different managed public link already present")
        link = inherited[0]
        if not explicit:
            servers, fallback = inherited[1], []
    elif not explicit and not link:
        servers, fallback = [], servers + fallback
    return configure_global(GLOBAL, servers, fallback, check, link, restart)


def main():
    from ansible.module_utils.basic import AnsibleModule
    module = AnsibleModule(argument_spec=dict(
        interface=dict(type="str", default=""),
        servers=dict(type="list", elements="str", required=True),
        fallback_servers=dict(type="list", elements="str", default=[]),
        restart=dict(type="bool", default=False),
        explicit=dict(type="bool", default=False),
    ), supports_check_mode=True)
    try:
        result = configure_host(module.params["interface"], module.params["servers"],
                                module.params["fallback_servers"], module.params["explicit"],
                                module.check_mode, module.params["restart"])
    except (OSError, ValueError, subprocess.TimeoutExpired) as err:
        module.fail_json(msg=str(err))
    module.exit_json(**result)


if __name__ == "__main__":
    main()
