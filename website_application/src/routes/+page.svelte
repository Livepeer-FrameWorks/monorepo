<script lang="ts">
  import { onMount, onDestroy } from "svelte";
  import { get } from "svelte/store";
  import { resolve } from "$app/paths";
  import { goto } from "$app/navigation";
  import { auth } from "$lib/stores/auth";
  import {
    fragment,
    GetPlatformOverviewStore,
    GetBillingStatusStore,
    GetStreamsConnectionStore,
    StreamCoreFieldsStore,
    StreamMetricsListFieldsStore,
    BillingTierFieldsStore,
  } from "$houdini";
  import { toast } from "$lib/stores/toast.js";
  import { getIconComponent } from "$lib/iconUtils";
  import { Button } from "$lib/components/ui/button";
  import { GridSeam, SectionDivider } from "$lib/components/layout";
  import DashboardMetricCard from "$lib/components/shared/DashboardMetricCard.svelte";
  import StreamStatsGrid from "$lib/components/dashboard/StreamStatsGrid.svelte";
  import ConnectionStatusBanner from "$lib/components/dashboard/ConnectionStatusBanner.svelte";
  import PrimaryStreamCard from "$lib/components/dashboard/PrimaryStreamCard.svelte";
  import DynamicHints from "$lib/components/dashboard/DynamicHints.svelte";
  import EmptyState from "$lib/components/EmptyState.svelte";
  import AccountVerificationBanner from "$lib/components/verification/AccountVerificationBanner.svelte";
  import { accountVerification, loadAccountVerification } from "$lib/stores/account-verification";
  import { EventLog, type StreamEvent } from "$lib/components/stream-details";
  import TrendChart from "$lib/components/charts/TrendChart.svelte";
  import { palette } from "$lib/components/charts/theme";
  import { formatCurrency } from "$lib/utils/formatters";
  import {
    realtimeStreams,
    streamMetrics,
    realtimeViewers,
    connectionStatus,
  } from "$lib/stores/realtime";

  // Houdini stores
  const platformOverviewStore = new GetPlatformOverviewStore();
  const billingStatusStore = new GetBillingStatusStore();
  const streamsConnectionStore = new GetStreamsConnectionStore();

  // Fragment stores for unmasking nested data
  const streamCoreStore = new StreamCoreFieldsStore();
  const streamMetricsStore = new StreamMetricsListFieldsStore();
  const tierFragmentStore = new BillingTierFieldsStore();

  // User type from auth store
  interface UserData {
    email?: string;
    first_name?: string;
    last_name?: string;
    [key: string]: unknown;
  }

  let isAuthenticated = $state(false);
  let user = $state<UserData | null>(null);
  let loading = $state(true);

  // Stream metrics type for real-time data (matches realtime.ts StreamMetric)
  interface StreamMetrics {
    // Bandwidth in bits per second (from ViewerMetrics subscription)
    bandwidthInBps?: number;
    bandwidthOutBps?: number;
  }

  // Real-time dashboard data
  let realtimeData = $state<Array<{ status?: string }>>([]);
  let liveMetrics = $state<Record<string, StreamMetrics>>({});
  let totalRealtimeViewers = $state(0);
  let wsConnectionStatus = $state<{ status: string; message: string }>({
    status: "disconnected",
    message: "Disconnected",
  });

  // Platform events for event log
  let platformEvents = $state<StreamEvent[]>([]);
  let eventLogCollapsed = $state(true);

  // Helper to add platform events
  function addPlatformEvent(
    type: StreamEvent["type"],
    message: string,
    details?: string,
    streamName?: string
  ) {
    const event: StreamEvent = {
      id: `event-${Date.now()}-${Math.random().toString(36).substr(2, 9)}`,
      timestamp: new Date().toISOString(),
      type,
      message,
      details,
      streamName,
    };
    platformEvents = [event, ...platformEvents].slice(0, 50); // Keep last 50 events
  }

  // Get masked data from Houdini stores
  let maskedNodes = $derived(
    $streamsConnectionStore.data?.streamsConnection?.edges?.map((e) => e.node) ?? []
  );
  let maskedBillingStatus = $derived($billingStatusStore.data?.billingStatus ?? null);

  // Unmask streams with fragment() and get() pattern
  let streams = $derived(
    maskedNodes.map((node) => {
      const core = get(fragment(node, streamCoreStore));
      const metrics = node.metrics ? get(fragment(node.metrics, streamMetricsStore)) : null;
      return { ...core, metrics };
    })
  );

  // Unmask billing tier
  let currentTier = $derived(
    maskedBillingStatus?.currentTier
      ? get(fragment(maskedBillingStatus.currentTier, tierFragmentStore))
      : null
  );

  // Combine billing status with unmasked tier
  let billingStatus = $derived(
    maskedBillingStatus
      ? {
          ...maskedBillingStatus,
          currentTier,
        }
      : null
  );
  let isPrepaidAccount = $derived(
    billingStatus?.subscription?.billingModel?.toLowerCase() === "prepaid"
  );

  let usageData = $derived(
    $platformOverviewStore.data?.analytics?.overview
      ? {
          totalStreams: $platformOverviewStore.data.analytics.overview.totalStreams || 0,
          activeStreams: $platformOverviewStore.data.analytics.overview.activeStreams || 0,
          totalViewers: $platformOverviewStore.data.analytics.overview.totalViewers || 0,
          averageViewers: $platformOverviewStore.data.analytics.overview.averageViewers || 0,
          peakBandwidth: $platformOverviewStore.data.analytics.overview.peakBandwidth || 0,
          streamHours: $platformOverviewStore.data.analytics.overview.streamHours || 0,
          egressGb: $platformOverviewStore.data.analytics.overview.egressGb || 0,
          peakViewers: $platformOverviewStore.data.analytics.overview.peakViewers || 0,
          // Viewer consumption metrics
          viewerHours: $platformOverviewStore.data.analytics.overview.viewerHours || 0,
          deliveredMinutes: $platformOverviewStore.data.analytics.overview.deliveredMinutes || 0,
          uniqueViewers: $platformOverviewStore.data.analytics.overview.uniqueViewers || 0,
          ingestHours: $platformOverviewStore.data.analytics.overview.ingestHours || 0,
          peakConcurrentViewers:
            $platformOverviewStore.data.analytics.overview.peakConcurrentViewers || 0,
          // Aggregate totals
          totalViews: $platformOverviewStore.data.analytics.overview.totalViews || 0,
          totalUploadBytes: $platformOverviewStore.data.analytics.overview.totalUploadBytes || 0,
          totalDownloadBytes:
            $platformOverviewStore.data.analytics.overview.totalDownloadBytes || 0,
        }
      : null
  );

  // Daily stats for 7-day trend sparklines
  let dailyStats = $derived($platformOverviewStore.data?.analytics?.overview?.dailyStats ?? []);

  // Subscribe to auth store (user info only, streams fetched separately)
  const unsubscribeAuth = auth.subscribe((authState) => {
    isAuthenticated = authState.isAuthenticated;
    user = (authState.user as unknown as UserData) || null;
    loading = authState.loading;
  });

  onDestroy(() => {
    unsubscribeAuth();
    unsubscribeRealtimeStreams();
    unsubscribeStreamMetrics();
    unsubscribeRealtimeViewers();
    unsubscribeConnectionStatus();
  });

  // Track previous stream statuses to detect changes
  let prevStreamStatuses = $state<Record<string, string>>({});

  // Subscribe to real-time data
  const unsubscribeRealtimeStreams = realtimeStreams.subscribe((data) => {
    const newData = data as Array<{ status?: string; name?: string }>;
    // Check for status changes
    newData.forEach((stream) => {
      const streamName = stream.name || "Unknown";
      const currentStatus = stream.status || "OFFLINE";
      const prevStatus = prevStreamStatuses[streamName];
      if (prevStatus !== currentStatus) {
        if (currentStatus === "LIVE") {
          addPlatformEvent("stream_start", `Stream started`, undefined, streamName);
        } else if (currentStatus === "OFFLINE" && prevStatus === "LIVE") {
          addPlatformEvent("stream_end", `Stream ended`, undefined, streamName);
        }
        prevStreamStatuses[streamName] = currentStatus;
      }
    });
    realtimeData = newData;
  });

  const unsubscribeStreamMetrics = streamMetrics.subscribe((data) => {
    liveMetrics = data as Record<string, StreamMetrics>;
  });

  const unsubscribeRealtimeViewers = realtimeViewers.subscribe((data) => {
    totalRealtimeViewers = data;
  });

  const unsubscribeConnectionStatus = connectionStatus.subscribe((status) => {
    // Log connection status changes to platform events
    if (wsConnectionStatus.status !== status.status) {
      if (status.status === "connected") {
        addPlatformEvent("info", "Real-time connection established");
      } else if (status.status === "disconnected") {
        addPlatformEvent("warning", "Real-time connection lost", status.message);
      } else if (status.status === "error") {
        addPlatformEvent("error", "Connection error", status.message);
      }
    }
    wsConnectionStatus = status;
  });

  onMount(async () => {
    await auth.checkAuth();

    // Load dashboard data if authenticated (layout handles redirects)
    if (isAuthenticated) {
      void loadAccountVerification();
      addPlatformEvent("info", "Dashboard loaded", `Welcome back!`);
      await loadDashboardData();
    }
  });

  async function loadDashboardData() {
    try {
      // Load platform overview, billing status, and streams in parallel
      await Promise.all([
        platformOverviewStore.fetch({
          variables: {
            timeRange: {
              start: new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString(),
              end: new Date().toISOString(),
            },
          },
        }),
        billingStatusStore.fetch(),
        streamsConnectionStore.fetch({ variables: { first: 25 } }),
      ]);
    } catch (err) {
      console.error("Failed to load dashboard data:", err);
    }
  }

  // Note: Authentication redirects are handled by +layout.svelte

  // Get primary stream (most recently active or first stream)
  let primaryStream = $derived(
    streams && streams.length > 0
      ? streams.find((s) => s.ingest?.state === "LIVE") || streams[0]
      : null
  );

  // Enhanced stream stats with real-time data
  let enhancedStreamStats = $derived({
    total: streams?.length || 0,
    live:
      streams?.filter((s) => s.ingest?.state === "LIVE").length ||
      realtimeData?.filter((s) => s.status === "live").length ||
      0,
    totalViewers:
      totalRealtimeViewers > 0
        ? totalRealtimeViewers
        : streams?.reduce((sum, s) => sum + (s.metrics?.currentViewers || 0), 0) || 0,
    realtimeStreams: realtimeData?.length || 0,
  });

  // Calculate total bandwidth in bytes/sec. Realtime subscriptions use bits/sec;
  // PlatformOverview uses the latest ClickHouse QoE rate in bytes/sec as a fallback.
  let totalBandwidth = $derived(
    Object.values(liveMetrics).reduce((total: number, stream) => {
      return total + (stream.bandwidthInBps || 0) + (stream.bandwidthOutBps || 0);
    }, 0) / 8 ||
      usageData?.peakBandwidth ||
      0
  );

  function copyToClipboard(text: string) {
    navigator.clipboard.writeText(text);
    toast.success("Stream key copied to clipboard!");
  }

  function formatBytes(bytes: number): string {
    if (bytes === 0) return "0 B";
    const k = 1024;
    const sizes = ["B", "KB", "MB", "GB", "TB"];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + " " + sizes[i];
  }

  function formatNumber(num: number): string {
    return new Intl.NumberFormat().format(Math.round(num));
  }
