import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createPagePoll, isNotFound } from "./page-poll";

describe("createPagePoll", () => {
  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => void vi.useRealTimers());

  it("repeats until stopped", () => {
    const run = vi.fn();
    const poll = createPagePoll(run, 1000);
    poll.start();
    poll.start();
    vi.advanceTimersByTime(3000);
    expect(run).toHaveBeenCalledTimes(3);
    poll.stop();
    vi.advanceTimersByTime(5000);
    expect(run).toHaveBeenCalledTimes(3);
  });

  it("never starts for a page that was left during its first load", () => {
    const run = vi.fn();
    const poll = createPagePoll(run, 1000);
    poll.stop();
    poll.start();
    vi.advanceTimersByTime(5000);
    expect(run).not.toHaveBeenCalled();
    expect(poll.stopped).toBe(true);
  });
});

describe("isNotFound", () => {
  it("separates a missing resource from failures worth retrying", () => {
    expect(isNotFound([{ message: "stream not found", extensions: { code: "NOT_FOUND" } }])).toBe(
      true
    );
    expect(isNotFound([{ message: "try again", extensions: { code: "UNAVAILABLE" } }])).toBe(false);
    expect(isNotFound([{ message: "no code" }])).toBe(false);
    expect(isNotFound(null)).toBe(false);
  });
});

describe("pages that poll after an awaited first load", () => {
  it.each([
    "routes/streams/[id]/+page.svelte",
    "routes/streams/[id]/health/+page.svelte",
    "routes/infrastructure/federation/+page.svelte",
  ])("%s polls through createPagePoll", (page) => {
    const source = readFileSync(resolve("src", page), "utf8");
    expect(source).not.toContain("setInterval(");
    expect(source).toContain("createPagePoll(");
  });
});
