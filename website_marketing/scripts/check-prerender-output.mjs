import {
  cpSync,
  existsSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  statSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { deploymentHosts } from "../../scripts/check-deployment-hosts.mjs";
import { renderClientDir } from "../../scripts/render-public-runtime-config.mjs";

const buildDir = join(process.cwd(), "build", "client");

// The checks below read a copy rendered the way a container renders it when it
// starts, for a cluster that is not the hosted platform.
const clientDir = mkdtempSync(join(tmpdir(), "foredeck-rendered-"));
process.on("exit", () => rmSync(clientDir, { recursive: true, force: true }));
cpSync(buildDir, clientDir, { recursive: true });
await renderClientDir("foredeck", clientDir, {
  BASEMAP_PROVIDER: "openfreemap",
  BASEMAP_STYLE: "dark",
  GATEWAY_PUBLIC_URL: "https://bridge.cluster.example",
  WEBAPP_PUBLIC_URL: "https://chartroom.cluster.example",
  MARKETING_PUBLIC_URL: "https://cluster.example",
  DOCS_PUBLIC_URL: "https://logbook.cluster.example",
  FORMS_PUBLIC_URL: "https://steward.cluster.example",
  FROM_EMAIL: "info@cluster.example",
  ABUSE_EMAIL: "abuse@cluster.example",
});

// The showcase renders its group labels and lead item from the generated
// status data.
const statusData = JSON.parse(
  readFileSync(join(process.cwd(), "src", "data", "status.json"), "utf8")
);
const showcaseTierLabels = statusData.tiers.map((tier) => tier.label);

const routes = [
  [
    "index.html",
    "FrameWorks - Independent Video Cloud, Hosted or Self-Hosted",
    "Run the whole live video path",
  ],
  // Snippet stops before "QoE & Geo" because the built title HTML-encodes the ampersand.
  ["analytics/index.html", "FrameWorks Analytics - Real-Time Streaming Telemetry"],
  ["pricing/index.html", "FrameWorks Pricing - Hosted, Hybrid, and Self-Hosted Video Cloud"],
  [
    "about/index.html",
    "About FrameWorks - Built by the Team Behind MistServer",
    'href="/network?view=livepeer"',
  ],
  [
    "showcase/index.html",
    "FrameWorks Showcase - What Ships Today and What Comes Next",
    statusData.features.streamcrafter.showcase.title,
    'href="/stream-test"',
    // Each group is titled with its status.json label, not a page-local name.
    ...showcaseTierLabels.map((label) => `<h2 class="headline-stack__title">${label}</h2>`),
  ],
  [
    "stream-test/index.html",
    "Stream Test - Try the FrameWorks Player and StreamCrafter",
    "utm_content=stream-test-final",
    'href="/contact?topic=engineering"',
  ],
  ["contact/index.html", "Contact FrameWorks - Talk to the Video Engineers"],
  [
    "network/index.html",
    "FrameWorks Network Explorer - Infrastructure and Livepeer Transcoding Map",
    '<link rel="canonical" href="https://cluster.example/network"/>',
    'property="og:url" content="https://cluster.example/network"',
    "Network explorer",
  ],
  ["status/index.html", "FrameWorks Status - Live Streaming Network Health"],
  ["privacy/index.html", "FrameWorks Privacy Policy"],
  [
    "terms/index.html",
    "FrameWorks Terms of Service",
    "Terms governing your use of FrameWorks.",
    'href="/aup" class="text-accent underline">FrameWorks Acceptable Use Policy</a>',
    'href="/privacy" class="text-accent underline">our Privacy Policy</a>',
    'href="/abuse" class="text-accent underline">Report abuse</a>',
    "For prepaid accounts, metered usage is deducted from your prepaid balance as usage is reported.",
    "For postpaid accounts, metered usage is invoiced after each billing period, with payment due 14 days after that period ends.",
  ],
  [
    "aup/index.html",
    "FrameWorks Acceptable Use Policy",
    "restreaming TV or sports channels you are not licensed to redistribute",
    "online cockfighting (e-sabong)",
    "New free accounts must verify a payment method before their streams reach a public audience.",
    'href="/abuse" class="text-accent underline">Report abuse</a>',
  ],
  // Snippets stop before the ampersand because the built HTML encodes it.
  [
    "abuse/index.html",
    "Report Abuse",
    "What a notice must contain",
    "We terminate accounts that receive repeated valid notices.",
    "Counter-notices and appeals",
    'href="mailto:abuse@cluster.example?subject=Copyright%20notice&amp;body=',
  ],
  // Snippet stops before "& Responsible" because the built title HTML-encodes the ampersand.
  [
    "security/index.html",
    "FrameWorks Security",
    "needs our written permission first",
    "test a copy you host yourself",
  ],
  // serve answers unknown paths with this page.
  ["404.html", "Page not found", "This page does not exist", 'href="/showcase"'],
];

const staticFiles = [
  "health",
  "robots.txt",
  "llms.txt",
  "sitemap.xml",
  "favicon.ico",
  "favicon-192.png",
  "apple-touch-icon.png",
  "site.webmanifest",
  ".well-known/security.txt",
];
const failures = [
  ...deploymentHosts(buildDir).map((host) => `the build names a deployment host: ${host}`),
  ...deploymentHosts(clientDir, { rendered: true }).map(
    (host) => `another cluster would serve a deployment host: ${host}`
  ),
];

for (const [relativePath, ...snippets] of routes) {
  const absolutePath = join(clientDir, relativePath);
  if (!existsSync(absolutePath)) {
    failures.push(`missing route output: build/client/${relativePath}`);
    continue;
  }

  const html = readFileSync(absolutePath, "utf8");
  for (const snippet of snippets) {
    if (!html.includes(snippet)) {
      failures.push(`build/client/${relativePath} missing ${JSON.stringify(snippet)}`);
    }
  }

  // Search and assistive clients need one document title and one primary
  // heading per prerendered content route.
  const titleMatch = html.match(/<title>([^<]*)<\/title>/);
  if (!titleMatch || titleMatch[1].trim().length === 0) {
    failures.push(`build/client/${relativePath} has no non-empty <title>`);
  }
  const h1Count = (html.match(/<h1[\s>]/g) || []).length;
  if (h1Count !== 1) {
    failures.push(`build/client/${relativePath} has ${h1Count} <h1> tags (expected exactly 1)`);
  }
  const emptyHeadings = html.match(/<h[1-6][^>]*>\s*<\/h[1-6]>/g) || [];
  if (emptyHeadings.length > 0) {
    failures.push(`build/client/${relativePath} has ${emptyHeadings.length} empty heading tag(s)`);
  }

  if (!html.includes('<main id="main-content">')) {
    failures.push(`build/client/${relativePath} is missing the primary main landmark`);
  }
}

const homeHtml = readFileSync(join(clientDir, "index.html"), "utf8");
if (!homeHtml.includes("hero-player-card__overlay-glitch")) {
  failures.push("build/client/index.html is missing the animated hero glitch overlay");
}
if (!homeHtml.includes("hero-player-card__standby")) {
  failures.push("build/client/index.html is missing the automatic-player standby surface");
}
if (homeHtml.includes("Start live demo")) {
  failures.push("build/client/index.html unexpectedly requires a click to start the live demo");
}

const executableHomeHead = homeHtml
  .split("</head>", 1)[0]
  .replaceAll(/<noscript>[\s\S]*?<\/noscript>/g, "");
for (const deferredRuntime of [
  "fonts.googleapis.com",
  "NetworkMap-",
  "player-",
  "hls-",
  "video.es-",
  "dash.all",
  "maplibre-gl-",
]) {
  if (executableHomeHead.includes(deferredRuntime)) {
    failures.push(`build/client/index.html eagerly loads deferred runtime ${deferredRuntime}`);
  }
}

const landingSource = readFileSync(
  join(process.cwd(), "src/components/pages/LandingPage.jsx"),
  "utf8"
);
if (
  !landingSource.includes("requestIdleCallback(loadPlayer") ||
  !landingSource.includes("autoplay: true")
) {
  failures.push("LandingPage must automatically load and autoplay the deferred live player");
}

for (const relativePath of staticFiles) {
  const absolutePath = join(clientDir, relativePath);
  if (!existsSync(absolutePath)) {
    failures.push(`missing static output: build/client/${relativePath}`);
  }
}

const assetsDir = join(clientDir, "assets");
const mapLibreWorker = existsSync(assetsDir)
  ? readdirSync(assetsDir)
      .filter((name) => /^maplibre-gl-worker-[^/]+\.js$/.test(name))
      .sort(
        (left, right) =>
          statSync(join(assetsDir, right)).size - statSync(join(assetsDir, left)).size
      )[0]
  : undefined;
if (!mapLibreWorker) {
  failures.push("missing bundled MapLibre worker asset");
} else if (statSync(join(assetsDir, mapLibreWorker)).size < 100_000) {
  failures.push(`bundled MapLibre worker asset is unexpectedly small: ${mapLibreWorker}`);
} else if (
  readFileSync(join(assetsDir, mapLibreWorker), "utf8").includes("maplibre-gl-shared.mjs")
) {
  failures.push(
    `bundled MapLibre worker still references a missing shared module: ${mapLibreWorker}`
  );
}

// Non-content artifacts need explicit noindex headers because they are copied
// into the served build output beside the real routes.
const serveConfigPath = join(clientDir, "serve.json");
if (!existsSync(serveConfigPath)) {
  failures.push("missing build/client/serve.json (de-index rules for non-content files)");
} else {
  const serveConfig = readFileSync(serveConfigPath, "utf8");
  if (!serveConfig.includes("__spa-fallback.html")) {
    failures.push("build/client/serve.json missing the __spa-fallback.html noindex rule");
  }
  if (!serveConfig.includes("X-Robots-Tag")) {
    failures.push("build/client/serve.json missing X-Robots-Tag noindex headers");
  }
  if (!serveConfig.includes("sitemap.xml.data")) {
    failures.push("build/client/serve.json missing the sitemap sidecar noindex rule");
  }
  if (!serveConfig.includes("max-age=31536000, immutable")) {
    failures.push("build/client/serve.json missing immutable caching for hashed assets");
  }
}

const sitemapPath = join(clientDir, "sitemap.xml");
if (existsSync(sitemapPath)) {
  const sitemap = readFileSync(sitemapPath, "utf8");
  if (!sitemap.startsWith("<?xml")) {
    failures.push("build/client/sitemap.xml is not XML");
  }
  for (const path of ["pricing", "showcase", "stream-test", "network"]) {
    if (!sitemap.includes(`<loc>https://cluster.example/${path}</loc>`)) {
      failures.push(`build/client/sitemap.xml is missing the ${path} route`);
    }
  }
  if (sitemap.includes("<lastmod>")) {
    failures.push("build/client/sitemap.xml contains synthetic build-time lastmod values");
  }
}

const dockerfile = readFileSync(join(process.cwd(), "Dockerfile"), "utf8");
if (/serve\s+-s\s+build\/client/.test(dockerfile)) {
  failures.push("Dockerfile uses serve -s, which rewrites deep routes to the root HTML");
}
if (!/serve\s+build\/client\s+-l/.test(dockerfile)) {
  failures.push("Dockerfile does not serve build/client as static route files");
}

if (failures.length > 0) {
  console.error("Marketing prerender output check failed:");
  for (const failure of failures) {
    console.error(`- ${failure}`);
  }
  process.exit(1);
}

console.log("Marketing prerender output verified.");
