import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { checkChartroom, checkForedeck, foreignHost, foreignHostsIn } from "./web-addresses.mjs";

const root = "staging.frameworks.network";
const target = {
  bridge: `https://bridge.${root}`,
  chartroom: `https://chartroom.${root}`,
  foredeck: `https://${root}`,
  root,
};

assert(foreignHost("bridge.frameworks.network", root));
assert(foreignHost("frameworks.network", root));
assert(!foreignHost(`bridge.${root}`, root));
assert(!foreignHost(root, root));
assert(!foreignHost("forum.frameworks.network", root));
assert(!foreignHost("notframeworks.network", root));
assert(!foreignHost("bridge.frameworks.network", "frameworks.network"));
assert.deepEqual(
  foreignHostsIn(`https://logbook.frameworks.network/x security@frameworks.network ${root}`, root),
  ["logbook.frameworks.network"]
);

const chartroomPage = (bridge) => `<!doctype html>
<form id="login-form"><input id="email"><input id="password" type="password"></form>
<button type="submit" form="login-form">Sign in</button>
<script>
  const api = (path) => fetch(${JSON.stringify(bridge)} + path, { method: "POST" });
  document.getElementById("login-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const answer = await api("/auth/login");
    if (!answer.ok) return;
    history.pushState({}, "", "/");
    await new Promise((resolve) => setTimeout(resolve, 200));
    api("/graphql");
  });
</script>`;

const foredeckPage = (path, { site, app, docs }) => `<!doctype html>
<link rel="canonical" href="${site}${path}"/>
<a href="${app}/register">Start</a><a href="${docs}/blog">Blog</a>
<a href="https://forum.frameworks.network">Forum</a><a href="mailto:security@frameworks.network">Report</a>`;

const require = createRequire(new URL("./package.json", import.meta.url));
const { chromium } = require("playwright");
const browser = await chromium.launch({ headless: true });

// withContext serves the given pages at the target's addresses and answers
// every other request, so nothing leaves the browser.
async function withContext({ bridge, foredeck, file = "" }, run) {
  const context = await browser.newContext();
  await context.route("**/*", (route) => {
    const url = new URL(route.request().url());
    if (url.origin === target.chartroom) {
      return route.fulfill({ contentType: "text/html", body: chartroomPage(bridge) });
    }
    if (url.origin === target.foredeck) {
      return /\.\w+$/.test(url.pathname)
        ? route.fulfill({ contentType: "text/plain", body: file })
        : route.fulfill({ contentType: "text/html", body: foredeckPage(url.pathname, foredeck) });
    }
    return route.fulfill({ headers: { "access-control-allow-origin": "*" }, json: { data: {} } });
  });
  try {
    return await run(context);
  } finally {
    await context.close();
  }
}

const own = { site: target.foredeck, app: target.chartroom, docs: `https://logbook.${root}` };
const login = { email: "qa@example.net", password: "synthetic" };
try {
  await withContext({ bridge: target.bridge, foredeck: own }, async (context) => {
    assert.match(await checkChartroom(context, target, login), /all to bridge\.staging/);
    await checkForedeck(context, target);
  });
  await withContext({ bridge: "https://bridge.frameworks.network", foredeck: own }, (context) =>
    assert.rejects(
      checkChartroom(context, target, login),
      /bridge\.frameworks\.network\/auth\/login/
    )
  );
  await withContext({ bridge: "https://api.elsewhere.example", foredeck: own }, (context) =>
    assert.rejects(checkChartroom(context, target, login), /not sent to bridge\.staging/)
  );
  for (const [foredeck, problem] of [
    [{ ...own, docs: "https://logbook.frameworks.network" }, /logbook\.frameworks\.network/],
    [{ ...own, site: "https://frameworks.network" }, /canonical/],
    [{ ...own, app: "https://app.example" }, /no link to/],
  ]) {
    await withContext({ bridge: target.bridge, foredeck }, (context) =>
      assert.rejects(checkForedeck(context, target), problem)
    );
  }
  await withContext(
    { bridge: target.bridge, foredeck: own, file: "https://frameworks.network/pricing" },
    (context) => assert.rejects(checkForedeck(context, target), /sitemap\.xml: frameworks\.network/)
  );
} finally {
  await browser.close();
}
console.log("web address checks verified");
