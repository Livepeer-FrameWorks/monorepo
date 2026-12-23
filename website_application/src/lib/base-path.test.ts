import { describe, expect, it } from "vitest";
import { assertBasePath } from "./base-path";

describe("assertBasePath", () => {
  it("accepts the address the build serves", () => {
    assertBasePath("https://chartroom.example.net", "");
    assertBasePath("https://chartroom.example.net/", "");
    assertBasePath("http://localhost:18090/app", "/app");
    assertBasePath("", "");
  });

  it("refuses an address under another path", () => {
    expect(() => assertBasePath("https://example.net/app", "")).toThrow(
      /WEBAPP_PUBLIC_URL.*"\/app"/
    );
    expect(() => assertBasePath("https://example.net", "/app")).toThrow(/built for "\/app"/);
  });
});
