package publicnetwork

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_gateway/graph/model"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakePeriscope struct {
	mu           sync.Mutex
	liveReads    int
	historyReads map[string]int
	clusterIDs   []string
	excluded     []string
	liveErr      error
	historyErr   error

	broadcasterReads    int
	broadcasterClusters []string
	broadcasterExcluded []string
	broadcasterErr      error
}

func (f *fakePeriscope) GetPublicLiveBroadcasters(_ context.Context, clusterIDs, excludeTenantIDs []string) (*periscopepb.GetPublicLiveBroadcastersResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcasterReads++
	f.broadcasterClusters = append([]string(nil), clusterIDs...)
	f.broadcasterExcluded = append([]string(nil), excludeTenantIDs...)
	if f.broadcasterErr != nil {
		return nil, f.broadcasterErr
	}
	return &periscopepb.GetPublicLiveBroadcastersResponse{ActiveBroadcasters: 3}, nil
}

func (f *fakePeriscope) GetNetworkLiveStats(context.Context) (*periscopepb.GetNetworkLiveStatsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.liveReads++
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	return &periscopepb.GetNetworkLiveStatsResponse{Clusters: []*periscopepb.NetworkClusterLiveStats{
		{ClusterId: "media-eu-1", ActiveStreams: 3, CurrentViewers: 40, UploadBytesPerSec: 12_500_000, DownloadBytesPerSec: 1_250_000, EgressBudgetBytesPerSec: 125_000_000},
		{ClusterId: "media-us-1", ActiveStreams: 1, CurrentViewers: 5, UploadBytesPerSec: 2_500_000, DownloadBytesPerSec: 250_000, EgressBudgetBytesPerSec: 125_000_000},
		{ClusterId: "private-tenant-cluster", ActiveStreams: 99, CurrentViewers: 999, UploadBytesPerSec: 999_000_000},
	}}, nil
}

func (f *fakePeriscope) GetPublicNetworkSummary(_ context.Context, clusterIDs, excludeTenantIDs []string, window string) (*periscopepb.GetPublicNetworkSummaryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.historyReads == nil {
		f.historyReads = map[string]int{}
	}
	f.historyReads[window]++
	f.clusterIDs = append([]string(nil), clusterIDs...)
	f.excluded = append([]string(nil), excludeTenantIDs...)
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	peak, hot, cold := uint64(7), uint64(900), uint64(600)
	start := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	return &periscopepb.GetPublicNetworkSummaryResponse{
		Window: window, Interval: "1h", Start: timestamppb.New(start), End: timestamppb.New(start.Add(23 * time.Hour)), GeneratedAt: timestamppb.New(start.Add(23 * time.Hour)),
		Clusters: []*periscopepb.PublicNetworkClusterTotals{
			{ClusterId: "media-eu-1", ViewerHours: 10, EgressBytes: 1000, StreamHours: 2, TranscodeSecondsLivepeer: 30, TranscodeSecondsLocal: 5},
			{ClusterId: "media-us-1", ViewerHours: 1.5, EgressBytes: 200, StreamHours: 0.5, TranscodeSecondsLocal: 10},
		},
		UniqueViewers: 12, PeakViewers: &peak, TranscodeSecondsH264: 40, ActiveBroadcasters: 5, ActiveAccounts: 9,
		Storage:   &periscopepb.PublicNetworkStorage{HotBytes: &hot, ColdBytes: &cold},
		Series:    []*periscopepb.PublicNetworkSeriesPoint{{Ts: timestamppb.New(start), ViewerHours: 11.5, PeakViewers: &peak, EgressBytes: 1200, StorageHotBytes: proto.Uint64(900), StorageColdBytes: proto.Uint64(600), ActiveBroadcasters: 4}},
		Countries: []*periscopepb.PublicNetworkCountry{{CountryCode: "NL", ViewerHours: 11.5, EgressBytes: 1200}},
	}, nil
}

type fakeArtifacts struct {
	mu         sync.Mutex
	reads      int
	clusterIDs []string
	err        error
}

func (f *fakeArtifacts) GetPublicArtifactTotals(_ context.Context, clusterIDs []string) (*commodorepb.GetPublicArtifactTotalsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	f.clusterIDs = append([]string(nil), clusterIDs...)
	if f.err != nil {
		return nil, f.err
	}
	return &commodorepb.GetPublicArtifactTotalsResponse{Clusters: []*commodorepb.PublicClusterArtifactTotals{
		{ClusterId: "media-eu-1", Vod: &commodorepb.PublicArtifactTotals{Count: 3, Bytes: 500}, Clip: &commodorepb.PublicArtifactTotals{Count: 2, Bytes: 40}},
		{ClusterId: "media-us-1", Vod: &commodorepb.PublicArtifactTotals{Count: 1, Bytes: 100}, Dvr: &commodorepb.PublicArtifactTotals{Count: 4, Bytes: 300}},
	}}, nil
}

