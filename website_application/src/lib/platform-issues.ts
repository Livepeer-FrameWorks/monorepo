import { refreshAuthSession } from "$lib/auth/refresh";
import { getGraphqlHttpUrl } from "$lib/config";

export const issueKinds = { incident: "Incident", known_issue: "Known issue" };
export const issueStates = {
  investigating: "Investigating",
  identified: "Identified",
  monitoring: "Monitoring",
  resolved: "Resolved",
};
export const issueComponents = {
  ingest: "Live ingest",
  playback: "Playback and delivery",
  dvr: "DVR and recordings",
  vod: "VOD",
  api: "API and dashboard",
  analytics: "Analytics",
};
export const issueRegions = {
  global: "Global",
  unknown: "Scope under investigation",
  us: "US",
  europe: "Europe",
  asia_pacific: "Asia Pacific",
};
export const issueImpacts = { advisory: "Advisory", degraded: "Degraded", outage: "Outage" };

export type IssueScope = {
  component: keyof typeof issueComponents;
  region: keyof typeof issueRegions;
  impact: keyof typeof issueImpacts;
};

export type IssueContent = {
  kind: keyof typeof issueKinds;
  status: keyof typeof issueStates;
  title: string;
  impactSummary: string;
  message: string;
  workaround: string;
  scope: IssueScope[];
  affectedFrom?: string;
  affectedTo?: string;
  nextUpdateAt?: string;
};

export type PlatformIssue = {
  id: string;
  publicId: string;
  version: number;
  draft: IssueContent;
  linkedIncidentIds: string[];
  ownerId: string;
  internalReference: string;
  publishedRevision: number;
  publishedStatus: keyof typeof issueStates | "";
  withdrawn: boolean;
  deliveries: { revision: number; state: string; lastError: string }[];
};

export type IssuePage = { issues: PlatformIssue[]; nextBeforeId: string };

export async function platformIssueRequest<T>(params?: {
  before?: string;
  body?: object;
  action?: boolean;
}): Promise<T> {
  const gateway = new URL(getGraphqlHttpUrl() || "/graphql", window.location.origin);
  const url = new URL("/v1/admin/platform-issues" + (params?.action ? "/actions" : ""), gateway);
  if (params?.before) url.searchParams.set("before", params.before);
  const init: RequestInit = {
    credentials: "include",
    headers: params?.body ? { "Content-Type": "application/json" } : undefined,
    method: params?.body ? "POST" : "GET",
    body: params?.body ? JSON.stringify(params.body) : undefined,
  };
  let response = await fetch(url, init);
  if (response.status === 401 && (await refreshAuthSession()) === "ok") {
    response = await fetch(url, init);
  }
  if (!response.ok) {
    const payload = (await response.json().catch(() => undefined)) as
      | { error?: string }
      | undefined;
    throw new Error(payload?.error || "Platform issues are unavailable.");
  }
  return (await response.json()) as T;
}
