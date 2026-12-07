import { afterEach, expect, it, vi } from "vitest";
import { render, screen, cleanup } from "@testing-library/svelte";
import { tick } from "svelte";
import ErrorBoundary from "../../src/lib/components/ErrorBoundary.svelte";
import { errorBoundary } from "../../src/lib/stores/errorBoundary";
import { toast } from "../../src/lib/stores/toast";

vi.mock("$lib/stores/toast.js", () => ({ toast: { error: vi.fn() } }));

afterEach(() => {
  cleanup();
  errorBoundary.clearError();
});

it("keeps the page usable after a background promise rejects", async () => {
  render(ErrorBoundary);
  await tick();
  const rejection = new Event("unhandledrejection", { cancelable: true }) as PromiseRejectionEvent;
  Object.defineProperty(rejection, "reason", { value: new Error("poll failed") });
  window.dispatchEvent(rejection);
  await tick();
  expect(screen.queryByText("Something went wrong")).toBeNull();
  expect(toast.error).toHaveBeenCalledWith("poll failed");
});

it("shows the actual message for a page error", async () => {
  render(ErrorBoundary);
  await tick();
  window.dispatchEvent(new ErrorEvent("error", { error: new Error("page failed") }));
  await tick();
  expect(screen.getAllByText("page failed").length).toBeGreaterThan(0);
});
