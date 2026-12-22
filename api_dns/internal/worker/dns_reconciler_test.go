package worker

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"frameworks/api_dns/internal/logic"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
)

type trackingQMClient struct {
	listClustersCount int
	listBundlesCount  int
}

func (t *trackingQMClient) ListHealthyNodesForDNS(_ context.Context, _ int, _ string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	return nil, errors.New("intentional test stub")
}

func (t *trackingQMClient) ListHealthyNodesForDNSForCluster(_ context.Context, _ int, _ string, _ string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	return nil, errors.New("intentional test stub")
}

func (t *trackingQMClient) ListClusters(_ context.Context, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	t.listClustersCount++
	return &quartermasterpb.ListClustersResponse{}, nil
}

func (t *trackingQMClient) GetCluster(_ context.Context, _ string) (*quartermasterpb.ClusterResponse, error) {
	return &quartermasterpb.ClusterResponse{}, nil
}

func (t *trackingQMClient) ListTLSBundles(_ context.Context, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	t.listBundlesCount++
	return &quartermasterpb.ListTLSBundlesResponse{}, nil
}

func (t *trackingQMClient) ListNodes(_ context.Context, _, _, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	return &quartermasterpb.ListNodesResponse{}, nil
}

func (t *trackingQMClient) ListServiceInstancesByType(_ context.Context, _ string, _ string, _ int32) (*quartermasterpb.ListServiceInstancesByTypeResponse, error) {
	return &quartermasterpb.ListServiceInstancesByTypeResponse{}, nil
}

func (t *trackingQMClient) ListIngressSites(_ context.Context, _ string, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListIngressSitesResponse, error) {
	return &quartermasterpb.ListIngressSitesResponse{}, nil
}

func TestReconciler_CallsSyncServiceByClusterForClusterScopedTypes(t *testing.T) {
	qm := &trackingQMClient{}
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)

	dnsManager := logic.NewDNSManager(nil, qm, logger, "example.com", 60, 60, 5*time.Minute, logic.MonitorConfig{})

	reconciler := NewDNSReconciler(dnsManager, nil, qm, logger, time.Hour, "example.com", "", []string{
		"edge-egress",
		"edge-ingest",
		"edge-storage",
		"edge-processing",
		"foghorn",
		"livepeer-gateway",
		"bridge",
		"chartroom",
	}, 300)

	reconciler.reconcile(context.Background())

	// SyncServiceByCluster calls ListClusters once per cluster-scoped type.
	// edge-egress, edge-ingest, edge-storage, edge-processing, foghorn, and
	// livepeer-gateway trigger it (6 calls). bridge and chartroom do not.
	if qm.listClustersCount != 6 {
		t.Fatalf("expected ListClusters called 6 times (edge-egress, edge-ingest, edge-storage, edge-processing, foghorn, livepeer-gateway), got %d", qm.listClustersCount)
	}
}

type dueCertificatesQM struct {
	fakeScopeQM
	trackingQMClient
	nodes map[string]error // a cluster with a node maps to nil, a failing read to its error
}

func (d *dueCertificatesQM) ListClusters(ctx context.Context, p *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	return d.fakeScopeQM.ListClusters(ctx, p)
}

func (d *dueCertificatesQM) ListTLSBundles(ctx context.Context, clusterID string, p *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	return d.fakeScopeQM.ListTLSBundles(ctx, clusterID, p)
}

func (d *dueCertificatesQM) ListNodes(_ context.Context, clusterID, _, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	err, known := d.nodes[clusterID]
	if err != nil {
		return nil, err
	}
	resp := &quartermasterpb.ListNodesResponse{}
	if known {
		resp.Nodes = []*quartermasterpb.InfrastructureNode{{ClusterId: clusterID}}
	}
	return resp, nil
}

