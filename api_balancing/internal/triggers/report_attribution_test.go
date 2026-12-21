package triggers

import (
	"context"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const (
	victimTenant   = "tenant-victim"
	victimCluster  = "cluster-victim"
	foreignCluster = "attacker-private-cluster"
	foreignNode    = "attacker-edge"
	victimNode     = "victim-edge"
)

// useAttributionGate restores the production gate. The tenant's entitlement
// names only its official cluster unless entitlementErr says it cannot be read;
// ingestHeld is the ingest-session evidence.
func useAttributionGate(t *testing.T, entitlementErr error, ingestHeld func(tenant, internal, node string) (bool, error)) {
	t.Helper()
	prevGate, prevEntitlement, prevIngest := attributeNodeReport, tenantClusterEntitlement, ingestSessionHeldOnNode
	t.Cleanup(func() {
		attributeNodeReport, tenantClusterEntitlement, ingestSessionHeldOnNode = prevGate, prevEntitlement, prevIngest
	})
	attributeNodeReport = (*Processor).attributeReport
	entitleOnly(victimCluster, entitlementErr)
	if ingestHeld == nil {
		ingestHeld = func(string, string, string) (bool, error) { return false, nil }
	}
	ingestSessionHeldOnNode = func(_ context.Context, tenant, internal, node string) (bool, error) {
		return ingestHeld(tenant, internal, node)
	}
}

func entitleOnly(official string, err error) {
	tenantClusterEntitlement = func(_ context.Context, tenantID string) (string, []*clusterpeerpb.TenantClusterPeer, error) {
		if err != nil {
			return "", nil, err
		}
		if tenantID != victimTenant {
			return "", nil, control.ErrTenantEntitlementUnavailable
		}
		return official, nil, nil
	}
}

func entitleWithPeers(official string, peers []*clusterpeerpb.TenantClusterPeer) {
	tenantClusterEntitlement = func(context.Context, string) (string, []*clusterpeerpb.TenantClusterPeer, error) {
		return official, peers, nil
	}
}

func attributionProcessor(t *testing.T, internalName string) (*Processor, *prometheus.CounterVec) {
	t.Helper()
	resetStateTrigHandlers(t)
	p := newTestProcessor(t)
	p.viewerClusterAccess = control.ClusterServeAccessibleForTenantEnvelope
	sends := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "decklog_trigger_sends_total"}, []string{"trigger_type", "status"})
	p.SetMetrics(&ProcessorMetrics{DecklogTriggerSends: sends})
	p.streamCache.Set(streamContextCacheKey("live+"+internalName), streamContext{TenantID: victimTenant, StreamID: "victim-stream-id"}, time.Minute)
	return p, sends
}

// forwardedFor reports whether the handler sent the report to Decklog (the
// analytics and billing pipeline) under the tenant. The test processor has no
// Decklog client, so a forwarded durable report returns ErrTriggerPublish.
func forwardedFor(t *testing.T, sends *prometheus.CounterVec, trigger *ipcpb.MistTrigger, err error, tenant string) bool {
	t.Helper()
	attempted := testutil.ToFloat64(sends.WithLabelValues(trigger.GetTriggerType(), "attempt")) > 0
	if attempted && !errors.Is(err, control.ErrTriggerPublish) {
		t.Fatalf("forwarded report returned %v", err)
	}
	if !attempted && err != nil {
		t.Fatalf("report that was not forwarded returned %v", err)
	}
	return attempted && trigger.GetTenantId() == tenant
}

func resetSends(sends *prometheus.CounterVec) { sends.Reset() }

func userEndFrom(node, cluster, internalName, session string) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{
		TriggerType: "USER_END", NodeId: node, ClusterId: &cluster,
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
			SessionId: session, StreamName: "live+" + internalName, Connector: "HLS",
			Duration: 3600, DownBytes: 50 << 30,
		}},
	}
}

func streamEndFrom(node, cluster, internalName string) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: node, ClusterId: &cluster,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: &ipcpb.StreamEndTrigger{StreamName: "live+" + internalName}},
	}
}

