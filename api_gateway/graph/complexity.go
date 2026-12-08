package graph

import (
	"time"

	"frameworks/api_gateway/graph/generated"
	"frameworks/api_gateway/graph/model"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
)

// DefaultPageSize is the default pagination size when none is specified.
// Matches the schema default of 50.
const DefaultPageSize = 50

// ConnectionBaseCost is the fixed cost for any connection field (Shopify uses 2).
const ConnectionBaseCost = 2

// MaxPageSize is the maximum page size used for complexity estimation.
// Must match real pagination enforcement (see pkg/pagination.ClampLimit).
const MaxPageSize = 500

// HeavyFieldCost is the fixed cost for analytics roots that fan out to aggregations.
const HeavyFieldCost = 10

// ConnectionMetaOverhead accounts for per-connection fields (pageInfo, totalCount,
// __typename) that gqlgen includes in childComplexity but should not be multiplied
// by the page size. With scalar/enum cost zeroed (see complexity_extension.go), the
// only non-multiplied children left are the edges wrapper (+1) and pageInfo (+1);
// totalCount and all scalar leaves cost 0.
const ConnectionMetaOverhead = 2

// PerItemFetchCost weights a field whose resolver does one network/DB round-trip per
// parent row (an N+1 fetch). Inside a connection it is multiplied by the page size, so
// the cost tracks the real per-row fan-out rather than the cheap scalars projected
// alongside it. Scalar projections off the already-loaded row cost nothing.
const PerItemFetchCost = 5

// capabilitiesSourceCount is how many downstream services Query.capabilities
// reads when every section misses its cache.
const capabilitiesSourceCount = 3

// getPageMultiplier extracts the pagination size from ConnectionInput.
// Returns DefaultPageSize if page is nil or neither first/last is set.
func getPageMultiplier(page *model.ConnectionInput) int {
	if page == nil {
		return DefaultPageSize
	}
	if page.First != nil && *page.First > 0 {
		if *page.First > MaxPageSize {
			return MaxPageSize
		}
		return *page.First
	}
	if page.Last != nil && *page.Last > 0 {
		if *page.Last > MaxPageSize {
			return MaxPageSize
		}
		return *page.Last
	}
	return DefaultPageSize
}

// connectionComplexity calculates Shopify-style complexity for connection fields.
// Only per-item fields (edges) are multiplied by page size; per-connection fields
// (pageInfo, totalCount) are added once.
func connectionComplexity(childComplexity int, page *model.ConnectionInput) int {
	multiplier := getPageMultiplier(page)
	perItemCost := max(childComplexity-ConnectionMetaOverhead, 1)
	return ConnectionBaseCost + ConnectionMetaOverhead + (multiplier * perItemCost)
}

