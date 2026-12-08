import type { Cohort, Economics, Endpoint, Response } from "./network-data";
import type { LivepeerModule } from "./network-dashboard";
import {
  compareWorkAmounts,
  isPartialWork,
  sumWork,
  workAmount,
  workMinutes,
  type Amount,
  type WorkSummary,
} from "./network-work";
import "./network-leaderboard.css";

// Query parameters that persist the leaderboard sort in deep links.
export const LEADERBOARD_SORT_PARAM = "lp_rank";
export const LEADERBOARD_DIRECTION_PARAM = "lp_rank_dir";

export type LeaderboardColumn =
  | "orchestrator"
  | "work"
  | "success"
  | "latency"
  | "price"
  | "charge"
  | "credit"
  | "stake"
  | "reward_cut"
  | "fee_share"
  | "reward_round";
export type SortDirection = "asc" | "desc";

type Quote = { numerator: bigint; denominator: bigint; stale: boolean };

export type LeaderboardRow = {
  id: string;
  uri: string;
  // Active-set membership from the contract catalog; undefined when unknown.
  active?: boolean;
  endpoints: string[];
  // Undefined when the window's work history is unavailable or truncated.
  work?: { total?: WorkSummary; acceptedSourceMS?: bigint; creditIncomplete: boolean };
  performance?: Cohort;
  quote?: Quote;
  economics?: Economics;
};

export type LeaderboardState = {
  data?: Response;
  // Output profile filter of the host view; empty for all profiles.
  profile?: string;
  // Onchain identity currently open in the host's inspector.
  selected?: string;
};
export type LeaderboardOptions = {
  // Opens the host's inspector for an orchestrator identity.
  onSelect: (resourceId: string) => void;
  onQueryChange?: (query: URLSearchParams) => void;
};
export type LeaderboardHandle = {
  // Replaces the data and profile; keeps the selection unless `selected` is given.
  update(state: LeaderboardState): void;
  // Highlights the identity open in the host's inspector; undefined clears it.
  select(resourceId?: string): void;
  destroy(): void;
};

const COLUMNS: Array<{
  key: LeaderboardColumn;
  label: string;
  title: string;
  initial: SortDirection;
  numeric: boolean;
}> = [
  {
    key: "orchestrator",
    label: "Orchestrator",
    title: "Onchain identity and advertised service URI",
    initial: "asc",
    numeric: false,
  },
  {
    key: "work",
    label: "Accepted min",
    title: "Source minutes FrameWorks gateways accepted from this orchestrator in the period",
    initial: "desc",
    numeric: true,
  },
  {
    key: "success",
    label: "Success",
    title: "Successful qualifying transcodes across all of the orchestrator's workers",
    initial: "desc",
    numeric: true,
  },
  {
    key: "latency",
    label: "p95 latency",
    title: "95th percentile response time across all of the orchestrator's workers",
    initial: "asc",
    numeric: true,
  },
  {
    key: "price",
    label: "Price",
    title: "Lowest quote observed across the orchestrator's workers",
    initial: "asc",
    numeric: true,
  },
  {
    key: "charge",
    label: "Service charge",
    title: "Known service charges for FrameWorks work in the period",
    initial: "desc",
    numeric: true,
  },
  {
    key: "credit",
    label: "Ticket credit",
    title: "Expected ticket credit FrameWorks gateways sent in the period",
    initial: "desc",
    numeric: true,
  },
  {
    key: "stake",
    label: "Stake",
    title: "Total stake bonded to the orchestrator (BondingManager)",
    initial: "desc",
    numeric: true,
  },
  {
    key: "reward_cut",
    label: "Reward cut",
    title: "Share of inflationary rewards the orchestrator keeps",
    initial: "asc",
    numeric: true,
  },
  {
    key: "fee_share",
    label: "Fee share",
    title: "Share of fees the orchestrator passes to its delegators",
    initial: "desc",
    numeric: true,
  },
  {
    key: "reward_round",
    label: "Last reward",
    title: "Round in which the orchestrator last called reward",
    initial: "desc",
    numeric: true,
  },
];
const DEFAULT_SORT: { column: LeaderboardColumn; direction: SortDirection } = {
  column: "work",
  direction: "desc",
};

