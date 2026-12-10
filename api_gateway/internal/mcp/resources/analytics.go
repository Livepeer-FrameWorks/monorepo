package resources

import (
	"context"
	"fmt"
	"time"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/mcp/untrusted"
	"frameworks/api_gateway/internal/resolvers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RegisterAnalyticsResources registers analytics-related MCP resources.
func RegisterAnalyticsResources(server *mcp.Server, clients *clients.ServiceClients, resolver *resolvers.Resolver, logger logging.Logger) {
	// analytics://usage - Usage aggregates
	server.AddResource(&mcp.Resource{
		URI:         "analytics://usage",
		Name:        "Usage Analytics",
		Description: "Purser-rated current-period usage with every itemized meter, unit, dimension bucket, cost, and work-cluster attribution.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleUsageAnalytics(ctx, clients, logger)
	})

	// analytics://viewers - Viewer metrics
	server.AddResource(&mcp.Resource{
		URI:         "analytics://viewers",
		Name:        "Viewer Analytics",
		Description: "Viewer metrics and trends.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleViewerAnalytics(ctx, clients, logger)
	})

	// analytics://geographic - Geographic distribution
	server.AddResource(&mcp.Resource{
		URI:         "analytics://geographic",
		Name:        "Geographic Distribution",
		Description: "Geographic distribution of viewers.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleGeographicAnalytics(ctx, clients, logger)
	})

	// analytics://routing - Routing efficiency + cross-cluster breakdown
	server.AddResource(&mcp.Resource{
		URI:         "analytics://routing",
		Name:        "Routing Analytics",
		Description: "Routing efficiency, cross-cluster traffic breakdown, and top cluster pairs.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleRoutingAnalytics(ctx, clients, logger)
	})

	// analytics://federation - Federation operations summary
	server.AddResource(&mcp.Resource{
		URI:         "analytics://federation",
		Name:        "Federation Analytics",
		Description: "Origin-pull stats, peer health, query counts, and loop prevention.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleFederationAnalytics(ctx, clients, logger)
	})

	// analytics://network-topology - Cluster topology and peer connections
	server.AddResource(&mcp.Resource{
		URI:         "analytics://network-topology",
		Name:        "Network Topology",
		Description: "Topology of the clusters you can see (public, subscribed, and owned): location, health, node counts, and peer connections. Operator-written cluster names and descriptions are under untrusted_user_content.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleNetworkTopology(ctx, resolver, logger)
	})
}

// UsageAnalytics represents the analytics://usage response.
type UsageAnalytics struct {
	Period      string             `json:"period"`
	StartTime   string             `json:"start_time"`
	EndTime     string             `json:"end_time"`
	Currency    string             `json:"currency"`
	BaseAmount  string             `json:"base_amount"`
	UsageAmount string             `json:"usage_amount"`
	TotalCost   float64            `json:"total_cost"`
	Usage       map[string]float64 `json:"usage"`
	Costs       map[string]float64 `json:"costs"`
	LineItems   []InvoiceLineInfo  `json:"line_items"`
}

func handleUsageAnalytics(ctx context.Context, clients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, mcperrors.AuthRequired()
	}

	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := now

	subscriptionResp, err := clients.Purser.GetSubscription(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to get billing period: %w", err)
	}
	if subscription := subscriptionResp.GetSubscription(); subscription != nil {
		if subscription.GetBillingPeriodStart() != nil && subscription.GetBillingPeriodStart().IsValid() {
			start = subscription.GetBillingPeriodStart().AsTime().UTC()
		}
		if subscription.GetBillingPeriodEnd() != nil && subscription.GetBillingPeriodEnd().IsValid() {
			periodEnd := subscription.GetBillingPeriodEnd().AsTime().UTC()
			if periodEnd.Before(end) {
				end = periodEnd
			}
		}
	}

	resp, err := clients.Purser.GetTenantUsage(ctx, tenantID, start.Format("2006-01-02"), end.Format("2006-01-02"))
	if err != nil {
		logger.WithError(err).Warn("Failed to get authoritative tenant usage")
		return nil, fmt.Errorf("failed to get tenant usage: %w", err)
	}
	usage := UsageAnalytics{
		Period:      resp.GetBillingPeriod(),
		StartTime:   start.Format("2006-01-02T15:04:05Z"),
		EndTime:     end.Format("2006-01-02T15:04:05Z"),
		Currency:    resp.GetCurrency(),
		BaseAmount:  resp.GetBaseAmount(),
		UsageAmount: resp.GetUsageAmount(),
		TotalCost:   resp.GetTotalCost(),
		Usage:       resp.GetUsage(),
		Costs:       resp.GetCosts(),
		LineItems:   make([]InvoiceLineInfo, 0, len(resp.GetLineItems())),
	}
	for _, line := range resp.GetLineItems() {
		if line != nil {
			usage.LineItems = append(usage.LineItems, invoiceLineInfo(line))
		}
	}

	return marshalResourceResult("analytics://usage", usage)
}