func billingFrom(node, cluster, internalName string) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{
		TriggerType: "LIVEPEER_SEGMENT_COMPLETE", NodeId: node, ClusterId: &cluster,
		TriggerPayload: &ipcpb.MistTrigger_ProcessBilling{ProcessBilling: &ipcpb.ProcessBillingEvent{
			StreamName: "live+" + internalName, ProcessType: "Livepeer", DurationMs: 3_600_000,
		}},
	}
}

// A node in another tenant's self-hosted cluster names the victim's stream in
// its viewer, stream-end and transcode reports. None of them reaches the
// pipeline under the victim; the same reports from the victim's own cluster do.
func TestForeignClusterReportsAreNotAttributedToStreamOwner(t *testing.T) {
	const internalName = "victim-live"

	t.Run("USER_END", func(t *testing.T) {
		p, sends := attributionProcessor(t, internalName)
		useAttributionGate(t, nil, nil)
		forged := userEndFrom(foreignNode, foreignCluster, internalName, "forged-session")
		_, _, err := p.handleUserEnd(forged)
		if forwardedFor(t, sends, forged, err, victimTenant) {
			t.Fatalf("foreign cluster's USER_END was billed to %s", victimTenant)
		}
		genuine := userEndFrom(victimNode, victimCluster, internalName, "genuine-session")
		_, _, err = p.handleUserEnd(genuine)
		if !forwardedFor(t, sends, genuine, err, victimTenant) {
			t.Fatal("USER_END from the tenant's own cluster was not forwarded")
		}
	})

	t.Run("STREAM_END", func(t *testing.T) {
		p, _ := attributionProcessor(t, internalName)
		useAttributionGate(t, nil, nil)
		forged := streamEndFrom(foreignNode, foreignCluster, internalName)
		if _, _, err := p.handleStreamEnd(forged); err != nil {
			t.Fatalf("refused STREAM_END must be acknowledged, got %v", err)
		}
		if forged.GetStreamEnd().NodeId != nil {
			t.Fatalf("foreign cluster's STREAM_END was processed for %s: %+v", victimTenant, forged.GetStreamEnd())
		}
	})

	t.Run("PROCESS_BILLING", func(t *testing.T) {
		p, sends := attributionProcessor(t, internalName)
		useAttributionGate(t, nil, nil)
		forged := billingFrom(foreignNode, foreignCluster, internalName)
		_, _, err := p.handleProcessBilling(forged)
		if forwardedFor(t, sends, forged, err, victimTenant) || forged.GetProcessBilling().GetTenantId() == victimTenant {
			t.Fatalf("foreign cluster's transcode sample was billed to %s", victimTenant)
		}
		genuine := billingFrom(victimNode, victimCluster, internalName)
		_, _, err = p.handleProcessBilling(genuine)
		if !forwardedFor(t, sends, genuine, err, victimTenant) || genuine.GetProcessBilling().GetTenantId() != victimTenant {
			t.Fatalf("billing sample from the tenant's own cluster was not billed: %+v", genuine.GetProcessBilling())
		}
	})
}

// A viewer admitted while the cluster had access keeps its USER_END billed
// after the cluster loses access; a session the node was never admitted for
// is still refused.
func TestRevokedClusterStillReportsSessionsAdmittedBeforeRevocation(t *testing.T) {
	const internalName = "revoked-live"
	p, sends := attributionProcessor(t, internalName)
	admitViewerPlacementForTest(t, p)
	rememberVerifiedForTest(p, victimTenant)
	p.streamCache.Set(streamContextCacheKey("live+"+internalName), streamContext{
		TenantID: victimTenant, StreamID: "victim-stream-id", OfficialClusterID: victimCluster, RequiresAuthKnown: true,
	}, time.Minute)
	connect := &ipcpb.MistTrigger{
		TriggerType: "USER_NEW", NodeId: victimNode, ClusterId: ptrTrigHandlers(victimCluster),
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
			StreamName: "live+" + internalName, Connector: "HLS",
			RequestUrl: "https://edge.example/hls/" + internalName + "/index.m3u8", SessionId: "admitted-session",
		}},
	}
	if resp, _, err := p.handleUserNew(connect); err != nil || resp != "true" {
		t.Fatalf("viewer on the tenant's cluster was not admitted: %q %v", resp, err)
	}

	useAttributionGate(t, nil, nil)
	entitleOnly("cluster-after-revocation", nil)

	admitted := userEndFrom(victimNode, victimCluster, internalName, "admitted-session")
	_, _, err := p.handleUserEnd(admitted)
	if !forwardedFor(t, sends, admitted, err, victimTenant) {
		t.Fatal("USER_END of a session admitted before revocation was not billed")
	}
	resetSends(sends)
	unadmitted := userEndFrom(victimNode, victimCluster, internalName, "never-admitted")
	_, _, err = p.handleUserEnd(unadmitted)
	if forwardedFor(t, sends, unadmitted, err, victimTenant) {
		t.Fatal("revoked cluster's USER_END for a session never admitted was billed")
	}
}