// SetupComplexity configures pagination-aware complexity functions on the given
// ComplexityRoot. This follows Shopify's model where connections cost:
// base + (requested_items × child_complexity).
//
// See: https://shopify.engineering/rate-limiting-graphql-apis-calculating-query-complexity
func SetupComplexity(c *generated.ComplexityRoot) {
	c.Cluster.Capacity = func(child int) int { return child + PerItemFetchCost }
	c.Cluster.MaxBandwidthMbps = func(child int) int { return child + PerItemFetchCost }
	c.InfrastructureNode.Capacity = func(child int) int { return child + PerItemFetchCost }
	c.Mutation.SetNodeCapacity = func(child int, _ model.SetNodeCapacityInput) int { return child + 3*PerItemFetchCost }
	c.Query.AuthSessionsConnection = func(childComplexity int, first *int, _ *string) int {
		return connectionComplexity(childComplexity, &model.ConnectionInput{First: first})
	}
	c.Query.SecurityActivityConnection = func(childComplexity int, first *int, _ *string) int {
		return connectionComplexity(childComplexity, &model.ConnectionInput{First: first})
	}
	// APIUsage connections
	c.APIUsage.APIUsageConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}

	// ProcessingUsage connections
	c.ProcessingUsage.ProcessingUsageConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}

	// StorageUsage connections
	c.StorageUsage.StorageUsageConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}

	// StreamingUsage connections
	c.StreamingUsage.QualityTierDailyConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.StreamAnalyticsDailyConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.StreamConnectionHourlyConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.TenantAnalyticsDailyConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.ViewerGeoHourlyConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.ViewerGeographicsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.ViewerHoursHourlyConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.ViewerTimeSeriesConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *model.TimeRangeInput, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.StreamingUsage.StreamAnalyticsSummariesConnection = func(childComplexity int, page *model.ConnectionInput, _ model.TimeRangeInput, _ *periscopepb.StreamSummarySortField, _ *commonpb.SortOrder) int {
		return connectionComplexity(childComplexity, page)
	}

	// AnalyticsHealth connections
	c.AnalyticsHealth.ClientQoeConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsHealth.RebufferingEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsHealth.StreamHealth5mConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsHealth.StreamHealthConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsHealth.VodRetentionAssets = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}

	// Rollup summary fields (fixed cost, no pagination)
	c.AnalyticsHealth.StreamHealthSummary = func(childComplexity int, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return HeavyFieldCost + childComplexity
	}
	c.AnalyticsHealth.ClientQoeSummary = func(childComplexity int, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return HeavyFieldCost + childComplexity
	}
	c.AnalyticsInfra.RoutingEfficiency = func(childComplexity int, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return HeavyFieldCost + childComplexity
	}

	// Public network roots aggregate across every public cluster or the whole
	// Livepeer inventory; their caches absorb repeats, not the first load.
	c.Query.NetworkSummary = func(childComplexity int, _ *model.NetworkSummaryWindow) int {
		return HeavyFieldCost + childComplexity
	}
	c.Query.LivepeerNetwork = func(childComplexity int, _ *string, _ *time.Time, _ *time.Time, _ *bool, _ *model.LivepeerNetworkInterval, _ *string, _ *string) int {
		return HeavyFieldCost + childComplexity
	}
	c.Query.LivepeerNetworkDiagnostics = func(childComplexity int, _ *string, _ *time.Time, _ *time.Time, _ *bool, _ *model.LivepeerNetworkInterval, _ *string, _ *string) int {
		return HeavyFieldCost + childComplexity
	}

	// Analytics root costs
	c.Query.Analytics = func(childComplexity int) int {
		return HeavyFieldCost + childComplexity
	}
	c.Analytics.Health = func(childComplexity int) int {
		return HeavyFieldCost + childComplexity
	}
	c.Analytics.Infra = func(childComplexity int) int {
		return HeavyFieldCost + childComplexity
	}
	c.Analytics.Lifecycle = func(childComplexity int) int {
		return HeavyFieldCost + childComplexity
	}
	c.Analytics.Usage = func(childComplexity int) int {
		return HeavyFieldCost + childComplexity
	}
	c.Analytics.Overview = func(childComplexity int, _ *model.TimeRangeInput) int {
		return HeavyFieldCost + childComplexity
	}

	// AnalyticsInfra connections
	c.AnalyticsInfra.NodeMetrics1hConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput, _ *string, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsInfra.NodeMetricsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsInfra.NodePerformance5mConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsInfra.RoutingEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *string, _ *string, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsInfra.ServiceInstancesConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.InstanceStatus) int {
		return connectionComplexity(childComplexity, page)
	}

	// AnalyticsLifecycle connections
	c.AnalyticsLifecycle.ArtifactEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.ArtifactStatesConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.BufferEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.ConnectionEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.RecordingEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.StorageEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.StreamEventsConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.TrackListConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}
	c.AnalyticsLifecycle.ViewerSessionsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput, _ *bool) int {
		return connectionComplexity(childComplexity, page)
	}

	// Query connections (root-level)
	c.Query.BalanceTransactionsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.TimeRangeInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.BootstrapTokensConnection = func(childComplexity int, page *model.ConnectionInput, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.ClusterInvitesConnection = func(childComplexity int, page *model.ConnectionInput, _ string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.ClustersAccessConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.ClustersAvailableConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.ClustersConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.ConversationsConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.DeveloperTokensConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.DiscoverServicesConnection = func(childComplexity int, page *model.ConnectionInput, _ string, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.IncidentsConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.IncidentFilterInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.InvoicesConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.OrchestratorsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.PaymentsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *string, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.SigningKeysConnection = func(childComplexity int, _ *string, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.MarketplaceClustersConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.MessagesConnection = func(childComplexity int, _ string, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.MyClusterInvitesConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.MySubscriptionsConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.NodesConnection = func(childComplexity int, page *model.ConnectionInput, _ *string, _ *model.NodeStatus, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.PendingSubscriptionsConnection = func(childComplexity int, page *model.ConnectionInput, _ string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.StreamKeysConnection = func(childComplexity int, page *model.ConnectionInput, _ string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.StreamsConnection = func(childComplexity int, page *model.ConnectionInput, _ *string) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.UsageRecordsConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.WebhookEndpointsConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.Query.WebhookDeliveriesConnection = func(childComplexity int, _ *string, _ []model.WebhookDeliveryStatus, _ *string, _ *string, _ *time.Time, _ *time.Time, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}

	// Query.capabilities reads three downstream sources per cache miss (Purser
	// billing status for the retention cap, Purser subscription + tier for the
	// processing flag, Quartermaster for domains and clusters), so it carries one
	// fetch cost per source rather than the default object cost. Query.serverInfo
	// answers from process state and keeps the default cost.
	c.Query.Capabilities = func(childComplexity int) int {
		return capabilitiesSourceCount*PerItemFetchCost + childComplexity
	}

	// Cluster.nodesConnection
	c.Cluster.NodesConnection = func(childComplexity int, page *model.ConnectionInput) int {
		return connectionComplexity(childComplexity, page)
	}

	// InfrastructureNode.metrics connections
	c.InfrastructureNode.Metrics1hConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput) int {
		return connectionComplexity(childComplexity, page)
	}
	c.InfrastructureNode.MetricsConnection = func(childComplexity int, page *model.ConnectionInput, _ *model.TimeRangeInput) int {
		return connectionComplexity(childComplexity, page)
	}

	// Stream per-item fetch fields: each resolver does one cross-service round-trip per
	// row, so they carry PerItemFetchCost which the enclosing connection multiplies by
	// the page size. Scalar/struct-projection fields (pullSource, thumbnailAssets,
	// retentionOverrides) have no resolver I/O and keep the default object cost.
	c.Stream.Recordings = func(child int, page *model.ConnectionInput) int { return connectionComplexity(child, page) }
	c.Stream.Clips = func(child int, page *model.ConnectionInput) int { return connectionComplexity(child, page) }
	c.DVRRequest.Chapters = func(child int, page *model.ConnectionInput, _, _ *float64) int {
		return connectionComplexity(child, page)
	}
	c.Query.DvrRecording = func(child int, _ string) int { return child + PerItemFetchCost }
	c.Stream.Ingest = func(child int) int { return child + PerItemFetchCost }
	c.Stream.Metrics = func(childComplexity int) int {
		return PerItemFetchCost + childComplexity
	}
	c.Stream.PushTargets = func(childComplexity int) int {
		return PerItemFetchCost + childComplexity
	}
	c.Stream.PlaybackPolicy = func(childComplexity int) int {
		return PerItemFetchCost + childComplexity
	}
	c.Stream.RecentPullSourceEvents = func(childComplexity int, _ *int) int {
		return PerItemFetchCost + childComplexity
	}
}
