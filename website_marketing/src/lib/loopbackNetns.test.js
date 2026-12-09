import assert from "node:assert/strict";
import { test } from "node:test";

import { loopbackNamespaceLaunch } from "../../../scripts/loopback-netns.mjs";

const host = "net:[4026531840]";
const launch = (options) =>
  loopbackNamespaceLaunch({
    platform: "linux",
    env: {},
    netns: host,
    execPath: "/usr/bin/node",
    execArgv: ["--no-warnings"],
    argv: ["/usr/bin/node", "scripts/browser-fixtures.mjs"],
    ...options,
  });

test("a Linux fixture run reruns itself in a loopback-only user and network namespace", () => {
  assert.deepEqual(launch(), {
    command: "unshare",
    args: [
      "--user",
      "--map-root-user",
      "--net",
      "--",
      "sh",
      "-c",
      'ip link set lo up && exec "$@"',
      "sh",
      "/usr/bin/node",
      "--no-warnings",
      "scripts/browser-fixtures.mjs",
    ],
    env: { FRAMEWORKS_BROWSER_FIXTURE_HOST_NETNS: host },
  });
});

test("the rerun process, out of the namespace it was launched from, runs in place", () => {
  assert.equal(
    launch({ env: { FRAMEWORKS_BROWSER_FIXTURE_HOST_NETNS: host }, netns: "net:[4026532999]" }),
    null
  );
});

test("an inherited launch record for the namespace the process still runs in isolates again", () => {
  assert.equal(launch({ env: { FRAMEWORKS_BROWSER_FIXTURE_HOST_NETNS: host } }).command, "unshare");
});

test("macOS, without network namespaces, runs in place", () => {
  assert.equal(launch({ platform: "darwin", netns: "" }), null);
});
