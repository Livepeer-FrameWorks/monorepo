// Package publicnetwork serves the public network summary: cluster-level
// load and activity of the platform's public-topology clusters, aggregated
// across tenants, behind one in-process cache per Bridge replica so visitor
// count does not change Quartermaster or Periscope load.
package publicnetwork

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"frameworks/api_gateway/graph/model"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"
	"github.com/google/uuid"
)

const (
	liveTTL    = 15 * time.Second
	historyTTL = 60 * time.Second
	// failureTTL bounds how often a failing dependency is retried while every
	// visitor keeps asking.
	failureTTL  = 5 * time.Second
	loadTimeout = 10 * time.Second
	// heartbeatWindow is how recent a node's Quartermaster heartbeat must be
	// for the node to count as healthy, the same window the web console uses.
	heartbeatWindow = 5 * time.Minute
	nodePageSize    = 2000
)

// periscopeWindows maps each GraphQL window to the window name Periscope
// resolves.
var periscopeWindows = map[model.NetworkSummaryWindow]string{
	model.NetworkSummaryWindowLast24h: "24h",
	model.NetworkSummaryWindowLast7d:  "7d",
	model.NetworkSummaryWindowLast30d: "30d",
	model.NetworkSummaryWindowLast90d: "90d",
}

// ErrUnknownWindow rejects a window outside NetworkSummaryWindow.
var ErrUnknownWindow = errors.New("unknown window")

// PeriscopeWindow is the Periscope name of window.
func PeriscopeWindow(window model.NetworkSummaryWindow) (string, bool) {
	name, ok := periscopeWindows[window]
	return name, ok
}

// WindowNamed is the GraphQL window of a Periscope window name.
func WindowNamed(name string) model.NetworkSummaryWindow {
	for window, periscopeName := range periscopeWindows {
		if periscopeName == name {
			return window
		}
	}
	return model.NetworkSummaryWindowLast24h
}

// Periscope is the analytics surface the summary reads.
type Periscope interface {
	GetNetworkLiveStats(ctx context.Context) (*periscopepb.GetNetworkLiveStatsResponse, error)
	GetPublicNetworkSummary(ctx context.Context, clusterIDs, excludeTenantIDs []string, window string) (*periscopepb.GetPublicNetworkSummaryResponse, error)
	GetPublicLiveBroadcasters(ctx context.Context, clusterIDs, excludeTenantIDs []string) (*periscopepb.GetPublicLiveBroadcastersResponse, error)
}

// Topology is the Quartermaster surface the summary reads.
type Topology interface {
	ListPublicTopologyClusters(ctx context.Context) (*quartermasterpb.ListClustersResponse, error)
	ListNodes(ctx context.Context, clusterID, nodeType, region string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
}

// ArtifactCatalog is the Commodore surface for VOD, clip and DVR totals.
type ArtifactCatalog interface {
	GetPublicArtifactTotals(ctx context.Context, clusterIDs []string) (*commodorepb.GetPublicArtifactTotalsResponse, error)
}

// OrchestratorCounter returns the number of active Livepeer orchestrators.
type OrchestratorCounter func(ctx context.Context) (int, error)

type Config struct {
	Periscope Periscope
	Topology  Topology
	// Artifacts is nil when Commodore is not configured; the summary then
	// omits the artifact totals.
	Artifacts ArtifactCatalog
	// Orchestrators is nil when network observations are not configured; the
	// summary then omits the orchestrator counter.
	Orchestrators OrchestratorCounter
	// PlatformTenantIDs are accounts the platform operates
	// (NETWORK_PUBLIC_TENANT_IDS); with the reserved system, anonymous and
	// service identities they are left out of the active account counts.
	PlatformTenantIDs []string
	Logger            logging.Logger
	Now               func() time.Time
}

// Service caches the live part for 15 seconds and each window's history for
// 60 seconds. Loads are singleflighted and run with the service identity,
// never the visitor's.
type Service struct {
	periscope     Periscope
	topology      Topology
	artifacts     ArtifactCatalog
	orchestrators OrchestratorCounter
	excluded      []string
	logger        logging.Logger
	now           func() time.Time
	live          *cache.Cache
	history       *cache.Cache
}

func New(cfg Config) *Service {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		periscope:     cfg.Periscope,
		topology:      cfg.Topology,
		artifacts:     cfg.Artifacts,
		orchestrators: cfg.Orchestrators,
		excluded:      excludedTenants(cfg.PlatformTenantIDs),
		logger:        cfg.Logger,
		now:           now,
		live:          cache.New(cache.Options{TTL: liveTTL, StaleWhileRevalidate: liveTTL, NegativeTTL: failureTTL, MaxEntries: 8}, cache.MetricsHooks{}),
		history:       cache.New(cache.Options{TTL: historyTTL, StaleWhileRevalidate: historyTTL, NegativeTTL: failureTTL, MaxEntries: 32}, cache.MetricsHooks{}),
	}
}