// ViewerAnalytics represents the analytics://viewers response.
type ViewerAnalytics struct {
	Period        string          `json:"period"`
	TotalViewers  int64           `json:"total_viewers"`
	UniqueViewers int64           `json:"unique_viewers"`
	TotalHours    float64         `json:"total_viewer_hours"`
	AvgWatchTime  float64         `json:"avg_watch_time_minutes"`
	HourlyTrend   []HourlyViewers `json:"hourly_trend"`
}

// HourlyViewers represents viewer count for an hour.
type HourlyViewers struct {
	Hour    string `json:"hour"`
	Viewers int    `json:"viewers"`
}

func handleViewerAnalytics(ctx context.Context, clients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, mcperrors.AuthRequired()
	}

	analytics := ViewerAnalytics{
		Period:      "last_24h",
		HourlyTrend: []HourlyViewers{},
	}

	// Get viewer metrics from Periscope
	now := time.Now()
	start := now.Add(-24 * time.Hour)

	timeRange := &periscope.TimeRangeOpts{
		StartTime: start,
		EndTime:   now,
	}

	pagination := &periscope.CursorPaginationOpts{
		First: 24,
	}

	resp, err := clients.Periscope.GetViewerHoursHourly(ctx, tenantID, nil, timeRange, pagination)
	if err != nil {
		logger.WithError(err).Debug("Failed to get viewer hourly data")
	} else {
		for _, record := range resp.Records {
			sessionHours := float64(record.TotalSessionSeconds) / 3600
			analytics.TotalHours += sessionHours
			analytics.TotalViewers += int64(record.UniqueViewers)
			analytics.HourlyTrend = append(analytics.HourlyTrend, HourlyViewers{
				Hour:    record.Hour.AsTime().Format("2006-01-02T15:00:00Z"),
				Viewers: int(record.UniqueViewers),
			})
		}
		analytics.UniqueViewers = analytics.TotalViewers // Approximation
		if analytics.TotalViewers > 0 {
			analytics.AvgWatchTime = (analytics.TotalHours * 60) / float64(analytics.TotalViewers)
		}
	}

	return marshalResourceResult("analytics://viewers", analytics)
}

// GeographicAnalytics represents the analytics://geographic response.
type GeographicAnalytics struct {
	Period     string           `json:"period"`
	Countries  []CountryViewers `json:"countries"`
	TotalCount int              `json:"total_count"`
}

// CountryViewers represents viewer count by country.
type CountryViewers struct {
	Country     string  `json:"country"`
	CountryCode string  `json:"country_code"`
	Viewers     int     `json:"viewers"`
	Percentage  float64 `json:"percentage"`
}

