/**
 * GatewayClient.ts
 *
 * Framework-agnostic client for resolving viewer endpoints from the Gateway GraphQL API.
 * Extracted from useViewerEndpoints.ts for use in headless core.
 */

import {
  ResolveViewerEndpointDocument,
  type ResolveViewerEndpointQuery,
  type ResolveViewerEndpointQueryVariables,
  ServerTooOldError,
} from "@livepeer-frameworks/api";
import {
  checkGatewayFor,
  isSchemaMismatchCode,
  recheckGatewayFor,
} from "@livepeer-frameworks/api/gateway-probe";
import { TypedEventEmitter } from "./EventEmitter";
import type { ContentEndpoints, ContentType, PlaybackAuth, EndpointInfo } from "../types";
import {
  requireViewerProtocol,
  VIEWER_PROTOCOL_SELECTION_FEATURE,
  viewerProtocols,
  type ViewerProtocol,
} from "./ViewerProtocol";

// ============================================================================
// Types
// ============================================================================

export type GatewayStatus = "idle" | "loading" | "ready" | "error";

export interface GatewayClientConfig {
  /** Gateway GraphQL endpoint URL. Defaults to the official FrameWorks Gateway. */
  gatewayUrl?: string;
  /** Content identifier (stream name) */
  contentId: string;
  /** Optional content type (no longer required for resolution) */
  contentType?: ContentType;
  /** Optional auth token for private streams */
  authToken?: string;
  /** Viewer playback auth token forwarded to resolve-time access control. */
  playbackAuth?: PlaybackAuth;
  /**
   * Required playback format. Gateways that list the viewer-protocol-selection
   * feature receive it as the resolve argument; others are asked without it.
   * Either way the returned endpoint must match it, and a schema error is
   * never retried without it.
   */
  protocol?: ViewerProtocol;
  /** Maximum retry attempts (default: 3) */
  maxRetries?: number;
  /** Initial retry delay in ms (default: 500) */
  initialDelayMs?: number;
  /**
   * How long to keep resolving a stream the gateway reports as starting
   * (default: 30000). Past it the resolve fails like any other.
   */
  startingWindowMs?: number;
}

export interface GatewayClientEvents {
  /** Emitted when status changes */
  statusChange: { status: GatewayStatus; error?: string };
  /** Emitted when endpoints are successfully resolved */
  endpointsResolved: { endpoints: ContentEndpoints };
  /** Emitted before each re-resolve of a stream the gateway reports as starting */
  streamStarting: { retryAfterMs: number };
}

/** The gateway reported the stream as starting for longer than the starting window. */
export class StreamStartingError extends Error {
  readonly code = "STREAM_STARTING";
}

// ============================================================================
// Constants
// ============================================================================

const DEFAULT_MAX_RETRIES = 3;
const DEFAULT_INITIAL_DELAY_MS = 500;
export const DEFAULT_GATEWAY_URL = "https://bridge.frameworks.network/graphql";
// The operations the player sends to a gateway; a gateway is supported when
// it serves all of them, whatever the SDK line's minimum server.
const GATEWAY_OPERATIONS = ["ServerInfo", "ResolveViewerEndpoint"] as const;
// F2: Cache TTL for resolved endpoints
const DEFAULT_CACHE_TTL_MS = 10000;
// F3: Circuit breaker constants
const CIRCUIT_BREAKER_THRESHOLD = 5; // Open after 5 consecutive failures
const CIRCUIT_BREAKER_TIMEOUT_MS = 30000; // Half-open after 30 seconds
const RETRYABLE_HTTP_STATUSES = new Set([408, 429, 500, 502, 503, 504]);
const DEFAULT_STARTING_WINDOW_MS = 30000;
const DEFAULT_STARTING_RETRY_MS = 1000;
// A server-advised delay is clamped so a bad hint neither hot-loops nor stalls.
const MIN_ADVISED_RETRY_MS = 250;
const MAX_ADVISED_RETRY_MS = 5000;