// A publisher's ingest session on the node vouches for its transcode samples
// after the cluster loses access; it does not vouch for another stream.
func TestRevokedClusterStillBillsTranscodeOfItsAdmittedIngest(t *testing.T) {
	const internalName = "ingest-live"
	p, sends := attributionProcessor(t, internalName)
	useAttributionGate(t, nil, func(tenant, internal, node string) (bool, error) {
		return tenant == victimTenant && internal == internalName && node == foreignNode, nil
	})
	sample := billingFrom(foreignNode, foreignCluster, internalName)
	_, _, err := p.handleProcessBilling(sample)
	if !forwardedFor(t, sends, sample, err, victimTenant) {
		t.Fatal("transcode of an admitted ingest was not billed after revocation")
	}

	resetSends(sends)
	p.streamCache.Set(streamContextCacheKey("live+other-live"), streamContext{TenantID: victimTenant}, time.Minute)
	other := billingFrom(foreignNode, foreignCluster, "other-live")
	_, _, err = p.handleProcessBilling(other)
	if forwardedFor(t, sends, other, err, victimTenant) {
		t.Fatal("an ingest session of one stream vouched for another")
	}
}

// An entitled node cannot move a tenant's usage onto another of its streams
// by naming that stream on the envelope or in the billing payload.
func TestNodeAssertedStreamIDDoesNotRelabelUsage(t *testing.T) {
	const internalName = "relabel-live"
	p, sends := attributionProcessor(t, internalName)
	useAttributionGate(t, nil, nil)

	end := userEndFrom(victimNode, victimCluster, internalName, "relabel-session")
	end.StreamId = ptrTrigHandlers("cheaper-stream-id")
	_, _, err := p.handleUserEnd(end)
	if !forwardedFor(t, sends, end, err, victimTenant) || end.GetStreamId() != "victim-stream-id" || end.GetViewerDisconnect().GetStreamId() != "victim-stream-id" {
		t.Fatalf("USER_END kept the node's stream label: envelope %q payload %q", end.GetStreamId(), end.GetViewerDisconnect().GetStreamId())
	}

	sample := billingFrom(victimNode, victimCluster, internalName)
	sample.StreamId = ptrTrigHandlers("cheaper-stream-id")
	sample.GetProcessBilling().StreamId = ptrTrigHandlers("cheaper-stream-id")
	_, _, err = p.handleProcessBilling(sample)
	if !forwardedFor(t, sends, sample, err, victimTenant) || sample.GetProcessBilling().GetStreamId() != "victim-stream-id" {
		t.Fatalf("billing sample kept the node's stream label %q", sample.GetProcessBilling().GetStreamId())
	}
}

