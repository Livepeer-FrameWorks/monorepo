import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { LOGBOOK_PLACEHOLDERS } from "@frameworks/site-config/public-config";
import { describe, expect, it } from "vitest";
import { developmentConfig } from "./developmentConfig";
import { docsTokens, replaceTokens } from "./tokens";

describe("documentation tokens", () => {
  it("show the developer's own stack on the dev server", () => {
    const tokens = docsTokens(
      developmentConfig({
        VITE_GATEWAY_URL: "http://localhost:18090",
        VITE_STREAMING_INGEST_URL: "http://localhost:8080",
      })
    );
    expect(
      replaceTokens("%GATEWAY_URL%/mcp %GATEWAY_WS_URL% %RTMP_URL% %WHIP_URL% %APPDATA%", tokens)
    ).toBe(
      "http://localhost:18090/mcp ws://localhost:18090/graphql/ws rtmp://localhost:1935/live http://localhost:8080/webrtc %APPDATA%"
    );
  });

  it("have a value for every one the documentation uses", () => {
    const tokens = docsTokens(LOGBOOK_PLACEHOLDERS);
    const content = join(process.cwd(), "src", "content", "docs");
    const unknown = readdirSync(content, { recursive: true, encoding: "utf8" })
      .filter((name) => /\.mdx?$/.test(name))
      .flatMap((name) => readFileSync(join(content, name), "utf8").match(/%[A-Z]+_[A-Z_]+%/g) ?? [])
      .filter((token) => !(token.slice(1, -1) in tokens));
    expect(unknown).toEqual([]);
  });
});