function node<K extends keyof HTMLElementTagNameMap>(
  name: K,
  text?: string,
  className?: string
): HTMLElementTagNameMap[K] {
  const element = document.createElement(name);
  if (text !== undefined) element.textContent = text;
  if (className) element.className = className;
  return element;
}
function short(value: string) {
  return value.length > 22 ? `${value.slice(0, 10)}…${value.slice(-6)}` : value;
}
function host(uri: string) {
  try {
    return new URL(uri).host;
  } catch {
    return uri;
  }
}
function time(value?: string) {
  if (!value || value.startsWith("0001-") || !Number.isFinite(Date.parse(value))) return "";
  return new Date(value).toLocaleString(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function quoteOf(endpoint: Endpoint): Quote | undefined {
  const q = endpoint.price;
  if (
    !q ||
    q.currency.toLowerCase() !== "wei" ||
    q.unit !== "pixel" ||
    !/^\d{1,30}$/.test(q.numerator) ||
    !/^\d{1,30}$/.test(q.denominator) ||
    BigInt(q.denominator) === 0n
  )
    return undefined;
  const age = Date.now() - Date.parse(q.observed_at);
  const fresh =
    Number.isFinite(age) &&
    age >= -60000 &&
    age <= Math.max(180, 2 * endpoint.cadence_seconds) * 1000;
  return { numerator: BigInt(q.numerator), denominator: BigInt(q.denominator), stale: !fresh };
}
function compareQuotes(a: Quote, b: Quote) {
  const difference = a.numerator * b.denominator - b.numerator * a.denominator;
  return difference < 0n ? -1 : difference > 0n ? 1 : 0;
}

function acceptedSourceMS(total?: WorkSummary): bigint | undefined {
  // No work rows in a complete work history means FrameWorks accepted nothing.
  if (!total) return 0n;
  const known = total.accounted_attempts > 0 || total.accepted_segments > 0;
  const acceptedKnown = total.accepted_segments ? total.accepted_duration_samples > 0 : known;
  return acceptedKnown ? BigInt(total.accepted_source_ms) : undefined;
}

// leaderboardRows aggregates the public projection per onchain identity:
// work and charges sum the identity's work summaries; success rate and latency
// come from the server's identity summaries, whose quantiles were merged
// across every IP and region rather than combined from per-endpoint values.
export function leaderboardRows(data: Response, profile = ""): LeaderboardRow[] {
  const rows = new Map<string, LeaderboardRow>();
  const row = (id: string, uri: string) => {
    const key = id.toLowerCase();
    let entry = rows.get(key);
    if (!entry) {
      entry = { id: key, uri, endpoints: [] };
      rows.set(key, entry);
    }
    return entry;
  };
  for (const resource of data.inventory.resources) {
    const entry = row(resource.id, resource.uri);
    if (resource.catalog_source !== "advertised" || !entry.uri) entry.uri = resource.uri;
    if (resource.catalog_source !== "advertised" || entry.active === undefined)
      entry.active = resource.active;
    entry.economics ??= resource.economics;
  }
  for (const endpoint of data.inventory.endpoints) {
    const entry = row(endpoint.resource.id, endpoint.resource.uri);
    entry.endpoints.push(endpoint.id);
    entry.active ??= endpoint.resource.active;
    entry.economics ??= endpoint.resource.economics;
    const quote = quoteOf(endpoint);
    if (quote && (!entry.quote || compareQuotes(quote, entry.quote) < 0)) entry.quote = quote;
  }
  const work = data.history.work;
  if (work && !work.truncated) {
    const byResource = new Map<string, WorkSummary[]>();
    for (const summary of work.summaries) {
      if (profile && summary.profile_key !== profile) continue;
      const key = summary.resource_id.toLowerCase();
      if (!byResource.has(key)) byResource.set(key, []);
      byResource.get(key)!.push(summary);
    }
    for (const key of byResource.keys()) row(key, "");
    for (const entry of rows.values()) {
      const total = sumWork(byResource.get(entry.id) ?? []);
      entry.work = {
        total,
        acceptedSourceMS: acceptedSourceMS(total),
        creditIncomplete: !!work.ticket_credit_truncated || !!total?.ticket_credit_incomplete,
      };
    }
  }
  const summaries = (data.history.resource_summaries ?? []).filter(
    (c) =>
      (c.kind === "attempt" || c.kind === "segment") &&
      c.samples > 0 &&
      (profile ? !c.all_profiles && c.profile_key === profile : !!c.all_profiles)
  );
  for (const entry of rows.values()) {
    const own = summaries.filter((c) => c.resource_id.toLowerCase() === entry.id);
    // Dispatched attempts measure the orchestrator directly; final segment
    // outcomes stand in only where no attempt was recorded.
    entry.performance =
      own.find((c) => c.kind === "attempt") ?? own.find((c) => c.kind === "segment");
  }
  return [...rows.values()];
}

function successRate(row: LeaderboardRow) {
  const p = row.performance;
  return p && p.qualified_samples > 0 ? p.successes / p.qualified_samples : undefined;
}
function latency(row: LeaderboardRow) {
  const p = row.performance;
  return p && p.qualified_samples > 0 ? p.p95_ms : undefined;
}
function stake(row: LeaderboardRow) {
  const value = row.economics?.total_stake;
  return value && /^\d+$/.test(value) ? BigInt(value) : undefined;
}
function credit(row: LeaderboardRow): Amount | undefined {
  return row.work?.creditIncomplete ? undefined : row.work?.total?.ticket_credit_sent;
}
function compareNumbers(a: number | bigint, b: number | bigint) {
  return a < b ? -1 : a > b ? 1 : 0;
}
// compareKnown orders two values ascending; unknown values return undefined.
function compareKnown(column: LeaderboardColumn, a: LeaderboardRow, b: LeaderboardRow) {
  const pair = <T>(get: (row: LeaderboardRow) => T | undefined) => {
    const left = get(a),
      right = get(b);
    return left === undefined || right === undefined ? undefined : ([left, right] as [T, T]);
  };
  switch (column) {
    case "orchestrator":
      return (host(a.uri) || a.id).localeCompare(host(b.uri) || b.id);
    case "work": {
      const values = pair((r) => r.work?.acceptedSourceMS);
      return values && compareNumbers(...values);
    }
    case "success": {
      const values = pair(successRate);
      return values && compareNumbers(...values);
    }
    case "latency": {
      const values = pair(latency);
      return values && compareNumbers(...values);
    }
    case "price": {
      const values = pair((r) => r.quote);
      return values && compareQuotes(...values);
    }
    case "charge": {
      const values = pair((r) => r.work?.total?.service_charge);
      // compareWorkAmounts orders larger amounts first.
      return values && -compareWorkAmounts(...values);
    }
    case "credit": {
      const values = pair(credit);
      return values && -compareWorkAmounts(...values);
    }
    case "stake": {
      const values = pair(stake);
      return values && compareNumbers(...values);
    }
    case "reward_cut": {
      const values = pair((r) => r.economics?.reward_cut_ppm);
      return values && compareNumbers(...values);
    }
    case "fee_share": {
      const values = pair((r) => r.economics?.fee_share_ppm);
      return values && compareNumbers(...values);
    }
    case "reward_round": {
      const values = pair((r) => r.economics?.last_reward_round);
      return values && compareNumbers(...values);
    }
  }
}
function known(column: LeaderboardColumn, row: LeaderboardRow) {
  return compareKnown(column, row, row) !== undefined;
}

// sortLeaderboard keeps rows with an unknown value last in either direction,
// then breaks ties by identity so the order is stable across refreshes.
export function sortLeaderboard(
  rows: LeaderboardRow[],
  column: LeaderboardColumn,
  direction: SortDirection
): LeaderboardRow[] {
  return [...rows].sort((a, b) => {
    const aKnown = known(column, a),
      bKnown = known(column, b);
    if (aKnown !== bKnown) return aKnown ? -1 : 1;
    const order = aKnown ? compareKnown(column, a, b)! : 0;
    return (direction === "asc" ? order : -order) || a.id.localeCompare(b.id);
  });
}

export function formatStake(value?: string) {
  if (!value || !/^\d+$/.test(value)) return "Unknown";
  const base = BigInt(value);
  const whole = base / 1000000000000000000n;
  if (whole === 0n) return base === 0n ? "0 LPT" : "<1 LPT";
  return `${whole.toLocaleString("en-US")} LPT`;
}
export function formatPPM(value?: number) {
  if (value === undefined) return "Unknown";
  return `${(value / 10000).toFixed(2).replace(/\.?0+$/, "")}%`;
}
export function formatQuote(quote?: Quote) {
  if (!quote) return "No quote";
  // wei per pixel → gwei per megapixel.
  const scaled = (quote.numerator * 10000n) / (quote.denominator * 1000n);
  if (quote.numerator > 0n && scaled === 0n) return "<0.0001 gwei/MP";
  const fraction = String(scaled % 10000n)
    .padStart(4, "0")
    .replace(/0+$/, "");
  return `${scaled / 10000n}${fraction ? `.${fraction}` : ""} gwei/MP`;
}
// formatETH rounds to six decimals for the table; the exact value is in the
// cell's title.
export function formatETH(amount?: Amount) {
  if (!amount) return "—";
  if (amount.currency !== "ETH" || amount.unit !== "wei") return workAmount(amount);
  const numerator = BigInt(amount.numerator),
    denominator = BigInt(amount.denominator);
  if (numerator === 0n) return "0 ETH";
  // One micro-ETH is 10^12 wei; round half up.
  const micro = (numerator + denominator * 500000000000n) / (denominator * 1000000000000n);
  if (micro === 0n) return "<0.000001 ETH";
  const fraction = String(micro % 1000000n)
    .padStart(6, "0")
    .replace(/0+$/, "");
  return `${micro / 1000000n}${fraction ? `.${fraction}` : ""} ETH`;
}

// orchestratorChainFacts lists an identity's contract facts for an inspector;
// values never read from the contracts render as Unknown.
export function orchestratorChainFacts(
  data: Response,
  resourceId: string
): Array<[string, string]> {
  const row = leaderboardRows(data).find((r) => r.id === resourceId.toLowerCase());
  const e = row?.economics;
  return [
    ["Active set", row?.active === undefined ? "Unknown" : row.active ? "Yes" : "No"],
    ["Total stake", formatStake(e?.total_stake)],
    ["Reward cut", formatPPM(e?.reward_cut_ppm)],
    ["Fee share", formatPPM(e?.fee_share_ppm)],
    [
      "Last reward round",
      !e
        ? "Unknown"
        : e.last_reward_round >= e.current_round
          ? `Round ${e.last_reward_round} (current round)`
          : `Round ${e.last_reward_round} (${e.current_round - e.last_reward_round} rounds ago)`,
    ],
  ];
}

function readSort(query: URLSearchParams) {
  const column = query.get(LEADERBOARD_SORT_PARAM) as LeaderboardColumn | null;
  const definition = COLUMNS.find((c) => c.key === column);
  if (!definition) return { ...DEFAULT_SORT };
  const direction = query.get(LEADERBOARD_DIRECTION_PARAM);
  return {
    column: definition.key,
    direction: direction === "asc" || direction === "desc" ? direction : definition.initial,
  };
}

export function mountLivepeerLeaderboard(
  container: HTMLElement,
  options: LeaderboardOptions
): LeaderboardHandle {
  let sort = readSort(new URLSearchParams(window.location.search));
  let state: LeaderboardState = {};
  const root = node("section", undefined, "network-leaderboard");
  root.setAttribute("aria-label", "Orchestrator leaderboard");
  const header = node("div", undefined, "leaderboard-header");
  const heading = node("div");
  heading.append(
    node("span", "LIVEPEER ORCHESTRATORS", "map-eyebrow"),
    node("h3", "Orchestrator leaderboard")
  );
  const period = node("span", "", "leaderboard-period muted");
  header.append(heading, period);
  const scroll = node("div", undefined, "leaderboard-scroll");
  const notes = node("div", undefined, "leaderboard-notes");
  root.append(header, scroll, notes);
  container.replaceChildren(root);

  function persist() {
    const query = new URLSearchParams(window.location.search);
    query.set(LEADERBOARD_SORT_PARAM, sort.column);
    query.set(LEADERBOARD_DIRECTION_PARAM, sort.direction);
    if (query.toString() === window.location.search.slice(1)) return;
    if (options.onQueryChange) options.onQueryChange(query);
    else window.history.replaceState(window.history.state, "", `?${query}`);
  }
  function choose(column: LeaderboardColumn) {
    const definition = COLUMNS.find((c) => c.key === column)!;
    sort =
      sort.column === column
        ? { column, direction: sort.direction === "asc" ? "desc" : "asc" }
        : { column, direction: definition.initial };
    persist();
    render();
    scroll.querySelector<HTMLButtonElement>(`th[data-column="${column}"] button`)?.focus();
  }
  function cell(text: string, title?: string, className = "") {
    const td = node("td", text, className);
    if (title) td.title = title;
    return td;
  }
  function render() {
    const data = state.data;
    period.textContent = "";
    notes.replaceChildren();
    if (!data) {
      scroll.replaceChildren(
        node("p", "Waiting for network observations…", "leaderboard-empty muted")
      );
      return;
    }
    const work = data.history.work;
    const start = time(work?.start ?? data.history.start),
      end = time(work?.end ?? data.history.end);
    period.textContent = [
      start && end ? `${start} – ${end}` : "",
      state.profile ? `Profile ${state.profile}` : "All profiles",
    ]
      .filter(Boolean)
      .join(" · ");
    const rows = sortLeaderboard(
      leaderboardRows(data, state.profile ?? ""),
      sort.column,
      sort.direction
    );
    if (!rows.length) {
      scroll.replaceChildren(
        node("p", "No orchestrators in the catalog yet.", "leaderboard-empty muted")
      );
      return;
    }
    const table = node("table", undefined, "leaderboard-table");
    const caption = node("caption", "Livepeer orchestrators ranked by FrameWorks observations");
    caption.className = "visually-hidden";
    const head = node("thead");
    const headRow = node("tr");
    const rank = node("th", "#", "leaderboard-rank");
    rank.scope = "col";
    headRow.append(rank);
    for (const column of COLUMNS) {
      const th = node("th", undefined, column.numeric ? "is-numeric" : "");
      th.scope = "col";
      th.dataset.column = column.key;
      th.setAttribute(
        "aria-sort",
        sort.column === column.key
          ? sort.direction === "asc"
            ? "ascending"
            : "descending"
          : "none"
      );
      const sortButton = node("button", column.label, "leaderboard-sort");
      sortButton.type = "button";
      sortButton.title = column.title;
      if (sort.column === column.key)
        sortButton.append(node("span", sort.direction === "asc" ? " ↑" : " ↓", "sort-indicator"));
      sortButton.onclick = () => choose(column.key);
      th.append(sortButton);
      headRow.append(th);
    }
    head.append(headRow);
    const body = node("tbody");
    rows.forEach((row, index) => {
      const tr = node("tr");
      tr.dataset.orchestrator = row.id;
      const selectable = row.endpoints.length > 0;
      if (selectable) {
        tr.classList.add("is-selectable");
        tr.onclick = () => options.onSelect(row.id);
      }
      if (state.selected && state.selected.toLowerCase() === row.id) {
        tr.classList.add("is-selected");
        tr.setAttribute("aria-current", "true");
      }
      const identityCell = node("td");
      const identity = node("div", undefined, "leaderboard-identity");
      identityCell.append(identity);
      const label = node(selectable ? "button" : "span", undefined, "leaderboard-orchestrator");
      if (label instanceof HTMLButtonElement) {
        label.type = "button";
        label.setAttribute("aria-label", `Inspect orchestrator ${row.id}`);
      }
      label.append(node("strong", host(row.uri) || short(row.id)), node("code", short(row.id)));
      identity.append(label);
      if (row.active !== undefined)
        identity.append(
          node(
            "span",
            row.active ? "Active set" : "Not in active set",
            `leaderboard-badge ${row.active ? "is-active" : "is-inactive"}`
          )
        );
      const p = row.performance;
      const rate = successRate(row);
      const p95 = latency(row);
      const total = row.work?.total;
      const charge = total?.service_charge;
      const creditValue = credit(row);
      const e = row.economics;
      tr.append(
        cell(String(index + 1), undefined, "leaderboard-rank"),
        identityCell,
        cell(
          !row.work
            ? "Unavailable"
            : row.work.acceptedSourceMS === undefined
              ? "No data"
              : workMinutes(String(row.work.acceptedSourceMS)),
          total && isPartialWork(total)
            ? "Some work data is missing; totals may be incomplete."
            : undefined,
          "is-numeric"
        ),
        cell(
          rate === undefined ? "—" : `${(rate * 100).toFixed(1)}%`,
          p ? `${p.successes} of ${p.qualified_samples} qualifying ${p.kind}s` : undefined,
          "is-numeric"
        ),
        cell(
          p95 === undefined ? "—" : `${Math.round(p95)} ms`,
          p ? `${p.qualified_samples} timed ${p.kind}s` : undefined,
          "is-numeric"
        ),
        cell(
          formatQuote(row.quote) + (row.quote?.stale ? " (stale)" : ""),
          row.quote ? `Lowest of ${row.endpoints.length} worker quotes` : undefined,
          "is-numeric"
        ),
        cell(
          row.work ? formatETH(charge) : "Unavailable",
          charge ? workAmount(charge) : undefined,
          "is-numeric"
        ),
        cell(
          !row.work
            ? "Unavailable"
            : row.work.creditIncomplete
              ? "Incomplete"
              : formatETH(creditValue),
          creditValue ? workAmount(creditValue) : undefined,
          "is-numeric"
        ),
        cell(formatStake(e?.total_stake), e ? `Read at block ${e.block}` : undefined, "is-numeric"),
        cell(formatPPM(e?.reward_cut_ppm), undefined, "is-numeric"),
        cell(formatPPM(e?.fee_share_ppm), undefined, "is-numeric"),
        cell(
          e ? `Round ${e.last_reward_round}` : "Unknown",
          e
            ? e.last_reward_round >= e.current_round
              ? "Reward called in the current round"
              : `${e.current_round - e.last_reward_round} rounds before the current round ${e.current_round}`
            : undefined,
          "is-numeric"
        )
      );
      body.append(tr);
    });
    table.append(caption, head, body);
    scroll.replaceChildren(table);
    if (!work)
      notes.append(node("p", "Work history is unavailable for this period.", "evidence-note"));
    else if (work.truncated)
      notes.append(
        node(
          "p",
          "Too much work history to rank. Try a shorter period or one region.",
          "evidence-note"
        )
      );
    else if (work.ticket_credit_truncated)
      notes.append(
        node(
          "p",
          "Ticket credit is incomplete for this period. Work and charges are complete.",
          "evidence-note"
        )
      );
    notes.append(
      node(
        "p",
        "Work, success rate, latency and charges come from FrameWorks gateways only, not the orchestrator's other customers. Charges and ticket credit aren’t confirmed earnings. Prices are the lowest quote offered to our broadcaster. Stake, reward cut and fee share are read from the Livepeer contracts.",
        "evidence-note"
      )
    );
  }
  render();
  return {
    update(next) {
      state = "selected" in next ? next : { ...next, selected: state.selected };
      render();
    },
    select(resourceId) {
      state = { ...state, selected: resourceId };
      const wanted = resourceId?.toLowerCase();
      for (const row of scroll.querySelectorAll<HTMLElement>("tbody tr")) {
        const current = !!wanted && row.dataset.orchestrator === wanted;
        row.classList.toggle("is-selected", current);
        if (current) row.setAttribute("aria-current", "true");
        else row.removeAttribute("aria-current");
      }
    },
    destroy() {
      container.replaceChildren();
    },
  };
}

// The leaderboard as a Livepeer panel module: rows open the panel's orchestrator inspector, and the row of the
// orchestrator open there stays highlighted across refreshes and deep links.
export const livepeerLeaderboardModule: LivepeerModule = (context) => {
  const leaderboard = mountLivepeerLeaderboard(context.slot, {
    onSelect: (id) => context.selectOrchestrator(id),
    onQueryChange: (query) =>
      context.persist({
        [LEADERBOARD_SORT_PARAM]: query.get(LEADERBOARD_SORT_PARAM) ?? "",
        [LEADERBOARD_DIRECTION_PARAM]: query.get(LEADERBOARD_DIRECTION_PARAM) ?? "",
      }),
  });
  const show = (data: Response) =>
    leaderboard.update({
      data,
      profile: context.profile(),
      selected: context.inspectedOrchestrator(),
    });
  const current = context.data();
  if (current) show(current);
  const offData = context.onData(show);
  const offSelection = context.onSelection((id) => leaderboard.select(id));
  return () => {
    offData();
    offSelection();
    leaderboard.destroy();
  };
};
