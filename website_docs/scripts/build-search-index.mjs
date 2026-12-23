// Replaces the search index Starlight built from the placeholder pages. The
// index is compressed and content-hashed, so the container cannot put its
// cluster's addresses into it. It is built from pages rendered for example.com
// instead: a result links to the page by path, and an address in an excerpt
// reads as an example until the page itself shows the cluster's.

import { rmSync } from "node:fs";
import { join } from "node:path";
import * as pagefind from "pagefind";
import { basePath, outputDir, renderedCopy } from "./rendered-copy.mjs";

const outputPath = join(outputDir, basePath, "pagefind");

function check({ errors, ...response }) {
  if (errors.length > 0) throw new Error(`Pagefind: ${errors.join("; ")}`);
  return response;
}

try {
  const { index } = check(await pagefind.createIndex());
  const { page_count: pages } = check(
    await index.addDirectory({ path: await renderedCopy("example.com") })
  );
  if (pages === 0) throw new Error("Pagefind indexed no page");
  rmSync(outputPath, { recursive: true, force: true });
  check(await index.writeFiles({ outputPath }));
  console.log(`Search index built from ${pages} pages.`);
} finally {
  await pagefind.close();
}