type CircuitBreakerState = "closed" | "open" | "half-open";
type GraphQLErrorPayload = {
  message?: string;
  extensions?: {
    code?: string;
    reason?: string;
    retry_after_ms?: number;
  };
};

// A stream of an unverified account plays only as its owner's preview; the
// gateway refuses every other viewer with STREAM_NOT_PUBLIC.
const STREAM_NOT_PUBLIC_MESSAGE = "This stream isn't public yet";

function isStreamNotPublic(error: GraphQLErrorPayload): boolean {
  return (
    error.extensions?.code?.toUpperCase() === "STREAM_NOT_PUBLIC" ||
    error.extensions?.reason === "tenant_unverified"
  );
}

type ResolvedViewerEndpoint = NonNullable<
  NonNullable<ResolveViewerEndpointQuery["resolveViewerEndpoint"]>["primary"]
>;

// ============================================================================
// Helper Functions
// ============================================================================

function getRetryDelay(initialDelay: number, attempt: number): number {
  return initialDelay * Math.pow(2, attempt);
}

function clampAdvisedDelay(ms: number): number {
  return Math.min(MAX_ADVISED_RETRY_MS, Math.max(MIN_ADVISED_RETRY_MS, ms));
}

// The Retry-After header carries seconds or an HTTP date.
function retryAfterHeaderMs(response: Response): number | undefined {
  const value = response.headers?.get?.("Retry-After")?.trim();
  if (!value) return undefined;
  if (/^\d+$/.test(value)) return clampAdvisedDelay(Number(value) * 1000);
  const date = Date.parse(value);
  return Number.isNaN(date) ? undefined : clampAdvisedDelay(date - Date.now());
}

function retryAfterExtensionMs(error: GraphQLErrorPayload): number | undefined {
  const advised = error.extensions?.retry_after_ms;
  return typeof advised === "number" && Number.isFinite(advised)
    ? clampAdvisedDelay(advised)
    : undefined;
}

function sleep(delay: number, signal?: AbortSignal | null): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    if (signal?.aborted) {
      reject(new Error("Request aborted"));
      return;
    }
    const cleanup = () => signal?.removeEventListener("abort", abort);
    const timer = setTimeout(() => {
      cleanup();
      resolve();
    }, delay);
    const abort = () => {
      clearTimeout(timer);
      cleanup();
      reject(new Error("Request aborted"));
    };
    signal?.addEventListener("abort", abort, { once: true });
  });
}

async function waitBeforeRetry(
  logPrefix: string,
  attempt: number,
  maxRetries: number,
  initialDelay: number,
  signal?: AbortSignal | null,
  advisedDelay?: number
): Promise<void> {
  const delay = advisedDelay ?? getRetryDelay(initialDelay, attempt);
  console.warn(`[${logPrefix}] Retry ${attempt + 1}/${maxRetries - 1} after ${delay}ms`);
  await sleep(delay, signal);
}

/** The gateway rejected the resolve as invalid against its schema. */
class GatewaySchemaMismatch extends Error {}

// A gateway rejects an operation its schema does not accept with HTTP 422 or
// 400 and a validation error code.
async function schemaMismatchError(response: Response): Promise<GatewaySchemaMismatch | null> {
  if (response.status !== 400 && response.status !== 422) return null;
  let payload: unknown;
  try {
    payload = await response.json();
  } catch {
    return null;
  }
  const error = getFirstGraphQLError(payload);
  return error && isSchemaMismatchCode(error.extensions?.code)
    ? new GatewaySchemaMismatch(error.message || "GraphQL validation error")
    : null;
}

function getFirstGraphQLError(payload: unknown): GraphQLErrorPayload | null {
  const errors = (payload as { errors?: GraphQLErrorPayload[] })?.errors;
  return Array.isArray(errors) && errors.length > 0 ? errors[0] : null;
}

