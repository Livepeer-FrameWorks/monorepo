package triggers

import (
	"context"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/state"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func playRewriteRefusalReason(t *testing.T, err error) string {
	t.Helper()
	refusal, ok := errors.AsType[*control.PlaybackRefusal](err)
	if !ok {
		return ""
	}
	return refusal.Reason
}

// A denial from the cell's signed authority is a decision about the viewer, so
// Mist must be told it is denied and why, not that the handler is unavailable.
func TestPlayRewriteLocalAuthorityDenialIsARefusalWithItsReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		object func(*mediaauthoritypb.MediaObjectAuthority)
		tenant func(*mediaauthoritypb.TenantAuthority)
		reason string
	}{
		{name: "deleted stream", reason: "stream_deleted", object: func(o *mediaauthoritypb.MediaObjectAuthority) {
			o.Lifecycle = mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_TOMBSTONE
		}},
		{name: "inactive stream", reason: "stream_unavailable", object: func(o *mediaauthoritypb.MediaObjectAuthority) {
			o.Lifecycle = mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE
		}},
		{name: "suspended owner", reason: "owner_suspended", tenant: func(a *mediaauthoritypb.TenantAuthority) {
			a.BillingDecision = mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_SUSPENDED
		}},
		{name: "unpaid owner", reason: "payment_required", tenant: func(a *mediaauthoritypb.TenantAuthority) {
			a.BillingDecision = mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_PAYMENT_REQUIRED
		}},
		{name: "inactive owner", reason: "owner_inactive", tenant: func(a *mediaauthoritypb.TenantAuthority) {
			a.Lifecycle = mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, mock, closeDB, tenantBytes, objectBytes := localAuthorityFixture(t)
			defer closeDB()
			if tc.object != nil {
				objectBytes = remarshalForTest(t, objectBytes, &mediaauthoritypb.MediaObjectAuthority{}, func(m proto.Message) { tc.object(m.(*mediaauthoritypb.MediaObjectAuthority)) })
			}
			if tc.tenant != nil {
				tenantBytes = remarshalForTest(t, tenantBytes, &mediaauthoritypb.TenantAuthority{}, func(m proto.Message) { tc.tenant(m.(*mediaauthoritypb.TenantAuthority)) })
			}
			validUntil := time.Now().Add(time.Hour)
			expectLocalPair(mock, objectBytes, tenantBytes, validUntil, validUntil, true)
			resetStateTrigHandlers(t)
			admitViewerPlacementForTest(t, p)
			trigger := &ipcpb.MistTrigger{NodeId: "edge-node-1", TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
				RequestedStream: "PlaybackKey", ViewerHost: "192.0.2.10", OutputType: "HLS"}}}
			response, abort, err := p.handlePlayRewrite(trigger)
			if response != "" || !abort || err == nil {
				t.Fatalf("denied PLAY_REWRITE = response:%q abort:%v err:%v", response, abort, err)
			}
			if got := playRewriteRefusalReason(t, err); got != tc.reason {
				t.Fatalf("refusal reason = %q (err %v), want %q", got, err, tc.reason)
			}
			if !IsLocalAuthorityDenied(err) {
				t.Fatalf("refusal lost the local denial it came from: %v", err)
			}
		})
	}
}

func remarshalForTest(t *testing.T, payload []byte, message proto.Message, edit func(proto.Message)) []byte {
	t.Helper()
	if err := proto.Unmarshal(payload, message); err != nil {
		t.Fatal(err)
	}
	edit(message)
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func playRewritePlacementFixture(t *testing.T, outputType string, admit func() error) (*Processor, *ipcpb.MistTrigger) {
	t.Helper()
	resetStateTrigHandlers(t)
	p := newTestProcessor(t)
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true}, time.Minute)
	p.SetViewerPlacementAdmission(func(_ context.Context, connection ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
		if err := admit(); err != nil {
			return federation.PlacementAdmissionDecision{}, err
		}
		protocol, err := connection.protocol()
		if err != nil {
			return federation.PlacementAdmissionDecision{}, err
		}
		decision := placementDecisionForTest(connection.TenantID, connection.InternalName, connection.ClusterID, connection.NodeID, protocol, placement.Serve)
		decision.SourceGeneration = "source"
		return decision, nil
	})
	token, err := mist.NewViewerSessionID()
	if err != nil {
		t.Fatal(err)
	}
	trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
		PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: outputType, ViewerHost: "203.0.113.1",
			RequestUrl: "https://edge/hls/stream/index.m3u8?" + mist.ViewerSessionParam + "=" + token}}}
	return p, trigger
}

