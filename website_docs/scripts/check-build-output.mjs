import { existsSync, readFileSync, readdirSync } from "node:fs";
import { basename, extname, join } from "node:path";
import { LOGBOOK_PLACEHOLDERS, PLACEHOLDER_DOMAIN } from "@frameworks/site-config/public-config";
import { deploymentHosts } from "../../scripts/check-deployment-hosts.mjs";
import { basePath, outputDir as servedDir, renderedCopy } from "./rendered-copy.mjs";

// The checks read a copy rendered for a cluster that is not the hosted
// platform.
const outputDir = await renderedCopy("cluster.example");
const blogSourceDir = join(process.cwd(), "src", "content", "docs", "blog");
const failures = [];

// Reference pages generated from the CLI, the configuration schema and the
// GraphQL schema print those sources' own defaults and examples. The two
// samples are Skipper's default sender and what Bridge answers.
const GENERATED = /^(?:operators\/(?:cli|configuration)-reference|builders\/api-schema\/)/;
const SAMPLES = {
  "operators/skipper": "noreply@frameworks.network",
  "agents/mcp": "https://logbook.frameworks.network/",
};

function withoutReferences(page, text) {
  if (GENERATED.test(page)) return "";
  return SAMPLES[page] ? text.replaceAll(SAMPLES[page], "") : text;
}

function without(docsUrl) {
  return (name, text) => {
    if (name !== "llms-full.txt") {
      return withoutReferences(name.replace(/\/index\.html$/, ""), text);
    }
    return text
      .split("\n\n---\n# ")
      .map((section) => {
        const url = section.split("\n", 2)[1] ?? "";
        return withoutReferences(url.slice(docsUrl.length + 1), section);
      })
      .join("");
  };
}

for (const host of deploymentHosts(join(servedDir, basePath), {
  without: without(LOGBOOK_PLACEHOLDERS.docsUrl),
})) {
  failures.push(`the build names a deployment host: ${host}`);
}
for (const host of deploymentHosts(outputDir, {
  rendered: true,
  without: without(`https://logbook.cluster.example${basePath}`),
})) {
  failures.push(`another cluster would serve a deployment host: ${host}`);
}

// Markup between two parts of an address, such as a syntax highlighter's, keeps
// the container from replacing it. So does a heading id made from one.
const placeholderName = new RegExp(PLACEHOLDER_DOMAIN.replaceAll(/[.-]/g, "[.-]?"));
for (const entry of readdirSync(outputDir, { recursive: true, withFileTypes: true })) {
  if (!entry.isFile() || ![".html", ".xml", ".txt", ".js"].includes(extname(entry.name))) continue;
  const path = join(entry.parentPath, entry.name);
  const text = readFileSync(path, "utf8");
  if (placeholderName.test(text) || placeholderName.test(text.replace(/<[^>]*>/g, ""))) {
    failures.push(`${path.slice(outputDir.length + 1)} still holds part of a placeholder`);
  }
}

for (const sourceName of readdirSync(blogSourceDir).filter((name) => name.endsWith(".mdx"))) {
  const slug = basename(sourceName, ".mdx");
  const outputPath = join(outputDir, "blog", slug, "index.html");
  if (!existsSync(outputPath)) {
    failures.push(`missing blog output: dist/blog/${slug}/index.html`);
    continue;
  }

  const html = readFileSync(outputPath, "utf8");
  if (!/<meta name="description" content="[^"]+"\s*\/>/.test(html)) {
    failures.push(`dist/blog/${slug}/index.html has no meta description`);
  }
  if (!/<meta property="og:description" content="[^"]+"\s*\/>/.test(html)) {
    failures.push(`dist/blog/${slug}/index.html has no Open Graph description`);
  }
  if (!html.includes('"@type":"BlogPosting"')) {
    failures.push(`dist/blog/${slug}/index.html has no BlogPosting JSON-LD`);
  }
  if (!html.includes('"@type":"BreadcrumbList"')) {
    failures.push(`dist/blog/${slug}/index.html has no BreadcrumbList JSON-LD`);
  }
  const expectedCanonical = `https://logbook.cluster.example${basePath}/blog/${slug}/`;
  if (!html.includes(`rel="canonical" href="${expectedCanonical}"`)) {
    failures.push(`dist/blog/${slug}/index.html has an unexpected canonical URL`);
  }
}

const indexHtml = readFileSync(join(outputDir, "index.html"), "utf8");
if (!indexHtml.includes(`<script src="${basePath}/runtime-config.js"></script>`)) {
  failures.push("dist/index.html does not load runtime-config.js");
}

const serveConfigPath = join(outputDir, "serve.json");
if (!existsSync(serveConfigPath)) {
  failures.push("missing dist/serve.json");
} else {
  const serveConfig = readFileSync(serveConfigPath, "utf8");
  for (const required of [
    '"trailingSlash": true',
    '"source": "/streamers/quick-start"',
    '"source": "@(404|404.html)"',
    '"source": "_astro/**"',
    "max-age=31536000, immutable",
  ]) {
    if (!serveConfig.includes(required)) failures.push(`dist/serve.json missing ${required}`);
  }
}

const healthPath = join(outputDir, "health", "index.html");
if (!existsSync(healthPath)) {
  failures.push("missing dist/health/index.html");
} else if (readFileSync(healthPath, "utf8").trim() !== "ok") {
  failures.push("dist/health/index.html must contain only the health marker");
}

if (failures.length > 0) {
  console.error("Docs build output check failed:");
  for (const failure of failures) console.error(`- ${failure}`);
  process.exit(1);
}

console.log("Docs build output verified.");
