package logic

import (
	"context"
	"testing"
	"time"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

const preserveMessage = "No healthy nodes for cluster; preserving existing DNS"

func preserveWarnings(hook *logrustest.Hook) int {
	count := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel && entry.Message == preserveMessage {
			count++
		}
	}
	return count
}

// A cluster service whose registered nodes are all unhealthy keeps its DNS on
// every reconcile, but warns only when the state begins and once per reminder
// interval after that; the gauge carries the state between warnings and is
// removed once a node is healthy again.
func TestSyncServiceByClusterWarnsOnceWhileNoNodeIsHealthy(t *testing.T) {
	const clusterID = "tenant-unhealthy-state"
	qm := &fakeQuartermasterClient{
		clustersResponse: &quartermasterpb.ListClustersResponse{Clusters: []*quartermasterpb.InfrastructureCluster{{
			ClusterId:   clusterID,
			ClusterType: "edge",
			IsActive:    true,
		}}},
		response: &quartermasterpb.ListHealthyNodesForDNSResponse{},
		responseByCluster: map[string]*quartermasterpb.ListHealthyNodesForDNSResponse{
			clusterID: {TotalNodes: 1, HealthyNodes: 0},
		},
	}
	manager := newTestManager(&fakeCloudflareClient{})
	manager.qmClient = qm
	manager.bunnyClient = &fakeBunnyClient{}
	start := time.Unix(1_800_000_000, 0)
	now := start
	manager.now = func() time.Time { return now }
	hook := logrustest.NewLocal(manager.logger)
	sync := func() {
		t.Helper()
		if _, err := manager.SyncServiceByCluster(context.Background(), "edge-ingest"); err != nil {
			t.Fatalf("SyncServiceByCluster returned error: %v", err)
		}
	}
	gauge := func() float64 {
		return testutil.ToFloat64(dnsWithoutHealthyNodesSince.WithLabelValues(clusterID, "edge-ingest"))
	}

	for range 10 {
		sync()
		now = now.Add(6 * time.Second)
	}
	if got := preserveWarnings(hook); got != 1 {
		t.Fatalf("ten reconciles without a healthy node warned %d times, want 1", got)
	}
	if got := gauge(); got != float64(start.Unix()) {
		t.Fatalf("gauge = %v, want state start %d", got, start.Unix())
	}

	now = start.Add(noHealthyNodesReminderInterval)
	sync()
	if got := preserveWarnings(hook); got != 2 {
		t.Fatalf("reconcile after the reminder interval warned %d times in total, want 2", got)
	}

	qm.response = &quartermasterpb.ListHealthyNodesForDNSResponse{Nodes: []*quartermasterpb.InfrastructureNode{{
		NodeId: "edge-1", ClusterId: clusterID, ExternalIp: strPtr("198.51.100.20"),
	}}}
	sync()
	recovered := false
	for _, entry := range hook.AllEntries() {
		if entry.Message == "Cluster service left the no-healthy-node state" && entry.Level == logrus.InfoLevel {
			recovered = true
		}
	}
	if !recovered {
		t.Fatal("return of a healthy node was not logged")
	}
	if dnsWithoutHealthyNodesSince.DeleteLabelValues(clusterID, "edge-ingest") {
		t.Fatal("gauge kept its labelset after the cluster service recovered")
	}
}

