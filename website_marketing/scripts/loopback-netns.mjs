// Runs a browser fixture process in its own network namespace that holds only
// loopback. Chromium aborts in-flight requests with net::ERR_NETWORK_CHANGED
// whenever an interface or address in its namespace changes, and on a shared
// Linux host every Docker network or container another job creates or removes
// is such a change. In a private namespace those host changes are invisible,
// and the dev server, fixture API and browser still reach each other on
// 127.0.0.1 because they all live in it.
//
// The namespace is an unprivileged user namespace (`unshare --user
// --map-root-user --net`): the mapped root may bring up its own loopback and
// nothing else. macOS has no network namespaces, and Docker there keeps its
// bridges inside its VM, so the process runs in place.

import { spawnSync } from "node:child_process";
import { readlinkSync } from "node:fs";

// The network namespace the launching process ran in. A process whose own
// namespace differs from it runs in the private namespace created for it.
const launchedFrom = "FRAMEWORKS_BROWSER_FIXTURE_HOST_NETNS";
const unshare = [
  "--user",
  "--map-root-user",
  "--net",
  "--",
  "sh",
  "-c",
  'ip link set lo up && exec "$@"',
  "sh",
];

const currentNetns = () => readlinkSync("/proc/self/ns/net");

// The command that reruns this process in a loopback-only namespace, or null
// when it already runs in one or the platform has no network namespaces.
export function loopbackNamespaceLaunch({
  platform = process.platform,
  env = process.env,
  netns = platform === "linux" ? currentNetns() : "",
  execPath = process.execPath,
  execArgv = process.execArgv,
  argv = process.argv,
} = {}) {
  if (platform !== "linux") return null;
  if (env[launchedFrom] && env[launchedFrom] !== netns) return null;
  return {
    command: "unshare",
    args: [...unshare, execPath, ...execArgv, ...argv.slice(1)],
    env: { ...env, [launchedFrom]: netns },
  };
}

// Why this host refuses an unprivileged user and network namespace, or null
// when it grants one.
export function loopbackNamespaceRefusal() {
  const probe = spawnSync("unshare", [...unshare, "true"], { encoding: "utf8" });
  if (!probe.error && probe.status === 0) return null;
  return probe.error?.message || probe.stderr.trim() || `exit ${probe.status}`;
}

// Reruns the calling script in a loopback-only namespace and exits with its
// status; returns when the caller already runs isolated, on macOS, and on a
// Linux host that refuses unprivileged namespaces. Ubuntu 23.10 and later
// refuse them by default (kernel.apparmor_restrict_unprivileged_userns=1),
// which includes single-tenant CI runners with no other jobs changing their
// interfaces; the run then stays in the host namespace and says so.
export function isolateFromHostNetwork(options) {
  const launch = loopbackNamespaceLaunch(options);
  if (!launch) return;
  const refusal = loopbackNamespaceRefusal();
  if (refusal) {
    console.warn(
      "browser fixtures run in the host network namespace, where interface changes by other " +
        `jobs abort loopback requests: \`unshare --user --map-root-user --net\` failed: ${refusal}. ` +
        "Ubuntu allows it after `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`."
    );
    return;
  }
  const child = spawnSync(launch.command, launch.args, { env: launch.env, stdio: "inherit" });
  if (child.error) throw child.error;
  process.exit(child.status ?? 1);
}