type fakeTopology struct {
	mu        sync.Mutex
	listReads int
	now       time.Time
}

func (f *fakeTopology) ListPublicTopologyClusters(context.Context) (*quartermasterpb.ListClustersResponse, error) {
	f.mu.Lock()
	f.listReads++
	f.mu.Unlock()
	return &quartermasterpb.ListClustersResponse{Clusters: []*quartermasterpb.InfrastructureCluster{
		{ClusterId: "media-eu-1", IsActive: true},
		{ClusterId: "media-us-1", IsActive: true},
		{ClusterId: "core-central-primary", IsActive: true},
		{ClusterId: "retired", IsActive: false},
	}}, nil
}

func (f *fakeTopology) ListNodes(_ context.Context, clusterID, _, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	region := func(s string) *string { return &s }
	fresh := timestamppb.New(f.now.Add(-time.Minute))
	stale := timestamppb.New(f.now.Add(-10 * time.Minute))
	switch clusterID {
	case "media-eu-1":
		return &quartermasterpb.ListNodesResponse{Nodes: []*quartermasterpb.InfrastructureNode{
			{NodeId: "a", ClusterId: clusterID, Region: region("eu"), LastHeartbeat: fresh},
			{NodeId: "b", ClusterId: clusterID, Region: region("eu"), LastHeartbeat: stale},
			{NodeId: "c", ClusterId: clusterID, Region: region("us"), LastHeartbeat: fresh},
		}}, nil
	case "media-us-1":
		return &quartermasterpb.ListNodesResponse{Nodes: []*quartermasterpb.InfrastructureNode{
			{NodeId: "d", ClusterId: clusterID, Region: region("us"), LastHeartbeat: fresh},
		}}, nil
	default:
		return &quartermasterpb.ListNodesResponse{Nodes: []*quartermasterpb.InfrastructureNode{{NodeId: "core", ClusterId: clusterID}}}, nil
	}
}

func newTestService(periscope *fakePeriscope, orchestrators OrchestratorCounter) (*Service, *fakeTopology) {
	svc, topology, _ := newTestServiceWithArtifacts(periscope, &fakeArtifacts{}, orchestrators)
	return svc, topology
}

func newTestServiceWithArtifacts(periscope *fakePeriscope, artifacts *fakeArtifacts, orchestrators OrchestratorCounter) (*Service, *fakeTopology, *fakeArtifacts) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	topology := &fakeTopology{now: now}
	return New(Config{Periscope: periscope, Topology: topology, Artifacts: artifacts, Orchestrators: orchestrators, Now: func() time.Time { return now }}), topology, artifacts
}

