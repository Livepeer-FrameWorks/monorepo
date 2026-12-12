import "virtual:react-router/inject-hmr-runtime";
import { createElement } from "react";
import { createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router";
import PublicIncidents from "../../src/components/pages/PublicIncidents.jsx";
import StatusPage from "../../src/components/pages/StatusPage.jsx";

const report = document.querySelector("output");
const host = document.querySelector("#fixture");
const fetched = window.fetch;
const interval = window.setInterval;
let refresh;
let result;
let networkReply;
window.setInterval = (callback, delay, ...args) => {
  if (delay === 30_000) refresh = callback;
  return interval(callback, delay, ...args);
};
window.fetch = (input, options) => {
  const path = new URL(input instanceof Request ? input.url : String(input), location.origin)
    .pathname;
  if (path === "/v1/status/incidents") {
    return Promise.resolve(result ? Response.json(result) : Response.json({}, { status: 503 }));
  }
  if (path === "/graphql" && networkReply) return networkReply();
  return fetched(input, options);
};

async function expectText(text) {
  for (let attempt = 0; attempt < 120; attempt += 1) {
    if (host.textContent.includes(text)) return;
    await new Promise((resolve) => setTimeout(resolve, 25));
  }
  throw new Error(`Missing "${text}" in "${host.textContent}"`);
}

const root = createRoot(host);
const now = new Date().toISOString();
const issue = {
  publicId: "fixture-issue",
  kind: "known_issue",
  status: "identified",
  title: "DVR recordings missing",
  impactSummary: "Some recordings are unavailable.",
  scope: [{ component: "dvr", region: "us", impact: "degraded" }],
  updates: [{ publishedAt: now, status: "identified", message: "Recovery is underway." }],
};

try {
  root.render(createElement(PublicIncidents));
  await expectText("Incident updates unavailable.");
  if (!host.querySelector('a[href*="discord.gg"]'))
    throw new Error("Missing emergency Discord link");

  result = { checkedAt: now, open: [issue], recent: [] };
  refresh();
  await expectText("Recovery is underway.");
  await expectText("DVR and recordings · US · Degraded");

  result = undefined;
  refresh();
  await expectText("Showing incident updates last checked");
  await expectText("DVR recordings missing");
  if (host.textContent.includes("No active incidents"))
    throw new Error("Stale feed implies no incidents");

  result = {
    checkedAt: new Date().toISOString(),
    open: [],
    recent: [{ ...issue, status: "resolved" }],
  };
  refresh();
  await expectText("No active incidents or known issues.");
  await expectText("Recent resolutions");
  await expectText("DVR recordings missing");

  result = { checkedAt: new Date().toISOString(), open: [issue], recent: [] };
  networkReply = () =>
    Promise.resolve(
      Response.json({
        data: { networkStatus: { clusters: [{ clusterId: "fixture-us", status: "healthy" }] } },
      })
    );
  root.render(createElement(MemoryRouter, null, createElement(StatusPage)));
  await expectText("Network operational");
  await expectText("DVR recordings missing");

  const refreshNetwork = [...host.querySelectorAll("button")].find(
    (button) => button.textContent.trim() === "Refresh"
  );
  networkReply = () => Promise.resolve(Response.json({}, { status: 503 }));
  refreshNetwork.click();
  await expectText("Network data stale");

  let settleNetwork;
  networkReply = () => new Promise((resolve) => (settleNetwork = resolve));
  refreshNetwork.click();
  await expectText("Refreshing…");
  if (host.textContent.includes("Network operational")) {
    throw new Error("Refreshing an unavailable network feed displayed stale data as operational");
  }
  settleNetwork(Response.json({}, { status: 503 }));

  report.textContent =
    "Cold failure, live issue, stale fallback, resolved history, and independent network health passed.";
  report.dataset.status = "pass";
} catch (error) {
  report.textContent = error.message;
  report.dataset.status = "fail";
} finally {
  root.unmount();
  window.fetch = fetched;
  window.setInterval = interval;
}