// Placement that refuses this node, or a connector placement cannot serve, is
// final for the request. Authority that has not arrived and a dependency that is
// briefly unavailable stay retryable.
func TestPlayRewritePlacementDenialIsARefusalButNotReadyStays503(t *testing.T) {
	for _, tc := range []struct {
		name       string
		outputType string
		err        error
		reason     string
	}{
		{name: "policy denial", outputType: "HLS", err: balancer.ErrPlacementAuthorityDenied, reason: "placement_denied"},
		{name: "peer denial", outputType: "HLS", err: status.Error(codes.PermissionDenied, "not permitted"), reason: "placement_denied"},
		{name: "protocol not offered", outputType: "HLS", err: federation.ErrProtocolNotOffered, reason: "protocol_not_offered"},
		{name: "unsupported connector", outputType: "UNKNOWN", reason: "protocol_not_offered"},
		{name: "authority not ready", outputType: "HLS", err: balancer.ErrPlacementAuthorityNotReady},
		{name: "peer unavailable", outputType: "HLS", err: status.Error(codes.Unavailable, "down")},
		{name: "timeout", outputType: "HLS", err: context.DeadlineExceeded},
		{name: "no destination", outputType: "HLS", err: balancer.ErrPlacementUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, trigger := playRewritePlacementFixture(t, tc.outputType, func() error { return tc.err })
			response, abort, err := p.handlePlayRewrite(trigger)
			if response != "" || err == nil {
				t.Fatalf("refused placement returned a source: %q %v", response, err)
			}
			got := playRewriteRefusalReason(t, err)
			if got != tc.reason {
				t.Fatalf("refusal reason = %q (err %v), want %q", got, err, tc.reason)
			}
			if tc.reason != "" && !abort {
				t.Fatal("a placement refusal must abort the request")
			}
		})
	}
}

// A node out of egress capacity refuses the viewer, whether its preparation or
// its start found it. A session ID that already serves another stream does not:
// a viewer changing streams can present it. A bandwidth store that cannot
// answer and a node that is not connected are faults and stay retryable.
func TestPlayRewriteCapacityExhaustedIsARefusalAndStoreErrorIsNot(t *testing.T) {
	t.Run("capacity exhausted", func(t *testing.T) {
		p, trigger := playRewritePlacementFixture(t, "HLS", func() error { return nil })
		sm := state.DefaultManager()
		sm.SetNodeCapacity("node", &ipcpb.NodeBandwidthCapacity{EgressBudgetBytesPerSec: 1, IngressBudgetBytesPerSec: 1})
		response, abort, err := p.handlePlayRewrite(trigger)
		if response != "" || !abort || playRewriteRefusalReason(t, err) != "capacity" {
			t.Fatalf("exhausted node = response:%q abort:%v err:%v, want a capacity refusal", response, abort, err)
		}
	})
	t.Run("session of another stream", func(t *testing.T) {
		p, trigger := playRewritePlacementFixture(t, "HLS", func() error { return nil })
		sm := state.DefaultManager()
		sm.StartVirtualViewerByID(mist.ViewerSessionID(trigger.GetPlayRewrite().GetRequestUrl()), "node", "other-stream", "203.0.113.1")
		response, abort, err := p.handlePlayRewrite(trigger)
		if response == "" || abort || err != nil {
			t.Fatalf("reused session = response:%q abort:%v err:%v, want the viewer admitted", response, abort, err)
		}
	})
	t.Run("capacity exhausted in placement", func(t *testing.T) {
		p, trigger := playRewritePlacementFixture(t, "HLS", func() error { return state.ErrNodeEgressCapacityExhausted })
		response, abort, err := p.handlePlayRewrite(trigger)
		if response != "" || !abort || playRewriteRefusalReason(t, err) != "capacity" {
			t.Fatalf("exhausted node = response:%q abort:%v err:%v, want a capacity refusal", response, abort, err)
		}
	})
	t.Run("node not connected in placement", func(t *testing.T) {
		p, trigger := playRewritePlacementFixture(t, "HLS", func() error { return state.ErrNodeNotConnected })
		if _, abort, err := p.handlePlayRewrite(trigger); err == nil || abort || playRewriteRefusalReason(t, err) != "" {
			t.Fatalf("disconnected node = abort:%v err:%v, want a retryable fault", abort, err)
		}
	})
	t.Run("store error", func(t *testing.T) {
		err := viewerStartError(context.DeadlineExceeded)
		if err == nil || playRewriteRefusalReason(t, err) != "" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("store error = %v, want a retryable fault", err)
		}
	})
}