// A cluster service that stays without a healthy node for days, such as a
// self-hosted cluster whose only edge went offline, is warned about when the
// state begins and then at reminder intervals that double up to a day. Each
// reminder counts the reconciles logged at debug since the previous warning,
// and the line that ends the state counts every reconcile spent in it.
func TestNoHealthyNodesRemindersBackOffAndCarryCounts(t *testing.T) {
	const clusterID = "self-hosted-offline"
	qm := &fakeQuartermasterClient{
		clustersResponse: &quartermasterpb.ListClustersResponse{Clusters: []*quartermasterpb.InfrastructureCluster{{
			ClusterId:   clusterID,
			ClusterType: "edge",
			IsActive:    true,
		}}},
		response: &quartermasterpb.ListHealthyNodesForDNSResponse{},
		responseByCluster: map[string]*quartermasterpb.ListHealthyNodesForDNSResponse{
			clusterID: {TotalNodes: 1, HealthyNodes: 0},
		},
	}
	manager := newTestManager(&fakeCloudflareClient{})
	manager.qmClient = qm
	manager.bunnyClient = &fakeBunnyClient{}
	now := time.Unix(1_800_000_000, 0)
	manager.now = func() time.Time { return now }
	hook := logrustest.NewLocal(manager.logger)

	// Production reconciles each service about every two minutes.
	const tick = 2 * time.Minute
	const days = 7
	for elapsed := time.Duration(0); elapsed < days*24*time.Hour; elapsed += tick {
		if _, err := manager.SyncServiceByCluster(context.Background(), "edge-ingest"); err != nil {
			t.Fatalf("SyncServiceByCluster returned error: %v", err)
		}
		now = now.Add(tick)
	}

	var warns []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel && entry.Message == preserveMessage {
			warns = append(warns, entry)
		}
	}
	// 1h, 2h, 4h, 8h and 16h after the state began, then once a day.
	if len(warns) > 12 {
		t.Fatalf("a week without a healthy node warned %d times, want at most 12", len(warns))
	}
	if len(warns) < 2 {
		t.Fatalf("a week without a healthy node warned %d times, want reminders after the first warning", len(warns))
	}
	if _, ok := warns[0].Data["suppressed_reconciles"]; ok {
		t.Fatal("the warning that opens the state carries a suppressed count")
	}
	if got := warns[1].Data["suppressed_reconciles"]; got != int64(time.Hour/tick-1) {
		t.Fatalf("first reminder suppressed_reconciles = %v, want %d", got, int64(time.Hour/tick-1))
	}
	reminderGaps := []time.Duration{}
	for i := 1; i < len(warns); i++ {
		sinceRaw, _ := warns[i].Data["unhealthy_since"].(string)
		if sinceRaw == "" {
			t.Fatalf("reminder %d has no unhealthy_since", i)
		}
		count, ok := warns[i].Data["reconciles"].(int64)
		if !ok || count <= 0 {
			t.Fatalf("reminder %d reconciles = %v, want a positive count", i, warns[i].Data["reconciles"])
		}
		prev, _ := warns[i-1].Data["reconciles"].(int64)
		reminderGaps = append(reminderGaps, time.Duration(count-prev)*tick)
	}
	for i := 1; i < len(reminderGaps); i++ {
		if reminderGaps[i] < reminderGaps[i-1] {
			t.Fatalf("reminder gaps shrink: %v", reminderGaps)
		}
	}
	if final := reminderGaps[len(reminderGaps)-1]; final != noHealthyNodesMaxReminderInterval {
		t.Fatalf("reminder gap after a week = %v, want %v", final, noHealthyNodesMaxReminderInterval)
	}

	qm.response = &quartermasterpb.ListHealthyNodesForDNSResponse{Nodes: []*quartermasterpb.InfrastructureNode{{
		NodeId: "edge-1", ClusterId: clusterID, ExternalIp: strPtr("198.51.100.21"),
	}}}
	if _, err := manager.SyncServiceByCluster(context.Background(), "edge-ingest"); err != nil {
		t.Fatalf("SyncServiceByCluster returned error: %v", err)
	}
	var left *logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == "Cluster service left the no-healthy-node state" {
			left = entry
		}
	}
	if left == nil {
		t.Fatal("return of a healthy node was not logged")
	}
	if got := left.Data["reconciles"]; got != int64(days*24*time.Hour/tick) {
		t.Fatalf("state exit reconciles = %v, want %d", got, int64(days*24*time.Hour/tick))
	}
	dnsWithoutHealthyNodesSince.DeleteLabelValues(clusterID, "edge-ingest")
}

// A cluster that a full sync no longer lists drops its no-healthy-node gauge.
func TestSyncServiceByClusterForgetsUnlistedClusterState(t *testing.T) {
	const clusterID = "tenant-unhealthy-removed"
	qm := &fakeQuartermasterClient{
		clustersResponse: &quartermasterpb.ListClustersResponse{Clusters: []*quartermasterpb.InfrastructureCluster{{
			ClusterId:   clusterID,
			ClusterType: "edge",
			IsActive:    true,
		}}},
		response: &quartermasterpb.ListHealthyNodesForDNSResponse{},
		responseByCluster: map[string]*quartermasterpb.ListHealthyNodesForDNSResponse{
			clusterID: {TotalNodes: 1, HealthyNodes: 0},
		},
	}
	manager := newTestManager(&fakeCloudflareClient{})
	manager.qmClient = qm
	manager.bunnyClient = &fakeBunnyClient{}
	if _, err := manager.SyncServiceByCluster(context.Background(), "edge-ingest"); err != nil {
		t.Fatalf("SyncServiceByCluster returned error: %v", err)
	}
	qm.clustersResponse = &quartermasterpb.ListClustersResponse{}
	if _, err := manager.SyncServiceByCluster(context.Background(), "edge-ingest"); err != nil {
		t.Fatalf("SyncServiceByCluster returned error: %v", err)
	}
	if dnsWithoutHealthyNodesSince.DeleteLabelValues(clusterID, "edge-ingest") {
		t.Fatal("gauge kept its labelset for an unlisted cluster")
	}
}
