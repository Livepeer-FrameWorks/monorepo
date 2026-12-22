package middleware

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"frameworks/api_gateway/internal/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/x402"

	"github.com/gin-gonic/gin"
)

type viewerCommodore struct {
	commodore.Interface
	delay time.Duration
	calls atomic.Int64
}

func (f *viewerCommodore) ResolveArtifactPlaybackID(ctx context.Context, _ string) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
	f.calls.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(f.delay):
	}
	return &commodorepb.ResolveArtifactPlaybackIDResponse{}, nil
}

func (f *viewerCommodore) ResolvePlaybackID(_ context.Context, id string) (*commodorepb.ResolvePlaybackIDResponse, error) {
	if strings.HasPrefix(id, "missing") {
		return nil, errors.New("not found")
	}
	return &commodorepb.ResolvePlaybackIDResponse{TenantId: "owner-1"}, nil
}

func (f *viewerCommodore) ResolveChapterPlaybackID(context.Context, string) (*commodorepb.ResolveChapterPlaybackIDResponse, error) {
	return &commodorepb.ResolveChapterPlaybackIDResponse{}, nil
}

type viewerQuartermaster struct {
	quartermaster.Interface
	mu        sync.Mutex
	delay     time.Duration
	suspended bool
	err       error
	calls     atomic.Int64
}

func (f *viewerQuartermaster) set(suspended bool, delay time.Duration, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended, f.delay, f.err = suspended, delay, err
}

func (f *viewerQuartermaster) ValidateTenant(ctx context.Context, _, _ string) (*quartermasterpb.ValidateTenantResponse, error) {
	f.calls.Add(1)
	f.mu.Lock()
	suspended, delay, err := f.suspended, f.delay, f.err
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(delay):
	}
	if err != nil {
		return nil, err
	}
	return &quartermasterpb.ValidateTenantResponse{Valid: true, BillingModel: "prepaid", IsSuspended: suspended}, nil
}

type viewerPurser struct {
	purser.Interface
}

func (viewerPurser) GetPaymentRequirements(context.Context, string, string) (*purserpb.PaymentRequirements, error) {
	return nil, errors.New("unavailable")
}

func (viewerPurser) VerifyX402Payment(context.Context, string, *x402pb.X402PaymentPayload, string) (*purserpb.VerifyX402PaymentResponse, error) {
	return &purserpb.VerifyX402PaymentResponse{Valid: true}, nil
}

func (viewerPurser) SettleX402Payment(context.Context, string, *x402pb.X402PaymentPayload, string) (*purserpb.SettleX402PaymentResponse, error) {
	return &purserpb.SettleX402PaymentResponse{Success: true}, nil
}

func (viewerPurser) GetTenantAdmissionStatus(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return &purserpb.GetTenantAdmissionStatusResponse{BillingModel: "prepaid"}, nil
}

type viewerGate struct {
	commodore     *viewerCommodore
	quartermaster *viewerQuartermaster
	router        *gin.Engine
}

func newViewerGate() *viewerGate {
	gin.SetMode(gin.TestMode)
	g := &viewerGate{commodore: &viewerCommodore{}, quartermaster: &viewerQuartermaster{}, router: gin.New()}
	g.router.Use(ViewerX402Middleware(&clients.ServiceClients{
		Commodore: g.commodore, Quartermaster: g.quartermaster, Purser: viewerPurser{},
	}, logging.NewLogger()))
	g.router.POST("/graphql", func(c *gin.Context) { c.Status(http.StatusOK) })
	return g
}

func (g *viewerGate) resolve(contentID, payment string) int {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql",
		strings.NewReader(`{"query":"query($contentId: String!) { resolveViewerEndpoint(contentId: $contentId) { __typename } }","variables":{"contentId":"`+contentID+`"}}`))
	if payment != "" {
		req.Header.Set("X-PAYMENT", payment)
	}
	response := httptest.NewRecorder()
	g.router.ServeHTTP(response, req)
	return response.Code
}

func viewerPaymentHeader() string {
	return base64.StdEncoding.EncodeToString([]byte(`{"x402Version":1,"scheme":"exact","network":"base","payload":{"signature":"0xabc","authorization":{"from":"0x1","to":"0x2","value":"100","validAfter":"0","validBefore":"9999999999","nonce":"0x3"}}}`))
}

func TestViewerGateSharesOneLookupBetweenViewers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newViewerGate()
		g.commodore.delay = 50 * time.Millisecond
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { g.resolve("live", "") })
		}
		wg.Wait()
		start := time.Now()
		for range 50 {
			g.resolve("live", "")
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("viewers of a known stream waited %v on a lookup", waited)
		}
		if owners, tenants := g.commodore.calls.Load(), g.quartermaster.calls.Load(); owners != 1 || tenants != 1 {
			t.Fatalf("100 viewers made %d owner and %d tenant lookups, want 1 and 1", owners, tenants)
		}
	})
}

