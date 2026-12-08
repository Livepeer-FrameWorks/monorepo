package publicnetwork

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakePeriscope struct {
	mu           sync.Mutex
	liveReads    int
	historyReads map[string]int
	clusterIDs   []string
	liveErr      error
	historyErr   error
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

func (f *fakePeriscope) GetPublicNetworkSummary(_ context.Context, clusterIDs []string, window string) (*periscopepb.GetPublicNetworkSummaryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.historyReads == nil {
		f.historyReads = map[string]int{}
	}
	f.historyReads[window]++
	f.clusterIDs = append([]string(nil), clusterIDs...)
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	peak := uint64(7)
	start := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	return &periscopepb.GetPublicNetworkSummaryResponse{
		Window: window, Interval: "1h", Start: timestamppb.New(start), End: timestamppb.New(start.Add(23 * time.Hour)), GeneratedAt: timestamppb.New(start.Add(23 * time.Hour)),
		Clusters: []*periscopepb.PublicNetworkClusterTotals{
			{ClusterId: "media-eu-1", ViewerHours: 10, EgressBytes: 1000, StreamHours: 2, TranscodeSecondsLivepeer: 30, TranscodeSecondsLocal: 5},
			{ClusterId: "media-us-1", ViewerHours: 1.5, EgressBytes: 200, StreamHours: 0.5, TranscodeSecondsLocal: 10},
		},
		UniqueViewers: 12, PeakViewers: &peak, TranscodeSecondsH264: 40,
		Storage:   &periscopepb.PublicNetworkStorage{TotalBytes: 900, VodBytes: 500, ClipBytes: 300, DvrBytes: 100},
		Series:    []*periscopepb.PublicNetworkSeriesPoint{{Ts: timestamppb.New(start), ViewerHours: 11.5, PeakViewers: &peak, EgressBytes: 1200, StorageBytes: 900}},
		Countries: []*periscopepb.PublicNetworkCountry{{CountryCode: "NL", ViewerHours: 11.5, EgressBytes: 1200}},
	}, nil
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
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	topology := &fakeTopology{now: now}
	return New(Config{Periscope: periscope, Topology: topology, Orchestrators: orchestrators, Now: func() time.Time { return now }}), topology
}

func TestSummaryAggregatesPublicClustersOnly(t *testing.T) {
	periscope := &fakePeriscope{}
	svc, _ := newTestService(periscope, func(context.Context) (int, error) { return 17, nil })
	got, err := svc.Summary(context.Background(), "24h")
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
	if got.Totals.StorageBytes == nil || *got.Totals.StorageBytes != 900 || got.Totals.Artifacts == nil || got.Totals.Artifacts.VOD.Bytes != 500 {
		t.Fatalf("storage = %v artifacts = %+v", got.Totals.StorageBytes, got.Totals.Artifacts)
	}
	if len(got.Regions) != 2 || got.Regions[0].Region != "eu" || got.Regions[1].Region != "us" ||
		strings.Join(got.Regions[0].ClusterIDs, ",") != "media-eu-1" || got.Regions[0].Live.Viewers != 40 || got.Regions[1].Totals.TranscodeSeconds != 10 {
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
	for _, key := range []string{`"generated_at"`, `"window":{"name":"24h"`, `"interval":"1h"`, `"livepeer_orchestrators_active":17`, `"unique_viewers":12`, `"peak_viewers":7`, `"transcode_seconds_by_codec":{"h264":40,"hevc":0,"av1":0,"vp9":0}`, `"artifacts":{"vod":{"bytes":500}`, `"country_code":"NL"`} {
		if !strings.Contains(string(body), key) {
			t.Fatalf("summary JSON lacks %s: %s", key, body)
		}
	}
}

func TestSummaryCachesEachPartAcrossVisitors(t *testing.T) {
	periscope := &fakePeriscope{}
	svc, topology := newTestService(periscope, nil)
	for i := 0; i < 5; i++ {
		if _, err := svc.Summary(context.Background(), "24h"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Summary(context.Background(), "7d"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.LiveStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if periscope.liveReads != 1 || topology.listReads != 1 || periscope.historyReads["24h"] != 1 || periscope.historyReads["7d"] != 1 {
		t.Fatalf("live=%d topology=%d history=%v, want one load per part and window", periscope.liveReads, topology.listReads, periscope.historyReads)
	}
}

func TestSummaryOmitsUnavailableOrchestratorsAndFailsOnMissingHistory(t *testing.T) {
	svc, _ := newTestService(&fakePeriscope{}, func(context.Context) (int, error) { return 0, errors.New("observer down") })
	got, err := svc.Summary(context.Background(), "24h")
	if err != nil {
		t.Fatal(err)
	}
	if got.Live.LivepeerOrchestratorsActive != nil {
		t.Fatal("orchestrator counter reported while the observer is unavailable")
	}
	body, _ := json.Marshal(got)
	if strings.Contains(string(body), "livepeer_orchestrators_active") {
		t.Fatalf("absent counter serialized: %s", body)
	}

	failing, _ := newTestService(&fakePeriscope{historyErr: errors.New("clickhouse down")}, nil)
	if _, err := failing.Summary(context.Background(), "24h"); err == nil {
		t.Fatal("summary served without history")
	}
	if _, err := failing.Summary(context.Background(), "1y"); !errors.Is(err, ErrUnknownWindow) {
		t.Fatalf("err = %v, want ErrUnknownWindow", err)
	}
}
