// Runs the browser fixture scripts while the network namespace they start in keeps
// gaining and losing a veth pair with addresses, the way Docker changes a shared
// host's interfaces for every network and container. That namespace stands in for
// the host and is itself an unprivileged one, so the test needs no root. A browser
// that sees those changes fails its loopback requests with net::ERR_NETWORK_CHANGED.
// Whether a short script's few sub-millisecond fetches happen to overlap a change is
// luck, so each run also records the network namespace of every Chromium it starts:
// none may share the churning host's.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { loopbackNamespaceRefusal } from "../../../scripts/loopback-netns.mjs";

const repo = join(import.meta.dirname, "..", "..", "..");
const runner = join(repo, "website_marketing", "scripts", "browser-fixtures.mjs");
const playbackContext = join(repo, "scripts", "stack", "test_playback_browser_context.mjs");

// The watcher keeps only Chromium processes descended from this shell, so browsers of
// other jobs on the host are ignored. Chromium overwrites its environment block with
// its process title, so ancestry is what identifies a run's browsers.
const churningHost = `
set -u
ip link set lo up
readlink /proc/self/ns/net > "$NETNS_LOG.host"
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
descends() {
  p=$1
  while [ -n "$p" ] && [ "$p" -gt 1 ]; do
    [ "$p" = "$$" ] && return 0
    p=$(awk '/^PPid:/ { print $2 }' "/proc/$p/status" 2>/dev/null)
  done
  return 1
}
(
  while :; do
    for pid in $(pgrep '^chrom'); do
      if descends "$pid"; then
        readlink "/proc/$pid/ns/net"
      fi
    done
    sleep 0.05
  done
) >> "$NETNS_LOG" 2>/dev/null &
watch=$!
"$@"
status=$?
kill "$churn" "$watch"
exit "$status"
`;

const skip =
  process.platform !== "linux"
    ? "network namespaces are Linux-only"
    : loopbackNamespaceRefusal() !== null && "this host refuses unprivileged network namespaces";

async function runOnChurningHost(script, extraEnv = {}) {
  const dir = await mkdtemp(join(tmpdir(), "browser-netns-"));
  const netnsLog = join(dir, "netns");
  const env = { ...process.env, ...extraEnv, NETNS_LOG: netnsLog };
  delete env.FRAMEWORKS_BROWSER_FIXTURE_HOST_NETNS;
  try {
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
        script,
      ],
      { env, stdio: ["ignore", "pipe", "pipe"] }
    );
    let output = "";
    child.stdout.on("data", (chunk) => (output += chunk));
    child.stderr.on("data", (chunk) => (output += chunk));
    const [code] = await once(child, "exit");
    const hostNetns = (await readFile(`${netnsLog}.host`, "utf8")).trim();
    const browserNetns = new Set(
      (await readFile(netnsLog, "utf8").catch(() => "")).split("\n").filter(Boolean)
    );
    return { code, output, hostNetns, browserNetns };
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

function assertBrowsersLeftHost({ output, hostNetns, browserNetns }) {
  assert.ok(browserNetns.size > 0, `no Chromium of this run was seen\n${output}`);
  assert.ok(
    !browserNetns.has(hostNetns),
    `Chromium ran in the host network namespace ${hostNetns} (seen: ${[...browserNetns]})\n${output}`
  );
}

test(
  "host interface changes do not reach the fixture browser or its loopback servers",
  { skip, timeout: 300_000 },
  async () => {
    const run = await runOnChurningHost(runner, { BROWSER_FIXTURE: "skipper-height.html" });
    assertBrowsersLeftHost(run);
    assert.doesNotMatch(run.output, /ERR_NETWORK_CHANGED|RETRY /, run.output);
    assert.equal(run.code, 0, run.output);
    assert.match(run.output, /All 2 browser fixture runs passed\./, run.output);
  }
);

test(
  "host interface changes do not reach the playback browser-context check",
  { skip, timeout: 120_000 },
  async () => {
    const run = await runOnChurningHost(playbackContext);
    assertBrowsersLeftHost(run);
    assert.equal(run.code, 0, run.output);
    assert.match(run.output, /^PASS named private media works/m, run.output);
  }
);