func TestSummaryAggregatesPublicClustersOnly(t *testing.T) {
	periscope := &fakePeriscope{}
	svc, _ := newTestService(periscope, func(context.Context) (int, error) { return 17, nil })
	got, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(periscope.clusterIDs, ",") != "core-central-primary,media-eu-1,media-us-1" {
		t.Fatalf("history clusters = %v, want the active public clusters", periscope.clusterIDs)
	}
	if got.Live.Streams != 4 || got.Live.Viewers != 45 || got.Live.EgressMbps != 120 || got.Live.IngressMbps != 12 || got.Live.EgressCapacityMbps != 2000 {
		t.Fatalf("live = %+v, want public clusters only", got.Live)
	}
	if got.Live.Clusters != 3 || got.Live.NodesTotal != 5 || got.Live.NodesHealthy != 3 {
		t.Fatalf("nodes = %+v, want 5 nodes with 3 recent heartbeats", got.Live)
	}
	if got.Live.LivepeerOrchestratorsActive == nil || *got.Live.LivepeerOrchestratorsActive != 17 {
		t.Fatalf("orchestrators = %v", got.Live.LivepeerOrchestratorsActive)
	}
	if got.Totals.ViewerHours != 11.5 || got.Totals.EgressBytes != 1200 || got.Totals.StreamHours != 2.5 || got.Totals.TranscodeSeconds.Livepeer != 30 || got.Totals.TranscodeSeconds.Local != 15 {
		t.Fatalf("totals = %+v", got.Totals)
	}
	if got.Totals.Storage == nil || *got.Totals.Storage.HotBytes != 900 || *got.Totals.Storage.ColdBytes != 600 {
		t.Fatalf("storage = %+v, want hot and cold apart", got.Totals.Storage)
	}
	if a := got.Totals.Artifacts; a == nil || *a.Vod != (model.PublicNetworkArtifactTotals{Count: 4, Bytes: 600}) || *a.Clip != (model.PublicNetworkArtifactTotals{Count: 2, Bytes: 40}) || *a.Dvr != (model.PublicNetworkArtifactTotals{Count: 4, Bytes: 300}) {
		t.Fatalf("artifacts = %+v, want Commodore's totals summed over public clusters", got.Totals.Artifacts)
	}
	if len(got.Regions) != 2 || got.Regions[0].Region != "eu" || got.Regions[1].Region != "us" ||
		strings.Join(got.Regions[0].ClusterIds, ",") != "media-eu-1" || got.Regions[0].Live.Viewers != 40 || got.Regions[1].Totals.TranscodeSeconds != 10 {
		t.Fatalf("regions = %+v, want media-eu-1 under its node majority eu", got.Regions)
	}
	if len(got.Clusters) != 3 || got.Clusters[0].ClusterID != "core-central-primary" || got.Clusters[0].Region != "" {
		t.Fatalf("clusters = %+v", got.Clusters)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "private-tenant-cluster") || strings.Contains(string(body), "retired") {
		t.Fatalf("summary leaks a non-public cluster: %s", body)
	}
	if got.Window.Name != model.NetworkSummaryWindowLast24h || got.Window.Interval != "1h" || got.Totals.UniqueViewers != 12 || got.Totals.PeakViewers == nil || *got.Totals.PeakViewers != 7 {
		t.Fatalf("window = %+v unique = %d peak = %v", got.Window, got.Totals.UniqueViewers, got.Totals.PeakViewers)
	}
	if *got.Totals.TranscodeSecondsByCodec != (model.PublicNetworkCodecSeconds{H264: 40}) {
		t.Fatalf("codecs = %+v", got.Totals.TranscodeSecondsByCodec)
	}
	if p := got.Series[0]; p.StorageHotBytes == nil || *p.StorageHotBytes != 900 || p.StorageColdBytes == nil || *p.StorageColdBytes != 600 {
		t.Fatalf("series[0] storage = %v / %v", p.StorageHotBytes, p.StorageColdBytes)
	}
	if len(got.Countries) == 0 || got.Countries[0].CountryCode != "NL" {
		t.Fatalf("countries = %+v", got.Countries)
	}
}

// The active account counters come from Periscope with the platform's own
// accounts excluded: the reserved identities always, the configured platform
// tenants when they parse.
func TestSummaryCountsActiveAccountsWithoutPlatformAccounts(t *testing.T) {
	periscope := &fakePeriscope{}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc := New(Config{
		Periscope: periscope, Topology: &fakeTopology{now: now}, Now: func() time.Time { return now },
		PlatformTenantIDs: []string{" 5EED517E-BA5E-DA7A-517E-BA5EDA7A0001 ", "not-a-uuid", "00000000-0000-0000-0000-000000000001"},
	})
	got, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h)
	if err != nil {
		t.Fatal(err)
	}
	want := "00000000-0000-0000-0000-000000000000,00000000-0000-0000-0000-000000000001,00000000-0000-0000-0000-000000000002,5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	if strings.Join(periscope.excluded, ",") != want || strings.Join(periscope.broadcasterExcluded, ",") != want {
		t.Fatalf("excluded summary=%v live=%v, want %s", periscope.excluded, periscope.broadcasterExcluded, want)
	}
	if strings.Join(periscope.broadcasterClusters, ",") != "core-central-primary,media-eu-1,media-us-1" {
		t.Fatalf("live broadcaster clusters = %v, want the public clusters", periscope.broadcasterClusters)
	}
	if got.Live.ActiveBroadcasters == nil || *got.Live.ActiveBroadcasters != 3 || got.Totals.ActiveBroadcasters != 5 || got.Totals.ActiveAccounts != 9 || got.Series[0].ActiveBroadcasters != 4 {
		t.Fatalf("live=%v totals broadcasters=%d accounts=%d point=%d", got.Live.ActiveBroadcasters, got.Totals.ActiveBroadcasters, got.Totals.ActiveAccounts, got.Series[0].ActiveBroadcasters)
	}
	for i := 0; i < 3; i++ {
		if _, err = svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h); err != nil {
			t.Fatal(err)
		}
	}
	if periscope.broadcasterReads != 1 {
		t.Fatalf("live broadcaster reads = %d, want 1 within the live cache", periscope.broadcasterReads)
	}
}