// The gateway's endpoint passes through as returned, nulls included; outputs
// is the JSON scalar, sent as an object or as encoded JSON.
function decodeEndpointOutputs(resolved: ResolvedViewerEndpoint): EndpointInfo {
  const endpoint = resolved as unknown as EndpointInfo;
  if (typeof endpoint.outputs !== "string") return endpoint;
  let outputs: unknown;
  try {
    outputs = JSON.parse(endpoint.outputs);
  } catch {
    throw new Error("Gateway returned invalid playback outputs JSON");
  }
  if (!outputs || typeof outputs !== "object" || Array.isArray(outputs)) {
    throw new Error("Gateway returned invalid playback outputs object");
  }
  return { ...endpoint, outputs: outputs as EndpointInfo["outputs"] };
}

function isRetryableGraphQLError(error: GraphQLErrorPayload): boolean {
  const code = error.extensions?.code?.toUpperCase();
  const message = (error.message || "").toLowerCase();

  return (
    code === "UNAVAILABLE" ||
    code === "SERVICE_UNAVAILABLE" ||
    message.includes("temporarily unavailable")
  );
}

interface ResolveRetryPolicy {
  maxRetries: number;
  initialDelay: number;
  startingWindowMs: number;
  onStarting: (retryAfterMs: number) => void;
}

// Transient failures get maxRetries attempts. A stream reported as starting
// is re-resolved at the advised cadence until the starting window closes,
// without spending those attempts.
async function fetchResolvePayloadWithRetry(
  url: string,
  options: RequestInit,
  policy: ResolveRetryPolicy
): Promise<unknown> {
  const { maxRetries, initialDelay, startingWindowMs, onStarting } = policy;
  let lastError: Error | null = null;
  let startingDeadline: number | null = null;

  for (let attempt = 0; attempt < maxRetries; attempt++) {
    let response: Response | null = null;

    try {
      response = await fetch(url, options);
    } catch (e) {
      lastError = e instanceof Error ? e : new Error("Fetch failed");

      // Don't retry on abort
      if (options.signal?.aborted) {
        throw lastError;
      }

      if (attempt < maxRetries - 1) {
        await waitBeforeRetry("GatewayClient", attempt, maxRetries, initialDelay, options.signal);
        continue;
      }
    }

    if (!response) {
      throw lastError ?? new Error("Gateway unreachable after retries");
    }

    if (!response.ok) {
      const rejected = await schemaMismatchError(response);
      if (rejected) throw rejected;
      lastError = new Error(`Gateway GQL error ${response.status}`);

      if (RETRYABLE_HTTP_STATUSES.has(response.status) && attempt < maxRetries - 1) {
        await waitBeforeRetry(
          "GatewayClient",
          attempt,
          maxRetries,
          initialDelay,
          options.signal,
          retryAfterHeaderMs(response)
        );
        continue;
      }

      throw lastError;
    }

    const payload = await response.json();
    const gqlError = getFirstGraphQLError(payload);

    if (gqlError) {
      if (isSchemaMismatchCode(gqlError.extensions?.code)) {
        throw new GatewaySchemaMismatch(gqlError.message || "GraphQL validation error");
      }

      if (gqlError.extensions?.code?.toUpperCase() === "STREAM_STARTING") {
        const delay = retryAfterExtensionMs(gqlError) ?? DEFAULT_STARTING_RETRY_MS;
        startingDeadline ??= Date.now() + startingWindowMs;
        if (Date.now() + delay > startingDeadline) {
          throw new StreamStartingError("Stream is starting but did not become playable in time");
        }
        onStarting(delay);
        await sleep(delay, options.signal);
        attempt--;
        continue;
      }

      if (isStreamNotPublic(gqlError)) {
        throw new Error(STREAM_NOT_PUBLIC_MESSAGE);
      }

      lastError = new Error(gqlError.message || "GraphQL error");

      if (isRetryableGraphQLError(gqlError) && attempt < maxRetries - 1) {
        await waitBeforeRetry(
          "GatewayClient",
          attempt,
          maxRetries,
          initialDelay,
          options.signal,
          retryAfterExtensionMs(gqlError) ?? retryAfterHeaderMs(response)
        );
        continue;
      }

      throw lastError;
    }

    return payload;
  }

  throw lastError ?? new Error("Gateway unreachable after retries");
}

