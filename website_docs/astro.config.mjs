// @ts-check
import { defineConfig } from "astro/config";
import svelte from "@astrojs/svelte";
import starlight from "@astrojs/starlight";
import sitemap from "@astrojs/sitemap";
import starlightBlog from "starlight-blog";
import mermaid from "astro-mermaid";
import { visit } from "unist-util-visit";
import { loadEnv } from "vite";
import { codecovVitePlugin } from "@codecov/vite-plugin";
import { GITHUB_URL, DISCORD_URL, TWITTER_URL, DOCS_SITE_URL } from "@frameworks/site-config";
import { LOGBOOK_PLACEHOLDERS } from "@frameworks/site-config/public-config";
import { developmentConfig } from "./src/lib/developmentConfig.ts";
import { docsTokens, replaceTokens } from "./src/lib/tokens.ts";

// Load .env files manually - Astro doesn't auto-load them in config
// See: https://docs.astro.build/en/guides/environment-variables/
const env = loadEnv(process.env.NODE_ENV ?? "development", process.cwd(), "");

const isProductionBuild = process.argv.includes("build");

// A build is deployed to any cluster: its pages hold placeholders, which
// scripts/render-public-runtime-config.mjs replaces when the container starts.
const site = isProductionBuild ? LOGBOOK_PLACEHOLDERS : developmentConfig(env);
const tokens = docsTokens(site);

// Remark plugin to replace %TOKEN% with its value (src/lib/tokens.ts)
// Using % instead of {{ because MDX interprets {{ as JSX expressions
function remarkTokens() {
  return (tree) => {
    visit(tree, (node) => {
      // Text nodes (regular markdown text)
      if (node.type === "text" && node.value) {
        node.value = replaceTokens(node.value, tokens);
      }
      // Code blocks (fenced ```code```)
      if (node.type === "code" && node.value) {
        node.value = replaceTokens(node.value, tokens);
      }
      // Inline code (`code`)
      if (node.type === "inlineCode" && node.value) {
        node.value = replaceTokens(node.value, tokens);
      }
      // Links [text](url)
      if (node.type === "link" && node.url) {
        node.url = replaceTokens(node.url, tokens);
      }
    });
  };
}

// Astro compiles the base path into every page address, so a build takes it
// from the environment. The released image is built for the root of its host.
const docsUrl =
  process.env.VITE_DOCS_SITE_URL || (!isProductionBuild && env.VITE_DOCS_SITE_URL) || DOCS_SITE_URL;
const basePath = new URL(docsUrl).pathname.replace(/\/$/, "");

// Rehype plugin to prefix root-relative links with base path
function rehypeBaseLinks() {
  return (tree) => {
    if (!basePath) return;
    visit(tree, "element", (node) => {
      if (node.tagName === "a" && node.properties?.href) {
        const href = node.properties.href;
        // Prefix root-relative links (start with / but not //) that don't already have base
        if (
          typeof href === "string" &&
          href.startsWith("/") &&
          !href.startsWith("//") &&
          !href.startsWith(basePath)
        ) {
          node.properties.href = basePath + href;
        }
      }
    });
  };
}

// Rehype plugin that keeps inline components out of heading slugs. Astro slugs
// a heading from its text nodes only, so the space in `### DRM <Badge />` would
// end the id with a hyphen (`drm-`). A non-breaking space renders the same and
// is dropped by the slugger, so the id becomes `drm`. It must run before
// Astro's own heading-id plugin, which user rehype plugins do.
function rehypeInlineComponentHeadingIds() {
  return (tree) => {
    visit(tree, "element", (node) => {
      if (!/^h[1-6]$/.test(node.tagName)) return;
      const children = node.children ?? [];
      for (let i = 0; i < children.length - 1; i++) {
        const child = children[i];
        const next = children[i + 1];
        if (child.type !== "text" || next.type !== "mdxJsxTextElement") continue;
        child.value = child.value.replace(/\s+$/, " ");
      }
    });
  };
}

