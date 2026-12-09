// NetworkSource is how the explorer reads Bridge. Each app implements it with the GraphQL client `make graphql-all`
// generates for it (the webapp's Houdini stores, the marketing site's @livepeer-frameworks/api operations), so the
// explorer renders the operations in pkg/graphql/operations without sending documents of its own. Every method
// resolves to the root field of its operation's result and rejects with the request's error; an error that carries
// GraphQL's extensions.code exposes it as code.
export type NetworkSource = {
  // networkStatus is GetNetworkStatus's networkStatus.
  networkStatus(signal: AbortSignal): Promise<unknown>;
  // orchestratorVantages is GetOrchestratorVantages's orchestratorVantages.
  orchestratorVantages(signal: AbortSignal): Promise<unknown>;
  // networkSummary is GetNetworkSummary's networkSummary for the window.
  networkSummary(window: string, signal: AbortSignal): Promise<unknown>;
  // livepeerNetwork is GetLivepeerNetwork's livepeerNetwork or, with diagnostics, the platform operator's
  // GetLivepeerNetworkDiagnostics's livepeerNetworkDiagnostics.
  livepeerNetwork(
    variables: LivepeerNetworkVariables,
    diagnostics: boolean,
    signal?: AbortSignal
  ): Promise<unknown>;
};

export type LivepeerNetworkVariables = {
  region?: string;
  start?: string;
  end?: string;
  includeInactive?: boolean;
  interval?: "FIVE_MINUTES" | "ONE_HOUR";
  resource?: string;
  ip?: string;
};

// errorCode is the extensions.code a source's error carries, or "".
export function errorCode(error: unknown): string {
  const code = (error as { code?: unknown } | null)?.code;
  return typeof code === "string" ? code : "";
}

// withoutNulls drops null members, so readers treat a field GraphQL reports as unavailable the same as one it left
// out.
export function withoutNulls<T>(input: T): T {
  if (Array.isArray(input)) return input.map(withoutNulls) as T;
  if (input && typeof input === "object") {
    const out: Record<string, unknown> = {};
    for (const [key, child] of Object.entries(input))
      if (child !== null) out[key] = withoutNulls(child);
    return out as T;
  }
  return input;
}
