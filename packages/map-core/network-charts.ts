import type { Cohort } from "./network-data";

type Range = { start: string; end: string; intervalSeconds: number };
export type CheckBucket = {
  start: string;
  end: string;
  samples: number;
  successes: number;
  failures: number;
};
const ns = "http://www.w3.org/2000/svg";
function element<K extends keyof HTMLElementTagNameMap>(tag: K, className: string, text?: string) {
  const result = document.createElement(tag);
  result.className = className;
  if (text !== undefined) result.textContent = text;
  return result;
}
function vector(tag: string, attributes: Record<string, string | number>, text?: string) {
  const result = document.createElementNS(ns, tag);
  for (const [key, value] of Object.entries(attributes)) result.setAttribute(key, String(value));
  if (text !== undefined) result.textContent = text;
  return result;
}
function count(value: number, noun: string) {
  return `${value.toLocaleString()} ${noun}${value === 1 ? "" : "s"}`;
}
function clock(value: number) {
  return new Date(value).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
}
function date(value: number) {
  return new Date(value).toLocaleDateString(undefined, { month: "short", day: "numeric" });
}
function stamp(value: number) {
  return `${date(value)}, ${clock(value)}`;
}
function niceScale(value: number) {
  const magnitude = 10 ** Math.floor(Math.log10(Math.max(1, value) / 4));
  const ratio = Math.max(1, value) / (4 * magnitude);
  const step =
    (ratio <= 1 ? 1 : ratio <= 2 ? 2 : ratio <= 2.5 ? 2.5 : ratio <= 5 ? 5 : 10) * magnitude;
  const steps = Math.ceil(Math.max(1, value) / step);
  return { limit: steps * step, steps };
}

