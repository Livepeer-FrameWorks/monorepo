// Writes public/llms-full.txt, the full-content companion to llms.txt: the
// whole documentation in one fetch for AI agents, frontmatter stripped, one URL
// header per page. Its addresses are the placeholders the pages are built with;
// scripts/render-public-runtime-config.mjs replaces them when the container
// starts.

import { readFileSync, readdirSync, writeFileSync } from "node:fs";
import { join, relative, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { LOGBOOK_PLACEHOLDERS } from "@frameworks/site-config/public-config";
import { docsTokens, replaceTokens } from "../src/lib/tokens.ts";

const root = fileURLToPath(new URL("..", import.meta.url));
const content = join(root, "src", "content", "docs");
const tokens = docsTokens(LOGBOOK_PLACEHOLDERS);

const pages = readdirSync(content, { recursive: true, withFileTypes: true })
  .filter((entry) => entry.isFile() && /\.mdx?$/.test(entry.name))
  .map((entry) => relative(content, join(entry.parentPath, entry.name)).split(sep).join("/"))
  .sort((a, b) => (a < b ? -1 : 1));

function section(page) {
  const [, frontmatter, body] = /^---\s*\n([\s\S]*?)\n---\s*\n([\s\S]*)$/.exec(
    readFileSync(join(content, page), "utf8")
  );
  if (/^draft: true/m.test(frontmatter)) return "";
  const url = `${LOGBOOK_PLACEHOLDERS.docsUrl}/${page.replace(/\.mdx?$/, "").replace(/index$/, "")}`;
  const title = /^title:\s*(.*)$/m.exec(frontmatter)?.[1].replace(/^"|"$/g, "");
  // Component imports lead the page; an import inside a code sample does not.
  const text = body.replace(/^(?:[ \t]*\n|import .*\n)+/, "");
  return `\n\n---\n# ${title ? `${title}\n` : ""}${url}\n\n${replaceTokens(text, tokens)}`;
}

const text =
  "# FrameWorks full documentation\n\n" +
  `> Every page from ${LOGBOOK_PLACEHOLDERS.docsUrl}/ concatenated. See llms.txt for the curated index.\n` +
  pages.map(section).join("");
writeFileSync(join(root, "public", "llms-full.txt"), text);
