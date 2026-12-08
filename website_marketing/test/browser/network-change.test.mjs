// Runs the browser fixture runner while the network namespace it starts in keeps
// gaining and losing a veth pair with addresses, the way Docker changes a shared
// host's interfaces for every network and container. That namespace stands in for
// the host and is itself an unprivileged one, so the test needs no root. A runner
// whose browser sees those changes logs net::ERR_NETWORK_CHANGED for its loopback
// requests to the dev server; the runner must keep its browser and servers out of them.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { join } from "node:path";
import { test } from "node:test";
import { loopbackNamespaceRefusal } from "../../scripts/loopback-netns.mjs";

const runner = join(import.meta.dirname, "..", "..", "scripts", "browser-fixtures.mjs");

const churningHost = `
set -u
ip link set lo up
(
  while :; do
    ip link add churn0 type veth peer name churn1
    ip addr add 10.77.0.1/24 dev churn0
    ip link set churn0 up
    ip link set churn1 up
    sleep 0.1
    ip link del churn0
    sleep 0.1
  done
) >/dev/null 2>&1 &
churn=$!
"$@"
status=$?
kill "$churn"
exit "$status"
`;

test(
  "host interface changes do not reach the fixture browser or its loopback servers",
  {
    skip:
      process.platform !== "linux"
        ? "network namespaces are Linux-only"
        : loopbackNamespaceRefusal() !== null &&
          "this host refuses unprivileged network namespaces",
    timeout: 300_000,
  },
  async () => {
    const env = { ...process.env, BROWSER_FIXTURE: "skipper-height.html" };
    delete env.FRAMEWORKS_BROWSER_FIXTURE_HOST_NETNS;
    const child = spawn(
      "unshare",
      [
        "--user",
        "--map-root-user",
        "--net",
        "--",
        "sh",
        "-c",
        churningHost,
        "sh",
        process.execPath,
        runner,
      ],
      { env, stdio: ["ignore", "pipe", "pipe"] }
    );
    let output = "";
    child.stdout.on("data", (chunk) => (output += chunk));
    child.stderr.on("data", (chunk) => (output += chunk));
    const [code] = await once(child, "exit");

    assert.doesNotMatch(output, /ERR_NETWORK_CHANGED|RETRY /, output);
    assert.equal(code, 0, output);
    assert.match(output, /All 2 browser fixture runs passed\./, output);
  }
);