export function renderLatencyChart(target: HTMLElement, cohorts: Cohort[], range: Range) {
  const start = Date.parse(range.start),
    end = Date.parse(range.end);
  const points = cohorts.filter(
    (c) =>
      Number.isFinite(c.p95Ms) &&
      c.p95Ms >= 0 &&
      Date.parse(c.bucket) >= start &&
      Date.parse(c.bucket) <= end &&
      c.qualifiedSamples > 0
  );
  if (!points.length || !Number.isFinite(start) || !Number.isFinite(end) || end <= start) {
    target.append(element("p", "evidence-note", "No response-time data for this selection."));
    return;
  }
  const figure = element("figure", "latency-figure");
  const svg = vector("svg", {
    viewBox: "0 0 340 212",
    class: "observation-chart",
    role: "group",
    tabindex: 0,
    "aria-label": "p95 response time chart. Use left and right arrows to inspect samples.",
  });
  svg.append(
    vector("title", {}, "p95 response time"),
    vector(
      "desc",
      {},
      "Response time in milliseconds over local time. Gaps mean no data. Use arrow keys to inspect samples."
    )
  );
  const left = 48,
    right = 322,
    top = 28,
    bottom = 154;
  const { limit, steps } = niceScale(Math.max(1, ...points.map((c) => c.p95Ms)));
  const x = (c: Cohort) => left + ((right - left) * (Date.parse(c.bucket) - start)) / (end - start);
  const y = (c: Cohort) => bottom - ((bottom - top) * c.p95Ms) / limit;
  const yAxis = vector("g", { "aria-label": "Response time (ms)" });
  yAxis.append(
    vector("text", { x: left, y: 15, class: "chart-axis-title" }, "Response time · p95 (ms)")
  );
  for (let i = 0; i <= steps; i++) {
    const value = (limit * i) / steps,
      position = bottom - ((bottom - top) * i) / steps;
    yAxis.append(
      vector("line", { x1: left, y1: position, x2: right, y2: position, class: "chart-grid" }),
      vector(
        "text",
        { x: left - 7, y: position + 4, "text-anchor": "end", class: "chart-y-tick" },
        value.toLocaleString(undefined, {
          maximumFractionDigits: 2,
          ...(value >= 10000 ? { notation: "compact" as const } : {}),
        })
      )
    );
  }
  const xAxis = vector("g", { "aria-label": "Time (local)" });
  xAxis.append(
    vector("path", { d: `M${left} ${top}V${bottom}H${right}`, class: "chart-axis-line" })
  );
  for (let i = 0; i <= 2; i++) {
    const value = start + ((end - start) * i) / 2,
      position = left + ((right - left) * i) / 2;
    const label = vector("text", {
      x: position,
      y: 173,
      class: "chart-x-tick",
      "text-anchor": i === 0 ? "start" : i === 2 ? "end" : "middle",
    });
    label.append(
      vector("tspan", { x: position }, clock(value)),
      vector("tspan", { x: position, dy: 15 }, date(value))
    );
    xAxis.append(
      vector("line", {
        x1: position,
        y1: bottom,
        x2: position,
        y2: bottom + 5,
        class: "chart-axis-line",
      }),
      label
    );
  }
  xAxis.append(
    vector(
      "text",
      { x: (left + right) / 2, y: 205, "text-anchor": "middle", class: "chart-axis-title" },
      "Time (local)"
    )
  );
  svg.append(yAxis, xAxis);
  const groups = new Map<string, Cohort[]>();
  for (const point of points) {
    const key = `${point.region || "Unknown region"} · ${point.kind === "discovery" ? "Discovery" : point.profileKey || "Unspecified profile"}`;
    groups.set(key, [...(groups.get(key) ?? []), point]);
  }
  const colors = [
    "#7aa2f7",
    "#9ece6a",
    "#e0af68",
    "#7dcfff",
    "#bb9af7",
    "#f7768e",
    "#ff9e64",
    "#c0caf5",
  ];
  const legend = element("div", "chart-key");
  const readout = element("div", "chart-readout");
  readout.setAttribute("role", "status");
  const guide = vector("line", {
    x1: left,
    x2: left,
    y1: top,
    y2: bottom,
    class: "chart-crosshair",
    visibility: "hidden",
  });
  svg.append(guide);
  const selections: Array<{ point: Cohort; label: string; color: string; dot: Element }> = [];
  let selected = -1;
  const inspect = (index: number) => {
    selected = (index + selections.length) % selections.length;
    for (const item of selections) item.dot.classList.remove("is-selected");
    const item = selections[selected],
      point = item.point;
    item.dot.classList.add("is-selected");
    guide.setAttribute("x1", String(x(point)));
    guide.setAttribute("x2", String(x(point)));
    guide.setAttribute("visibility", "visible");
    readout.replaceChildren(
      element(
        "strong",
        "",
        `${Math.round(point.p95Ms).toLocaleString()} ms · ${stamp(Date.parse(point.bucket))}`
      ),
      element(
        "span",
        "",
        `${item.label} · ${count(point.samples, "sample")} · ${point.failures.toLocaleString()} failed`
      )
    );
  };
  let seriesIndex = 0;
  for (const [label, values] of groups) {
    const color = colors[seriesIndex++ % colors.length];
    let previous: Cohort | undefined;
    for (const point of values.sort((a, b) => Date.parse(a.bucket) - Date.parse(b.bucket))) {
      if (
        previous &&
        Date.parse(point.bucket) - Date.parse(previous.bucket) <= range.intervalSeconds * 1500
      )
        svg.append(
          vector("line", {
            x1: x(previous),
            y1: y(previous),
            x2: x(point),
            y2: y(point),
            stroke: color,
            class: "chart-series-line",
          })
        );
      const dot = vector("circle", {
        cx: x(point),
        cy: y(point),
        r: 3.5,
        fill: color,
        class: "chart-point",
      });
      dot.append(
        vector(
          "title",
          {},
          `${label}: ${Math.round(point.p95Ms)} ms · ${count(point.samples, "sample")} · ${stamp(Date.parse(point.bucket))}`
        )
      );
      const index = selections.length;
      selections.push({ point, label, color, dot });
      dot.addEventListener("mouseenter", () => inspect(index));
      dot.addEventListener("pointerdown", () => inspect(index));
      svg.append(dot);
      previous = point;
    }
    const key = element("span", "", label);
    key.style.color = color;
    legend.append(key);
  }
  svg.addEventListener("keydown", (event) => {
    const key = (event as KeyboardEvent).key;
    if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(key)) return;
    event.preventDefault();
    inspect(
      key === "Home"
        ? 0
        : key === "End"
          ? selections.length - 1
          : selected + (key === "ArrowRight" ? 1 : -1)
    );
  });
  const inspectAtPointer = (event: PointerEvent) => {
    const bounds = svg.getBoundingClientRect();
    const px = ((event.clientX - bounds.left) * 340) / bounds.width;
    const py = ((event.clientY - bounds.top) * 212) / bounds.height;
    if (px < left || px > right || py < top || py > bottom) return;
    let nearest = 0,
      distance = Infinity;
    selections.forEach((item, i) => {
      const next = (x(item.point) - px) ** 2 + (y(item.point) - py) ** 2;
      if (next < distance) {
        distance = next;
        nearest = i;
      }
    });
    inspect(nearest);
  };
  svg.addEventListener("pointermove", (event) => inspectAtPointer(event as PointerEvent));
  svg.addEventListener("pointerdown", (event) => inspectAtPointer(event as PointerEvent));
  svg.addEventListener("focus", () => {
    if (selected < 0) inspect(selections.length - 1);
  });
  inspect(selections.length - 1);
  figure.append(svg, legend, readout);
  target.append(figure);
}