// https://astro.build/config
export default defineConfig({
  site: site.docsOrigin,
  base: basePath,
  outDir: `./dist${basePath}`,
  redirects: {
    "/streamers/quick-start": "/builders/quick-start",
    "/streamers/encoder-setup": "/builders/encoder-setup",
    "/streamers/integration-guide": "/builders/integration-guide",
    "/streamers/ingest": "/builders/ingest",
    "/streamers/ingest-react": "/builders/ingest-react",
    "/streamers/ingest-svelte": "/builders/ingest-svelte",
    "/streamers/ingest-wc": "/builders/ingest-wc",
    "/streamers/ingest-vanilla": "/builders/ingest-vanilla",
    "/streamers/ingest-compositor": "/builders/ingest-compositor",
    "/streamers/ingest-advanced": "/builders/ingest-advanced",
    "/streamers/playback": "/builders/playback",
    "/streamers/playback-react": "/builders/playback-react",
    "/streamers/playback-svelte": "/builders/playback-svelte",
    "/streamers/playback-wc": "/builders/playback-wc",
    "/streamers/playback-vanilla": "/builders/playback-vanilla",
    "/streamers/playback-theming": "/builders/playback-theming",
    "/streamers/playback-advanced": "/builders/playback-advanced",
    "/streamers/multistreaming": "/builders/multistreaming",
    "/streamers/recordings": "/builders/recordings",
    "/streamers/api-reference": "/builders/api-reference",
    "/streamers/billing": "/builders/billing",
    "/streamers/troubleshooting": "/builders/troubleshooting",
  },
  markdown: {
    remarkPlugins: [remarkTokens],
    rehypePlugins: [rehypeInlineComponentHeadingIds, rehypeBaseLinks],
  },
  vite: {
    resolve: {
      noExternal: ["svelte-turnstile"],
    },
    plugins: [
      codecovVitePlugin({
        enableBundleAnalysis: process.env.CODECOV_TOKEN !== undefined,
        bundleName: "website-docs",
        uploadToken: process.env.CODECOV_TOKEN,
      }),
    ],
    server: {
      proxy: {
        "/auth": {
          target: env.VITE_GATEWAY_URL || "http://localhost:18090",
          changeOrigin: true,
        },
        "/graphql": {
          target: env.VITE_GATEWAY_URL || "http://localhost:18090",
          changeOrigin: true,
          ws: true,
        },
      },
    },
  },
  integrations: [
    sitemap(),
    mermaid({
      theme: "dark",
      autoTheme: true,
    }),
    svelte(),
    starlight({
      title: "FrameWorks Docs",
      favicon: "/favicon.svg",
      head: [
        {
          tag: "link",
          attrs: { rel: "icon", type: "image/png", sizes: "48x48", href: "/favicon-48.png" },
        },
        {
          tag: "link",
          attrs: { rel: "icon", type: "image/png", sizes: "96x96", href: "/favicon-96.png" },
        },
        {
          tag: "link",
          attrs: { rel: "icon", type: "image/png", sizes: "192x192", href: "/favicon-192.png" },
        },
        {
          tag: "link",
          attrs: { rel: "apple-touch-icon", sizes: "180x180", href: "/apple-touch-icon.png" },
        },
        { tag: "link", attrs: { rel: "manifest", href: "/site.webmanifest" } },
        {
          tag: "meta",
          attrs: { property: "og:image", content: `${site.docsOrigin}${basePath}/og-card.png` },
        },
        { tag: "meta", attrs: { property: "og:image:width", content: "1200" } },
        { tag: "meta", attrs: { property: "og:image:height", content: "630" } },
        { tag: "meta", attrs: { name: "twitter:card", content: "summary_large_image" } },
        // Written when the container starts. The dev server has no such file.
        ...(isProductionBuild
          ? [{ tag: "script", attrs: { src: `${basePath}/runtime-config.js` } }]
          : []),
      ],
      plugins: [
        starlightBlog({
          authors: {
            frameworks: {
              name: "FrameWorks Team",
            },
          },
        }),
      ],
      components: {
        Head: "./src/components/Head.astro",
        Hero: "./src/components/Hero.astro",
        Header: "./src/components/Header.astro",
        MobileMenuFooter: "./src/components/MobileMenuFooter.astro",
        PageFrame: "./src/components/DocsPageFrame.astro",
        ThemeProvider: "./src/components/ThemeProvider.astro",
      },
      social: [
        {
          icon: "github",
          label: "GitHub",
          href: GITHUB_URL,
        },
        {
          icon: "x.com",
          label: "X (Twitter)",
          href: TWITTER_URL,
        },
        {
          icon: "discord",
          label: "Discord",
          href: DISCORD_URL,
        },
      ],
      customCss: [
        // Relative path to your custom CSS file
        "./src/styles/custom.css",
      ],
      sidebar: [
        {
          label: "Platform",
          items: [
            { label: "Capabilities", slug: "platform/feature-matrix" },
            { label: "Capability inventory", slug: "platform/platform-capabilities" },
            { slug: "roadmap" },
          ],
        },
        {
          label: "Migrate",
          autogenerate: { directory: "migrate" },
        },
        {
          label: "For Builders",
          items: [
            { slug: "builders/quick-start" },
            { slug: "builders/go-live-browser" },
            { slug: "builders/streams" },
            { slug: "builders/encoder-setup" },
            { slug: "builders/integration-guide" },
            {
              label: "StreamCrafter (Ingest)",
              items: [
                { slug: "builders/ingest" },
                { slug: "builders/ingest-react" },
                { slug: "builders/ingest-svelte" },
                { slug: "builders/ingest-wc" },
                { slug: "builders/ingest-vanilla" },
                { slug: "builders/ingest-compositor" },
                { slug: "builders/ingest-advanced" },
              ],
            },
            {
              label: "Player (Playback)",
              items: [
                { slug: "builders/playback" },
                { slug: "builders/playback-react" },
                { slug: "builders/playback-svelte" },
                { slug: "builders/playback-wc" },
                { slug: "builders/playback-vanilla" },
                { slug: "builders/playback-theming" },
                { slug: "builders/playback-advanced" },
              ],
            },
            { slug: "builders/multistreaming" },
            { slug: "builders/pull-streams" },
            { slug: "builders/thumbnails-and-previews" },
            { slug: "builders/recordings" },
            { slug: "builders/clips" },
            { slug: "builders/dvr-chapters" },
            { slug: "builders/storage-and-retention" },
            { slug: "builders/playback-access-control" },
            { slug: "builders/api-reference" },
            {
              label: "GraphQL schema reference",
              autogenerate: { directory: "builders/api-schema" },
            },
            { slug: "builders/sdks" },
            { slug: "builders/events" },
            { slug: "builders/webhooks" },
            { slug: "builders/analytics-api" },
            { slug: "builders/incidents" },
            { slug: "builders/billing" },
            { slug: "builders/wallet-and-crypto" },
            { slug: "builders/troubleshooting" },
          ],
        },
        {
          label: "For Agents",
          autogenerate: { directory: "agents" },
        },
        {
          label: "For Selfhosters",
          autogenerate: { directory: "hybrid" },
        },
        {
          label: "For Infrastructure Operators",
          items: [
            {
              label: "Start Here",
              items: [
                { slug: "operators/deployment" },
                { slug: "operators/prerequisites" },
                { slug: "operators/cluster-manifest" },
                { slug: "operators/cli-reference" },
                { slug: "operators/configuration-reference" },
              ],
            },
            {
              label: "Architecture",
              items: [{ slug: "operators/architecture" }, { slug: "operators/data-models" }],
            },
            {
              label: "Deployment & Lifecycle",
              items: [
                { slug: "operators/ansible-provisioning" },
                { slug: "operators/deployment-manual" },
                { slug: "operators/running-upgrades" },
                { slug: "operators/release-lifecycle" },
                { slug: "operators/backup-restore" },
                { slug: "operators/postgres-migrations" },
                { slug: "operators/clickhouse-migrations" },
                { slug: "operators/yugabyte-layout" },
                { slug: "operators/selfhosted-edge-rollout" },
              ],
            },
            {
              label: "Networking",
              items: [
                { slug: "operators/dns" },
                { slug: "operators/mesh-bootstrap" },
                { slug: "operators/multi-cluster" },
                { slug: "operators/media-placement" },
                { slug: "operators/network-observations" },
              ],
            },
            {
              label: "Operations",
              items: [
                { slug: "operators/operations" },
                { slug: "operators/trial-accounts" },
                { slug: "operators/abuse-reports" },
                { slug: "operators/billing-financials" },
                { slug: "operators/crypto-payments" },
                { slug: "operators/alerting" },
                { slug: "operators/media-storage" },
                { slug: "operators/dvr" },
                { slug: "operators/external-services" },
              ],
            },
            {
              label: "Integrations",
              items: [
                { slug: "operators/chatwoot-setup" },
                { slug: "operators/listmonk-setup" },
                { slug: "operators/skipper" },
              ],
            },
          ],
        },
      ],
    }),
  ],
});