func TestViewerGateServesTheLastAnswerWhileItRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newViewerGate()
		g.resolve("live", "")
		g.quartermaster.set(false, time.Second, nil)
		time.Sleep(viewerAdmittedFresh + time.Second)
		start := time.Now()
		for range 20 {
			if code := g.resolve("live", ""); code != http.StatusOK {
				t.Fatalf("status = %d", code)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("viewers waited %v for a refresh", waited)
		}
		time.Sleep(2 * time.Second)
		if got := g.quartermaster.calls.Load(); got != 2 {
			t.Fatalf("tenant lookups = %d, want 2", got)
		}
	})
}

func TestViewerGateStopsUsingAnAdmissionAfterItsShortLifetime(t *testing.T) {
	t.Run("idle stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newViewerGate()
			g.resolve("live", "")
			g.quartermaster.set(true, 0, nil)
			time.Sleep(viewerAdmittedFresh + viewerAdmittedStale)
			if code := g.resolve("live", ""); code != http.StatusPaymentRequired {
				t.Fatalf("status = %d for a suspended owner, want 402", code)
			}
		})
	})
	t.Run("watched stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newViewerGate()
			g.resolve("live", "")
			g.quartermaster.set(true, 0, nil)
			revoked := time.Now()
			for g.resolve("live", "") == http.StatusOK {
				if time.Since(revoked) > viewerAdmittedFresh+viewerAdmittedStale {
					t.Fatal("a suspended owner's stream passed after the admission lifetime")
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	})
	t.Run("failed refresh does not extend it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newViewerGate()
			g.resolve("live", "")
			g.quartermaster.set(false, 0, errors.New("unreachable"))
			time.Sleep(viewerAdmittedFresh + time.Second)
			g.resolve("live", "")
			synctest.Wait()
			g.quartermaster.set(true, 0, nil)
			time.Sleep(viewerAdmittedStale)
			if code := g.resolve("live", ""); code != http.StatusPaymentRequired {
				t.Fatalf("status = %d, want 402", code)
			}
		})
	})
}

func TestViewerGateRemembersUnknownContentBriefly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newViewerGate()
		for range 20 {
			g.resolve("missing", "")
		}
		if got := g.commodore.calls.Load(); got != 1 {
			t.Fatalf("owner lookups = %d, want 1", got)
		}
		time.Sleep(viewerLookupRetry)
		g.resolve("missing", "")
		if got := g.commodore.calls.Load(); got != 2 {
			t.Fatalf("owner lookups after the retry delay = %d, want 2", got)
		}
	})
}

// A first viewer waits only briefly: Foghorn checks the owner's billing on
// every resolve, so the request may continue without this answer. A viewer who
// sent a payment waits, because the payment needs the owner.
func TestViewerGateBoundsTheFirstLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newViewerGate()
		g.quartermaster.set(true, 1500*time.Millisecond, nil)
		start := time.Now()
		if code := g.resolve("live", ""); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		if waited := time.Since(start); waited > viewerColdWait {
			t.Fatalf("first viewer waited %v, want at most %v", waited, viewerColdWait)
		}
		time.Sleep(2 * time.Second)
		if code := g.resolve("live", ""); code != http.StatusPaymentRequired {
			t.Fatalf("status = %d after the lookup finished, want 402", code)
		}
	})
}

func TestViewerGatePaymentReplacesTheRememberedRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newViewerGate()
		g.quartermaster.set(true, 0, nil)
		if code := g.resolve("live", ""); code != http.StatusPaymentRequired {
			t.Fatalf("status = %d, want 402", code)
		}
		if code := g.resolve("live", viewerPaymentHeader()); code != http.StatusOK {
			t.Fatalf("status = %d with a settled payment, want 200", code)
		}
		if code := g.resolve("live", ""); code != http.StatusOK {
			t.Fatalf("next viewer got %d after the owner's balance was paid, want 200", code)
		}
	})
}

func BenchmarkViewerX402Middleware(b *testing.B) {
	g := newViewerGate()
	g.commodore.delay = time.Millisecond
	g.quartermaster.set(false, time.Millisecond, nil)
	b.ReportAllocs()
	for b.Loop() {
		g.resolve("live", "")
	}
	b.ReportMetric(float64(g.commodore.calls.Load()+g.quartermaster.calls.Load())/float64(b.N), "lookups/op")
}

var _ x402.PurserClient = viewerPurser{}
