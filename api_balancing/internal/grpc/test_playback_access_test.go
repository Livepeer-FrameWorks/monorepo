package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

type webhookPolicyCommodore struct {
	commodoreIngestFake
}

func (*webhookPolicyCommodore) ResolvePlaybackPolicy(_ context.Context, req *commodorepb.ResolvePlaybackPolicyRequest) (*commodorepb.ResolvePlaybackPolicyResponse, error) {
	return &commodorepb.ResolvePlaybackPolicyResponse{Type: "webhook",
		WebhookPolicy: &commodorepb.PlaybackWebhookPolicy{Url: "https://127.0.0.1:9/access", SecretPt: "s"}}, nil
}

func testAccess(t *testing.T, s *FoghornGRPCServer, tenant string, fire bool) string {
	t.Helper()
	resp, err := s.TestPlaybackAccess(t.Context(), &foghorncontrolpb.TestPlaybackAccessRequest{TenantId: tenant, InternalName: "stream", FireWebhook: fire})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetAllowed() {
		t.Fatalf("a refused destination allowed the viewer: %v", resp)
	}
	return resp.GetReason()
}

// The tester makes a request to an address the tenant chose and reports its
// status and timing, so each tenant has a limited number of calls per hour,
// counted across the cell's replicas.
func TestPlaybackAccessWebhookTestsAreLimitedPerTenant(t *testing.T) {
	startCommodoreIngestFake(t, &webhookPolicyCommodore{})
	mr := miniredis.RunT(t)
	store := state.NewRedisStateStore(goredis.NewClient(&goredis.Options{Addr: mr.Addr()}), "cell-1")
	for name, replicas := range map[string][]*FoghornGRPCServer{
		"redis":         {{logger: logging.NewLogger(), redisStore: store}, {logger: logging.NewLogger(), redisStore: store}},
		"without redis": {{logger: logging.NewLogger()}},
	} {
		t.Run(name, func(t *testing.T) {
			for i := range playbackWebhookTestsPerHour {
				if got := testAccess(t, replicas[i%len(replicas)], "tenant-a", true); got != "webhook-blocked-ssrf" {
					t.Fatalf("call %d: reason %q, want the webhook to be called", i+1, got)
				}
			}
			for _, s := range replicas {
				if got := testAccess(t, s, "tenant-a", true); got != "webhook-test-rate-limited" {
					t.Fatalf("over the limit: reason %q, want webhook-test-rate-limited", got)
				}
				if got := testAccess(t, s, "tenant-a", false); got != "webhook-test-skipped" {
					t.Fatalf("a test without a request: reason %q, want webhook-test-skipped", got)
				}
				if got := testAccess(t, s, "tenant-b", true); got != "webhook-blocked-ssrf" {
					t.Fatalf("another tenant: reason %q, want the webhook to be called", got)
				}
			}
		})
	}
	mr.FastForward(playbackWebhookTestWindow)
	if got := testAccess(t, &FoghornGRPCServer{logger: logging.NewLogger(), redisStore: store}, "tenant-a", true); got != "webhook-blocked-ssrf" {
		t.Fatalf("after the window: reason %q, want the webhook to be called", got)
	}
	mr.Close()
	if got := testAccess(t, &FoghornGRPCServer{logger: logging.NewLogger(), redisStore: store}, "tenant-c", true); got != "webhook-test-rate-limited" {
		t.Fatalf("limit unreadable: reason %q, want no request", got)
	}
}