export function renderCheckTimeline(target: HTMLElement, buckets: CheckBucket[]) {
  if (!buckets.length) return;
  const figure = element("figure", "check-figure");
  const timeline = element("div", "timeline");
  timeline.tabIndex = 0;
  timeline.setAttribute("role", "group");
  timeline.setAttribute(
    "aria-label",
    "Discovery checks over time. Use left and right arrows to inspect checks."
  );
  const readout = element("div", "chart-readout");
  readout.setAttribute("role", "status");
  const cells: HTMLElement[] = [];
  let selected = buckets.length - 1;
  const inspect = (index: number) => {
    selected = (index + buckets.length) % buckets.length;
    cells.forEach((cell, i) => cell.classList.toggle("is-selected", i === selected));
    const b = buckets[selected];
    readout.replaceChildren(
      element("strong", "", `${stamp(Date.parse(b.start))} – ${clock(Date.parse(b.end))}`),
      element(
        "span",
        "",
        b.samples
          ? `${b.successes} passed · ${b.failures} failed · ${count(b.samples, "check")}`
          : "No checks"
      )
    );
  };
  buckets.forEach((bucket, i) => {
    const state =
      bucket.successes > 0
        ? bucket.failures > 0
          ? "mixed"
          : "up"
        : bucket.failures > 0
          ? "unavailable"
          : "unknown";
    const cell = element("span", state);
    cell.title = `${stamp(Date.parse(bucket.start))}: ${bucket.successes} passed · ${bucket.failures} failed · ${count(bucket.samples, "check")}`;
    cell.addEventListener("mouseenter", () => inspect(i));
    cell.addEventListener("pointerdown", () => inspect(i));
    cells.push(cell);
    timeline.append(cell);
  });
  const start = Date.parse(buckets[0].start),
    end = Date.parse(buckets[buckets.length - 1].end);
  const axis = element("div", "timeline-axis");
  for (const value of [start, (start + end) / 2, end])
    axis.append(element("span", "", stamp(value)));
  const legend = element("div", "chart-key timeline-key");
  for (const [state, label] of [
    ["up", "Passed"],
    ["mixed", "Mixed"],
    ["unavailable", "Failed"],
    ["unknown", "No data"],
  ])
    legend.append(element("span", `check-${state}`, label));
  timeline.addEventListener("keydown", (event) => {
    if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    inspect(
      event.key === "Home"
        ? 0
        : event.key === "End"
          ? buckets.length - 1
          : selected + (event.key === "ArrowRight" ? 1 : -1)
    );
  });
  inspect(selected);
  figure.append(timeline, axis, legend, readout);
  target.append(figure);
}

export type SeriesChartSeries = {
  label: string;
  color: string;
  values: Array<{ ts: string; value?: number }>;
};
export type SeriesChartOptions = {
  title: string;
  axis: string;
  format: (value: number) => string;
  range: Range;
  kind: "bar" | "line";
  series: SeriesChartSeries[];
  // note explains what the measure counts.
  note?: string;
  // empty replaces "No data for this period." when the summary explains why a series is absent.
  empty?: string;
};