</script>

<svelte:head>
  <title>Dashboard - FrameWorks</title>
</svelte:head>

<div class="h-full flex flex-col">
  {#if loading}
    <div class="px-4 sm:px-6 lg:px-8 py-6">
      <div class="flex items-center justify-center min-h-64">
        <div class="loading-spinner w-8 h-8"></div>
      </div>
    </div>
  {:else if isAuthenticated}
    {@const PlayIcon = getIconComponent("Play")}
    {@const UsersIcon = getIconComponent("Users")}
    {@const WifiIcon = getIconComponent("Wifi")}
    {@const ClockIcon = getIconComponent("Clock")}
    {@const VideoIcon = getIconComponent("Video")}
    {@const ChartLineIcon = getIconComponent("ChartLine")}
    {@const CreditCardIcon = getIconComponent("CreditCard")}
    {@const _GlobeIcon = getIconComponent("Globe")}
    {@const GaugeIcon = getIconComponent("Gauge")}
    {@const _ServerIcon = getIconComponent("Server")}
    {@const LayoutDashboardIcon = getIconComponent("LayoutDashboard")}
    <!-- Fixed Page Header -->
    <div class="px-4 sm:px-6 lg:px-8 py-4 border-b border-[hsl(var(--tn-fg-gutter)/0.3)] shrink-0">
      <div class="flex items-center gap-3">
        <LayoutDashboardIcon class="w-5 h-5 text-primary" />
        <div>
          <h1 class="text-xl font-bold text-foreground">Dashboard</h1>
          <p class="text-sm text-muted-foreground">
            Welcome back, {user?.first_name || "Captain"}
          </p>
        </div>
      </div>
    </div>

    <AccountVerificationBanner verification={$accountVerification} />

    <!-- Scrollable Content -->
    <div class="flex-1 overflow-y-auto">
      <div class="page-transition">
        {#if isPrepaidAccount}
          <div class="px-4 sm:px-6 lg:px-8 py-4">
            <div class="border border-primary/30 bg-primary/5 p-4">
              <div class="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
                <div>
                  <p class="font-medium text-foreground">Your prepaid workspace is ready</p>
                  <p class="mt-1 text-sm text-muted-foreground">
                    You can finish setup and configure streams now. Add funds before starting rated
                    usage, or complete billing details and switch to postpaid.
                  </p>
                </div>
                <div class="flex shrink-0 flex-wrap gap-2">
                  <Button href={resolve("/account/balance")} class="gap-2">
                    <CreditCardIcon class="w-4 h-4" />
                    Add funds
                  </Button>
                  <Button
                    href={resolve(user?.email ? "/account/billing" : "/settings")}
                    variant="outline"
                  >
                    {user?.email ? "Set up postpaid" : "Complete account setup"}
                  </Button>
                </div>
              </div>
            </div>
          </div>
        {/if}

        <!-- Real-time Dashboard Stats (4→2×2→1 responsive) -->
        <div class="px-4 sm:px-6 lg:px-8 py-2">
          <div class="flex items-center gap-2">
            <span class="text-xs font-medium text-muted-foreground uppercase tracking-wider"
              >Real-Time</span
            >
            <span
              class="text-[10px] px-1.5 py-0.5 rounded bg-success/20 text-success flex items-center gap-1"
            >
              <span class="w-1.5 h-1.5 rounded-full bg-success animate-pulse"></span>
              Live
            </span>
          </div>
        </div>
        <GridSeam cols={4} stack="2x2" surface="panel" flush={true} class="mb-0">
          <div>
            <DashboardMetricCard
              icon={PlayIcon}
              iconColor="text-destructive"
              value={enhancedStreamStats.live}
              valueColor="text-success"
              label="Streams Live"
              statusIndicator={{
                connected: wsConnectionStatus.status === "connected",
                label: "Live",
              }}
            />
          </div>

          <div>
            <DashboardMetricCard
              icon={UsersIcon}
              iconColor="text-info"
              value={formatNumber(enhancedStreamStats.totalViewers)}
              valueColor="text-info"
              label="Total Viewers"
            />
          </div>

          <div>
            <DashboardMetricCard
              icon={WifiIcon}
              iconColor="text-accent-purple"
              value={`${formatBytes(totalBandwidth)}/s`}
              valueColor="text-accent-purple"
              label="Live Bandwidth"
            />
          </div>

          <div>
            <DashboardMetricCard
              icon={ClockIcon}
              iconColor="text-warning"
              value={`${usageData?.streamHours ? formatNumber(usageData.streamHours) : "0"}h`}
              valueColor="text-warning"
              label="Stream Hours (24h)"
            />
          </div>
        </GridSeam>

        <!-- 7-Day Trends (Historical) -->
        {#if dailyStats.length > 0}
          <div class="px-4 sm:px-6 lg:px-8 py-4 border-t border-[hsl(var(--tn-fg-gutter)/0.3)]">
            <div class="flex items-center gap-2 mb-3">
              <span class="text-xs font-medium text-muted-foreground uppercase tracking-wider"
                >7-Day Trends</span
              >
              <span class="text-[10px] px-1.5 py-0.5 rounded bg-muted text-muted-foreground"
                >Historical</span
              >
            </div>
            <div class="grid grid-cols-1 sm:grid-cols-3 gap-4">
              <!-- Viewer Hours Trend -->
              <div class="bg-muted/30 rounded-lg p-3">
                <div class="flex items-center justify-between mb-2">
                  <span class="text-xs text-muted-foreground">Viewer Hours</span>
                  <span class="text-sm font-semibold text-info">
                    {formatNumber(dailyStats.reduce((sum, d) => sum + (d.viewerHours || 0), 0))}h
                  </span>
                </div>
                <TrendChart
                  data={dailyStats.map((d) => ({ timestamp: d.date, viewers: d.viewerHours || 0 }))}
                  mini={true}
                  height={40}
                  series={[
                    {
                      key: "viewers",
                      label: "Viewer Hours",
                      color: palette.cyan,
                      filled: true,
                      format: (v) => `${formatNumber(v)}h`,
                    },
                  ]}
                />
              </div>
              <!-- Egress Trend -->
              <div class="bg-muted/30 rounded-lg p-3">
                <div class="flex items-center justify-between mb-2">
                  <span class="text-xs text-muted-foreground">Egress</span>
                  <span class="text-sm font-semibold text-primary">
                    {formatNumber(dailyStats.reduce((sum, d) => sum + (d.egressGb || 0), 0))} GB
                  </span>
                </div>
                <TrendChart
                  data={dailyStats.map((d) => ({ timestamp: d.date, viewers: d.egressGb || 0 }))}
                  mini={true}
                  height={40}
                  series={[
                    {
                      key: "viewers",
                      label: "Egress",
                      color: palette.blue,
                      filled: true,
                      format: (v) => `${formatNumber(v)} GB`,
                    },
                  ]}
                />
              </div>
              <!-- Sessions Trend -->
              <div class="bg-muted/30 rounded-lg p-3">
                <div class="flex items-center justify-between mb-2">
                  <span class="text-xs text-muted-foreground">Sessions</span>
                  <span class="text-sm font-semibold text-accent-purple">
                    {formatNumber(dailyStats.reduce((sum, d) => sum + (d.totalSessions || 0), 0))}
                  </span>
                </div>
                <TrendChart
                  data={dailyStats.map((d) => ({
                    timestamp: d.date,
                    viewers: d.totalSessions || 0,
                  }))}
                  mini={true}
                  height={40}
                  series={[
                    {
                      key: "viewers",
                      label: "Sessions",
                      color: palette.purple,
                      filled: true,
                      format: (v) => formatNumber(v),
                    },
                  ]}
                />
              </div>
            </div>
          </div>
        {/if}

        <SectionDivider class="my-8" />

        <!-- Tips Banner -->
        <DynamicHints
          hasStreams={enhancedStreamStats.total > 0}
          hasLiveStreams={enhancedStreamStats.live > 0}
          streamKey={primaryStream?.streamKey}
        />

        <!-- Main Content Grid (seamed layout, no outer padding) -->
        <div class="dashboard-grid">
          <!-- Streams Overview Slab -->
          <div class="slab">
            <div class="slab-header">
              <h3>Streams Overview</h3>
            </div>
            <div class="slab-body--padded space-y-4">
              {#if enhancedStreamStats.total === 0}
                <EmptyState
                  iconName="Video"
                  title="No streams yet"
                  description="Create your first stream to start broadcasting and see real-time stats."
                  actionText="Create Stream"
                  onAction={() => goto(resolve("/streams"))}
                />
              {:else}
                <StreamStatsGrid
                  totalStreams={enhancedStreamStats.total}
                  liveStreams={enhancedStreamStats.live}
                  totalViewers={formatNumber(enhancedStreamStats.totalViewers)}
                />

                <ConnectionStatusBanner
                  visible={wsConnectionStatus.status !== "connected"}
                  message={wsConnectionStatus.message}
                />

                <PrimaryStreamCard
                  stream={primaryStream}
                  onCopyStreamKey={copyToClipboard}
                  createStreamUrl={resolve("/streams")}
                />
              {/if}
            </div>
            <div class="slab-actions slab-actions--row">
              <Button href={resolve("/streams")} variant="ghost" class="gap-2">
                <VideoIcon class="w-4 h-4" />
                Manage Streams
              </Button>
              <Button href={resolve("/analytics")} variant="ghost" class="gap-2">
                <ChartLineIcon class="w-4 h-4" />
                Stream Analytics
              </Button>
            </div>
          </div>

          <!-- Usage & Billing Slab -->
          <div class="slab">
            <div class="slab-header">
              <h3>Usage & Billing</h3>
            </div>
            <div class="slab-body--padded">
              {#if billingStatus}
                <div class="space-y-4">
                  <div class="flex items-center justify-between">
                    <span class="text-foreground font-medium">
                      {billingStatus.currentTier?.displayName || "Free"} Plan
                    </span>
                    <span class="bg-success/20 text-success px-2 py-1 text-xs capitalize">
                      {billingStatus.billingStatus || "active"}
                    </span>
                  </div>

                  <div class="grid grid-cols-2 gap-4 text-sm">
                    <div>
                      <p class="text-muted-foreground">Monthly Cost</p>
                      <p class="font-semibold text-foreground text-lg">
                        {billingStatus.currentTier?.basePrice
                          ? formatCurrency(
                              billingStatus.currentTier.basePrice,
                              billingStatus.currentTier.currency
                            )
                          : "Free"}
                      </p>
                      {#if billingStatus.currentTier?.basePrice && billingStatus.subscription?.presentmentCurrency && billingStatus.subscription.presentmentCurrency !== billingStatus.currentTier.currency}
                        <p class="text-xs text-muted-foreground">
                          Charged in {billingStatus.subscription.presentmentCurrency} at the ECB reference
                          rate
                        </p>
                      {/if}
                    </div>
                    <div>
                      <p class="text-muted-foreground">Usage (24h)</p>
                      <p class="font-semibold text-foreground text-lg">
                        {usageData?.streamHours ? `${formatNumber(usageData.streamHours)}h` : "0h"}
                      </p>
                    </div>
                  </div>

                  {#if usageData && (usageData.egressGb > 0 || usageData.peakViewers > 0 || usageData.viewerHours > 0)}
                    <div class="grid grid-cols-2 gap-4 text-sm pt-4 border-t border-border/30">
                      <div>
                        <p class="text-muted-foreground">Egress (24h)</p>
                        <p class="font-semibold text-primary">
                          {usageData.egressGb ? formatNumber(usageData.egressGb) : "0"} GB
                        </p>
                      </div>
                      <div>
                        <p class="text-muted-foreground">Viewer Hours</p>
                        <p class="font-semibold text-info">
                          {usageData.viewerHours ? formatNumber(usageData.viewerHours) : "0"}h
                        </p>
                      </div>
                      <div>
                        <p class="text-muted-foreground">Unique Viewers</p>
                        <p class="font-semibold text-accent-purple">
                          {usageData.uniqueViewers || 0}
                        </p>
                      </div>
                      <div>
                        <p class="text-muted-foreground">Peak Concurrent</p>
                        <p class="font-semibold text-success">
                          {usageData.peakConcurrentViewers || 0}
                        </p>
                      </div>
                      <div class="col-span-2">
                        <p class="text-muted-foreground">Delivered Minutes</p>
                        <p class="font-semibold text-warning">
                          {usageData.deliveredMinutes
                            ? formatNumber(usageData.deliveredMinutes)
                            : "0"}
                        </p>
                      </div>
                    </div>
                  {/if}

                  {#if usageData && (usageData.totalViews > 0 || usageData.totalUploadBytes > 0 || usageData.totalDownloadBytes > 0)}
                    <div class="grid grid-cols-3 gap-4 text-sm pt-4 border-t border-border/30">
                      <div>
                        <p class="text-muted-foreground">Total Views</p>
                        <p class="font-semibold text-foreground">
                          {formatNumber(usageData.totalViews)}
                        </p>
                      </div>
                      <div>
                        <p class="text-muted-foreground">Upload</p>
                        <p class="font-semibold text-foreground">
                          {formatBytes(usageData.totalUploadBytes)}
                        </p>
                      </div>
                      <div>
                        <p class="text-muted-foreground">Download</p>
                        <p class="font-semibold text-foreground">
                          {formatBytes(usageData.totalDownloadBytes)}
                        </p>
                      </div>
                    </div>
                  {/if}
                </div>
              {/if}
            </div>
            <div class="slab-actions slab-actions--row">
              <Button href={resolve("/account/billing")} variant="ghost" class="gap-2">
                <CreditCardIcon class="w-4 h-4" />
                Billing
              </Button>
              <Button href={resolve("/analytics/usage")} variant="ghost" class="gap-2">
                <GaugeIcon class="w-4 h-4" />
                Usage Analytics
              </Button>
            </div>
          </div>

          <!-- Recent Activity Event Log -->
          <EventLog
            class="col-span-full"
            events={platformEvents}
            title="Recent Activity"
            maxVisible={5}
            collapsed={eventLogCollapsed}
            onToggle={() => (eventLogCollapsed = !eventLogCollapsed)}
            showStreamName={true}
            emptyMessage="No recent activity. Events will appear here as streams go live and viewers connect."
          />
        </div>
      </div>
    </div>
  {/if}
</div>