// Commodore declining to admit a bare stream name is a decision about it, not a
// fault, so the viewer is refused with that answer.
func TestPlayRewriteUnadmittedBareStreamIsARefusal(t *testing.T) {
	oldCommodore := control.CommodoreClient
	control.SetCommodoreClient(nil)
	t.Cleanup(func() { control.SetCommodoreClient(oldCommodore) })
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
	t.Cleanup(cleanup)
	unadmitted := &commodorepb.ResolveStreamContextResponse{Admitted: false, AdmissionReason: "Tenant account is suspended", InternalName: "bare-stream", TenantId: "tenant"}
	stub.resolveStreamContextByKey = map[string]*commodorepb.ResolveStreamContextResponse{
		"playback_id:bare-stream": unadmitted, "internal_name:bare-stream": unadmitted,
	}
	p := newTestProcessor(t)
	p.commodoreClient = commodoreClient
	admitViewerPlacementForTest(t, p)
	response, abort, err := p.handlePlayRewrite(&ipcpb.MistTrigger{NodeId: "edge", TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
		RequestedStream: "bare-stream", ViewerHost: "192.0.2.10", OutputType: "HLS"}}})
	if response != "" || !abort || playRewriteRefusalReason(t, err) != "stream_unavailable" {
		t.Fatalf("unadmitted stream = response:%q abort:%v err:%v, want a stream_unavailable refusal", response, abort, err)
	}
}

func TestPlayRewriteRechecksDeletionWhenTheSourceDisappears(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		p, mock, closeDB, tenant, active := localAuthorityFixture(t)
		defer closeDB()
		resetStateTrigHandlers(t)
		now := time.Now().Add(time.Hour)
		expectLocalPair(mock, active, tenant, now, now, true)
		asked := recordFetches(p)
		mock.ExpectQuery("BeginMediaAuthorityConfirmation").WillReturnRows(sqlmock.NewRows([]string{"started_at"}).AddRow(time.Now()))
		current := active
		if deleted {
			current = remarshalForTest(t, active, &mediaauthoritypb.MediaObjectAuthority{}, func(m proto.Message) {
				m.(*mediaauthoritypb.MediaObjectAuthority).Lifecycle = mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_TOMBSTONE
			})
		}
		expectLocalPair(mock, current, tenant, now, now, true)
		p.SetViewerPlacementAdmission(func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
			return federation.PlacementAdmissionDecision{}, &federation.NoSourcePathError{ClusterID: "cluster-a", NodeID: "edge-node-1"}
		})
		trigger := &ipcpb.MistTrigger{NodeId: "edge-node-1", ClusterId: ptrTrigHandlers("cluster-a"),
			TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
				RequestedStream: "PlaybackKey", ViewerHost: "192.0.2.10", OutputType: "HLS"}}}
		response, abort, err := p.handlePlayRewrite(trigger)
		if response != "" || err == nil || abort != deleted || (playRewriteRefusalReason(t, err) == "stream_deleted") != deleted {
			t.Fatalf("deleted=%t got response=%q abort=%t err=%v", deleted, response, abort, err)
		}
		if got := asked(); len(got) != 1 || got[0].AuthorityID == "" {
			t.Fatalf("expected one refresh by authority ID, got %+v", got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}