func TestClusterCertificateWaitsForATenantClustersFirstMachine(t *testing.T) {
	cluster := func(id, class, kind string, active bool) *quartermasterpb.InfrastructureCluster {
		return &quartermasterpb.InfrastructureCluster{ClusterId: id, ClusterClass: class, ClusterType: kind, IsActive: active}
	}
	qm := &dueCertificatesQM{
		fakeScopeQM: fakeScopeQM{
			clusterPages: [][]*quartermasterpb.InfrastructureCluster{
				{
					cluster("platform", "platform_official", "edge", true),
					cluster("unused", "tenant_private", "edge", true),
					cluster("unused-market", "third_party_marketplace", "edge", true),
					cluster("node-unreadable", "tenant_private", "edge", true),
				},
				{
					cluster("enrolling", "tenant_private", "edge", true),
					cluster("has-node", "tenant_private", "edge", true),
					cluster("disabled", "tenant_private", "edge", false),
					cluster("central", "", "central", true),
				},
			},
			bundlePages: [][]*quartermasterpb.TLSBundle{{{BundleId: "wildcard", ClusterId: "platform"}}, {{BundleId: "cluster:enrolling", ClusterId: "enrolling"}, {BundleId: "cluster:disabled", ClusterId: "disabled"}}},
		},
		nodes: map[string]error{"has-node": nil, "node-unreadable": errors.New("unavailable")},
	}
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)
	due, err := (&DNSReconciler{qmClient: qm, logger: logger}).clustersDueCertificates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range due {
		got = append(got, c.GetClusterId())
	}
	if want := []string{"platform", "enrolling", "has-node"}; !slices.Equal(got, want) {
		t.Fatalf("clusters due a certificate = %v, want %v", got, want)
	}
	qm.err = errors.New("unavailable")
	if _, err := (&DNSReconciler{qmClient: qm, logger: logger}).clustersDueCertificates(context.Background()); err == nil {
		t.Fatal("an unreadable list was taken for an empty one")
	}
}

func TestUsesBunnyClusterDNSOnlyForEdgeClusters(t *testing.T) {
	if !usesBunnyClusterDNS(&quartermasterpb.InfrastructureCluster{ClusterType: "edge"}) {
		t.Fatal("expected edge cluster to use Bunny DNS")
	}
	if usesBunnyClusterDNS(&quartermasterpb.InfrastructureCluster{ClusterType: "central"}) {
		t.Fatal("expected central cluster to stay out of Bunny DNS")
	}
}

func TestReconciler_DNSDisabledStillReconcilesDesiredTLSBundles(t *testing.T) {
	qm := &trackingQMClient{}
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)

	dnsManager := logic.NewDNSManager(nil, qm, logger, "example.com", 60, 60, 5*time.Minute, logic.MonitorConfig{})
	reconciler := NewDNSReconciler(
		dnsManager,
		logic.NewCertManager(nil),
		qm,
		logger,
		time.Hour,
		"example.com",
		"ops@example.com",
		[]string{"foghorn", "bridge"},
		300,
	)
	reconciler.SetDNSRecordsEnabled(false)

	reconciler.reconcile(context.Background())

	if qm.listClustersCount != 0 {
		t.Fatalf("disabled DNS reconciliation queried clusters %d times", qm.listClustersCount)
	}
	if qm.listBundlesCount != 1 {
		t.Fatalf("desired TLS bundles queried %d times, want 1", qm.listBundlesCount)
	}
}

func TestPrioritizeTLSBundles_WildcardsBeforePhysicalEndpoints(t *testing.T) {
	bundles := []*quartermasterpb.TLSBundle{
		{BundleId: "physical-livepeer-gateway-node-infra-example-com"},
		{BundleId: "apex-example-com"},
		{BundleId: "wildcard-media-eu-example-com"},
		{BundleId: "explicit-custom"},
		{BundleId: "wildcard-media-us-example-com"},
	}

	ordered := prioritizeTLSBundles(bundles)
	got := make([]string, 0, len(ordered))
	for _, bundle := range ordered {
		got = append(got, bundle.GetBundleId())
	}
	want := []string{
		"wildcard-media-eu-example-com",
		"wildcard-media-us-example-com",
		"apex-example-com",
		"explicit-custom",
		"physical-livepeer-gateway-node-infra-example-com",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("bundle order = %v, want %v", got, want)
		}
	}
}