func handleGeographicAnalytics(ctx context.Context, clients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, mcperrors.AuthRequired()
	}

	analytics := GeographicAnalytics{
		Period:    "last_24h",
		Countries: []CountryViewers{},
	}

	// Get geographic data from Periscope
	now := time.Now()
	start := now.Add(-24 * time.Hour)

	timeRange := &periscope.TimeRangeOpts{
		StartTime: start,
		EndTime:   now,
	}

	resp, err := clients.Periscope.GetGeographicDistribution(ctx, tenantID, nil, timeRange, 10)
	if err != nil {
		logger.WithError(err).Debug("Failed to get geographic data")
	} else {
		for _, c := range resp.TopCountries {
			analytics.Countries = append(analytics.Countries, CountryViewers{
				Country:     c.CountryCode, // CountryMetric only has code
				CountryCode: c.CountryCode,
				Viewers:     int(c.ViewerCount),
				Percentage:  float64(c.Percentage),
			})
		}
		analytics.TotalCount = int(resp.TotalViewers)
	}

	return marshalResourceResult("analytics://geographic", analytics)
}

// RoutingAnalytics represents the analytics://routing response.
type RoutingAnalytics struct {
	Period         string             `json:"period"`
	TotalDecisions int64              `json:"total_decisions"`
	SuccessRate    float64            `json:"success_rate"`
	AvgLatencyMs   float64            `json:"avg_latency_ms"`
	AvgDistanceKm  float64            `json:"avg_routing_distance_km"`
	ClusterPairs   []ClusterPairStats `json:"cluster_pairs"`
}

type ClusterPairStats struct {
	Source      string  `json:"source_cluster"`
	Remote      string  `json:"remote_cluster"`
	EventCount  uint64  `json:"event_count"`
	SuccessRate float64 `json:"success_rate"`
	AvgLatency  float64 `json:"avg_latency_ms"`
}

func handleRoutingAnalytics(ctx context.Context, svcClients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, mcperrors.AuthRequired()
	}

	now := time.Now()
	start := now.Add(-24 * time.Hour)
	timeRange := &periscope.TimeRangeOpts{StartTime: start, EndTime: now}

	analytics := RoutingAnalytics{
		Period:       "last_24h",
		ClusterPairs: []ClusterPairStats{},
	}

	// Routing efficiency
	effResp, err := svcClients.Periscope.GetRoutingEfficiency(ctx, tenantID, nil, timeRange)
	if err != nil {
		logger.WithError(err).Debug("Failed to get routing efficiency")
	} else if effResp.Summary != nil {
		analytics.TotalDecisions = effResp.Summary.TotalDecisions
		analytics.SuccessRate = effResp.Summary.SuccessRate
		analytics.AvgLatencyMs = effResp.Summary.AvgLatencyMs
		analytics.AvgDistanceKm = effResp.Summary.AvgRoutingDistance
	}

	// Cluster traffic matrix
	matrixResp, err := svcClients.Periscope.GetClusterTrafficMatrix(ctx, tenantID, timeRange)
	if err != nil {
		logger.WithError(err).Debug("Failed to get cluster traffic matrix")
	} else {
		for _, pair := range matrixResp.Pairs {
			analytics.ClusterPairs = append(analytics.ClusterPairs, ClusterPairStats{
				Source:      pair.ClusterId,
				Remote:      pair.RemoteClusterId,
				EventCount:  pair.EventCount,
				SuccessRate: pair.SuccessRate,
				AvgLatency:  pair.AvgLatencyMs,
			})
		}
	}

	return marshalResourceResult("analytics://routing", analytics)
}

// FederationAnalytics represents the analytics://federation response.
type FederationAnalytics struct {
	Period             string               `json:"period"`
	TotalEvents        uint64               `json:"total_events"`
	OverallFailureRate float64              `json:"overall_failure_rate"`
	OverallAvgLatency  float64              `json:"overall_avg_latency_ms"`
	EventBreakdown     []EventTypeBreakdown `json:"event_breakdown"`
}

