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
