package federation

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/state"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
)

// A peer drops a stream's source 30 seconds after the last advertisement it received, so a push must carry the
// advertisement of every live stream whatever their number, and the lifecycle refresh queued behind the
// advertisements must not displace them.
func TestPushAdvertisesEveryLiveStreamToASlowPeer(t *testing.T) {
	const streams = 400
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	pm := newTestPeerManager(t, "cluster-a", nil, false)
	pm.pool = newFoghornPoolAdapter(newNoopPool(t))
	out := &capturePeerChannelStream{}
	pm.mu.Lock()
	pm.peers["peer"] = &peerState{connected: true, stream: out, lifecycle: peerAlwaysOn, tenantIDs: []string{"tenant-a"}}
	for i := range streams {
		name := fmt.Sprintf("stream-%03d", i)
		seedFederationNodeAndStream(t, sm, "node-a", name, "tenant-a")
		pm.streamMemberships[name] = StreamPeerMembership{StreamName: name, TenantID: "tenant-a", SourceGeneration: "generation", SourceRevision: 7, Active: true}
	}
	pm.mu.Unlock()
	flush := pm.wireTestWriters()
	pm.pushStreamAds()
	pm.pushStreamAds()
	flush()

	ads, refreshes := map[string]int{}, map[string]int{}
	for _, msg := range out.sent {
		if ad := msg.GetStreamAd(); ad != nil {
			ads[ad.GetInternalName()]++
		}
		if lifecycle := msg.GetStreamLifecycle(); lifecycle != nil {
			refreshes[lifecycle.GetInternalName()]++
		}
	}
	if len(ads) != streams || len(refreshes) != streams {
		t.Fatalf("the peer received the advertisement of %d and the lifecycle refresh of %d of %d live streams", len(ads), len(refreshes), streams)
	}
	if len(out.sent) != 2*streams {
		t.Fatalf("the peer received %d frames for two pushes it had not read yet, want one per stream and kind (%d)", len(out.sent), 2*streams)
	}
}

func lifecycleVersion(stream string, revision int64, live bool) *foghornfederationpb.PeerMessage {
	return &foghornfederationpb.PeerMessage{Payload: &foghornfederationpb.PeerMessage_StreamLifecycle{StreamLifecycle: &foghornfederationpb.StreamLifecycleEvent{
		InternalName: stream, TenantId: "tenant-a", SourceRevision: revision, IsLive: live}}}
}

func adVersion(epoch, revision, timestamp int64, active bool) *foghornfederationpb.PeerMessage {
	return &foghornfederationpb.PeerMessage{Payload: &foghornfederationpb.PeerMessage_StreamAd{StreamAd: &foghornfederationpb.StreamAdvertisement{
		InternalName: "stream", TenantId: "tenant-a", SourceLeaseEpoch: epoch, SourceRevision: revision, Timestamp: timestamp, SourceActive: active}}}
}

func TestMailboxKeepsTheNewestStateOfAStream(t *testing.T) {
	for name, tc := range map[string]struct {
		first, second *foghornfederationpb.PeerMessage
		wantSecond    bool
	}{
		"end replaces live":                       {lifecycleVersion("s", 7, true), lifecycleVersion("s", 7, false), true},
		"late refresh does not undo an end":       {lifecycleVersion("s", 7, false), lifecycleVersion("s", 7, true), false},
		"next publisher replaces an end":          {lifecycleVersion("s", 7, false), lifecycleVersion("s", 8, true), true},
		"end of a replaced publisher is outdated": {lifecycleVersion("s", 8, true), lifecycleVersion("s", 7, false), false},
		"newer advertisement":                     {adVersion(3, 7, 10, true), adVersion(3, 7, 15, true), true},
		"older advertisement":                     {adVersion(3, 7, 15, true), adVersion(3, 7, 10, true), false},
		"withdrawal":                              {adVersion(3, 7, 10, true), adVersion(3, 7, 10, false), true},
		"late advertisement after a withdrawal":   {adVersion(3, 7, 10, false), adVersion(3, 7, 11, true), false},
		"older revision":                          {adVersion(3, 8, 10, true), adVersion(3, 7, 11, true), false},
		"next owner":                              {adVersion(3, 9, 10, true), adVersion(4, 1, 10, true), true},
	} {
		t.Run(name, func(t *testing.T) {
			mailbox := newPeerMailbox()
			mailbox.put(tc.first)
			mailbox.put(tc.second)
			want := tc.first
			if tc.wantSecond {
				want = tc.second
			}
			if got := mailbox.take(); got != want {
				t.Fatalf("mailbox kept %v, want %v", got, want)
			}
			if extra := mailbox.take(); extra != nil {
				t.Fatalf("mailbox held a second version: %v", extra)
			}
		})
	}
}

type failingPeerChannelStream struct{ capturePeerChannelStream }

func (*failingPeerChannelStream) Send(*foghornfederationpb.PeerMessage) error {
	return errors.New("channel closed")
}

// The end of a stream is announced once, so it survives the channel it could not be sent on.
func TestEndOfStreamSurvivesABrokenPeerChannel(t *testing.T) {
	pm := newTestPeerManager(t, "cluster-a", nil, false)
	mailbox := newPeerMailbox()
	mailbox.put(lifecycleVersion("ended", 7, false))
	mailbox.put(lifecycleVersion("live", 7, true))
	mailbox.put(adVersion(3, 7, 10, true))
	ctx, cancel := context.WithCancel(t.Context())
	pm.peerWriteLoop(ctx, "peer", mailbox, &failingPeerChannelStream{}, cancel)
	if ctx.Err() == nil {
		t.Fatal("a failed send left the channel open")
	}
	mailbox.keepRemovals()
	mailbox.retainTenants(func(tenantID string) bool { return tenantID == "tenant-a" })
	if got := mailbox.take().GetStreamLifecycle(); got.GetInternalName() != "ended" || got.GetIsLive() {
		t.Fatalf("frame kept for the next channel = %v, want the end of the stream", got)
	}
	if extra := mailbox.take(); extra != nil {
		t.Fatalf("kept a live frame for the next channel: %v", extra)
	}
}
