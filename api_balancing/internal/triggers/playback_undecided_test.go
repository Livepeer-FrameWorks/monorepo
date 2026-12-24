package triggers

import (
	"context"
	"database/sql"
	"net"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// unreachableCommodoreForTest is a Commodore client whose address has no
// listener, so every call fails as unavailable.
func unreachableCommodoreForTest(t *testing.T) *commodore.GRPCClient {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	client, err := commodore.NewGRPCClient(commodore.GRPCConfig{GRPCAddr: address, Logger: logging.Logger(logrus.New()), AllowInsecure: true, ServiceToken: "test-commodore-service-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	previous := control.CommodoreClient
	control.SetCommodoreClient(client)
	t.Cleanup(func() { control.SetCommodoreClient(previous) })
	return client
}

// With the cell's projection unusable and Commodore unreachable, Foghorn has no
// basis for a decision of its own: the edge may use the grant it holds.
func TestPlayRewriteCommodoreUnreachableAnswersUseGrant(t *testing.T) {
	p, mock, closeDB, _, _ := localAuthorityFixture(t)
	defer closeDB()
	for range 4 {
		mock.ExpectQuery(localAuthorityPairQuery).WillReturnError(sql.ErrConnDone)
	}
	p.SetCommodoreClient(unreachableCommodoreForTest(t))
	resetStateTrigHandlers(t)
	admitViewerPlacementForTest(t, p)
	response, _, err := p.handlePlayRewrite(&ipcpb.MistTrigger{NodeId: "edge-node-1", TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
		RequestedStream: "PlaybackKey", ViewerHost: "192.0.2.10", OutputType: "HLS"}}})
	if response != "" || !playbackUndecided(err) {
		t.Fatalf("PLAY_REWRITE with Commodore unreachable = response:%q err:%v, want use-grant", response, err)
	}
}

// A Commodore that does not answer spends the request's whole time. The edge
// waits only a little longer than that, so the use-grant answer must leave at
// the deadline, whatever the cell's caches still know about the stream.
func TestPlayRewriteUnansweredCommodoreAnswersUseGrantBeforeTheEdgeGivesUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached bool
	}{{"stream not in the registry", false}, {"stale registry entry", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p, mock, closeDB, _, _ := localAuthorityFixture(t)
			defer closeDB()
			for range 4 {
				mock.ExpectQuery(localAuthorityPairQuery).WillReturnError(sql.ErrConnDone)
			}
			client := unreachableCommodoreForTest(t)
			p.SetCommodoreClient(client)
			resetStateTrigHandlers(t)
			admitViewerPlacementForTest(t, p)
			previous := control.StreamRegistryInstance
			registry := control.NewStreamRegistry(client, "cluster", time.Nanosecond)
			control.StreamRegistryInstance = registry
			t.Cleanup(func() { control.StreamRegistryInstance = previous })
			if tc.cached {
				registry.UpsertLocalSource(control.StreamEntry{StreamID: "stream-id", TenantID: "tenant", PlaybackID: "PlaybackKey",
					InternalName: "stream-internal", RuntimeName: "live+stream-internal", RequiresAuthKnown: true})
			}
			started := time.Now()
			response, _, err := p.handlePlayRewrite(&ipcpb.MistTrigger{NodeId: "edge-node-1", TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
				RequestedStream: "PlaybackKey", ViewerHost: "192.0.2.10", OutputType: "HLS"}}})
			if took := time.Since(started); took >= mist.PublisherResponseTimeout {
				t.Errorf("answered after %s, the edge waits %s", took.Round(time.Millisecond), mist.PublisherResponseTimeout)
			}
			if response != "" || !playbackUndecided(err) {
				t.Fatalf("PLAY_REWRITE = response:%q err:%v, want use-grant", response, err)
			}
		})
	}
}

// A runtime name whose resolver call fails is a fault on Foghorn's side, not a
// stream that does not exist: answering "unresolved" denies the viewer for good.
func TestPlayRewritePrefixedNameResolverFaultIsNotUnresolved(t *testing.T) {
	p := newTestProcessor(t)
	p.SetCommodoreClient(unreachableCommodoreForTest(t))
	resetStateTrigHandlers(t)
	admitViewerPlacementForTest(t, p)
	response, _, err := p.handlePlayRewrite(&ipcpb.MistTrigger{NodeId: "edge-node-1", TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
		RequestedStream: "live+stream-internal", ViewerHost: "192.0.2.10", OutputType: "HLS"}}})
	if response != "" || err == nil {
		t.Fatalf("resolver fault = response:%q err:%v, want an error rather than the unresolved denial", response, err)
	}
	if !playbackUndecided(err) {
		t.Fatalf("resolver fault = %v, want use-grant", err)
	}
}

// Billing that cannot be read is not a fault the grant may cover: the grant
// has not learned of a suspension Foghorn cannot see right now either.
func TestPlayRewriteBillingUnavailableStays503(t *testing.T) {
	p, trigger := playRewritePlacementFixture(t, "HLS", func() error { return nil })
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", RequiresAuthKnown: true}, time.Minute)
	response, abort, err := p.handlePlayRewrite(trigger)
	if response != "" || err == nil || abort {
		t.Fatalf("billing unavailable = response:%q abort:%v err:%v, want a retryable error", response, abort, err)
	}
	if playbackUndecided(err) || isPlaybackRefusal(err) {
		t.Fatalf("billing unavailable = %v, want neither use-grant nor a refusal", err)
	}
}

func userNewTriggerForTest() *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{NodeId: "node", ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
		StreamName: "live+stream", Connector: "HLS", RequestUrl: "https://edge/hls/live+stream/index.m3u8", SessionId: "mist-session", Host: "203.0.113.1"}}}
}

// A policy Foghorn cannot fetch is its own fault, so the edge's grant, which
// carries the policy, may decide the session.
func TestUserNewPolicyErrorAnswersUseGrant(t *testing.T) {
	resetStateTrigHandlers(t)
	p := newTestProcessor(t)
	p.SetCommodoreClient(unreachableCommodoreForTest(t))
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid"}, time.Minute)
	admitViewerPlacementForTest(t, p)
	response, _, err := p.handleUserNew(userNewTriggerForTest())
	if !playbackUndecided(err) {
		t.Fatalf("USER_NEW with the policy unreadable = response:%q err:%v, want use-grant", response, err)
	}
}

// A stream context Foghorn cannot read is its own fault; a stream that does not
// exist stays a denial.
func TestUserNewStreamContextFaultAnswersUseGrant(t *testing.T) {
	resetStateTrigHandlers(t)
	p := newTestProcessor(t)
	p.SetCommodoreClient(unreachableCommodoreForTest(t))
	admitViewerPlacementForTest(t, p)
	response, _, err := p.handleUserNew(userNewTriggerForTest())
	if !playbackUndecided(err) {
		t.Fatalf("USER_NEW with the stream context unreadable = response:%q err:%v, want use-grant", response, err)
	}
	if count := state.DefaultTenantCapacity().CountViewers("tenant"); count != 0 {
		t.Fatalf("undecided session took tenant capacity: %d", count)
	}
}
