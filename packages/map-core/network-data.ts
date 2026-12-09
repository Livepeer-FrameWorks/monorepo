import type { NetworkSource } from "./network-source";
import type { WorkHistory } from "./network-work";

export type Location = {
  known: boolean;
  latitude: number;
  longitude: number;
  source: string;
  country?: string;
  city?: string;
};
// Economics are BondingManager/RoundsManager facts read at `block`; absent
// means unknown. Percentages are parts per million; stake is LPT base units.
export type Economics = {
  totalStake: string;
  rewardCutPpm: number;
  feeSharePpm: number;
  lastRewardRound: number;
  currentRound: number;
  block: number;
};
export type Resource = {
  id: string;
  uri: string;
  active: boolean;
  catalogSource?: string;
  economics?: Economics;
};
export type Endpoint = {
  id: string;
  resource: Resource;
  ip: string;
  authority?: string;
  status: string;
  location: Location;
  lastSuccess: string;
  lastCheck: string;
  cadenceSeconds: number;
  capabilities?: string[];
  hardware?: string;
  price?: {
    numerator: string;
    denominator: string;
    currency: string;
    unit: string;
    observedAt: string;
  };
};
export type Cohort = {
  bucket: string;
  kind: string;
  resourceId: string;
  ip: string;
  region: string;
  profileKey: string;
  samples: number;
  qualifiedSamples: number;
  successes: number;
  failures: number;
  p50Ms: number;
  p95Ms: number;
  p99Ms: number;
  durationSamples: number;
  p95DurationRatio: number;
  retries: number;
  fallbacks: number;
  deadlineMisses: number;
  allProfiles?: boolean;
};
export type Observation = {
  profileKey?: string;
  timestamp: string;
  kind: string;
  region: string;
  resourceId: string;
  uri?: string;
  ip: string;
  failureKind?: string;
  disposition?: string;
  success: boolean;
  qualifying: boolean;
  cadenceSeconds: number;
  price?: Endpoint["price"];
};
// Response is the livepeerNetwork result with null members dropped; details are the diagnostics correlation records
// in observation order.
export type Response = {
  historyStatus?: "AVAILABLE" | "UNAVAILABLE";
  inventory: {
    generatedAt: string;
    endpoints: Endpoint[];
    resources: Resource[];
    observers?: Array<{
      id: string;
      kind: string;
      region: string;
      location: Location;
      lastSeen: string;
      collectionStatus?: "reporting" | "offline" | "unverified" | "delayed" | "idle";
    }>;
  };
  history: {
    work?: WorkHistory;
    generatedAt: string;
    start: string;
    end: string;
    intervalSeconds: number;
    cohorts: Cohort[];
    summaries: Cohort[];
    resourceSummaries?: Cohort[];
    truncated: boolean;
    rolledUp: boolean;
    details?: Array<Record<string, unknown>>;
    observations: Observation[];
  };
};
export type Options = {
  // source reads livepeerNetwork (and livepeerNetworkDiagnostics) through the app's generated client.
  source: NetworkSource;
  // diagnostics reads livepeerNetworkDiagnostics, the platform operator's view with each observation's
  // correlation record, instead of the public livepeerNetwork.
  diagnostics?: boolean;
  // livepeerExplorerURL links each orchestrator to its Livepeer Explorer page.
  livepeerExplorerURL?: string;
};
export type InfrastructureNode = {
  nodeId: string;
  name: string;
  latitude: number | null;
  longitude: number | null;
  status: string;
};
export type GatewayCluster = {
  clusterId: string;
  name: string;
  region: string;
  latitude: number;
  longitude: number;
  services: string[];
};