type EventTypeBreakdown struct {
	Type         string  `json:"event_type"`
	Count        uint64  `json:"count"`
	FailureCount uint64  `json:"failure_count"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
}

func handleFederationAnalytics(ctx context.Context, svcClients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, mcperrors.AuthRequired()
	}

	now := time.Now()
	start := now.Add(-24 * time.Hour)
	timeRange := &periscope.TimeRangeOpts{StartTime: start, EndTime: now}

	analytics := FederationAnalytics{
		Period:         "last_24h",
		EventBreakdown: []EventTypeBreakdown{},
	}

	resp, err := svcClients.Periscope.GetFederationSummary(ctx, tenantID, timeRange)
	if err != nil {
		logger.WithError(err).Debug("Failed to get federation summary")
	} else if resp.Summary != nil {
		analytics.TotalEvents = resp.Summary.TotalEvents
		analytics.OverallFailureRate = resp.Summary.OverallFailureRate
		analytics.OverallAvgLatency = resp.Summary.OverallAvgLatencyMs
		for _, ec := range resp.Summary.EventCounts {
			analytics.EventBreakdown = append(analytics.EventBreakdown, EventTypeBreakdown{
				Type:         ec.EventType,
				Count:        ec.Count,
				FailureCount: ec.FailureCount,
				AvgLatencyMs: ec.AvgLatencyMs,
			})
		}
	}

	return marshalResourceResult("analytics://federation", analytics)
}

// NetworkTopology represents the analytics://network-topology response.
type NetworkTopology struct {
	Clusters        []TopologyCluster    `json:"clusters"`
	PeerConnections []TopologyConnection `json:"peer_connections"`
	TotalNodes      int                  `json:"total_nodes"`
	HealthyNodes    int                  `json:"healthy_nodes"`
}

type TopologyCluster struct {
	ID               string  `json:"cluster_id"`
	Region           string  `json:"region"`
	Latitude         float64 `json:"latitude"`
	Longitude        float64 `json:"longitude"`
	NodeCount        int     `json:"node_count"`
	HealthyNodeCount int     `json:"healthy_node_count"`
	PeerCount        int     `json:"peer_count"`
	Status           string  `json:"status"`
	ClusterType      string  `json:"cluster_type,omitempty"`
	// UntrustedUserContent holds the operator-written cluster name and
	// short description.
	UntrustedUserContent *untrusted.Content `json:"untrusted_user_content,omitempty"`
}

type TopologyConnection struct {
	Source         string `json:"source_cluster"`
	Target         string `json:"target_cluster"`
	Connected      bool   `json:"connected"`
	ConnectionType string `json:"connection_type,omitempty"`
}

// handleNetworkTopology serves the networkStatus topology the caller may see:
// public-topology clusters, clusters it subscribes to, and clusters it owns.
func handleNetworkTopology(ctx context.Context, resolver *resolvers.Resolver, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, mcperrors.AuthRequired()
	}

	status, err := resolver.DoGetNetworkStatus(ctx)
	if err != nil {
		logger.WithError(err).Debug("Failed to load network topology")
		return nil, fmt.Errorf("failed to load network topology: %w", err)
	}

	topology := NetworkTopology{
		Clusters:        make([]TopologyCluster, 0, len(status.Clusters)),
		PeerConnections: make([]TopologyConnection, 0, len(status.PeerConnections)),
		TotalNodes:      status.TotalNodes,
		HealthyNodes:    status.HealthyNodes,
	}
	for _, c := range status.Clusters {
		if c == nil {
			continue
		}
		description := ""
		if c.ShortDescription != nil {
			description = *c.ShortDescription
		}
		topology.Clusters = append(topology.Clusters, TopologyCluster{
			ID:               c.ClusterID,
			Region:           c.Region,
			Latitude:         c.Latitude,
			Longitude:        c.Longitude,
			NodeCount:        c.NodeCount,
			HealthyNodeCount: c.HealthyNodeCount,
			PeerCount:        c.PeerCount,
			Status:           c.Status,
			ClusterType:      c.ClusterType,
			UntrustedUserContent: untrusted.New(map[string]string{
				"name":              c.Name,
				"short_description": description,
			}),
		})
	}
	for _, p := range status.PeerConnections {
		if p == nil {
			continue
		}
		topology.PeerConnections = append(topology.PeerConnections, TopologyConnection{
			Source:         p.SourceCluster,
			Target:         p.TargetCluster,
			Connected:      p.Connected,
			ConnectionType: p.ConnectionType,
		})
	}

	return marshalResourceResult("analytics://network-topology", topology)
}
