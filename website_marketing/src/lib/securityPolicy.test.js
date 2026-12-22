import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const read = (path) =>
  readFileSync(new URL(`../../../${path}`, import.meta.url), "utf8")
    .replace(/^# /gm, "")
    .replace(/\*\*/g, "")
    .replace(/\s+/g, " ");

const policy = "SECURITY.md";
const page = "website_marketing/src/components/pages/SecurityPage.jsx";
const aup = "website_marketing/src/components/pages/AupPage.jsx";
const securityTxt = "docs/skills/security.txt";

const permissionRule =
  "Testing the security of the hosted FrameWorks service needs our written permission first.";

for (const path of [policy, page, aup, securityTxt]) {
  test(`${path} asks for permission and offers self-hosting instead`, () => {
    const text = read(path);
    assert.ok(text.includes(permissionRule), "permission rule");
    assert.match(text, /test a copy you host yourself/i);
  });
}

for (const path of [policy, page]) {
  test(`${path} says how to ask, how to report and what happens to accounts that probe`, () => {
    const text = read(path);
    assert.ok(text.includes("security@frameworks.network"), "security address");
    assert.match(text, /To ask for permission/);
    assert.match(text, /We may suspend accounts and block networks/);
    assert.doesNotMatch(text, /In scope: our web surfaces|\bbounty\b/i);
  });
}

test("security.txt carries the fields RFC 9116 requires", () => {
  const lines = readFileSync(new URL(`../../../${securityTxt}`, import.meta.url), "utf8").split(
    "\n"
  );
  const values = (field) =>
    lines
      .filter((line) => line.startsWith(`${field}: `))
      .map((line) => line.slice(field.length + 2));
  assert.ok(values("Contact").length > 0);
  assert.equal(values("Expires").length, 1);
  const expires = Date.parse(values("Expires")[0]);
  assert.ok(expires > Date.now(), "security.txt has expired");
  assert.ok(expires < Date.now() + 366 * 24 * 3600 * 1000, "Expires is more than a year ahead");
  assert.deepEqual(values("Canonical"), ["https://frameworks.network/.well-known/security.txt"]);
  for (const line of lines) {
    assert.match(line, /^(#.*|[A-Za-z-]+: \S.*|)$/);
  }
});
