package triggers

import (
	"errors"
	"testing"

	"frameworks/api_balancing/internal/blocklistcache"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/ingesterrors"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func blocklistWith(t *testing.T, entries ...blocklist.Entry) *blocklistcache.Cache {
	t.Helper()
	cache := blocklistcache.New(func() blocklistcache.Source { return nil }, nil)
	cache.Store(blocklist.NewSnapshot(entries))
	return cache
}

// A publish from a blocked network is refused before its stream key is
// resolved, and the refusal is counted with reason "blocked" and no tenant.
func TestPublishFromBlockedNetworkIsRefusedAndCounted(t *testing.T) {
	identity := &commodorepb.ValidateStreamKeyResponse{
		Valid: true, TenantId: "5eed0005-7a11-4e5e-8001-5eed0000000a", UserId: "user-1", StreamId: "stream-1", InternalName: "internal-1",
	}
	commodoreClient, cleanup, _ := setupCommodoreClientWithStub(t, identity, nil)
	t.Cleanup(cleanup)
	p := newTestProcessor(t)
	p.commodoreClient = commodoreClient
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.PublisherCIDR, Value: "203.0.113.0/24"}))
	sink := &capturedServiceEvents{}
	p.ingestRefusals = newIngestRefusalRecorder(sink.send, "foghorn-1", p.logger)

	_, abort, err := p.handlePushRewrite(pushRewriteFrom("blocked-attempt", "sk-pirate", "203.0.113.50", "RTMP"))
	if err == nil || !abort {
		t.Fatalf("blocked network publish: abort=%v err=%v, want refused", abort, err)
	}
	ingestErr, ok := errors.AsType[*ingesterrors.IngestError](err)
	if !ok || ingestErr.Code != ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED {
		t.Fatalf("refusal = %v, want INGEST_ERROR_BLOCKED", err)
	}
	if retry, explicit := ingestErr.RetryableOverride(); !explicit || retry {
		t.Fatalf("blocked refusal retry=%v explicit=%v, want terminal", retry, explicit)
	}
	p.ingestRefusals.flush()
	if len(sink.events) != 1 {
		t.Fatalf("sent %d batches, want 1", len(sink.events))
	}
	aggs := sink.events[0].GetIngestRefusalBatch().GetAggregates()
	if len(aggs) != 1 || aggs[0].GetReason() != "blocked" || aggs[0].GetTenantId() != "" || aggs[0].GetIpPrefix() != "203.0.113.0/24" {
		t.Fatalf("aggregates = %v, want one untenanted blocked refusal", aggs)
	}
}

func TestStreamBlockedRejectionMapsToBlockedIngestError(t *testing.T) {
	if got := ingestErrorCodeForStreamKeyRejection(commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED); got != ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED {
		t.Fatalf("STREAM_BLOCKED maps to %v", got)
	}
}

// A push target whose host is blocked is dropped from the activation and
// marked failed; other targets stay.
func TestRetireBlockedPushTargetsDropsBlockedHosts(t *testing.T) {
	p := newTestProcessor(t)
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "pirate-cdn.example"}))
	activation := &ipcpb.ActivatePushTargets{StreamName: "live+internal-1", Targets: []*ipcpb.PushTargetSpec{
		{TargetId: "blocked", TargetUri: "rtmp://ingest.pirate-cdn.example/live/key"},
		{TargetId: "allowed", TargetUri: "rtmp://live.twitch.tv/app/key"},
	}}
	_ = p.retireBlockedPushTargets(control.AdmissionEffect{TenantID: "tenant-1", NodeID: "edge-node-1"}, activation)
	if len(activation.GetTargets()) != 1 || activation.GetTargets()[0].GetTargetId() != "allowed" {
		t.Fatalf("targets = %v, want only the allowed target", activation.GetTargets())
	}
}

// A pull source whose host is blocked is not placed, so no node dials it.
func TestPullFromBlockedSourceHostIsNotPlaced(t *testing.T) {
	p := newTestProcessor(t)
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "pirate-cdn.example"}))
	resp := &commodorepb.ResolvePullSourceByInternalNameResponse{SourceUri: "https://pirate-cdn.example/match.m3u8", TenantId: "tenant-1", StreamId: "stream-1"}
	source, abort, err := p.placeResolvedPullSource(t.Context(), "pull+internal-1", "internal-1", &ipcpb.MistTrigger{NodeId: "edge-node-1"}, resp, localauthority.SourceSnapshot{}, false)
	if err != nil || abort || source != control.OfflineNotPlaced {
		t.Fatalf("blocked pull = %q abort=%v err=%v, want %q", source, abort, err, control.OfflineNotPlaced)
	}
}
