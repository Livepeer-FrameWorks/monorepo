package triggers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func observationFrom(node, cluster, triggerType string) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{TriggerType: triggerType, NodeId: node, ClusterId: &cluster}
}

// Analytics reports that name another tenant's media are dropped unless the
// reporting cluster may serve that tenant.
func TestForeignClusterAnalyticsAreNotForwardedUnderTheStreamOwner(t *testing.T) {
	const internalName = "victim-analytics"
	reports := map[string]struct {
		handle func(*Processor, *ipcpb.MistTrigger) (string, bool, error)
		set    func(*ipcpb.MistTrigger)
	}{
		"storage_lifecycle": {(*Processor).handleStorageLifecycleData, func(m *ipcpb.MistTrigger) {
			name := internalName
			m.TriggerPayload = &ipcpb.MistTrigger_StorageLifecycleData{StorageLifecycleData: &ipcpb.StorageLifecycleData{
				Action: ipcpb.StorageLifecycleData_ACTION_EVICTED, AssetHash: "asset", InternalName: &name,
			}}
		}},
		"dvr_lifecycle": {(*Processor).handleDVRLifecycleData, func(m *ipcpb.MistTrigger) {
			name := internalName
			m.TriggerPayload = &ipcpb.MistTrigger_DvrLifecycleData{DvrLifecycleData: &ipcpb.DVRLifecycleData{DvrHash: "dvr", StreamInternalName: &name}}
		}},
		"PUSH_OUT_START": {(*Processor).handlePushOutStart, func(m *ipcpb.MistTrigger) {
			m.TriggerPayload = &ipcpb.MistTrigger_PushOutStart{PushOutStart: &ipcpb.PushOutStartTrigger{StreamName: "live+" + internalName, PushTarget: "rtmp://target.example/app"}}
		}},
		"STREAM_BUFFER": {(*Processor).handleStreamBuffer, func(m *ipcpb.MistTrigger) {
			m.TriggerPayload = &ipcpb.MistTrigger_StreamBuffer{StreamBuffer: &ipcpb.StreamBufferTrigger{StreamName: "live+" + internalName, BufferState: "FULL"}}
		}},
		"LIVE_TRACK_LIST": {(*Processor).handleLiveTrackList, func(m *ipcpb.MistTrigger) {
			m.TriggerPayload = &ipcpb.MistTrigger_TrackList{TrackList: &ipcpb.StreamTrackListTrigger{StreamName: "live+" + internalName}}
		}},
		"STREAM_LIFECYCLE_UPDATE": {(*Processor).handleStreamLifecycleUpdate, func(m *ipcpb.MistTrigger) {
			m.TriggerPayload = &ipcpb.MistTrigger_StreamLifecycleUpdate{StreamLifecycleUpdate: &ipcpb.StreamLifecycleUpdate{InternalName: internalName, Status: "live"}}
		}},
	}
	for triggerType, report := range reports {
		t.Run(triggerType, func(t *testing.T) {
			p, sends := attributionProcessor(t, internalName)
			useAttributionGate(t, nil, nil)
			forged := observationFrom(foreignNode, foreignCluster, triggerType)
			report.set(forged)
			response, _, err := report.handle(p, forged)
			if err != nil {
				t.Errorf("a refused report must be acknowledged, got %v", err)
			}
			if testutil.ToFloat64(sends.WithLabelValues(control.TriggerTypeLabel(triggerType), "attempt")) != 0 {
				t.Errorf("foreign cluster's %s was forwarded under %s", triggerType, forged.GetTenantId())
			}
			if response != "" {
				t.Errorf("foreign cluster's %s was answered %q", triggerType, response)
			}
			if _, present := state.DefaultManager().GetStreamInstances(internalName)[foreignNode]; present {
				t.Errorf("foreign cluster's %s created an instance of the stream", triggerType)
			}
			if st := state.DefaultManager().GetStreamState(internalName); st != nil && st.NodeID == foreignNode {
				t.Errorf("foreign cluster's %s became the stream's node", triggerType)
			}

			resetSends(sends)
			genuine := observationFrom(victimNode, victimCluster, triggerType)
			report.set(genuine)
			if _, _, err := report.handle(p, genuine); err != nil {
				t.Errorf("%s from the tenant's own cluster: %v", triggerType, err)
			}
			// A lifecycle report is forwarded only by the stream's source.
			if triggerType != "STREAM_LIFECYCLE_UPDATE" && testutil.ToFloat64(sends.WithLabelValues(control.TriggerTypeLabel(triggerType), "attempt")) != 1 {
				t.Errorf("%s from the tenant's own cluster was not forwarded", triggerType)
			}
		})
	}
}

func snapshotFrom(node, cluster string, streams map[string]*ipcpb.StreamData) *ipcpb.MistTrigger {
	report := observationFrom(node, cluster, "NODE_LIFECYCLE_UPDATE")
	report.TriggerPayload = &ipcpb.MistTrigger_NodeLifecycleUpdate{NodeLifecycleUpdate: &ipcpb.NodeLifecycleUpdate{
		NodeId: node, IsHealthy: true, Streams: streams,
	}}
	return report
}

