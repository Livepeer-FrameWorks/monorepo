import { describe, expect, it } from "vitest";
import { renderSkipperMarkdown } from "./skipperMarkdown";

describe("renderSkipperMarkdown", () => {
  it("keeps every inline code span when a line has several or other underscores", () => {
    const html = renderSkipperMarkdown(`The lifecycle is \`a_b\` (or \`c\`), see snake_case.

| Flag | Value |
| --- | --- |
| \`x\` + \`y\` | 60 |

- \`p\` and \`q\``);

    for (const code of ["a_b", "c", "x", "y", "p", "q"]) {
      expect(html).toMatch(new RegExp(`<code[^>]*>${code}</code>`));
    }
    expect(html).toContain("snake_case");
    expect(html).not.toContain("CODE");
    expect(html).not.toContain("\uE000");
  });
});
