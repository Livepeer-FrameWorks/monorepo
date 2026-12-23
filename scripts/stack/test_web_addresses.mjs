import assert from "node:assert/strict";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import {
  checkBridge,
  checkChartroom,
  checkForedeck,
  checkLogbook,
  foreignHost,
  foreignHostsIn,
  resolverRules,
} from "./web-addresses.mjs";

const root = "staging.frameworks.network";
const target = {
  bridge: `https://bridge.${root}`,
  chartroom: `https://chartroom.${root}`,
  foredeck: `https://${root}`,
  logbook: `https://logbook.${root}`,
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
  addEventListener("load", () => setTimeout(() => api("/auth/refresh"), 200));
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

const logbookPage = (path, { site, app, bridge, socket }) => `<!doctype html>
<link rel="canonical" href="${site}${path}"/>
<script>globalThis.__FRAMEWORKS_RUNTIME_CONFIG__ = { site: { graphqlWsUrl: ${JSON.stringify(socket)} } };</script>
<a href="${app}">Sign up</a><a href="/blog/">Blog</a><code>${bridge}/graphql</code>
<div hidden><div class="docs-auth-wrapper"><button class="docs-auth-btn">Sign in</button></div></div>
<div class="docs-auth-wrapper"><button class="docs-auth-btn">Sign in</button></div>
<script>
  const wrapper = document.querySelectorAll(".docs-auth-wrapper")[1];
  fetch(${JSON.stringify(bridge)} + "/auth/me");
  wrapper.firstChild.addEventListener("click", () => {
    wrapper.innerHTML = '<form class="docs-auth-form"><input type="email"><input type="password"><button type="submit">Sign in</button></form>';
    wrapper.firstChild.addEventListener("submit", async (event) => {
      event.preventDefault();
      const answer = await fetch(${JSON.stringify(bridge)} + "/auth/login", { method: "POST" });
      if (answer.ok) wrapper.innerHTML = '<button class="docs-auth-btn docs-auth-btn--user">Q</button>';
    });
  });
</script>`;

const require = createRequire(new URL("./package.json", import.meta.url));
const { chromium } = require("playwright");
const browser = await chromium.launch({ headless: true });

// withContext serves the given pages at the target's addresses and answers
// every other request, so nothing leaves the browser.
async function withContext({ bridge, foredeck, logbook, file = "" }, run) {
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
    if (url.origin === target.logbook) {
      return /\.\w+$/.test(url.pathname)
        ? route.fulfill({ contentType: "text/plain", body: file })
        : route.fulfill({ contentType: "text/html", body: logbookPage(url.pathname, logbook) });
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
      /bridge\.frameworks\.network\/auth\/refresh/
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

  const docs = {
    site: target.logbook,
    app: target.chartroom,
    bridge: target.bridge,
    socket: `wss://bridge.${root}/graphql/ws`,
  };
  await withContext({ logbook: docs }, async (context) =>
    assert.match(await checkLogbook(context, target, login), /all to bridge\.staging/)
  );
  for (const [logbook, problem] of [
    [
      { ...docs, bridge: "https://bridge.frameworks.network" },
      /source: bridge\.frameworks\.network/,
    ],
    [{ ...docs, bridge: "https://api.elsewhere.example" }, /not sent to bridge\.staging/],
    [{ ...docs, socket: "wss://api.elsewhere.example/graphql/ws" }, /GraphQL/],
    [{ ...docs, socket: undefined }, /GraphQL/],
    [{ ...docs, site: "https://logbook.frameworks.network" }, /canonical/],
    [{ ...docs, app: "https://app.example" }, /no link to/],
  ]) {
    await withContext({ logbook }, (context) =>
      assert.rejects(checkLogbook(context, target, login), problem)
    );
  }
  await withContext(
    { logbook: docs, file: "https://logbook.frameworks.network/blog/" },
    (context) =>
      assert.rejects(
        checkLogbook(context, target, login),
        /sitemap-index\.xml: logbook\.frameworks\.network/
      )
  );
} finally {
  await browser.close();
}

// A Chartroom built for another deployment calls that deployment's Bridge. One
// real server stands in for both, told apart by the Host header: without the
// resolver rules the other Bridge sees the page's requests, and with them
// neither a preflight, a POST nor a WebSocket. Requests are not intercepted,
// because Playwright then answers preflights itself.
const seen = [];
const foreign = createServer((request, response) => {
  if (request.headers.host.startsWith("chartroom.localhost")) {
    response.writeHead(200, { "content-type": "text/html" });
    response.end(wrongBuild);
    return;
  }
  // The check signs out at the target's own Bridge when it ends.
  if (request.headers.host === foreignBridge) seen.push(`${request.method} ${request.url}`);
  response.writeHead(200, {
    "access-control-allow-origin": "*",
    "access-control-allow-headers": "*",
  });
  response.end("{}");
});
foreign.on("upgrade", (request, socket) => {
  seen.push(`WebSocket ${request.url}`);
  socket.destroy();
});
await new Promise((resolve) => foreign.listen(0, "127.0.0.1", resolve));
const foreignBridge = `bridge.frameworks.network:${foreign.address().port}`;
const wrongBuild = `<!doctype html>
<form id="login-form"><input id="email"><input id="password" type="password"></form>
<button type="submit" form="login-form">Sign in</button>
<script>
  const post = (path, body) => fetch("http://${foreignBridge}" + path, {
    method: "POST", headers: { "content-type": "application/json" }, body,
  });
  new WebSocket("ws://${foreignBridge}/graphql/ws");
  window.done = new Promise((resolve) => {
    addEventListener("load", () => setTimeout(resolve, 200));
  }).then(() => post("/auth/refresh", "{}")).catch(() => {});
  document.getElementById("login-form").addEventListener("submit", (event) => {
    event.preventDefault();
    window.submitted?.();
    window.done = post("/auth/login", document.getElementById("password").value).catch(() => {});
  });
</script>`;

async function openWrongBuild(rules, run) {
  const wrong = await chromium.launch({
    headless: true,
    args: [
      `--host-resolver-rules=${[...rules, "MAP bridge.frameworks.network 127.0.0.1"].join(",")}`,
      "--disable-features=LocalNetworkAccessChecks",
    ],
  });
  try {
    const context = await wrong.newContext();
    const own = (name) => `http://${name}.localhost:${foreign.address().port}`;
    await run(context, { bridge: own("bridge"), chartroom: own("chartroom"), root: "localhost" });
  } finally {
    await wrong.close();
  }
}
async function submitBlindly(context, { chartroom }) {
  const page = await context.newPage();
  await page.goto(`${chartroom}/login`);
  await page.locator("#password").fill(login.password);
  await page.locator("button").click();
  await page.evaluate(() => window.done);
}
try {
  await openWrongBuild([], submitBlindly);
  for (const request of ["OPTIONS /auth/login", "POST /auth/login", "WebSocket /graphql/ws"]) {
    assert(seen.includes(request), `the control run sends ${request}: ${seen}`);
  }
  seen.length = 0;
  await openWrongBuild(resolverRules("localhost"), submitBlindly);
  let submitted = false;
  await openWrongBuild(resolverRules("localhost"), async (context, wrong) => {
    await context.exposeFunction("submitted", () => (submitted = true));
    await assert.rejects(checkChartroom(context, wrong, login), /requests to another FrameWorks/);
  });
  assert(!submitted, "a wrong build is refused before the login is typed");
  assert.deepEqual(seen, [], "nothing reaches another deployment");
} finally {
  foreign.close();
}

// Bridge's answers to agents, from a server that names the given address.
async function withBridge({ named, missing, prompt }, run) {
  const server = createServer((request, response) => {
    const own = `http://${request.headers.host}`;
    if (request.url === missing) {
      response.writeHead(404).end("{}");
    } else if (request.url === "/mcp" && request.headers.authorization === "Bearer token") {
      let body = "";
      request.on("data", (part) => (body += part));
      request.on("end", () => {
        const { id, method } = JSON.parse(body);
        if (method !== "initialize" && request.headers["mcp-session-id"] !== "s1") {
          return response.writeHead(400).end("no session");
        }
        const text = method === "prompts/get" ? (prompt ?? `edge.${root}`) : `logbook.${root}`;
        response.setHeader("mcp-session-id", "s1");
        response.end(id ? `data: ${JSON.stringify({ jsonrpc: "2.0", id, result: { text } })}` : "");
      });
    } else if (request.url === "/mcp") {
      const metadata = `${named ?? own}/.well-known/oauth-protected-resource`;
      response.writeHead(401, { "www-authenticate": `Bearer resource_metadata="${metadata}"` });
      response.end("{}");
    } else {
      response.end(`${named ?? own}/mcp security@frameworks.network`);
    }
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  try {
    return await run({ ...target, bridge: `http://127.0.0.1:${server.address().port}` });
  } finally {
    server.close();
  }
}
await withBridge({}, async (own) => assert.match(await checkBridge(own), /name only staging/));
await withBridge({ named: "https://bridge.frameworks.network" }, (wrong) =>
  assert.rejects(checkBridge(wrong), (error) => {
    assert.match(error.message, /mcp\.json: bridge\.frameworks\.network/);
    assert.match(error.message, /\/mcp: HTTP 401/);
    return true;
  })
);
await withBridge({}, async (own) =>
  assert.match(await checkBridge(own, "token"), /2 MCP answers name only staging/)
);
await withBridge({ prompt: "edge.frameworks.network" }, (wrong) =>
  assert.rejects(checkBridge(wrong, "token"), /self_hosting prompt: edge\.frameworks\.network/)
);
await withBridge({ prompt: "edge.{root_domain}" }, (wrong) =>
  assert.rejects(checkBridge(wrong, "token"), /self_hosting prompt: does not name staging/)
);
await withBridge({}, (own) =>
  assert.rejects(checkBridge(own, "expired"), /knowledge:\/\/sources: HTTP 401/)
);
// A Bridge reached at another address than its public one.
await withBridge({ named: `https://bridge.${root}` }, async ({ bridge: bridgeAddress }) =>
  assert.match(await checkBridge({ ...target, bridgeAddress }), /name only staging/)
);
await withBridge({ missing: "/llms.txt" }, (wrong) =>
  assert.rejects(checkBridge(wrong), /llms\.txt: HTTP 404/)
);
console.log("web address checks verified");
