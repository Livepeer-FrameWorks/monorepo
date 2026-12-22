package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklistcache"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// /play refuses a viewer whose Origin or Referer host is a blocklisted
// referrer host with the policy-denied 403 before it hands out an endpoint,
// on public content too, and counts the refusal for the content's tenant.
// A viewer from another host still receives its endpoint.
func TestGenericViewerPlayback_BlockedReferrerIsPolicyDenied(t *testing.T) {
	for _, tc := range []struct {
		name            string
		origin, referer string
		blocked         bool
	}{
		{name: "referer on the blocked host", referer: "https://pirate-embed.example/watch?id=1", blocked: true},
		{name: "origin on a subdomain", origin: "https://www.pirate-embed.example", blocked: true},
		{name: "another host", origin: "https://fan.example", referer: "https://fan.example/watch", blocked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := balancingTestEnv(t)
			t.Cleanup(control.SetupTestRegistry("", nil))
			mock := withMockDBArms(t)
			startQuartermasterFake(t, &fakeTenantService{validate: func(_ context.Context, req *quartermasterpb.ValidateTenantRequest) (*quartermasterpb.ValidateTenantResponse, error) {
				return &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, TenantId: req.GetTenantId(), BillingModel: "postpaid"}, nil
			}})

			const hash = "vodhashbbbbbbbbbbbbbbbbbbbbbbbb7"
			seedArtifactEdgeArms(t, sm, "store-ref", "store-ref.example", "https://store-ref.example/", hash,
				map[string]any{"HLS": "https://store-ref.example/hls/$/index.m3u8"})
			startCommodoreFakeArms(t, &commodoreArmsFake{
				artifactPlaybackID: func(_ context.Context, _ *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
					return &commodorepb.ResolveArtifactPlaybackIDResponse{
						Found: true, ArtifactHash: hash, InternalName: "art", TenantId: "tenant-vod", StreamId: "stream-vod", ContentType: "vod",
					}, nil
				},
				vodHash: func(_ context.Context, _ *commodorepb.ResolveVodHashRequest) (*commodorepb.ResolveVodHashResponse, error) {
					return &commodorepb.ResolveVodHashResponse{Found: true, TenantId: "tenant-vod", Title: "My VOD"}, nil
				},
			})
			expectArtifactRowArms(mock, hash)

			processor := triggers.NewProcessor(logger, nil, nil, nil, nil)
			cache := blocklistcache.New(func() blocklistcache.Source { return nil }, nil)
			cache.Store(blocklist.NewSnapshot([]blocklist.Entry{{ID: "entry-1", Type: blocklist.ReferrerHost, Value: "pirate-embed.example"}}))
			processor.SetBlocklist(cache)
			processor.SetQuartermasterClient(quartermasterClient)
			previousProcessor := triggerProcessor
			triggerProcessor = processor
			t.Cleanup(func() { triggerProcessor = previousProcessor })
			refusals := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_abuse_publish_refusals_total"}, []string{"tenant_id", "reason"})
			abuse.SetRefusalMetrics(&abuse.Metrics{PublishRefusals: refusals})
			t.Cleanup(func() { abuse.SetRefusalMetrics(nil) })

			c, w := playbackCtxArms(t, "vodkey")
			if tc.origin != "" {
				c.Request.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				c.Request.Header.Set("Referer", tc.referer)
			}
			HandleGenericViewerPlayback(c)

			wantCount := 0.0
			if tc.blocked {
				wantCount = 1
				var body map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal %q: %v", w.Body.String(), err)
				}
				if w.Code != http.StatusForbidden || body["code"] != "PLAYBACK_ACCESS_DENIED" {
					t.Fatalf("status = %d code = %v, want 403 PLAYBACK_ACCESS_DENIED; body=%s", w.Code, body["code"], w.Body.String())
				}
			} else if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 with an endpoint; body=%s", w.Code, w.Body.String())
			}
			if count := testutil.ToFloat64(refusals.WithLabelValues("tenant-vod", abuse.ReasonBlocklistedTarget)); count != wantCount {
				t.Fatalf("blocklist refusals = %v, want %v", count, wantCount)
			}
		})
	}
}
