// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  formatETH,
  formatPPM,
  formatStake,
  leaderboardRows,
  mountLivepeerLeaderboard,
  orchestratorChainFacts,
  livepeerLeaderboardModule,
  sortLeaderboard,
} from "../../packages/map-core/network-leaderboard";
import { mountLivepeerExplorer } from "./fixtures/network-explorer";
import type { Cohort, Response } from "../../packages/map-core/network-data";
import { workFixture } from "./fixtures/network-work";

vi.mock("../../packages/map-core/index", () => ({
  loadMapLibre: () => Promise.reject(new Error("Map disabled in DOM test")),
  readRuntimePublicConfig: () => ({}),
  basemapMapOptions: () => ({}),
  addRequiredAttribution: () => {},
  bindModifierScrollZoom: () => () => {},
}));

let stop: (() => void) | undefined;
afterEach(() => {
  stop?.();
  stop = undefined;
  vi.unstubAllGlobals();
  document.body.replaceChildren();
  window.history.replaceState({}, "", "/");
});

const now = new Date().toISOString();
const economics = (stake: string, cut: number, share: number, round = 4432) => ({
  total_stake: stake,
  reward_cut_ppm: cut,
  fee_share_ppm: share,
  last_reward_round: round,
  current_round: 4432,
  block: 531447552,
});
function summary(overrides: Partial<Cohort>): Cohort {
  return {
    bucket: "0001-01-01T00:00:00Z",
    kind: "attempt",
    resource_id: "0xaaa",
    ip: "",
    region: "",
    profile_key: "",
    samples: 10,
    qualified_samples: 10,
    successes: 9,
    failures: 1,
    p50_ms: 100,
    p95_ms: 400,
    p99_ms: 500,
    duration_samples: 0,
    p95_duration_ratio: 0,
    retries: 0,
    fallbacks: 0,
    deadline_misses: 0,
    all_profiles: true,
    ...overrides,
  };
}
function endpoint(
  id: string,
  resource: Response["inventory"]["resources"][number],
  ip: string,
  price?: string
) {
  return {
    id,
    resource,
    ip,
    status: "up",
    location: { known: false, latitude: 0, longitude: 0, source: "unknown" },
    cadence_seconds: 60,
    last_check: now,
    last_success: now,
    ...(price
      ? {
          price: {
            numerator: price,
            denominator: "1",
            currency: "WEI",
            unit: "pixel",
            observed_at: now,
          },
        }
      : {}),
  };
}
// Three identities: A has two workers, most work and full economics; B has one
// worker, less work and unknown economics; C is in the catalog with economics
// but has no observed worker or work.
function fixture(): Response {
  const a = {
    id: "0xAAA",
    uri: "https://a.example:8935",
    active: true,
    catalog_source: "contract",
    economics: economics("4619623433555153133562170", 40000, 510000),
  };
  const b = {
    id: "0xbbb",
    uri: "https://b.example:8935",
    active: false,
    catalog_source: "contract",
  };
  const c = {
    id: "0xccc",
    uri: "https://c.example:8935",
    active: true,
    catalog_source: "contract",
    economics: economics("9000000000000000000000000", 100000, 900000, 4400),
  };
  return {
    history_status: "available",
    inventory: {
      generated_at: now,
      resources: [a, b, c],
      endpoints: [
        endpoint("a-1", a, "192.0.2.1", "1500"),
        endpoint("a-2", a, "192.0.2.2", "1200"),
        endpoint("b-1", b, "192.0.2.3", "900"),
      ],
    },
    history: {
      generated_at: now,
      start: new Date(Date.now() - 86400000).toISOString(),
      end: now,
      interval_seconds: 300,
      cohorts: [],
      summaries: [],
      observations: [],
      truncated: false,
      rolled_up: false,
      resource_summaries: [
        summary({ resource_id: "0xaaa", successes: 9, qualified_samples: 10, p95_ms: 400 }),
        summary({
          resource_id: "0xaaa",
          all_profiles: false,
          profile_key: "720p",
          successes: 5,
          qualified_samples: 5,
          samples: 5,
          p95_ms: 250,
        }),
        summary({
          resource_id: "0xbbb",
          kind: "segment",
          successes: 4,
          qualified_samples: 4,
          samples: 4,
          p95_ms: 900,
        }),
        summary({
          resource_id: "0xbbb",
          kind: "discovery",
          successes: 0,
          qualified_samples: 50,
          p95_ms: 20,
        }),
      ],
      work: {
        scope: "frameworks-gateways",
        start: new Date(Date.now() - 86400000).toISOString(),
        end: now,
        interval_seconds: 0,
        truncated: false,
        summaries: [
          workFixture({ resource_id: "0xaaa", ip: "192.0.2.1", accepted_source_ms: "120000" }),
          workFixture({
            resource_id: "0xaaa",
            ip: "192.0.2.2",
            profile_key: "1080p",
            accepted_source_ms: "60000",
            service_charge: {
              numerator: "2000000000000000",
              denominator: "1",
              currency: "ETH",
              unit: "wei",
            },
          }),
          workFixture({ resource_id: "0xbbb", ip: "192.0.2.3", accepted_source_ms: "30000" }),
        ],
      },
    },
  };
}
function order(container: HTMLElement) {
  return Array.from(container.querySelectorAll<HTMLElement>("tbody tr")).map(
    (row) => row.dataset.orchestrator
  );
}
function header(container: HTMLElement, label: string) {
  return Array.from(container.querySelectorAll<HTMLButtonElement>("th button")).find((b) =>
    b.textContent?.startsWith(label)
  )!;
}
function cellText(container: HTMLElement, id: string, column: number) {
  return container.querySelector(`tr[data-orchestrator="${id}"]`)!.children[column].textContent;
}

