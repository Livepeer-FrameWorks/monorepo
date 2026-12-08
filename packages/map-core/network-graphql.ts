// The explorer sends the shared operation documents under pkg/graphql/operations, so the Go shape test, the SDKs and
// the explorer read the same selection.
import summaryQuery from "../../pkg/graphql/operations/queries/GetNetworkSummary.gql?raw";
import livepeerQuery from "../../pkg/graphql/operations/queries/GetLivepeerNetwork.gql?raw";
import diagnosticsQuery from "../../pkg/graphql/operations/queries/GetLivepeerNetworkDiagnostics.gql?raw";
import networkFields from "../../pkg/graphql/operations/fragments/LivepeerNetworkFields.gql?raw";
import resourceFields from "../../pkg/graphql/operations/fragments/LivepeerResourceFields.gql?raw";
import locationFields from "../../pkg/graphql/operations/fragments/LivepeerLocationFields.gql?raw";
import priceFields from "../../pkg/graphql/operations/fragments/LivepeerPriceQuoteFields.gql?raw";
import amountFields from "../../pkg/graphql/operations/fragments/LivepeerAmountFields.gql?raw";
import cohortFields from "../../pkg/graphql/operations/fragments/LivepeerCohortFields.gql?raw";

const livepeerFragments = [
  networkFields,
  resourceFields,
  locationFields,
  priceFields,
  amountFields,
  cohortFields,
].join("\n");

export const NETWORK_SUMMARY_QUERY = summaryQuery;
export const LIVEPEER_NETWORK_QUERY = `${livepeerQuery}\n${livepeerFragments}`;
export const LIVEPEER_DIAGNOSTICS_QUERY = `${diagnosticsQuery}\n${livepeerFragments}`;

export type GraphQLError = { message?: string; extensions?: { code?: unknown } };
export type GraphQLResult = { data?: Record<string, unknown> | null; errors?: GraphQLError[] };

// GraphQLRequestError is a response without the requested field. status is the HTTP status, code the first error's
// extensions.code.
export class GraphQLRequestError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string
  ) {
    super(message);
  }
}

export async function graphqlRequest(
  url: string,
  request: { query: string; operationName: string; variables?: Record<string, unknown> },
  options: { headers?: Record<string, string>; signal?: AbortSignal }
): Promise<GraphQLResult> {
  const response = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...options.headers },
    body: JSON.stringify(request),
    signal: options.signal,
  });
  const body = (await response.json().catch(() => undefined)) as GraphQLResult | undefined;
  if (!response.ok && !body?.errors?.length)
    throw new GraphQLRequestError(`HTTP ${response.status}`, response.status, "");
  return body ?? {};
}

// graphqlField returns the root field of a result, or throws the first error when the field is missing.
export function graphqlField(result: GraphQLResult, field: string, status = 200): unknown {
  const value = result.data?.[field];
  if (value !== undefined && value !== null) return value;
  const first = result.errors?.[0];
  const code = typeof first?.extensions?.code === "string" ? first.extensions.code : "";
  throw new GraphQLRequestError(first?.message || "Empty response", status, code);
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