// A failing live broadcaster count leaves that counter null and the rest of
// the summary intact.
func TestSummaryOmitsUnavailableLiveBroadcasters(t *testing.T) {
	periscope := &fakePeriscope{broadcasterErr: errors.New("clickhouse down")}
	svc, _ := newTestService(periscope, nil)
	got, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Live.ActiveBroadcasters != nil || got.Live.Streams != 4 || got.Totals.ActiveAccounts != 9 {
		t.Fatalf("live = %+v accounts = %d, want a null broadcaster counter only", got.Live, got.Totals.ActiveAccounts)
	}
}

func TestSummaryCachesEachPartAcrossVisitors(t *testing.T) {
	periscope := &fakePeriscope{}
	svc, topology, artifacts := newTestServiceWithArtifacts(periscope, &fakeArtifacts{}, nil)
	for i := 0; i < 5; i++ {
		if _, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast7d); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.LiveStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if periscope.liveReads != 1 || topology.listReads != 1 || periscope.historyReads["24h"] != 1 || periscope.historyReads["7d"] != 1 || artifacts.reads != 1 {
		t.Fatalf("live=%d topology=%d history=%v artifacts=%d, want one load per part and window, artifacts shared by every window", periscope.liveReads, topology.listReads, periscope.historyReads, artifacts.reads)
	}
}

func TestSummaryOmitsUnavailableOrchestratorsAndFailsOnMissingHistory(t *testing.T) {
	svc, _ := newTestService(&fakePeriscope{}, func(context.Context) (int, error) { return 0, errors.New("observer down") })
	got, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Live.LivepeerOrchestratorsActive != nil {
		t.Fatal("orchestrator counter reported while the observer is unavailable")
	}

	failing, _ := newTestService(&fakePeriscope{historyErr: errors.New("clickhouse down")}, nil)
	if _, err := failing.Summary(context.Background(), model.NetworkSummaryWindowLast24h); err == nil {
		t.Fatal("summary served without history")
	}
	if _, err := failing.Summary(context.Background(), model.NetworkSummaryWindow("LAST_1Y")); !errors.Is(err, ErrUnknownWindow) {
		t.Fatalf("err = %v, want ErrUnknownWindow", err)
	}
}

func TestSummaryOmitsUnavailableArtifactsAndStorageTiers(t *testing.T) {
	svc, _, _ := newTestServiceWithArtifacts(&fakePeriscope{}, &fakeArtifacts{err: errors.New("commodore down")}, nil)
	got, err := svc.Summary(context.Background(), model.NetworkSummaryWindowLast24h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Totals.Artifacts != nil {
		t.Fatalf("artifacts = %+v while Commodore is unavailable", got.Totals.Artifacts)
	}

	cold := buildSummary(nil, &periscopepb.GetNetworkLiveStatsResponse{}, &periscopepb.GetPublicNetworkSummaryResponse{Storage: &periscopepb.PublicNetworkStorage{}}, nil)
	if cold.Totals.Storage != nil {
		t.Fatalf("storage = %+v without any fresh tier", cold.Totals.Storage)
	}
	hot := uint64(5)
	onlyHot := buildSummary(nil, &periscopepb.GetNetworkLiveStatsResponse{}, &periscopepb.GetPublicNetworkSummaryResponse{Storage: &periscopepb.PublicNetworkStorage{HotBytes: &hot}}, nil)
	if st := onlyHot.Totals.Storage; st == nil || st.HotBytes == nil || *st.HotBytes != 5 || st.ColdBytes != nil {
		t.Fatalf("storage = %+v, want only the hot tier", st)
	}
}

// A series point whose bucket had no storage usage for a tier leaves that
// tier null, so the explorer draws a gap instead of zero bytes.
func TestSummarySeriesOmitsStorageTiersPeriscopeLeftOut(t *testing.T) {
	hot := uint64(7)
	got := buildSummary(nil, &periscopepb.GetNetworkLiveStatsResponse{}, &periscopepb.GetPublicNetworkSummaryResponse{Series: []*periscopepb.PublicNetworkSeriesPoint{
		{Ts: timestamppb.New(time.Unix(0, 0)), StorageHotBytes: &hot},
		{Ts: timestamppb.New(time.Unix(3600, 0))},
	}}, nil)
	first, second := got.Series[0], got.Series[1]
	if first.StorageHotBytes == nil || *first.StorageHotBytes != 7 || first.StorageColdBytes != nil || second.StorageHotBytes != nil || second.StorageColdBytes != nil {
		t.Fatalf("series = %+v %+v, want hot only on the first point and no cold tier", first, second)
	}
}
