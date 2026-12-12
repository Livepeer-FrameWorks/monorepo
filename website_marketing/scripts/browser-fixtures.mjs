// Runs the layout fixtures in test/browser/ against the dev server in headless
// Chromium. Each fixture loads a real route in an iframe at a fixed width and
// sets data-status="pass" or "fail" on its <output>; any fail, or a fixture
// that never reports, fails the run.
//
// usage: node scripts/browser-fixtures.mjs   (needs `playwright install chromium`)

import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:net";
import { join } from "node:path";
import { chromium } from "playwright";
import { runBrowserFixture } from "./browser-fixture.mjs";
import { isolateFromHostNetwork } from "../../scripts/loopback-netns.mjs";
import { startNetworkFixtureAPI } from "../test/browser/network-fixture-api.mjs";

// The dev server, the fixture API and Chromium share one loopback-only network
// namespace, so interfaces other jobs add to the host cannot abort their requests.
isolateFromHostNetwork();

const siteDir = join(import.meta.dirname, "..");
const fixtureDir = join(siteDir, "test", "browser");

// Fixture runs that need no running backend. The dev server proxies the API to
// the synthetic network fixture API, so the explorer views render with data.
const cases = [
  ["header-and-headlines.html", "width=390"],
  ["header-and-headlines.html", "width=1280"],
  ["header-and-headlines.html", "width=1440"],
  ["network-layout.html", "width=390"],
  ["network-layout.html", "width=768"],
  ["network-layout.html", "width=1280"],
  ["network-layout.html", "view=network&width=390"],
  ["network-layout.html", "view=network&width=768"],
  ["network-layout.html", "view=network&width=1280"],
  ["skipper-height.html", "width=390"],
  ["skipper-height.html", "width=1280"],
  ["stream-test-lifecycle.html", ""],
  ["public-incidents.html", ""],
].filter(([fixture]) => !process.env.BROWSER_FIXTURE || fixture === process.env.BROWSER_FIXTURE);
if (cases.length === 0) throw new Error(`Unknown browser fixture: ${process.env.BROWSER_FIXTURE}`);

const freePort = () =>
  new Promise((resolve, reject) => {
    const server = createServer();
    server.unref();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address();
      server.close(() => resolve(port));
    });
  });

async function waitForServer(url, child, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (child.exitCode !== null) throw new Error(`dev server exited with ${child.exitCode}`);
    try {
      const response = await fetch(url);
      if (response.ok) return;
    } catch {
      // not listening yet
    }
    await new Promise((resolve) => setTimeout(resolve, 500));
  }
  throw new Error(`dev server did not answer ${url} within ${timeoutMs / 1000}s`);
}

const fixtureAPI = await startNetworkFixtureAPI({ requireExplorerFields: true });
const port = await freePort();
const origin = `http://127.0.0.1:${port}`;
const devServer = spawn("pnpm", ["exec", "react-router", "dev"], {
  cwd: siteDir,
  env: {
    ...process.env,
    HOST: "127.0.0.1",
    PORT: String(port),
    // Network routes get synthetic fixture data; every other API route answers 404 at once.
    DEV_PROXY_GATEWAY_URL: fixtureAPI.origin,
    VITE_GRAPHQL_HTTP_URL: "/graphql",
    VITE_MCP_URL: "/mcp",
  },
  stdio: ["ignore", "pipe", "pipe"],
  detached: true,
});
let serverLog = "";
devServer.stdout.on("data", (chunk) => (serverLog += chunk));
devServer.stderr.on("data", (chunk) => (serverLog += chunk));

const stopServer = () => {
  if (devServer.exitCode === null) {
    try {
      process.kill(-devServer.pid, "SIGTERM");
    } catch {
      devServer.kill("SIGTERM");
    }
  }
};
process.on("exit", stopServer);

let failed = 0;
try {
  await waitForServer(`${origin}/`, devServer, 120_000);
  const browser = await chromium.launch();
  try {
    for (const [fixture, query] of cases) {
      const url = `${origin}/@fs${join(fixtureDir, fixture)}?${query}`;
      const printDiagnostics = (result) => {
        console.error(`Browser diagnostics: ${result.diagnostics.join("\n") || "none captured"}`);
        console.error(serverLog.slice(-4000));
      };
      const { status, report, diagnostics } = await runBrowserFixture(browser, url, (result) => {
        console.error(
          `RETRY ${fixture}?${query}: local bootstrap request aborted by network change`
        );
        console.error(result.report);
        printDiagnostics(result);
      });
      if (status !== "pass") {
        failed += 1;
        printDiagnostics({ diagnostics });
      }
      console.log(`${status === "pass" ? "PASS" : "FAIL"} ${fixture}?${query} (${status})`);
      for (const line of String(report).trim().split("\n")) console.log(`    ${line}`);
    }
  } finally {
    await browser.close();
  }
} catch (error) {
  failed += 1;
  console.error(`browser fixtures could not run: ${error.message}`);
  console.error(serverLog.slice(-4000));
} finally {
  stopServer();
  await fixtureAPI.close();
}

if (failed > 0) {
  console.error(`${failed} browser fixture run(s) failed`);
  process.exit(1);
}
console.log(`All ${cases.length} browser fixture runs passed.`);
