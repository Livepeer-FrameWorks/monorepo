import assert from "node:assert/strict";
import { test } from "node:test";

import { ABUSE_NOTICE_KINDS, abuseNoticeBody, abuseNoticeMailto } from "./abuseNotice.js";

const decodedBody = (href) => new URL(href).searchParams.get("body");

test("every notice asks for the location, the reason and a good-faith statement", () => {
  for (const kind of ABUSE_NOTICE_KINDS) {
    const body = abuseNoticeBody(kind);
    assert.match(body, /URL\(s\) or playback ID\(s\):/, kind.id);
    assert.match(body, /live right now/, kind.id);
    assert.match(body, /in good faith/, kind.id);
  }
});

test("illegal content and copyright notices require the notifier's name and email", () => {
  for (const id of ["illegal", "copyright"]) {
    const body = abuseNoticeBody(ABUSE_NOTICE_KINDS.find((kind) => kind.id === id));
    assert.match(body, /^Your name:$/m, id);
    assert.match(body, /^Your email:$/m, id);
  }
});

test("a child sexual abuse report may be anonymous and never carries the material", () => {
  const body = abuseNoticeBody(ABUSE_NOTICE_KINDS.find((kind) => kind.id === "csam"));
  assert.match(body, /optional for this type of report/);
  assert.match(body, /do not attach or forward the material/);
  assert.doesNotMatch(body, /^Your email:$/m);
});

test("the mailto link addresses the abuse mailbox with subject and body", () => {
  const href = abuseNoticeMailto("abuse@example.com", "copyright");
  assert.ok(href.startsWith("mailto:abuse@example.com?"));
  const url = new URL(href);
  assert.equal(url.searchParams.get("subject"), "Copyright notice");
  assert.match(decodedBody(href), /The rights holder, and your relationship to them:/);
  assert.ok(!href.includes(" "), "mailto links must not contain raw spaces");
});

test("an unknown notice kind is a programming error", () => {
  assert.throws(() => abuseNoticeMailto("abuse@example.com", "spam"), /unknown abuse notice kind/);
});