// ============================================================================
// GatewayClient Class
// ============================================================================

/**
 * Client for resolving viewer endpoints from the Gateway GraphQL API.
 *
 * @example
 * ```typescript
 * const client = new GatewayClient({
 *   contentId: 'pk_...', // playbackId (view key)
 * });
 *
 * client.on('statusChange', ({ status }) => console.log('Status:', status));
 * client.on('endpointsResolved', ({ endpoints }) => console.log('Endpoints:', endpoints));
 *
 * const endpoints = await client.resolve();
 * ```
 */
export class GatewayClient extends TypedEventEmitter<GatewayClientEvents> {
  private config: GatewayClientConfig;
  private status: GatewayStatus = "idle";
  private endpoints: ContentEndpoints | null = null;
  private error: string | null = null;
  private abortController: AbortController | null = null;
  private generation = 0;
  private destroyed = false;

  // F2: Request deduplication - in-flight request tracking
  private inFlightRequest: Promise<ContentEndpoints> | null = null;
  // F2: Cache with TTL for resolved endpoints
  private cacheTimestamp = 0;
  private cacheTtlMs: number;

  // F3: Circuit breaker state
  private circuitState: CircuitBreakerState = "closed";
  private consecutiveFailures = 0;
  private circuitOpenedAt = 0;

  constructor(config: GatewayClientConfig) {
    super();
    this.config = config;
    this.cacheTtlMs = DEFAULT_CACHE_TTL_MS;
  }

  /**
   * Resolve endpoints from the gateway.
   * F2: Returns cached result if still valid, deduplicates concurrent requests.
   * F3: Respects circuit breaker state.
   * @param forceRefresh - If true, bypasses cache and fetches fresh data
   * @returns Promise resolving to ContentEndpoints
   * @throws Error if resolution fails after retries or circuit is open
   */
  async resolve(forceRefresh = false): Promise<ContentEndpoints> {
    if (this.destroyed) throw new Error("Gateway client is destroyed");
    // F2: Return cached result if still valid
    if (!forceRefresh && this.endpoints && this.isCacheValid()) {
      return this.endpoints;
    }

    // F3: Check circuit breaker
    if (!this.canAttemptRequest()) {
      throw new Error("Circuit breaker is open - too many recent failures");
    }

    // F2: Return in-flight request if one exists (deduplication)
    if (this.inFlightRequest) {
      return this.inFlightRequest;
    }

    // Create a new request and track it
    const request = this.doResolve();
    this.inFlightRequest = request;
    const generation = this.generation;

    try {
      const result = await request;
      // F3: Success - close circuit
      if (generation === this.generation) this.onSuccess();
      return result;
    } catch (e) {
      // F3: Failure - record for circuit breaker
      if (generation === this.generation) this.onFailure();
      throw e;
    } finally {
      if (this.inFlightRequest === request) this.inFlightRequest = null;
    }
  }

  /**
   * F2: Check if cache is still valid
   */
  private isCacheValid(): boolean {
    return Date.now() - this.cacheTimestamp < this.cacheTtlMs;
  }

  /**
   * F2: Set cache TTL (for testing or custom requirements)
   */
  setCacheTtl(ttlMs: number): void {
    this.cacheTtlMs = ttlMs;
  }

  /**
   * F2: Invalidate the cache manually
   */
  invalidateCache(): void {
    this.cacheTimestamp = 0;
  }

  // ==========================================================================
  // F3: Circuit Breaker Methods
  // ==========================================================================

  /**
   * F3: Check if a request can be attempted based on circuit state
   */
  private canAttemptRequest(): boolean {
    switch (this.circuitState) {
      case "closed":
        return true;

      case "open":
        // Check if enough time has passed to try half-open
        if (Date.now() - this.circuitOpenedAt >= CIRCUIT_BREAKER_TIMEOUT_MS) {
          this.circuitState = "half-open";
          return true;
        }
        return false;

      case "half-open":
        // Allow one request to test the circuit
        return true;
    }
  }