// excludedTenants is the sorted, deduplicated set of reserved platform
// identities plus the configured platform tenants that parse as UUIDs.
func excludedTenants(configured []string) []string {
	set := map[string]struct{}{
		tenants.ServiceAccountUserID.String(): {},
		tenants.SystemTenantID.String():       {},
		tenants.AnonymousTenantID.String():    {},
	}
	for _, id := range configured {
		if parsed, err := uuid.Parse(strings.TrimSpace(id)); err == nil {
			set[parsed.String()] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// loadContext detaches a cache load from the visitor: the result is shared by
// every caller, so it carries no caller identity and its own deadline.
func loadContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), loadTimeout)
}

// LiveStats returns Periscope's per-cluster live counters for every cluster,
// cached for 15 seconds. Callers filter to the clusters they may show.
func (s *Service) LiveStats(ctx context.Context) (*periscopepb.GetNetworkLiveStatsResponse, error) {
	return cached(ctx, s.live, "live-stats", s.periscope.GetNetworkLiveStats)
}

// cached reads key through c, loading it with a detached context on a miss.
func cached[T any](ctx context.Context, c *cache.Cache, key string, load func(context.Context) (T, error)) (T, error) {
	var zero T
	value, _, err := c.Get(ctx, key, func(context.Context, string) (any, bool, error) {
		loadCtx, cancel := loadContext()
		defer cancel()
		loaded, err := load(loadCtx)
		if err != nil {
			return nil, false, err
		}
		return loaded, true, nil
	})
	if err != nil {
		return zero, err
	}
	typed, ok := value.(T)
	if !ok {
		return zero, fmt.Errorf("public network cache %s holds %T", key, value)
	}
	return typed, nil
}

type clusterTopology struct {
	id           string
	region       string
	nodesTotal   int
	nodesHealthy int
}

func (s *Service) publicTopology(ctx context.Context) ([]clusterTopology, error) {
	return cached(ctx, s.live, "topology", func(loadCtx context.Context) ([]clusterTopology, error) {
		resp, err := s.topology.ListPublicTopologyClusters(loadCtx)
		if err != nil {
			return nil, err
		}
		now := s.now()
		var clusters []clusterTopology
		for _, c := range resp.GetClusters() {
			if c == nil || c.GetClusterId() == "" || !c.GetIsActive() {
				continue
			}
			nodes, err := s.topology.ListNodes(loadCtx, c.GetClusterId(), "", "", &commonpb.CursorPaginationRequest{First: nodePageSize})
			if err != nil {
				return nil, fmt.Errorf("list nodes of %s: %w", c.GetClusterId(), err)
			}
			topo := clusterTopology{id: c.GetClusterId()}
			regions := map[string]int{}
			for _, n := range nodes.GetNodes() {
				if n == nil {
					continue
				}
				topo.nodesTotal++
				if hb := n.GetLastHeartbeat(); hb != nil && now.Sub(hb.AsTime()) <= heartbeatWindow {
					topo.nodesHealthy++
				}
				if r := strings.TrimSpace(n.GetRegion()); r != "" {
					regions[r]++
				}
			}
			topo.region = dominantRegion(regions)
			clusters = append(clusters, topo)
		}
		sort.Slice(clusters, func(i, j int) bool { return clusters[i].id < clusters[j].id })
		return clusters, nil
	})
}

// dominantRegion is the region most of a cluster's nodes report; ties go to
// the lexically first so the answer is stable.
func dominantRegion(regions map[string]int) string {
	best, bestCount := "", 0
	for r, n := range regions {
		if n > bestCount || (n == bestCount && r < best) {
			best, bestCount = r, n
		}
	}
	return best
}

func (s *Service) activeOrchestrators(ctx context.Context) *int {
	if s.orchestrators == nil {
		return nil
	}
	n, err := cached(ctx, s.live, "orchestrators", s.orchestrators)
	if err != nil {
		if s.logger != nil {
			s.logger.WithError(err).Warn("Public network summary: orchestrator inventory unavailable; counter omitted")
		}
		return nil
	}
	return &n
}