// When neither the cell's signed authority nor Quartermaster can answer, a
// durable report is returned as retryable so Helmsman keeps it in its WAL; it
// is neither dropped nor attributed unchecked.
func TestUnverifiableEntitlementDefersDurableReports(t *testing.T) {
	const internalName = "outage-live"
	p, sends := attributionProcessor(t, internalName)
	useAttributionGate(t, control.ErrTenantEntitlementUnavailable, nil)

	end := userEndFrom(victimNode, victimCluster, internalName, "outage-session")
	if _, _, err := p.handleUserEnd(end); !errors.Is(err, control.ErrTenantEntitlementUnavailable) {
		t.Fatalf("USER_END during an entitlement outage was not deferred: %v", err)
	}
	sample := billingFrom(victimNode, victimCluster, internalName)
	if _, _, err := p.handleProcessBilling(sample); !errors.Is(err, control.ErrTenantEntitlementUnavailable) {
		t.Fatalf("billing sample during an entitlement outage was not deferred: %v", err)
	}
	if got := testutil.ToFloat64(sends.WithLabelValues("USER_END", "attempt")) + testutil.ToFloat64(sends.WithLabelValues("LIVEPEER_SEGMENT_COMPLETE", "attempt")); got != 0 {
		t.Fatalf("deferred reports were forwarded %v times", got)
	}

	// Session evidence that can be read still decides during the outage.
	if err := state.DefaultTenantCapacity().RecordViewerAdmission(context.Background(), victimTenant, victimNode, "admitted-before-outage"); err != nil {
		t.Fatal(err)
	}
	bound := userEndFrom(victimNode, victimCluster, internalName, "admitted-before-outage")
	_, _, err := p.handleUserEnd(bound)
	if !forwardedFor(t, sends, bound, err, victimTenant) {
		t.Fatal("admitted session's USER_END was not billed during the outage")
	}

	// The retry Helmsman sends once the entitlement answers is billed.
	entitleOnly(victimCluster, nil)
	retried := userEndFrom(victimNode, victimCluster, internalName, "outage-session")
	_, _, err = p.handleUserEnd(retried)
	if !forwardedFor(t, sends, retried, err, victimTenant) {
		t.Fatal("retried USER_END was not billed once entitlement answered")
	}
}

// Storage placement picks DVR and VOD storage nodes under the serve predicate,
// so their process samples are judged by it; publisher and processing-job
// samples need a cluster the tenant's media may run on.
func TestProcessReportScopeFollowsWhereTheProcessRuns(t *testing.T) {
	for name, want := range map[string]reportScope{
		"live+stream": reportRun, "pull+stream": reportRun, "stream": reportRun, "processing+hash": reportRun,
		"dvr+hash": reportServe, "vod+hash": reportServe,
	} {
		if got := processReportScope(name); got != want {
			t.Fatalf("%s: got %s want %s", name, got, want)
		}
	}
}

// A processing job or rolling DVR recording Foghorn assigned to a node vouches
// for that node's process samples after its cluster loses the tenant's grant;
// the assignment of one artifact does not vouch for another.
func TestRevokedClusterStillBillsArtifactJobsAssignedToIt(t *testing.T) {
	const jobTenant = "5f0c1e2a-8a39-4f0e-9a43-3f1d2a7c9b10"
	for _, tc := range []struct {
		name, runtime, other, table, key, otherKey string
	}{
		{"processing", "processing+0123456789abcdef0123456789abcdef", "processing+fedcba9876543210fedcba9876543210", "foghorn.processing_jobs", "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"},
		{"dvr", "dvr+dvr-internal", "dvr+other-dvr", "foghorn.artifacts", "dvr-internal", "other-dvr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sends := attributionProcessor(t, "unused")
			useAttributionGate(t, nil, nil)
			tenantClusterEntitlement = func(context.Context, string) (string, []*clusterpeerpb.TenantClusterPeer, error) {
				return "cluster-after-revocation", nil, nil
			}
			mock := installControlDBForTest(t)
			for _, runtime := range []string{tc.runtime, tc.other} {
				p.streamCache.Set(streamContextCacheKey(runtime), streamContext{TenantID: jobTenant}, time.Minute)
			}
			mock.MatchExpectationsInOrder(false)
			mock.ExpectQuery(tc.table).WithArgs(jobTenant, tc.key, foreignNode).
				WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(true))
			mock.ExpectQuery(tc.table).WithArgs(jobTenant, tc.otherKey, foreignNode).
				WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(false))

			sample := billingFrom(foreignNode, foreignCluster, "unused")
			sample.GetProcessBilling().StreamName = tc.runtime
			_, _, err := p.handleProcessBilling(sample)
			if !forwardedFor(t, sends, sample, err, jobTenant) {
				t.Fatalf("%s sample from the node assigned the job was not billed after revocation: %v", tc.runtime, err)
			}

			resetSends(sends)
			other := billingFrom(foreignNode, foreignCluster, "unused")
			other.GetProcessBilling().StreamName = tc.other
			_, _, err = p.handleProcessBilling(other)
			if forwardedFor(t, sends, other, err, jobTenant) {
				t.Fatalf("the job of one artifact vouched for %s", tc.other)
			}
		})
	}
}