// renderSeriesChart draws one measure over time on a zero-based axis. Bars of several series stack at a timestamp;
// an interval missing from the data stays a gap and is never drawn as zero. Hover, touch and arrow keys move one
// readout, which names every series' value, across timestamps.
export function renderSeriesChart(target: HTMLElement, options: SeriesChartOptions) {
  const start = Date.parse(options.range.start),
    end = Date.parse(options.range.end);
  // Index once per series. The 30-day view can have 720 hourly samples per line.
  const times = new Set<number>();
  const series = options.series.map((s) => {
    const samples = new Map<number, number>();
    for (const point of s.values) {
      const t = Date.parse(point.ts);
      if (!Number.isFinite(t) || t < start || t > end) continue;
      if (point.value === undefined || !Number.isFinite(point.value)) continue;
      times.add(t);
      samples.set(t, Math.max(0, point.value));
    }
    return { ...s, samples };
  });
  const stamps = [...times].sort((a, b) => a - b);
  const figure = element("figure", "series-figure");
  const caption = element("figcaption", "series-header");
  caption.append(element("span", "series-title", options.title));
  figure.append(caption);
  if (!stamps.length || !Number.isFinite(start) || !Number.isFinite(end) || end <= start) {
    figure.append(element("p", "evidence-note", options.empty ?? "No data for this period."));
    target.append(figure);
    return;
  }
  const stacked = options.kind === "bar";
  const peak = Math.max(
    1e-9,
    ...stamps.map((t) =>
      stacked
        ? series.reduce((n, s) => n + (s.samples.get(t) ?? 0), 0)
        : Math.max(0, ...series.map((s) => s.samples.get(t) ?? 0))
    )
  );
  const svg = vector("svg", {
    viewBox: "0 0 340 212",
    class: "observation-chart series-chart",
    role: "group",
    tabindex: 0,
    "aria-label": `${options.title} chart. Use left and right arrows to inspect intervals.`,
  });
  svg.append(
    vector("title", {}, options.title),
    vector("desc", {}, `${options.axis} over local time. Gaps mean no data.`)
  );
  const left = 52,
    right = 322,
    top = 28,
    bottom = 154;
  const { limit, steps } = niceScale(peak);
  const span = end - start;
  const slot = ((right - left) * options.range.intervalSeconds * 1000) / span;
  const x = (t: number) => left + ((right - left) * (t - start)) / span;
  const y = (v: number) => bottom - ((bottom - top) * v) / limit;
  const yAxis = vector("g", { "aria-label": options.axis });
  yAxis.append(vector("text", { x: left, y: 15, class: "chart-axis-title" }, options.axis));
  for (let i = 0; i <= steps; i++) {
    const tick = (limit * i) / steps,
      position = bottom - ((bottom - top) * i) / steps;
    yAxis.append(
      vector("line", { x1: left, y1: position, x2: right, y2: position, class: "chart-grid" }),
      vector(
        "text",
        { x: left - 7, y: position + 4, "text-anchor": "end", class: "chart-y-tick" },
        options.format(tick)
      )
    );
  }
  const xAxis = vector("g", { "aria-label": "Time (local)" });
  xAxis.append(
    vector("path", { d: `M${left} ${top}V${bottom}H${right}`, class: "chart-axis-line" })
  );
  const daily = options.range.intervalSeconds >= 86400;
  for (let i = 0; i <= 2; i++) {
    const tick = start + (span * i) / 2,
      position = left + ((right - left) * i) / 2;
    const label = vector("text", {
      x: position,
      y: 173,
      class: "chart-x-tick",
      "text-anchor": i === 0 ? "start" : i === 2 ? "end" : "middle",
    });
    if (daily) label.append(vector("tspan", { x: position }, date(tick)));
    else
      label.append(
        vector("tspan", { x: position }, clock(tick)),
        vector("tspan", { x: position, dy: 15 }, date(tick))
      );
    xAxis.append(
      vector("line", {
        x1: position,
        y1: bottom,
        x2: position,
        y2: bottom + 5,
        class: "chart-axis-line",
      }),
      label
    );
  }
  svg.append(yAxis, xAxis);
  const guide = vector("line", {
    x1: left,
    x2: left,
    y1: top,
    y2: bottom,
    class: "chart-crosshair",
    visibility: "hidden",
  });
  const marks = vector("g", {});
  svg.append(marks, guide);
  const barWidth = Math.min(slot, Math.max(1, Math.min(14, slot - 2)));
  for (const t of stacked ? stamps : []) {
    let base = 0;
    for (const s of series) {
      const v = s.samples.get(t);
      if (v === undefined || v <= 0) continue;
      // A 1px surface gap separates stacked segments.
      const y1 = y(base + v),
        y0 = y(base);
      marks.append(
        vector("rect", {
          x: x(t) - barWidth / 2,
          y: y1,
          width: barWidth,
          height: Math.max(0.5, y0 - y1 - (base > 0 ? 1 : 0)),
          fill: s.color,
          class: "chart-bar",
        })
      );
      base += v;
    }
  }
  // Past a couple of days of intervals a marker per point turns the line into a band of dots, so dense lines keep
  // markers only on points no segment reaches; the readout still names every interval.
  const dense = stamps.length > 48;
  if (!stacked)
    for (const s of series) {
      const joined = new Set<number>();
      let previous: number | undefined;
      for (const t of stamps) {
        const v = s.samples.get(t);
        if (v === undefined) {
          previous = undefined;
          continue;
        }
        const pv = previous === undefined ? undefined : s.samples.get(previous);
        if (
          previous !== undefined &&
          pv !== undefined &&
          t - previous <= options.range.intervalSeconds * 1500
        ) {
          marks.append(
            vector("line", {
              x1: x(previous),
              y1: y(pv),
              x2: x(t),
              y2: y(v),
              stroke: s.color,
              class: "chart-series-line",
            })
          );
          joined.add(previous).add(t);
        }
        previous = t;
      }
      for (const t of stamps) {
        const v = s.samples.get(t);
        if (v === undefined || (dense && joined.has(t))) continue;
        marks.append(
          vector("circle", { cx: x(t), cy: y(v), r: 2.5, fill: s.color, class: "chart-point" })
        );
      }
    }
  const readout = element("div", "chart-readout");
  readout.setAttribute("role", "status");
  let selected = stamps.length - 1;
  const describe = (t: number) =>
    series.map((s) => {
      const v = s.samples.get(t);
      return `${series.length > 1 ? `${s.label}: ` : ""}${v === undefined ? "No data" : options.format(v)}`;
    });
  const inspect = (index: number) => {
    selected = (index + stamps.length) % stamps.length;
    const t = stamps[selected];
    guide.setAttribute("x1", String(x(t)));
    guide.setAttribute("x2", String(x(t)));
    guide.setAttribute("visibility", "visible");
    readout.replaceChildren(
      element("strong", "", daily ? date(t) : stamp(t)),
      element("span", "", describe(t).join(" · "))
    );
  };
  svg.addEventListener("keydown", (event) => {
    const key = (event as KeyboardEvent).key;
    if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(key)) return;
    event.preventDefault();
    inspect(
      key === "Home"
        ? 0
        : key === "End"
          ? stamps.length - 1
          : selected + (key === "ArrowRight" ? 1 : -1)
    );
  });
  const inspectAtPointer = (event: PointerEvent) => {
    const bounds = svg.getBoundingClientRect();
    if (!bounds.width) return;
    const px = ((event.clientX - bounds.left) * 340) / bounds.width;
    if (px < left - slot || px > right + slot) return;
    let nearest = 0,
      distance = Infinity;
    stamps.forEach((t, i) => {
      if (Math.abs(x(t) - px) < distance) {
        distance = Math.abs(x(t) - px);
        nearest = i;
      }
    });
    inspect(nearest);
  };
  svg.addEventListener("pointermove", (event) => inspectAtPointer(event as PointerEvent));
  svg.addEventListener("pointerdown", (event) => inspectAtPointer(event as PointerEvent));
  inspect(selected);
  figure.append(svg);
  if (series.length > 1) {
    const legend = element("span", "chart-key");
    for (const s of series) {
      const key = element("span", "chart-key-entry", s.label);
      key.style.setProperty("--key-color", s.color);
      legend.append(key);
    }
    caption.append(legend);
  }
  figure.append(readout);
  if (options.note) figure.append(element("p", "evidence-note series-note", options.note));
  target.append(figure);
}