// A node snapshot lists every stream on the node. Listing another tenant's
// stream neither adds viewers to it nor makes the node a source for it; the
// tenant's own cluster, an invited cluster and a cluster whose entitlement
// cannot be read right now all keep reporting.
func TestNodeSnapshotOfAnotherTenantsStreamIsNotApplied(t *testing.T) {
	const internalName = "victim-snapshot"
	listed := func() map[string]*ipcpb.StreamData {
		return map[string]*ipcpb.StreamData{"live+" + internalName: {Total: 5000, Inputs: 1}}
	}
	for _, tc := range []struct {
		name, node, cluster string
		official            string
		peers               []*clusterpeerpb.TenantClusterPeer
		entitlementErr      error
		ingestHeld          bool
		applied             bool
	}{
		{name: "foreign cluster", node: foreignNode, cluster: foreignCluster, official: victimCluster},
		{name: "own cluster", node: victimNode, cluster: victimCluster, official: victimCluster, applied: true},
		{name: "invited cluster", node: foreignNode, cluster: foreignCluster, official: victimCluster, applied: true,
			peers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: foreignCluster}}},
		{name: "publisher admitted before revocation", node: foreignNode, cluster: foreignCluster, official: victimCluster, ingestHeld: true, applied: true},
		{name: "entitlement unreadable", node: victimNode, cluster: victimCluster, entitlementErr: control.ErrTenantEntitlementUnavailable, applied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := attributionProcessor(t, internalName)
			useAttributionGate(t, tc.entitlementErr, func(string, string, string) (bool, error) { return tc.ingestHeld, nil })
			if tc.entitlementErr == nil {
				entitleWithPeers(tc.official, tc.peers)
			}
			if _, _, err := p.handleNodeLifecycleUpdate(snapshotFrom(tc.node, tc.cluster, listed())); err != nil {
				t.Fatal(err)
			}
			instance, present := state.DefaultManager().GetStreamInstances(internalName)[tc.node]
			if present != tc.applied {
				t.Fatalf("instance present=%v (%+v), want %v", present, instance, tc.applied)
			}
		})
	}
}

// A node's file inventory decides where a tenant's artifacts are read from and
// whose hot storage they count as. A node of a cluster that may not serve the
// artifact's tenant cannot add it by listing its hash; copies the cell already
// recorded on the node stay, so their deletion can still be driven.
func TestNodeInventoryOfAnotherTenantsArtifactIsNotApplied(t *testing.T) {
	const own = "own-artifact"
	for _, tc := range []struct {
		name, node, cluster string
		peers               []*clusterpeerpb.TenantClusterPeer
		entitlementErr      error
		held                bool
		queryErr            error
		applied             bool
	}{
		{name: "foreign cluster", node: foreignNode, cluster: foreignCluster},
		{name: "own cluster", node: victimNode, cluster: victimCluster, applied: true},
		{name: "invited cluster", node: foreignNode, cluster: foreignCluster, applied: true,
			peers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: foreignCluster}}},
		{name: "copy recorded before revocation", node: foreignNode, cluster: foreignCluster, held: true, applied: true},
		{name: "entitlement unreadable", node: victimNode, cluster: victimCluster, entitlementErr: control.ErrTenantEntitlementUnavailable, applied: true},
		{name: "owners unreadable", node: foreignNode, cluster: foreignCluster, queryErr: errors.New("database unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := attributionProcessor(t, "unused")
			useAttributionGate(t, tc.entitlementErr, nil)
			if tc.entitlementErr == nil {
				entitleWithPeers(victimCluster, tc.peers)
			}
			mock := installControlDBForTest(t)
			mock.MatchExpectationsInOrder(false)
			query := mock.ExpectQuery("ListReportedArtifactOwners")
			if tc.queryErr != nil {
				query.WillReturnError(tc.queryErr)
			} else {
				query.WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "held"}).AddRow(own, victimTenant, tc.held))
			}
			report := snapshotFrom(tc.node, tc.cluster, nil)
			nu := report.GetNodeLifecycleUpdate()
			nu.ArtifactsReportSeq = 1
			nu.Artifacts = []*ipcpb.StoredArtifact{{ClipHash: own, FilePath: "/clips/own-artifact.mp4", SizeBytes: 1 << 40}}
			if _, _, err := p.handleNodeLifecycleUpdate(report); err != nil {
				t.Fatal(err)
			}
			listed := len(state.DefaultManager().GetNodeState(tc.node).Artifacts) == 1
			if listed != tc.applied {
				t.Fatalf("artifact listed=%v, want %v", listed, tc.applied)
			}
		})
	}
}