// liveBroadcasters counts the accounts live on the public clusters now,
// cached with the other live counters. Nil when Periscope cannot answer.
func (s *Service) liveBroadcasters(ctx context.Context, clusterIDs []string) *int {
	key := "broadcasters|" + strings.Join(clusterIDs, ",")
	resp, err := cached(ctx, s.live, key, func(loadCtx context.Context) (*periscopepb.GetPublicLiveBroadcastersResponse, error) {
		if len(clusterIDs) == 0 {
			return &periscopepb.GetPublicLiveBroadcastersResponse{}, nil
		}
		return s.periscope.GetPublicLiveBroadcasters(loadCtx, clusterIDs, s.excluded)
	})
	if err != nil {
		if s.logger != nil {
			s.logger.WithError(err).Warn("Public network summary: live broadcaster count unavailable; omitted")
		}
		return nil
	}
	n := int(resp.GetActiveBroadcasters())
	return &n
}

func (s *Service) windowHistory(ctx context.Context, window string, clusterIDs []string) (*periscopepb.GetPublicNetworkSummaryResponse, error) {
	key := window + "|" + strings.Join(clusterIDs, ",")
	return cached(ctx, s.history, key, func(loadCtx context.Context) (*periscopepb.GetPublicNetworkSummaryResponse, error) {
		return s.periscope.GetPublicNetworkSummary(loadCtx, clusterIDs, s.excluded, window)
	})
}

// artifactTotals sums Commodore's current VOD, clip and DVR totals over the
// public clusters. They are current state, the same for every window, and
// share the history cache. Nil when Commodore is not configured or fails.
func (s *Service) artifactTotals(ctx context.Context, clusterIDs []string) *model.PublicNetworkArtifacts {
	if s.artifacts == nil {
		return nil
	}
	key := "artifacts|" + strings.Join(clusterIDs, ",")
	resp, err := cached(ctx, s.history, key, func(loadCtx context.Context) (*commodorepb.GetPublicArtifactTotalsResponse, error) {
		if len(clusterIDs) == 0 {
			return &commodorepb.GetPublicArtifactTotalsResponse{}, nil
		}
		return s.artifacts.GetPublicArtifactTotals(loadCtx, clusterIDs)
	})
	if err != nil {
		if s.logger != nil {
			s.logger.WithError(err).Warn("Public network summary: artifact totals unavailable; omitted")
		}
		return nil
	}
	out := &model.PublicNetworkArtifacts{Vod: &model.PublicNetworkArtifactTotals{}, Clip: &model.PublicNetworkArtifactTotals{}, Dvr: &model.PublicNetworkArtifactTotals{}}
	add := func(dst *model.PublicNetworkArtifactTotals, src *commodorepb.PublicArtifactTotals) {
		dst.Count += int(src.GetCount())
		dst.Bytes += float64(src.GetBytes())
	}
	for _, c := range resp.GetClusters() {
		add(out.Vod, c.GetVod())
		add(out.Clip, c.GetClip())
		add(out.Dvr, c.GetDvr())
	}
	return out
}

// Summary assembles the public summary for window. Topology, live counters
// and history must all be available; only the orchestrator counter, storage
// and artifact totals degrade to null. The result is shared through the
// caches and must not be modified.
func (s *Service) Summary(ctx context.Context, requested model.NetworkSummaryWindow) (*model.PublicNetworkSummary, error) {
	window, ok := PeriscopeWindow(requested)
	if !ok {
		return nil, ErrUnknownWindow
	}
	topology, err := s.publicTopology(ctx)
	if err != nil {
		return nil, fmt.Errorf("public topology: %w", err)
	}
	live, err := s.LiveStats(ctx)
	if err != nil {
		return nil, fmt.Errorf("live stats: %w", err)
	}
	clusterIDs := make([]string, 0, len(topology))
	for _, c := range topology {
		clusterIDs = append(clusterIDs, c.id)
	}
	history, err := s.windowHistory(ctx, window, clusterIDs)
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	out := buildSummary(topology, live, history, s.activeOrchestrators(ctx))
	out.Live.ActiveBroadcasters = s.liveBroadcasters(ctx, clusterIDs)
	out.Totals.Artifacts = s.artifactTotals(ctx, clusterIDs)
	return out, nil
}

