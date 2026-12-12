import { useEffect, useRef, useState } from "react";
import config from "../../config";
import { Badge } from "@/components/ui/badge";
import { Section, SectionContainer } from "@/components/ui/section";

const components = {
  ingest: "Live ingest",
  playback: "Playback and delivery",
  dvr: "DVR and recordings",
  vod: "VOD",
  api: "API and dashboard",
  analytics: "Analytics",
};
const regions = {
  global: "Global",
  unknown: "Scope under investigation",
  us: "US",
  europe: "Europe",
  asia_pacific: "Asia Pacific",
};
const states = {
  investigating: "Investigating",
  identified: "Identified",
  monitoring: "Monitoring",
  resolved: "Resolved",
};
const impacts = { advisory: "Advisory", degraded: "Degraded", outage: "Outage" };
const pollInterval = 30_000;

const utc = new Intl.DateTimeFormat("en", {
  dateStyle: "medium",
  timeStyle: "short",
  timeZone: "UTC",
});
const time = (stamp) => `${utc.format(new Date(stamp))} UTC`;

function Issue({ issue }) {
  return (
    <article
      id={`issue-${issue.publicId}`}
      className="scroll-mt-24 rounded-md border p-5 space-y-3"
    >
      <div className="flex flex-wrap gap-2">
        <Badge>{states[issue.status]}</Badge>
        {issue.kind === "known_issue" && <Badge variant="outline">Known issue</Badge>}
      </div>
      <h3 className="text-xl font-semibold break-words">{issue.title}</h3>
      <p className="whitespace-pre-wrap break-words">{issue.impactSummary}</p>
      <ul
        className="flex flex-wrap gap-2 text-sm text-muted-foreground"
        aria-label="Affected components"
      >
        {issue.scope.map((scope) => (
          <li key={`${scope.component}-${scope.region}`} className="rounded border px-2 py-1">
            {components[scope.component]} · {regions[scope.region]} · {impacts[scope.impact]}
          </li>
        ))}
      </ul>
      {(issue.affectedFrom || issue.affectedTo) && (
        <p className="text-sm text-muted-foreground">
          Affected window · {issue.affectedFrom ? time(issue.affectedFrom) : "Start unknown"} to{" "}
          {issue.affectedTo
            ? time(issue.affectedTo)
            : issue.status === "resolved"
              ? "End unknown"
              : "ongoing"}
        </p>
      )}
      {issue.nextUpdateAt && issue.status !== "resolved" && (
        <p className="text-sm text-muted-foreground">Next update · {time(issue.nextUpdateAt)}</p>
      )}
      {issue.workaround && <p className="whitespace-pre-wrap break-words">{issue.workaround}</p>}
      <ol aria-label="Incident updates" className="space-y-3 border-l pl-3">
        {[...issue.updates].reverse().map((entry, index) => (
          <li key={`${entry.publishedAt}-${index}`}>
            <p className="text-sm text-muted-foreground">
              <time dateTime={entry.publishedAt}>{time(entry.publishedAt)}</time> ·{" "}
              {states[entry.status]}
            </p>
            <p className="whitespace-pre-wrap break-words">{entry.message}</p>
          </li>
        ))}
      </ol>
    </article>
  );
}

export default function PublicIncidents() {
  const [feed, setFeed] = useState(null);
  const [condition, setCondition] = useState("loading");
  const followedAnchor = useRef(false);

  useEffect(() => {
    const gateway = new URL(config.gatewayUrl || "/graphql", window.location.origin);
    const endpoint = new URL("/v1/status/incidents", gateway);
    let stopped = false;
    let active;
    const refresh = async () => {
      if (active) return;
      const request = new AbortController();
      active = request;
      const timeout = setTimeout(() => request.abort(), 8_000);
      try {
        const response = await fetch(endpoint, { credentials: "omit", signal: request.signal });
        if (!response.ok) throw new Error("Status feed unavailable");
        const result = await response.json();
        const checkedAt = Date.parse(result.checkedAt);
        if (
          !Number.isFinite(checkedAt) ||
          !Array.isArray(result.open) ||
          !Array.isArray(result.recent)
        ) {
          throw new Error("Invalid status feed");
        }
        if (!stopped) {
          setFeed(result);
          setCondition(Date.now() - checkedAt > pollInterval + 15_000 ? "stale" : "fresh");
        }
      } catch {
        if (!stopped) setCondition("stale");
      } finally {
        clearTimeout(timeout);
        active = undefined;
      }
    };
    void refresh();
    const interval = setInterval(refresh, pollInterval);
    return () => {
      stopped = true;
      active?.abort();
      clearInterval(interval);
    };
  }, []);

  useEffect(() => {
    if (!feed || followedAnchor.current || !window.location.hash.startsWith("#issue-")) return;
    const issue = document.getElementById(window.location.hash.slice(1));
    if (issue) {
      followedAnchor.current = true;
      issue.scrollIntoView();
    }
  }, [feed]);

  return (
    <Section className="bg-brand-surface-muted">
      <SectionContainer className="max-w-4xl space-y-6">
        <div className="flex flex-wrap items-baseline justify-between gap-3">
          <h2 className="text-2xl font-semibold">Incidents and known issues</h2>
          <a className="text-sm underline" href={config.discordUrl}>
            Status updates on Discord
          </a>
        </div>
        {condition === "loading" && <p role="status">Loading incident updates…</p>}
        {condition === "stale" && (
          <p role="status" className="text-sm text-muted-foreground">
            {feed
              ? `Showing incident updates last checked ${time(feed.checkedAt)}.`
              : "Incident updates unavailable."}
          </p>
        )}
        {condition === "fresh" && feed.open.length === 0 && (
          <p>No active incidents or known issues.</p>
        )}
        {feed?.open.map((issue) => (
          <Issue key={issue.publicId} issue={issue} />
        ))}
        {feed?.recent.length > 0 && (
          <section aria-label="Recent resolutions" className="space-y-4">
            <h3 className="text-lg font-semibold">Recent resolutions</h3>
            {feed.recent.map((issue) => (
              <Issue key={issue.publicId} issue={issue} />
            ))}
          </section>
        )}
      </SectionContainer>
    </Section>
  );
}