// The owner of an artifact comes from its registry, not from the stream name
// a node wrote next to its hash.
func TestReportedStreamNameDoesNotChooseAnArtifactsOwner(t *testing.T) {
	const attackerStream = "attacker-live"
	p, _ := attributionProcessor(t, attackerStream)
	p.streamCache.Set(streamContextCacheKey("live+"+attackerStream), streamContext{TenantID: "attacker-tenant", RequiresAuthKnown: true}, time.Minute)
	sm := state.DefaultManager()
	sm.SetNodeInfo(foreignNode, "https://attacker.example", true, nil, nil, "", "", nil)
	sm.TouchNode(foreignNode, true)
	if err := sm.SetNodeArtifacts(foreignNode, []*ipcpb.StoredArtifact{{ClipHash: "private-artifact", StreamName: "live+" + attackerStream}},
		state.ArtifactReportOrder{Fence: 1, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if _, artifact := sm.FindNodeByArtifactHash("private-artifact"); artifact == nil {
		t.Fatal("fixture artifact is not routable")
	}
	info, _, _ := p.resolveStreamContext(t.Context(), "private-artifact", true)
	if info.TenantID != "" {
		t.Fatalf("a node's inventory made %q the owner of another tenant's artifact", info.TenantID)
	}
}

// A processing job's source URL can carry credentials for the media; a node
// the job is not assigned to does not receive it.
func TestProcessSourceGoesOnlyToTheAssignedNode(t *testing.T) {
	const hash, source = "0123456789abcdef0123456789abcdef", "https://store.example/input.mp4?signature=secret"
	for node, want := range map[string]string{victimNode: source, foreignNode: control.OfflineNotUploaded} {
		p, _ := attributionProcessor(t, "unused")
		mock := installControlDBForTest(t)
		rows := sqlmock.NewRows([]string{"source_url"})
		if node == victimNode {
			rows.AddRow(source)
		}
		mock.ExpectQuery("processing_node_id = ").WithArgs(hash, node).WillReturnRows(rows)
		mock.ExpectQuery("UploadedArtifactFormat").WillReturnError(sql.ErrNoRows)
		got, _, err := p.resolveProcessSource(hash, node)
		if err != nil || got != want {
			t.Fatalf("node %s got %q (%v), want %q", node, got, err, want)
		}
	}
}

type capturedPayload struct{ body string }

func (c *capturedPayload) Match(v driver.Value) bool {
	switch body := v.(type) {
	case []byte:
		if len(body) > len(c.body) {
			c.body = string(body)
		}
	case string:
		if len(body) > len(c.body) {
			c.body = body
		}
	}
	return true
}

// The hourly storage snapshot charges a tenant for the bytes nodes hold for
// it. A node of a cluster that may not serve the tenant adds nothing to it.
func TestStorageSnapshotDoesNotChargeForAForeignNodesClaim(t *testing.T) {
	previous := resolveArtifactOwner
	t.Cleanup(func() { resolveArtifactOwner = previous })
	resolveArtifactOwner = func(context.Context, string) (*control.StreamTarget, error) {
		return &control.StreamTarget{TenantID: victimTenant, ContentType: "clip"}, nil
	}
	for node, cluster := range map[string]string{foreignNode: foreignCluster, victimNode: victimCluster} {
		t.Run(node, func(t *testing.T) {
			p, _ := attributionProcessor(t, "unused")
			p.ownerTenantID = "node-operator"
			useAttributionGate(t, nil, nil)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { artifactoutbox.Init(nil, nil, nil); _ = db.Close() })
			artifactoutbox.Init(db, logging.NewLogger(), nil)
			payload := &capturedPayload{}
			mock.ExpectExec("artifact_event_outbox").WithArgs(payload, payload, payload, payload, payload).WillReturnResult(sqlmock.NewResult(0, 1))

			sm := state.DefaultManager()
			sm.SetNodeInfo(node, "https://"+node, true, nil, nil, "", "", nil)
			sm.SetNodeConnectionInfo(t.Context(), node, "", "", cluster, nil)
			sm.UpdateNodeMetrics(node, struct {
				CPU                  float64
				RAMMax               float64
				RAMCurrent           float64
				UpSpeed              float64
				DownSpeed            float64
				BWLimit              float64
				CapIngest            bool
				CapEdge              bool
				CapStorage           bool
				CapProcessing        bool
				Roles                []string
				StorageCapacityBytes uint64
				StorageUsedBytes     uint64
				ProcessingClasses    map[string]state.ClassCapacity
			}{CapStorage: true})
			sm.TouchNode(node, true)
			if err := sm.SetNodeArtifacts(node, []*ipcpb.StoredArtifact{{ClipHash: "claimed", SizeBytes: 1 << 40}},
				state.ArtifactReportOrder{Fence: 1, Seq: 1}); err != nil {
				t.Fatal(err)
			}
			if err := p.GenerateAndSendStorageSnapshots(); err != nil {
				t.Fatal(err)
			}
			if payload.body == "" {
				t.Fatal("no snapshot was enqueued")
			}
			if charged := strings.Contains(payload.body, victimTenant); charged != (node == victimNode) {
				t.Fatalf("tenant charged=%v for %s: %s", charged, node, payload.body)
			}
		})
	}
}