  /**
   * F3: Record a successful request
   */
  private onSuccess(): void {
    this.consecutiveFailures = 0;
    this.circuitState = "closed";
  }

  /**
   * F3: Record a failed request
   */
  private onFailure(): void {
    this.consecutiveFailures++;

    if (this.circuitState === "half-open") {
      // Failed during half-open - re-open the circuit
      this.circuitState = "open";
      this.circuitOpenedAt = Date.now();
    } else if (this.consecutiveFailures >= CIRCUIT_BREAKER_THRESHOLD) {
      // Threshold reached - open the circuit
      this.circuitState = "open";
      this.circuitOpenedAt = Date.now();
      console.warn(
        `[GatewayClient] Circuit breaker opened after ${this.consecutiveFailures} consecutive failures`
      );
    }
  }

  /**
   * F3: Get current circuit breaker state (for monitoring/debugging)
   */
  getCircuitState(): { state: CircuitBreakerState; failures: number; openedAt: number | null } {
    return {
      state: this.circuitState,
      failures: this.consecutiveFailures,
      openedAt: this.circuitState === "open" ? this.circuitOpenedAt : null,
    };
  }

  /**
   * F3: Manually reset the circuit breaker
   */
  resetCircuitBreaker(): void {
    this.circuitState = "closed";
    this.consecutiveFailures = 0;
    this.circuitOpenedAt = 0;
  }

