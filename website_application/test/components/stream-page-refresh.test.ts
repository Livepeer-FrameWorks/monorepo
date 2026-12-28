import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/svelte";
import { page } from "$app/state";
import { initClient } from "$houdini/plugins/houdini-svelte/runtime/client";
import WithTooltips from "./fixtures/WithTooltips.svelte";
import StreamPage from "../../src/routes/streams/[id]/+page.svelte";
import HealthPage from "../../src/routes/streams/[id]/health/+page.svelte";
import FederationPage from "../../src/routes/infrastructure/federation/+page.svelte";

vi.mock("graphql-ws", () => ({
  createClient: () => ({ subscribe: () => () => {}, dispose: () => {}, on: () => () => {} }),
}));

vi.mock("$lib/public-config", async (original) => {
  const { publicConfig } = await original<typeof import("$lib/public-config")>();
  return {
    publicConfig: {
      ...publicConfig,
      graphqlUrl: "http://localhost/graphql",
      graphqlWsUrl: "ws://localhost/graphql",
    },
  };
});
vi.mock("@livepeer-frameworks/player-core", () => ({ PLAYBACK_FORMATS: [] }));
vi.mock("@livepeer-frameworks/player-svelte", () => ({ Player: () => {} }));

type Selection = {
  fields?: Record<string, Field>;
  abstractFields?: { fields: Record<string, Record<string, Field>> };
};
type Field = { type: string; nullable?: boolean; selection?: Selection; list?: unknown };

const artifacts = import.meta.glob("../../$houdini/artifacts/*.js");
const STREAM_ID = "10000000-0000-4000-8000-00000000000a";
let live = false;
let requests: string[] = [];
let held: Promise<void> | null = null;

/** Answers a query with the smallest result its selection accepts, except for the fields below. */
function answer(selection: Selection, type = "Query"): Record<string, unknown> {
  return Object.fromEntries(
    Object.entries(selection.fields ?? {}).map(([name, field]) => [
      name,
      name === "__typename" ? type : valueOf(name, field),
    ])
  );
}

function valueOf(name: string, field: Field): unknown {
  if (name === "isLive") return live;
  if (name === "status" || name === "state") return live ? "LIVE" : "OFFLINE";
  if (name === "edges" || name === "nodes" || name === "pushTargets") return [];
  if (field.selection) {
    if (field.nullable && !["stream", "metrics", "ingest", "recordings", "clips"].includes(name)) {
      return null;
    }
    return answer(field.selection, field.type);
  }
  if (field.nullable) return null;
  if (field.type === "Boolean") return false;
  if (field.type === "Int" || field.type === "Float") return 0;
  if (field.type === "Time") return "2027-01-01T00:00:00Z";
  return STREAM_ID;
}

// The first import of the client takes real time.
beforeAll(initClient);
beforeEach(() => {
  vi.useFakeTimers();
  live = false;
  held = null;
  requests = [];
  (page as { params: Record<string, string> }).params = { id: STREAM_ID };
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: string, init: { body: string }) => {
      const { operationName } = JSON.parse(init.body) as { operationName: string };
      requests.push(operationName);
      if (held) await held;
      const artifact = (await artifacts[`../../$houdini/artifacts/${operationName}.js`]()) as {
        default: { selection: Selection };
      };
      return new Response(JSON.stringify({ data: answer(artifact.default.selection) }), {
        headers: { "Content-Type": "application/json" },
      });
    })
  );
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function open(route: typeof StreamPage) {
  render(WithTooltips, { page: route });
  await vi.advanceTimersByTimeAsync(2_000);
  requests = [];
}

it("shows a stream that went live since the page was opened", async () => {
  await open(StreamPage);
  expect(screen.getAllByText("OFFLINE").length).toBeGreaterThan(0);
  live = true;
  await vi.advanceTimersByTimeAsync(61_000);
  expect(requests).toContain("GetStream");
  expect(screen.queryByText("OFFLINE")).toBeNull();
  expect(screen.getAllByText("LIVE").length).toBeGreaterThan(0);
});

it.each([
  ["stream", StreamPage, 60_000, "GetStream"],
  ["health", HealthPage, 30_000, "GetStreamHealthCore"],
  ["federation", FederationPage, 30_000, "GetNetworkStatus"],
] as const)("keeps the %s page in place while it refreshes", async (_name, route, wait, query) => {
  await open(route as typeof StreamPage);
  const before = document.body.innerHTML;
  let release = () => {};
  held = new Promise((resolve) => (release = resolve));
  await vi.advanceTimersByTimeAsync(wait);
  expect(requests).toContain(query);
  expect(document.body.innerHTML).toBe(before);
  release();
  await vi.advanceTimersByTimeAsync(100);
});