describe("Livepeer orchestrator leaderboard", () => {
  it("aggregates each identity across its workers and keeps unknown economics unknown", () => {
    const rows = leaderboardRows(fixture());
    const a = rows.find((r) => r.id === "0xaaa")!;
    expect(a.endpoints).toEqual(["a-1", "a-2"]);
    expect(a.work?.acceptedSourceMS).toBe(180000n);
    expect(a.quote?.numerator).toBe(1200n);
    expect(a.performance?.p95_ms).toBe(400);
    expect(a.economics?.reward_cut_ppm).toBe(40000);
    const b = rows.find((r) => r.id === "0xbbb")!;
    expect(b.economics).toBeUndefined();
    // Discovery checks never stand in for transcoding performance.
    expect(b.performance?.kind).toBe("segment");
    const c = rows.find((r) => r.id === "0xccc")!;
    expect(c.endpoints).toEqual([]);
    expect(c.work?.acceptedSourceMS).toBe(0n);
    expect(c.performance).toBeUndefined();
  });
  it("applies the output profile to work and to the identity's latency distribution", () => {
    const a = leaderboardRows(fixture(), "720p").find((r) => r.id === "0xaaa")!;
    expect(a.work?.acceptedSourceMS).toBe(120000n);
    expect(a.performance?.p95_ms).toBe(250);
  });
  it("keeps identities with unknown values last in both sort directions", () => {
    const rows = leaderboardRows(fixture());
    for (const direction of ["asc", "desc"] as const)
      expect(sortLeaderboard(rows, "stake", direction).at(-1)?.id).toBe("0xbbb");
    expect(sortLeaderboard(rows, "stake", "desc").map((r) => r.id)).toEqual([
      "0xccc",
      "0xaaa",
      "0xbbb",
    ]);
    expect(sortLeaderboard(rows, "latency", "asc").map((r) => r.id)).toEqual([
      "0xaaa",
      "0xbbb",
      "0xccc",
    ]);
    expect(sortLeaderboard(rows, "charge", "desc")[0].id).toBe("0xaaa");
  });
  it("formats stake, percentages and wei as ETH without floating-point loss", () => {
    expect(formatStake("4619623433555153133562170")).toBe("4,619,623 LPT");
    expect(formatStake(undefined)).toBe("Unknown");
    expect(formatPPM(40000)).toBe("4%");
    expect(formatPPM(125000)).toBe("12.5%");
    expect(formatPPM(undefined)).toBe("Unknown");
    expect(
      formatETH({ numerator: "2000000000000000", denominator: "1", currency: "ETH", unit: "wei" })
    ).toBe("0.002 ETH");
    expect(formatETH({ numerator: "1", denominator: "3", currency: "ETH", unit: "wei" })).toBe(
      "<0.000001 ETH"
    );
    expect(formatETH(undefined)).toBe("—");
  });
  it("sorts by a clicked column, persists it in the URL and restores it on mount", () => {
    window.history.replaceState({}, "", "/network?view=livepeer");
    const container = document.createElement("div");
    document.body.append(container);
    const onSelect = vi.fn();
    const board = mountLivepeerLeaderboard(container, { onSelect });
    board.update({ data: fixture() });
    expect(order(container)).toEqual(["0xaaa", "0xbbb", "0xccc"]);
    expect(header(container, "Accepted min").closest("th")!.getAttribute("aria-sort")).toBe(
      "descending"
    );
    header(container, "Stake").click();
    expect(order(container)).toEqual(["0xccc", "0xaaa", "0xbbb"]);
    const query = new URLSearchParams(window.location.search);
    expect(query.get("lp_rank")).toBe("stake");
    expect(query.get("lp_rank_dir")).toBe("desc");
    expect(query.get("view")).toBe("livepeer");
    header(container, "Stake").click();
    expect(order(container)).toEqual(["0xaaa", "0xccc", "0xbbb"]);
    expect(header(container, "Stake").closest("th")!.getAttribute("aria-sort")).toBe("ascending");
    expect(cellText(container, "0xbbb", 8)).toBe("Unknown");
    expect(cellText(container, "0xaaa", 8)).toBe("4,619,623 LPT");
    expect(cellText(container, "0xaaa", 9)).toBe("4%");
    expect(cellText(container, "0xaaa", 10)).toBe("51%");
    expect(cellText(container, "0xaaa", 6)).toBe("0.002 ETH");
    board.destroy();

    const restored = document.createElement("div");
    document.body.append(restored);
    const again = mountLivepeerLeaderboard(restored, { onSelect });
    again.update({ data: fixture() });
    expect(order(restored)).toEqual(["0xaaa", "0xccc", "0xbbb"]);
    again.destroy();
  });
  it("keeps every row cell a table cell so row seams align", () => {
    const container = document.createElement("div");
    document.body.append(container);
    const board = mountLivepeerLeaderboard(container, { onSelect: vi.fn() });
    board.update({ data: fixture() });
    for (const row of container.querySelectorAll("tbody tr")) {
      expect(row.children).toHaveLength(12);
      for (const cell of row.children) {
        expect(cell.tagName).toBe("TD");
        // A flex container on the cell itself drops it out of the table row.
        expect(cell.classList.contains("leaderboard-identity")).toBe(false);
      }
      expect(row.children[1].querySelector(".leaderboard-identity")).not.toBeNull();
    }
    board.destroy();
  });
  it("opens the inspector for a row with workers and leaves catalog-only rows inert", () => {
    const container = document.createElement("div");
    document.body.append(container);
    const onSelect = vi.fn();
    const board = mountLivepeerLeaderboard(container, { onSelect });
    board.update({ data: fixture(), selected: "0xAAA" });
    (container.querySelector('tr[data-orchestrator="0xbbb"]') as HTMLElement).click();
    expect(onSelect).toHaveBeenCalledWith("0xbbb");
    const inert = container.querySelector('tr[data-orchestrator="0xccc"]') as HTMLElement;
    expect(inert.querySelector("button")).toBeNull();
    inert.click();
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect(
      container.querySelector('tr[aria-current="true"]')?.getAttribute("data-orchestrator")
    ).toBe("0xaaa");
    board.destroy();
  });
  it("opens the panel's orchestrator inspector from a leaderboard row", async () => {
    const data = fixture();
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockImplementation(() =>
          Promise.resolve({ ok: true, json: async () => structuredClone(data) })
        )
    );
    const container = document.createElement("div");
    document.body.append(container);
    stop = mountLivepeerExplorer(container, {
      apiURL: "https://api.example/v1/network/livepeer",
      modules: [livepeerLeaderboardModule],
    });
    await vi.waitFor(() =>
      expect(container.querySelector(".network-leaderboard tbody tr")).not.toBeNull()
    );
    (
      container.querySelector(
        '.network-leaderboard button[aria-label="Inspect orchestrator 0xaaa"]'
      ) as HTMLButtonElement
    ).click();
    const detail = container.querySelector(".worker-inspector") as HTMLElement;
    expect(detail.hidden).toBe(false);
    expect(detail.getAttribute("aria-label")).toBe("Selected orchestrator");
    const query = new URLSearchParams(window.location.search);
    expect(query.get("lp_focus")).toBe("orchestrator");
    expect(query.get("lp_focus_id")).toBe("0xaaa");
    // The module's sort goes through the explorer's query, next to the panel's own keys.
    header(container, "Stake").click();
    const sorted = new URLSearchParams(window.location.search);
    expect(sorted.get("lp_rank")).toBe("stake");
    expect(sorted.get("lp_focus_id")).toBe("0xaaa");
    expect(sorted.get("view")).toBe("livepeer");
  });
  it("highlights a selected identity and keeps it across data refreshes", () => {
    const container = document.createElement("div");
    document.body.append(container);
    const board = mountLivepeerLeaderboard(container, { onSelect: vi.fn() });
    board.update({ data: fixture() });
    board.select("0xBBB");
    const current = () =>
      Array.from(container.querySelectorAll('tbody tr[aria-current="true"]')).map(
        (row) => (row as HTMLElement).dataset.orchestrator
      );
    expect(current()).toEqual(["0xbbb"]);
    board.update({ data: fixture() });
    expect(current()).toEqual(["0xbbb"]);
    board.select(undefined);
    expect(current()).toEqual([]);
    expect(container.querySelector("tbody tr.is-selected")).toBeNull();
    board.destroy();
  });
  it("describes an identity's chain economics, unknown when unread", () => {
    expect(Object.fromEntries(orchestratorChainFacts(fixture(), "0xaaa"))).toEqual({
      "Active set": "Yes",
      "Total stake": "4,619,623 LPT",
      "Reward cut": "4%",
      "Fee share": "51%",
      "Last reward round": "Round 4432 (current round)",
    });
    expect(
      Object.fromEntries(orchestratorChainFacts(fixture(), "0xccc"))["Last reward round"]
    ).toBe("Round 4400 (32 rounds ago)");
    expect(Object.fromEntries(orchestratorChainFacts(fixture(), "0xbbb"))).toEqual({
      "Active set": "No",
      "Total stake": "Unknown",
      "Reward cut": "Unknown",
      "Fee share": "Unknown",
      "Last reward round": "Unknown",
    });
    expect(Object.fromEntries(orchestratorChainFacts(fixture(), "0xmissing"))["Active set"]).toBe(
      "Unknown"
    );
  });
  it("syncs the inspected orchestrator with the leaderboard and shows its economics", async () => {
    const data = fixture();
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockImplementation(() =>
          Promise.resolve({ ok: true, json: async () => structuredClone(data) })
        )
    );
    const container = document.createElement("div");
    document.body.append(container);
    stop = mountLivepeerExplorer(container, {
      apiURL: "https://api.example/v1/network/livepeer",
      modules: [livepeerLeaderboardModule],
    });
    await vi.waitFor(() =>
      expect(container.querySelector(".network-leaderboard tbody tr")).not.toBeNull()
    );
    const highlighted = () =>
      Array.from(container.querySelectorAll('.network-leaderboard tr[aria-current="true"]')).map(
        (row) => (row as HTMLElement).dataset.orchestrator
      );
    expect(highlighted()).toEqual([]);
    (container.querySelector('tr[data-orchestrator="0xaaa"]') as HTMLElement).click();
    expect(highlighted()).toEqual(["0xaaa"]);
    const detail = container.querySelector(".worker-inspector") as HTMLElement;
    const fact = (name: string) =>
      Array.from(detail.querySelectorAll("dl > div"))
        .find((row) => row.querySelector("dt")?.textContent === name)
        ?.querySelector("dd")?.textContent;
    expect(fact("Total stake")).toBe("4,619,623 LPT");
    expect(fact("Reward cut")).toBe("4%");
    expect(fact("Fee share")).toBe("51%");
    expect(fact("Active set")).toBe("Yes");
    expect(fact("Last reward round")).toBe("Round 4432 (current round)");
    (container.querySelector('tr[data-orchestrator="0xbbb"]') as HTMLElement).click();
    expect(highlighted()).toEqual(["0xbbb"]);
    expect(fact("Total stake")).toBe("Unknown");
    expect(fact("Active set")).toBe("No");
    (detail.querySelector('[aria-label="Close exploration details"]') as HTMLButtonElement).click();
    expect(highlighted()).toEqual([]);
  });
  it("highlights the orchestrator a deep link opens", async () => {
    window.history.replaceState(
      {},
      "",
      "/network?view=livepeer&lp_focus=orchestrator&lp_focus_id=0xaaa"
    );
    const data = fixture();
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockImplementation(() =>
          Promise.resolve({ ok: true, json: async () => structuredClone(data) })
        )
    );
    const container = document.createElement("div");
    document.body.append(container);
    stop = mountLivepeerExplorer(container, {
      apiURL: "https://api.example/v1/network/livepeer",
      modules: [livepeerLeaderboardModule],
    });
    await vi.waitFor(() =>
      expect(container.querySelector(".network-leaderboard tbody tr")).not.toBeNull()
    );
    expect(
      container
        .querySelector('.network-leaderboard tr[aria-current="true"]')
        ?.getAttribute("data-orchestrator")
    ).toBe("0xaaa");
  });
});
