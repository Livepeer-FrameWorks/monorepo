#!/usr/bin/env python3
"""Converge a Kafka cluster's SCRAM credentials and ACLs to a desired state.

Reads one JSON document from the path given as the only argument:

  bin              Kafka's bin directory
  bootstrap        broker address the admin tools dial
  command_config   admin client properties file, or "" for an unauthenticated
                   listener (only while the cluster has no authorizer)
  scram            [{name, password}] upserted as SCRAM-SHA-512 credentials
  acls             [{principal, resource_type, name, pattern, operation}]
                   allow bindings for any host
  managed          principals whose bindings this file owns: a binding of a
                   managed principal that is not desired is removed, after
                   every desired one exists, so a principal never loses
                   access it keeps

Prints "changed" when it altered anything. Passwords travel in a mode-0600
temporary file, never on a command line.
"""

import json
import os
import re
import subprocess
import sys
import tempfile

ENV = dict(os.environ, KAFKA_HEAP_OPTS="-Xms64m -Xmx256m", KAFKA_JMX_OPTS="-Djava.awt.headless=true", JMX_PORT="")

RESOURCE_FLAGS = {"TOPIC": "--topic", "GROUP": "--group", "CLUSTER": "--cluster", "TRANSACTIONAL_ID": "--transactional-id"}
RESOURCE_RE = re.compile(r"ResourcePattern\(resourceType=(\w+), name=(.*), patternType=(\w+)\)")
BINDING_RE = re.compile(r"\(principal=([^,]+), host=([^,]+), operation=(\w+), permissionType=(\w+)\)")


def run(spec, tool, args):
    cmd = [os.path.join(spec["bin"], tool), "--bootstrap-server", spec["bootstrap"]]
    if spec.get("command_config"):
        cmd += ["--command-config", spec["command_config"]]
    result = subprocess.run(cmd + args, env=ENV, capture_output=True, text=True, check=False)
    if result.returncode != 0:
        sys.stderr.write(f"{tool} {' '.join(a for a in args if 'password' not in a)} failed:\n{result.stdout}\n{result.stderr}\n")
        sys.exit(1)
    return result.stdout


def key(principal, resource_type, name, pattern, operation):
    return (principal, resource_type.upper(), name, pattern.upper(), operation.upper())


def current_bindings(spec):
    bindings = set()
    resource = None
    for line in run(spec, "kafka-acls.sh", ["--list"]).splitlines():
        match = RESOURCE_RE.search(line)
        if match:
            resource = match.groups()
            continue
        match = BINDING_RE.search(line)
        if match and resource and match.group(4) == "ALLOW" and match.group(2) == "*":
            bindings.add(key(match.group(1), resource[0], resource[1], resource[2], match.group(3)))
    return bindings


def acl_args(action, binding):
    principal, resource_type, name, pattern, operation = binding
    # kafka-acls parses names such as DescribeConfigs, while its listing uses enum names.
    cli_operation = operation.title().replace("_", "")
    args = [action, "--allow-principal", principal, "--allow-host", "*", "--operation", cli_operation]
    flag = RESOURCE_FLAGS[resource_type]
    args += [flag] if resource_type == "CLUSTER" else [flag, name, "--resource-pattern-type", pattern.lower()]
    if action == "--remove":
        args.append("--force")
    return args


def sync_scram(spec):
    for user in spec.get("scram", []):
        fd, path = tempfile.mkstemp(prefix="kafka-scram-")
        try:
            with os.fdopen(fd, "w") as handle:
                # kafka-configs strips the [] grouping only from --add-config
                # arguments; a config file's value is taken literally.
                handle.write(f"SCRAM-SHA-512=iterations=8192,password={user['password']}\n")
            run(spec, "kafka-configs.sh", ["--alter", "--entity-type", "users", "--entity-name", user["name"], "--add-config-file", path])
        finally:
            os.unlink(path)
    return bool(spec.get("scram"))


def sync_acls(spec):
    desired = {key(a["principal"], a["resource_type"], a["name"], a["pattern"], a["operation"]) for a in spec.get("acls", [])}
    managed = set(spec.get("managed", []))
    current = current_bindings(spec)
    missing = sorted(desired - current)
    stale = sorted(b for b in current - desired if b[0] in managed)
    for binding in missing:
        run(spec, "kafka-acls.sh", acl_args("--add", binding))
    for binding in stale:
        run(spec, "kafka-acls.sh", acl_args("--remove", binding))
    return bool(missing or stale)


def main():
    with open(sys.argv[1], encoding="utf-8") as handle:
        spec = json.load(handle)
    changed = sync_scram(spec)
    if spec.get("acls") is not None:
        changed = sync_acls(spec) or changed
    if changed:
        print("changed")


if __name__ == "__main__":
    main()