func buildSummary(topology []clusterTopology, live *periscopepb.GetNetworkLiveStatsResponse, history *periscopepb.GetPublicNetworkSummaryResponse, orchestrators *int) *model.PublicNetworkSummary {
	liveByCluster := map[string]*periscopepb.NetworkClusterLiveStats{}
	for _, c := range live.GetClusters() {
		liveByCluster[c.GetClusterId()] = c
	}
	totalsByCluster := map[string]*periscopepb.PublicNetworkClusterTotals{}
	for _, c := range history.GetClusters() {
		totalsByCluster[c.GetClusterId()] = c
	}

	out := &model.PublicNetworkSummary{
		GeneratedAt: history.GetGeneratedAt().AsTime(),
		Window: &model.PublicNetworkSummaryPeriod{
			Name:     WindowNamed(history.GetWindow()),
			Start:    history.GetStart().AsTime(),
			End:      history.GetEnd().AsTime(),
			Interval: history.GetInterval(),
		},
		Live: &model.PublicNetworkLive{Clusters: len(topology), LivepeerOrchestratorsActive: orchestrators},
		Totals: &model.PublicNetworkTotals{
			TranscodeSeconds:        &model.PublicNetworkTranscodeSeconds{},
			TranscodeSecondsByCodec: &model.PublicNetworkCodecSeconds{},
		},
		Regions:   []*model.PublicNetworkRegion{},
		Clusters:  []*model.PublicNetworkCluster{},
		Series:    []*model.PublicNetworkPoint{},
		Countries: []*model.PublicNetworkViewerCountry{},
	}

	var ingressBPS, egressBPS, capacityBPS uint64
	regions := map[string]*model.PublicNetworkRegion{}
	var regionOrder []string
	for _, topo := range topology {
		cluster := &model.PublicNetworkCluster{ClusterID: topo.id, Region: topo.region, Live: &model.PublicNetworkAreaLive{}, Totals: &model.PublicNetworkAreaTotals{}}
		if ls := liveByCluster[topo.id]; ls != nil {
			cluster.Live = &model.PublicNetworkAreaLive{
				Streams:     int(ls.GetActiveStreams()),
				Viewers:     int(ls.GetCurrentViewers()),
				IngressMbps: mbps(ls.GetDownloadBytesPerSec()),
				EgressMbps:  mbps(ls.GetUploadBytesPerSec()),
			}
			ingressBPS += ls.GetDownloadBytesPerSec()
			egressBPS += ls.GetUploadBytesPerSec()
			capacityBPS += ls.GetEgressBudgetBytesPerSec()
		}
		if t := totalsByCluster[topo.id]; t != nil {
			cluster.Totals = &model.PublicNetworkAreaTotals{
				ViewerHours:      round(t.GetViewerHours(), 4),
				EgressBytes:      float64(t.GetEgressBytes()),
				StreamHours:      round(t.GetStreamHours(), 4),
				TranscodeSeconds: round(t.GetTranscodeSecondsLivepeer()+t.GetTranscodeSecondsLocal(), 3),
			}
			out.Totals.ViewerHours += t.GetViewerHours()
			out.Totals.StreamHours += t.GetStreamHours()
			out.Totals.EgressBytes += float64(t.GetEgressBytes())
			out.Totals.TranscodeSeconds.Livepeer += t.GetTranscodeSecondsLivepeer()
			out.Totals.TranscodeSeconds.Local += t.GetTranscodeSecondsLocal()
		}
		out.Live.Streams += cluster.Live.Streams
		out.Live.Viewers += cluster.Live.Viewers
		out.Live.NodesTotal += topo.nodesTotal
		out.Live.NodesHealthy += topo.nodesHealthy
		out.Clusters = append(out.Clusters, cluster)

		if topo.region == "" {
			continue
		}
		region, ok := regions[topo.region]
		if !ok {
			region = &model.PublicNetworkRegion{Region: topo.region, ClusterIds: []string{}, Live: &model.PublicNetworkAreaLive{}, Totals: &model.PublicNetworkAreaTotals{}}
			regions[topo.region] = region
			regionOrder = append(regionOrder, topo.region)
		}
		region.ClusterIds = append(region.ClusterIds, topo.id)
		region.Live.Streams += cluster.Live.Streams
		region.Live.Viewers += cluster.Live.Viewers
		region.Live.IngressMbps += cluster.Live.IngressMbps
		region.Live.EgressMbps += cluster.Live.EgressMbps
		region.Totals.ViewerHours += cluster.Totals.ViewerHours
		region.Totals.EgressBytes += cluster.Totals.EgressBytes
		region.Totals.StreamHours += cluster.Totals.StreamHours
		region.Totals.TranscodeSeconds += cluster.Totals.TranscodeSeconds
	}
	out.Live.IngressMbps = mbps(ingressBPS)
	out.Live.EgressMbps = mbps(egressBPS)
	out.Live.EgressCapacityMbps = mbps(capacityBPS)
	sort.Strings(regionOrder)
	for _, name := range regionOrder {
		r := regions[name]
		r.Live.IngressMbps = round(r.Live.IngressMbps, 2)
		r.Live.EgressMbps = round(r.Live.EgressMbps, 2)
		r.Totals.ViewerHours = round(r.Totals.ViewerHours, 4)
		r.Totals.StreamHours = round(r.Totals.StreamHours, 4)
		r.Totals.TranscodeSeconds = round(r.Totals.TranscodeSeconds, 3)
		out.Regions = append(out.Regions, r)
	}

	out.Totals.ViewerHours = round(out.Totals.ViewerHours, 4)
	out.Totals.StreamHours = round(out.Totals.StreamHours, 4)
	out.Totals.TranscodeSeconds.Livepeer = round(out.Totals.TranscodeSeconds.Livepeer, 3)
	out.Totals.TranscodeSeconds.Local = round(out.Totals.TranscodeSeconds.Local, 3)
	out.Totals.UniqueViewers = int(history.GetUniqueViewers())
	out.Totals.ActiveBroadcasters = int(history.GetActiveBroadcasters())
	out.Totals.ActiveAccounts = int(history.GetActiveAccounts())
	out.Totals.PeakViewers = intPtr(history.PeakViewers)
	out.Totals.TranscodeSecondsByCodec = &model.PublicNetworkCodecSeconds{
		H264: round(history.GetTranscodeSecondsH264(), 3),
		Hevc: round(history.GetTranscodeSecondsHevc(), 3),
		Av1:  round(history.GetTranscodeSecondsAv1(), 3),
		Vp9:  round(history.GetTranscodeSecondsVp9(), 3),
	}
	if storage := history.GetStorage(); storage != nil && (storage.HotBytes != nil || storage.ColdBytes != nil) {
		out.Totals.Storage = &model.PublicNetworkStoredBytes{HotBytes: floatPtr(storage.HotBytes), ColdBytes: floatPtr(storage.ColdBytes)}
	}
	for _, p := range history.GetSeries() {
		out.Series = append(out.Series, &model.PublicNetworkPoint{
			Ts:                       p.GetTs().AsTime(),
			ViewerHours:              round(p.GetViewerHours(), 4),
			PeakViewers:              intPtr(p.PeakViewers),
			EgressBytes:              float64(p.GetEgressBytes()),
			StreamHours:              round(p.GetStreamHours(), 4),
			TranscodeSecondsLivepeer: round(p.GetTranscodeSecondsLivepeer(), 3),
			TranscodeSecondsLocal:    round(p.GetTranscodeSecondsLocal(), 3),
			StorageHotBytes:          floatPtr(p.StorageHotBytes),
			StorageColdBytes:         floatPtr(p.StorageColdBytes),
			ActiveBroadcasters:       int(p.GetActiveBroadcasters()),
		})
	}
	for _, c := range history.GetCountries() {
		out.Countries = append(out.Countries, &model.PublicNetworkViewerCountry{CountryCode: c.GetCountryCode(), ViewerHours: round(c.GetViewerHours(), 4), EgressBytes: float64(c.GetEgressBytes())})
	}
	return out
}

func intPtr(v *uint64) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

func floatPtr(v *uint64) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

func mbps(bytesPerSecond uint64) float64 {
	return round(float64(bytesPerSecond)*8/1_000_000, 2)
}

func round(v float64, places int) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	scale := math.Pow(10, float64(places))
	return math.Round(v*scale) / scale
}

// ObserverOrchestrators counts the distinct orchestrator identities the
// network observer's catalog marks active in the configured namespace.
func ObserverOrchestrators(client *networkobserver.Client, network, environment string) OrchestratorCounter {
	if client == nil {
		return nil
	}
	return func(ctx context.Context) (int, error) {
		inventory, err := client.Inventory(ctx, false)
		if err != nil {
			return 0, err
		}
		if inventory.Network != network || inventory.Environment != environment {
			return 0, fmt.Errorf("inventory namespace %s/%s does not match %s/%s", inventory.Network, inventory.Environment, network, environment)
		}
		active := map[string]struct{}{}
		for _, r := range inventory.Resources {
			if r.Active && r.ID != "" {
				active[strings.ToLower(r.ID)] = struct{}{}
			}
		}
		return len(active), nil
	}
}
