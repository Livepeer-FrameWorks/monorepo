package triggers

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/url"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// USER_NEW refuses a public viewer of an unverified account's stream and
// admits the owner's preview, whose token the resolved URL carries.
func TestHandleUserNewHoldsUnverifiedAccountToOwnerPreview(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control.SetOwnerPreviewTrust(sharedauthority.TrustSet{"key-1": public})
	t.Cleanup(func() { control.SetOwnerPreviewTrust(nil) })
	owner, err := sharedauthority.SignOwnerPreview(private, "key-1", "tenant-unv", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, query, want string
	}{
		{"public viewer", "", "false"},
		{"owner preview", "?" + mist.OwnerPreviewParam + "=" + url.QueryEscape(owner), "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStateTrigHandlers(t)
			p := minimalProcessorTrigHandlers(t)
			admitViewerPlacementForTest(t, p)
			const internal = "unv-stream"
			p.streamCache.Set(streamContextCacheKey("live+"+internal), streamContext{
				TenantID: "tenant-unv", OriginClusterID: "cluster-origin", MaxViewers: 3,
				RequiresAuthKnown: true, BillingModel: "postpaid", AccountUnverified: true,
			}, time.Minute)
			resp, abort, err := p.handleUserNew(&ipcpb.MistTrigger{
				NodeId: "node-unv", ClusterId: ptrTrigHandlers("test-cluster"), TenantId: ptrTrigHandlers("tenant-unv"),
				TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
					StreamName: "live+" + internal, Connector: "HLS", SessionId: "sess-" + tc.name,
					RequestUrl: "https://edge.example/hls/" + internal + "/index.m3u8" + tc.query,
				}},
			})
			if err != nil || abort || resp != tc.want {
				t.Fatalf("USER_NEW = %q abort=%v err=%v, want %q", resp, abort, err, tc.want)
			}
		})
	}
}

// The trust refusal names tenant_unverified, and a verified account or the
// owner's own token passes.
func TestUnverifiedPlaybackRefusal(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control.SetOwnerPreviewTrust(sharedauthority.TrustSet{"key-1": public})
	t.Cleanup(func() { control.SetOwnerPreviewTrust(nil) })
	owner, err := sharedauthority.SignOwnerPreview(private, "key-1", "tenant-a", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	refusal := control.UnverifiedPlaybackRefusal(true, "tenant-a", "")
	var playback *control.PlaybackRefusal
	if !errors.As(refusal, &playback) || playback.Reason != "tenant_unverified" {
		t.Fatalf("refusal = %v, want tenant_unverified", refusal)
	}
	if control.UnverifiedPlaybackRefusal(false, "tenant-a", "") != nil {
		t.Fatal("a verified account's viewer was refused")
	}
	if control.UnverifiedPlaybackRefusal(true, "tenant-a", owner) != nil {
		t.Fatal("the owner's preview was refused")
	}
	if control.UnverifiedPlaybackRefusal(true, "tenant-b", owner) == nil {
		t.Fatal("tenant-a's owner token admitted tenant-b's stream")
	}
}

// PLAY_REWRITE refuses a public request for an unverified account's stream
// with reason tenant_unverified before any placement, and lets the owner's
// preview through to placement.
func TestPlayRewriteHoldsUnverifiedAccountToOwnerPreview(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control.SetOwnerPreviewTrust(sharedauthority.TrustSet{"key-1": public})
	t.Cleanup(func() { control.SetOwnerPreviewTrust(nil) })
	owner, err := sharedauthority.SignOwnerPreview(private, "key-1", "tenant", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	placed := false
	p, trigger := playRewritePlacementFixture(t, "HLS", func() error { placed = true; return nil })
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, AccountUnverified: true}, time.Minute)
	response, abort, err := p.handlePlayRewrite(trigger)
	if response != "" || !abort || playRewriteRefusalReason(t, err) != "tenant_unverified" {
		t.Fatalf("public request = %q abort=%v err=%v, want a tenant_unverified refusal", response, abort, err)
	}
	if placed {
		t.Fatal("a refused public request reached placement")
	}

	p, trigger = playRewritePlacementFixture(t, "HLS", func() error { placed = true; return nil })
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, AccountUnverified: true}, time.Minute)
	play := trigger.GetPlayRewrite()
	play.RequestUrl += "&" + mist.OwnerPreviewParam + "=" + url.QueryEscape(owner)
	if _, _, err := p.handlePlayRewrite(trigger); err != nil && playRewriteRefusalReason(t, err) == "tenant_unverified" {
		t.Fatalf("owner preview refused as unverified: %v", err)
	}
	if !placed {
		t.Fatal("owner preview did not reach placement")
	}
}