  /**
   * Internal method to perform the actual resolution.
   * @returns Promise resolving to ContentEndpoints
   */
  private async doResolve(): Promise<ContentEndpoints> {
    // Abort any in-flight fetch (different from inFlightRequest promise tracking)
    this.abort();

    const {
      gatewayUrl: configuredGatewayUrl,
      contentId,
      authToken,
      playbackAuth,
      protocol,
      maxRetries = DEFAULT_MAX_RETRIES,
      initialDelayMs = DEFAULT_INITIAL_DELAY_MS,
      startingWindowMs = DEFAULT_STARTING_WINDOW_MS,
    } = this.config;

    const gatewayUrl = configuredGatewayUrl?.trim() || DEFAULT_GATEWAY_URL;

    // Validate required params
    if (!contentId) {
      const error = "Missing required parameter: contentId";
      this.setStatus("error", error);
      throw new Error(error);
    }
    if (
      protocol !== undefined &&
      !Object.prototype.hasOwnProperty.call(viewerProtocols, protocol)
    ) {
      throw new Error("Unsupported viewer protocol");
    }

    this.setStatus("loading");

    const ac = new AbortController();
    this.abortController = ac;

    try {
      const graphqlEndpoint = gatewayUrl.replace(/\/$/, "");

      // One cached serverInfo probe per gateway both refuses a gateway older
      // than the operations this player sends and says whether it ships
      // viewer-protocol-selection.
      // Without a required format the resolve runs alongside the probe and
      // its answer is held until the probe settles.
      const gateway = checkGatewayFor(graphqlEndpoint, GATEWAY_OPERATIONS);
      gateway.catch(() => undefined);
      let sendProtocol = false;
      if (protocol !== undefined) {
        const status = await gateway;
        if (ac.signal.aborted) throw new Error("Request aborted");
        // A gateway that does not list the feature is asked without the
        // argument; requireViewerProtocol below applies the requirement.
        sendProtocol = status?.features.includes(VIEWER_PROTOCOL_SELECTION_FEATURE) ?? false;
      }

      const variables: ResolveViewerEndpointQueryVariables = sendProtocol
        ? { contentId, protocol }
        : { contentId };
      const payload = await fetchResolvePayloadWithRetry(
        graphqlEndpoint,
        {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            ...(authToken ? { Authorization: `Bearer ${authToken}` } : {}),
            ...(playbackAuth?.token ? { "X-Frameworks-Playback-JWT": playbackAuth.token } : {}),
          },
          body: JSON.stringify({
            query: String(ResolveViewerEndpointDocument),
            operationName: "ResolveViewerEndpoint",
            variables,
          }),
          signal: ac.signal,
        },
        {
          maxRetries,
          initialDelay: initialDelayMs,
          startingWindowMs,
          onStarting: (retryAfterMs) => {
            if (!ac.signal.aborted) this.emit("streamStarting", { retryAfterMs });
          },
        }
      );
      if (ac.signal.aborted) throw new Error("Request aborted");
      await gateway;
      if (ac.signal.aborted) throw new Error("Request aborted");

      const resp = (payload as { data?: Partial<ResolveViewerEndpointQuery> | null }).data
        ?.resolveViewerEndpoint;
      const primary = resp?.primary;
      const fallbacks = Array.isArray(resp?.fallbacks) ? resp.fallbacks : [];

      if (!primary) {
        throw new Error("No endpoints available");
      }

      let endpoints: ContentEndpoints = {
        primary: decodeEndpointOutputs(primary),
        fallbacks: fallbacks.map(decodeEndpointOutputs),
        // Metadata passes through as returned; ContentMetadata narrows its
        // string fields to the values the gateway sends.
        metadata: (resp?.metadata ?? undefined) as ContentEndpoints["metadata"],
      };
      if (protocol) endpoints = requireViewerProtocol(endpoints, protocol);

      this.endpoints = endpoints;
      // F2: Update cache timestamp
      this.cacheTimestamp = Date.now();
      this.setStatus("ready");
      this.emit("endpointsResolved", { endpoints });

      return endpoints;
    } catch (caught) {
      // Ignore abort errors
      if (ac.signal.aborted) {
        throw new Error("Request aborted");
      }

      let e = caught;
      // The gateway may have changed since the cached probe; a fresh answer
      // that refuses it explains the failed resolve better than the schema
      // error does.
      if (e instanceof GatewaySchemaMismatch) {
        try {
          await recheckGatewayFor(gatewayUrl.replace(/\/$/, ""), GATEWAY_OPERATIONS);
        } catch (verdict) {
          e = verdict;
        }
      }

      const message = e instanceof Error ? e.message : "Unknown gateway error";
      console.error("[GatewayClient] Gateway resolution failed:", message);
      this.setStatus("error", message);
      // ServerTooOldError and StreamStartingError keep their types so callers
      // can tell an unsupported gateway or a stream that never started from a
      // failed resolve.
      if (e instanceof ServerTooOldError || e instanceof StreamStartingError) throw e;
      throw new Error(message);
    }
  }

  /**
   * Abort any in-flight request.
   */
  abort(): void {
    this.generation++;
    if (this.abortController) {
      this.abortController.abort();
      this.abortController = null;
    }
  }

  /**
   * Get current status.
   */
  getStatus(): GatewayStatus {
    return this.status;
  }

  /**
   * Get resolved endpoints (null if not yet resolved).
   */
  getEndpoints(): ContentEndpoints | null {
    return this.endpoints;
  }

  /**
   * Get error message (null if no error).
   */
  getError(): string | null {
    return this.error;
  }

  /**
   * Update configuration and reset state.
   * F2: Also clears cache and in-flight request
   * F3: Resets circuit breaker (new config = fresh start)
   */
  updateConfig(config: Partial<GatewayClientConfig>): void {
    this.abort();
    this.config = { ...this.config, ...config };
    this.endpoints = null;
    this.error = null;
    // F2: Clear cache and in-flight tracking
    this.cacheTimestamp = 0;
    this.inFlightRequest = null;
    // F3: Reset circuit breaker for new config
    this.resetCircuitBreaker();
    this.setStatus("idle");
  }

  /**
   * Clean up resources.
   */
  destroy(): void {
    this.destroyed = true;
    this.abort();
    this.removeAllListeners();
  }

  private setStatus(status: GatewayStatus, error?: string): void {
    this.status = status;
    this.error = error ?? null;
    this.emit("statusChange", { status, error });
  }
}

export default GatewayClient;
