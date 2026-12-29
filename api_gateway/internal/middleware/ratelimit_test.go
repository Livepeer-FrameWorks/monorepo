package middleware

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/x402"
	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRateLimiterAllowInvalidLimits(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	allowed, remaining, reset := rl.Allow("tenant-1", 0, 0)
	if !allowed {
		t.Fatal("expected request to be allowed with invalid limits")
	}
	if remaining != 0 || reset != 0 {
		t.Fatalf("expected zero remaining/reset, got %d/%d", remaining, reset)
	}
}

func TestRateLimiterAllowAndBlock(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	allowed, _, _ := rl.Allow("tenant-1", 1, 1)
	if !allowed {
		t.Fatal("expected first request to be allowed")
	}
	allowed, _, _ = rl.Allow("tenant-1", 1, 1)
	if !allowed {
		t.Fatal("expected second request to be allowed")
	}
	allowed, _, reset := rl.Allow("tenant-1", 1, 1)
	if allowed {
		t.Fatal("expected third request to be rate limited")
	}
	if reset <= 0 {
		t.Fatalf("expected reset seconds > 0, got %d", reset)
	}
}

func TestRateLimiterCleanup(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	rl.Allow("tenant-1", 10, 5)
	bucketI, ok := rl.buckets.Load("tenant-1")
	if !ok {
		t.Fatal("expected bucket to exist")
	}
	bucket := bucketI.(*tokenBucket)
	bucket.mu.Lock()
	bucket.lastRequest = time.Now().Add(-6 * time.Minute)
	bucket.mu.Unlock()

	rl.cleanup()
	if _, ok := rl.buckets.Load("tenant-1"); ok {
		t.Fatal("expected bucket to be removed after cleanup")
	}
}

func TestEvaluateAccessPublicTenantSkipsGetLimits(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	getLimits := func(tenantID string) (int, int) {
		t.Fatalf("getLimits should not be called for public tenant, got %q", tenantID)
		return 0, 0
	}

	decision := EvaluateAccess(
		context.Background(),
		AccessRequest{
			TenantID:          "",
			ClientIP:          "172.18.0.1",
			Path:              "/graphql/",
			OperationName:     "serviceinstanceshealth",
			PublicAllowlisted: true,
		},
		rl,
		getLimits,
		nil, nil, nil, nil, nil,
	)

	if !decision.Allowed {
		t.Fatalf("expected public allowlisted request to be allowed, got status %d", decision.Status)
	}
}

// General public operations share a per-IP throttle; resolution uses its own
// bounded bucket so playback rushes do not consume general API capacity.
func TestEvaluateAccessPublicRateLimitedPerIP(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
	defer rl.Stop()

	req := AccessRequest{
		TenantID:          "",
		ClientIP:          "203.0.113.7",
		Path:              "graphql://networkStatus",
		OperationName:     "networkStatus",
		PublicAllowlisted: true,
	}

	// Bucket starts full at limit+burst = 2 tokens; first two pass, third blocks.
	for i := 0; i < 2; i++ {
		if d := EvaluateAccess(context.Background(), req, rl, nil, nil, nil, nil, nil, nil); !d.Allowed {
			t.Fatalf("expected public request %d to be allowed, got status %d", i+1, d.Status)
		}
	}
	blocked := EvaluateAccess(context.Background(), req, rl, nil, nil, nil, nil, nil, nil)
	if blocked.Allowed {
		t.Fatal("expected public caller to be rate limited after exhausting bucket")
	}
	if blocked.Status != http.StatusTooManyRequests {
		t.Fatalf("expected status 429, got %d", blocked.Status)
	}
	if blocked.Headers["Retry-After"] == "" {
		t.Fatal("expected Retry-After header on public rate-limited response")
	}

	// A different client IP has its own bucket and is unaffected.
	other := req
	other.ClientIP = "203.0.113.8"
	if d := EvaluateAccess(context.Background(), other, rl, nil, nil, nil, nil, nil, nil); !d.Allowed {
		t.Fatalf("expected separate IP to be allowed, got status %d", d.Status)
	}
}

// The public per-IP throttle is only as strong as its IP source. With no trusted
// proxies configured, a spoofed X-Forwarded-For must be ignored so an attacker
// can't mint a fresh bucket per request. This pins that the middleware keys on the
// trust-aware client IP, not gin's c.ClientIP() (which trusts XFF by default).
func TestRateLimitMiddlewareIgnoresSpoofedXFF(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
	defer rl.Stop()

	tp, _ := ParseTrustedProxies("") // trust no proxies → XFF is untrusted
	handler := rateLimitMiddlewareInternal(rl, nil, nil, nil, nil, nil, tp)

	gin.SetMode(gin.TestMode)
	send := func(spoofedXFF string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set(string(ctxkeys.KeyPublicAllowlisted), true)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", nil)
		req.RemoteAddr = "203.0.113.9:1234" // same real source every time
		req.Header.Set("X-Forwarded-For", spoofedXFF)
		c.Request = req
		handler(c)
		return w.Code
	}

	// Bucket = limit+burst = 2 tokens. First two pass; the third from the same real
	// source must be throttled despite each carrying a different spoofed XFF.
	if code := send("1.1.1.1"); code == http.StatusTooManyRequests {
		t.Fatalf("first request should pass, got %d", code)
	}
	if code := send("2.2.2.2"); code == http.StatusTooManyRequests {
		t.Fatalf("second request should pass, got %d", code)
	}
	if code := send("3.3.3.3"); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 (spoofed XFF must not create a new bucket), got %d", code)
	}
}

// A public caller resolving an OWNED resource (e.g. anonymous viewer playback via
// MCP, where TenantID is set to the stream owner for billing) must be throttled on
// its own per-IP bucket, not the owner's tenant bucket — otherwise anonymous
// traffic could exhaust a victim tenant's rate limit.
func TestEvaluateAccessDecouplesRateLimitFromOwnerTenant(t *testing.T) {
	// The owner would get a huge bucket; if the limiter keyed on the owner we'd
	// never see a 429. It must key on the caller's public:<ip> bucket instead.
	getLimits := func(string) (int, int) { return 100000, 100000 }
	anon := ""

	ownedByAnon := func(ip string) AccessRequest {
		return AccessRequest{
			TenantID:          "owner-tenant", // billing/owner identity
			RateLimitTenantID: &anon,          // caller is anonymous → per-IP bucket
			ClientIP:          ip,
			Path:              "viewer://abc",
			OperationName:     "resolve_playback_endpoint",
			PublicAllowlisted: true,
		}
	}

	t.Run("anonymous caller is throttled on the IP bucket, not the owner bucket", func(t *testing.T) {
		rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
		defer rl.Stop()

		for i := 0; i < 2; i++ { // public bucket = limit+burst = 2 tokens
			if d := EvaluateAccess(context.Background(), ownedByAnon("203.0.113.5"), rl, getLimits, nil, nil, nil, nil, nil); !d.Allowed {
				t.Fatalf("request %d should pass, got %d", i+1, d.Status)
			}
		}
		if d := EvaluateAccess(context.Background(), ownedByAnon("203.0.113.5"), rl, getLimits, nil, nil, nil, nil, nil); d.Status != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on IP bucket exhaustion, got %d", d.Status)
		}
	})

	t.Run("without decoupling the owner's large bucket applies (control)", func(t *testing.T) {
		rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
		defer rl.Stop()

		// Same owner tenant, but RateLimitTenantID nil → keyed on the owner bucket,
		// which getLimits sizes huge, so the 3rd request is NOT throttled.
		coupled := AccessRequest{TenantID: "owner-tenant", ClientIP: "203.0.113.6", Path: "viewer://abc", OperationName: "x"}
		for i := 0; i < 3; i++ {
			if d := EvaluateAccess(context.Background(), coupled, rl, getLimits, nil, nil, nil, nil, nil); !d.Allowed {
				t.Fatalf("owner-bucket request %d unexpectedly throttled: %d", i+1, d.Status)
			}
		}
	})
}

// A public caller with no resolvable client IP must still land in the public
// throttle (bucket "public:unknown"), not fall through to the authenticated path
// where nil limits fail open and the request goes unmetered.
func TestEvaluateAccessPublicWithEmptyClientIP(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
	defer rl.Stop()

	req := AccessRequest{
		TenantID:          "",
		ClientIP:          "",
		Path:              "status://public",
		OperationName:     "networkStatus",
		PublicAllowlisted: true,
	}
	for i := 0; i < 2; i++ { // public bucket = 2 tokens
		if d := EvaluateAccess(context.Background(), req, rl, nil, nil, nil, nil, nil, nil); !d.Allowed {
			t.Fatalf("request %d should pass on the public bucket, got %d", i+1, d.Status)
		}
	}
	if d := EvaluateAccess(context.Background(), req, rl, nil, nil, nil, nil, nil, nil); d.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 (empty-IP caller must still be public-throttled), got %d", d.Status)
	}
}

func TestEvaluateAccessRateLimitHeaders(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	getLimits := func(tenantID string) (int, int) {
		if tenantID != "tenant-1" {
			t.Fatalf("unexpected tenant id: %q", tenantID)
		}
		return 1, 1
	}

	req := AccessRequest{
		TenantID:      "tenant-1",
		ClientIP:      "172.18.0.1",
		Path:          "/graphql",
		OperationName: "streamsConnection",
	}

	for i := 0; i < 2; i++ {
		decision := EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
		if !decision.Allowed {
			t.Fatalf("expected request %d to be allowed, got status %d", i+1, decision.Status)
		}
		if decision.Headers["X-RateLimit-Limit"] == "" {
			t.Fatalf("expected rate limit headers on request %d", i+1)
		}
	}

	decision := EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	if decision.Allowed {
		t.Fatal("expected request to be rate limited")
	}
	if decision.Status != http.StatusTooManyRequests {
		t.Fatalf("expected status 429, got %d", decision.Status)
	}
	if decision.Headers["Retry-After"] == "" {
		t.Fatal("expected Retry-After header on rate limited response")
	}
}

type fakeBillingChecker struct {
	billingModel      string
	tierName          string
	collectionReady   bool
	isBalanceNegative bool
	isSuspended       bool
	operatorSuspended bool
	err               error
}

func (f fakeBillingChecker) GetBillingAccessStatus(string) (BillingAccessStatus, error) {
	return BillingAccessStatus{
		BillingModel:      f.billingModel,
		TierName:          f.tierName,
		CollectionReady:   f.collectionReady,
		IsBalanceNegative: f.isBalanceNegative,
		IsSuspended:       f.isSuspended,
		OperatorSuspended: f.operatorSuspended,
	}, f.err
}

type fakeX402Provider struct {
	requirements *purserpb.PaymentRequirements
	err          error
}

type fakeX402Settler struct {
	status     *purserpb.GetTenantAdmissionStatusResponse
	statusErr  error
	settle     *purserpb.SettleX402PaymentResponse
	settleFn   func() (*purserpb.SettleX402PaymentResponse, error)
	claimFn    func(*purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error)
	completeFn func(*purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error)
}

func (f fakeX402Settler) VerifyX402Payment(context.Context, string, *x402pb.X402PaymentPayload, string) (*purserpb.VerifyX402PaymentResponse, error) {
	return &purserpb.VerifyX402PaymentResponse{Valid: true}, nil
}

func (f fakeX402Settler) SettleX402Payment(context.Context, string, *x402pb.X402PaymentPayload, string) (*purserpb.SettleX402PaymentResponse, error) {
	if f.settleFn != nil {
		return f.settleFn()
	}
	if f.settle != nil {
		return f.settle, nil
	}
	return &purserpb.SettleX402PaymentResponse{Success: true}, nil
}

func TestRateLimitMiddlewareRejectsUnsupportedDirectX402MutationBeforeSettlement(t *testing.T) {
	for name, body := range map[string]string{
		"mutation": `{"query":"mutation { createClip(input: {streamId: \"stream-1\"}) { __typename } }"}`,
		// Over plain HTTP a subscription starts its work for every request.
		"subscription": `{"query":"subscription { skipperChat(input: {message: \"hi\"}) { __typename } }"}`,
	} {
		t.Run(name, func(t *testing.T) { assertX402HeaderRefusedBeforeSettlement(t, body) })
	}
}

func assertX402HeaderRefusedBeforeSettlement(t *testing.T, body string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	settlements := 0
	executions := 0
	settler := fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
		settlements++
		return &purserpb.SettleX402PaymentResponse{Success: true}, nil
	}}
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ctxkeys.KeyTenantID), "11111111-1111-1111-1111-111111111111")
		c.Next()
	})
	router.Use(rateLimitMiddlewareInternal(rl, func(string) (int, int) { return 100, 10 }, nil, nil, settler, nil, nil))
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.Status(http.StatusCreated)
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(x402.PaymentSignatureHeader, "must-not-be-consumed")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusConflict || settlements != 0 || executions != 0 {
		t.Fatalf("response=%d settlements=%d executions=%d", response.Code, settlements, executions)
	}
	if !strings.Contains(response.Body.String(), "X402_MUTATION_DIRECT_EXECUTION_UNSUPPORTED") {
		t.Fatalf("unexpected response: %s", response.Body.String())
	}
}

func TestRateLimitMiddlewareClassifiesMutationFieldInsteadOfDeclaredKeyword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settlements := 0
	executions := 0
	settler := fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
		settlements++
		return &purserpb.SettleX402PaymentResponse{Success: true}, nil
	}}
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ctxkeys.KeyTenantID), "11111111-1111-1111-1111-111111111111")
		c.Next()
	})
	router.Use(rateLimitMiddlewareInternal(rl, func(string) (int, int) { return 100, 10 }, nil, nil, settler, nil, nil))
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"query Probe { updateStream(id: \"private-stream\", input: {}) { id } }"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(x402.PaymentSignatureHeader, "must-not-be-consumed")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusConflict || settlements != 0 || executions != 0 {
		t.Fatalf("response=%d settlements=%d executions=%d", response.Code, settlements, executions)
	}
}

func TestRateLimitMiddlewareDoesNotPreconsumePaymentRecoveryHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settlements := 0
	executions := 0
	settler := fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
		settlements++
		return &purserpb.SettleX402PaymentResponse{Success: true}, nil
	}}
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ctxkeys.KeyTenantID), "11111111-1111-1111-1111-111111111111")
		c.Next()
	})
	router.Use(rateLimitMiddlewareInternal(rl, func(string) (int, int) { return 100, 10 }, nil, nil, settler, nil, nil))
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"mutation Recover { submitX402Payment(input: {payment: \"payload\"}) { success } }"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(x402.PaymentSignatureHeader, "resolver-owned-payment")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusOK || settlements != 0 || executions != 1 {
		t.Fatalf("response=%d settlements=%d executions=%d", response.Code, settlements, executions)
	}
}

func TestRateLimitMiddlewareDefersViewerSettlementUntilAfterThrottle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settlements := 0
	settler := fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
		settlements++
		return &purserpb.SettleX402PaymentResponse{Success: true}, nil
	}}
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ctxkeys.KeyPublicAllowlisted), true)
		c.Next()
	})
	router.Use(rateLimitMiddlewareInternal(rl, nil, nil, nil, settler, nil, nil))
	router.POST("/graphql", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"query Viewer { resolveViewerEndpoint(contentId: \"playback-id\") { streamName } }"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(x402.PaymentSignatureHeader, "viewer-middleware-owned-payment")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent || settlements != 0 {
		t.Fatalf("response=%d settlements=%d, want throttled pass-through without settlement", response.Code, settlements)
	}
}

func TestRateLimitMiddlewareRejectsAmbiguousPaidGraphQLDocumentBeforeSettlement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settlements := 0
	executions := 0
	settler := fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
		settlements++
		return &purserpb.SettleX402PaymentResponse{Success: true}, nil
	}}
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ctxkeys.KeyTenantID), "11111111-1111-1111-1111-111111111111")
		c.Next()
	})
	router.Use(rateLimitMiddlewareInternal(rl, func(string) (int, int) { return 100, 10 }, nil, nil, settler, nil, nil))
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"query ClientControlledName { stream(id: \"private-stream\") { id } tenant { id } }","operationName":"updateStream"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(x402.PaymentSignatureHeader, "must-not-be-consumed")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusConflict || settlements != 0 || executions != 0 {
		t.Fatalf("response=%d settlements=%d executions=%d", response.Code, settlements, executions)
	}
	if !strings.Contains(response.Body.String(), "X402_PAYMENT_RESOURCE_AMBIGUOUS") {
		t.Fatalf("unexpected response: %s", response.Body.String())
	}
}

func (f fakeX402Settler) GetTenantAdmissionStatus(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return f.status, f.statusErr
}

func (f fakeX402Settler) ClaimX402MutationResult(_ context.Context, req *purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
	if f.claimFn != nil {
		return f.claimFn(req)
	}
	return &purserpb.ClaimX402MutationResultResponse{State: "claimed"}, nil
}

func (f fakeX402Settler) CompleteX402MutationResult(_ context.Context, req *purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
	if f.completeFn != nil {
		return f.completeFn(req)
	}
	return &purserpb.CompleteX402MutationResultResponse{Completed: true}, nil
}

func (f fakeX402Provider) GetPaymentRequirements(ctx context.Context, tenantID, resource string) (*purserpb.PaymentRequirements, error) {
	return f.requirements, f.err
}

func TestBuild402ResponseIncludesRequirements(t *testing.T) {
	provider := fakeX402Provider{
		requirements: &purserpb.PaymentRequirements{
			X402Version: 1,
			Accepts: []*purserpb.PaymentRequirement{
				{
					Scheme:            "x402",
					Network:           "base",
					MaxAmountRequired: "100",
					PayTo:             "0xabc",
					Asset:             "USDC",
					MaxTimeoutSeconds: 120,
					Resource:          "viewer://content",
					Description:       "viewer endpoint",
				},
			},
		},
	}

	response := build402Response(context.Background(), "tenant-1", "resolveViewerEndpoint", "viewer://content", provider, nil)

	if response["x402Version"] != int32(1) {
		t.Fatalf("expected x402Version 1, got %#v", response["x402Version"])
	}
	accepts, ok := response["accepts"].([]map[string]any)
	if !ok || len(accepts) != 1 {
		t.Fatalf("expected accepts list, got %#v", response["accepts"])
	}
	expected := map[string]any{
		"scheme":            "x402",
		"network":           "base",
		"maxAmountRequired": "100",
		"payTo":             "0xabc",
		"asset":             "USDC",
		"maxTimeoutSeconds": int32(120),
		"resource":          "viewer://content",
		"description":       "viewer endpoint",
	}
	if !reflect.DeepEqual(expected, accepts[0]) {
		t.Fatalf("accepts mismatch: got %#v", accepts[0])
	}
}

func TestBuild402ResponseSkipsRequirementsOnError(t *testing.T) {
	provider := fakeX402Provider{err: context.DeadlineExceeded}

	response := build402Response(context.Background(), "tenant-1", "op", "/path", provider, nil)

	if _, ok := response["accepts"]; ok {
		t.Fatalf("expected accepts to be omitted on error, got %#v", response["accepts"])
	}
}

func TestBuild402ResponseEmitsOfficialV2Header(t *testing.T) {
	provider := fakeX402Provider{requirements: &purserpb.PaymentRequirements{
		X402Version:         2,
		ResourceUrl:         "https://api.example.com/graphql",
		ResourceDescription: "FrameWorks prepaid usage credit",
		ResourceMimeType:    "application/json",
		Accepts: []*purserpb.PaymentRequirement{{
			Scheme: "exact", Network: "eip155:8453", Amount: "5000000",
			PayTo: "0xabc", Asset: "0xasset", MaxTimeoutSeconds: 60,
			ExtraJson: []byte(`{"frameworks":{"quoteId":"quote-1"}}`),
		}},
	}}

	response, header := build402ResponseWithHeader(context.Background(), "tenant-1", "createStream", "graphql://createStream", provider, nil)
	if response["x402Version"] != int32(2) || header == "" {
		t.Fatalf("missing v2 response/header: response=%+v header=%q", response, header)
	}
	decoded, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(decoded, []byte(`"network":"eip155:8453"`)) || !bytes.Contains(decoded, []byte(`"quoteId":"quote-1"`)) {
		t.Fatalf("unexpected PAYMENT-REQUIRED document: %s", decoded)
	}
}

func TestEvaluateAccessPrepaidNegativeBalanceBlocks(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	getLimits := func(string) (int, int) { return 10, 2 }
	billing := fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true}

	decision := EvaluateAccess(context.Background(), AccessRequest{
		TenantID:      "tenant-1",
		ClientIP:      "10.0.0.1",
		Path:          "/graphql",
		OperationName: "createClip",
		OperationType: "mutation",
	}, rl, getLimits, billing, nil, nil, nil, nil)

	if decision.Allowed {
		t.Fatal("expected prepaid negative balance to be blocked")
	}
	if decision.Status != http.StatusPaymentRequired {
		t.Fatalf("expected 402, got %d", decision.Status)
	}
	if decision.Body["code"] != "INSUFFICIENT_BALANCE" {
		t.Fatalf("expected insufficient balance code, got %#v", decision.Body["code"])
	}
}

func TestEvaluateAccessThrottlesPaidRequestBeforeParsingOrSettlement(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	limits := func(string) (int, int) { return 1, 1 }
	req := AccessRequest{
		TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "graphql://createStream",
		OperationName: "createStream", OperationType: "mutation",
	}
	for i := 0; i < 2; i++ {
		if first := EvaluateAccess(context.Background(), req, rl, limits, nil, nil, nil, nil, nil); !first.Allowed {
			t.Fatalf("warm-up request %d unexpectedly denied: %+v", i+1, first)
		}
	}

	req.XPayment = "intentionally-not-a-payment"
	settlements := 0
	decision := EvaluateAccess(context.Background(), req, rl, limits, nil, nil,
		fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
			settlements++
			return &purserpb.SettleX402PaymentResponse{Success: true}, nil
		}}, nil, nil)
	if decision.Status != http.StatusTooManyRequests || settlements != 0 {
		t.Fatalf("decision=%+v settlements=%d, want pre-settlement 429", decision, settlements)
	}
}

func TestEvaluateAccessRechecksCanonicalBalanceAfterX402(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	authCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	authCtx = context.WithValue(authCtx, ctxkeys.KeyTenantID, "tenant-1")
	authCtx = context.WithValue(authCtx, ctxkeys.KeyRole, "owner")
	request := AccessRequest{
		TenantID:      "tenant-1",
		ClientIP:      "10.0.0.1",
		Path:          "graphql://createClip",
		OperationName: "createClip",
		OperationType: "mutation",
		XPayment:      base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"accepted":{"scheme":"exact","network":"eip155:8453","asset":"0x0000000000000000000000000000000000000001","amount":"5000000","payTo":"0x0000000000000000000000000000000000000002","maxTimeoutSeconds":60,"extra":{"frameworks":{"quoteId":"22222222-2222-2222-2222-222222222222"}}},"payload":{"signature":"0x00","authorization":{"from":"0x0000000000000000000000000000000000000003","to":"0x0000000000000000000000000000000000000002","value":"5000000","validAfter":"0","validBefore":"9999999999","nonce":"0x0000000000000000000000000000000000000000000000000000000000000001"}}}`)),
	}

	t.Run("insufficient topup remains blocked", func(t *testing.T) {
		decision := EvaluateAccess(authCtx, request, rl, func(string) (int, int) { return 10, 2 },
			fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: false}, nil,
			fakeX402Settler{status: &purserpb.GetTenantAdmissionStatusResponse{
				BillingModel:      "prepaid",
				IsBalanceNegative: true,
				BalanceCents:      -1,
			}}, nil, nil)
		if decision.Allowed || decision.Status != http.StatusPaymentRequired {
			t.Fatalf("decision = %+v, want 402 after insufficient topup", decision)
		}
	})

	t.Run("confirmed sufficient topup overrides stale negative cache", func(t *testing.T) {
		decision := EvaluateAccess(authCtx, request, rl, func(string) (int, int) { return 10, 2 },
			fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true}, nil,
			fakeX402Settler{status: &purserpb.GetTenantAdmissionStatusResponse{
				BillingModel: "prepaid",
				BalanceCents: 500,
			}}, nil, nil)
		if !decision.Allowed {
			t.Fatalf("decision = %+v, want allowed after canonical positive balance", decision)
		}
	})

	t.Run("status lookup failure is retryable and fail closed", func(t *testing.T) {
		decision := EvaluateAccess(authCtx, request, rl, func(string) (int, int) { return 10, 2 }, nil, nil,
			fakeX402Settler{statusErr: context.DeadlineExceeded}, nil, nil)
		if decision.Allowed || decision.Status != http.StatusServiceUnavailable {
			t.Fatalf("decision = %+v, want 503", decision)
		}
	})
}

func TestEvaluateAccessPreservesStableTerminalSettlementCode(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	payment := base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"accepted":{"scheme":"exact","network":"eip155:8453","asset":"0x0000000000000000000000000000000000000001","amount":"5000000","payTo":"0x0000000000000000000000000000000000000002","maxTimeoutSeconds":60,"extra":{"frameworks":{"quoteId":"22222222-2222-2222-2222-222222222222"}}},"payload":{"signature":"0x00","authorization":{"from":"0x0000000000000000000000000000000000000003","to":"0x0000000000000000000000000000000000000002","value":"5000000","validAfter":"0","validBefore":"9999999999","nonce":"0x0000000000000000000000000000000000000000000000000000000000000001"}}}`))
	authCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	authCtx = context.WithValue(authCtx, ctxkeys.KeyTenantID, "tenant-1")
	authCtx = context.WithValue(authCtx, ctxkeys.KeyRole, "owner")
	decision := EvaluateAccess(authCtx, AccessRequest{
		TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "graphql://createClip",
		OperationName: "createClip", OperationType: "mutation", XPayment: payment,
	}, rl, func(string) (int, int) { return 10, 2 }, nil, nil,
		fakeX402Settler{settle: &purserpb.SettleX402PaymentResponse{
			Success: false, Error: "authorization already used", ErrorCode: "AUTHORIZATION_USED",
		}}, nil, nil)
	if decision.Allowed || decision.Body["code"] != "AUTHORIZATION_USED" {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestEvaluateAccessReturnsStructuredSettlementPending(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	payment := base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"accepted":{"scheme":"exact","network":"eip155:8453","asset":"0x0000000000000000000000000000000000000001","amount":"5000000","payTo":"0x0000000000000000000000000000000000000002","maxTimeoutSeconds":60,"extra":{"frameworks":{"quoteId":"22222222-2222-2222-2222-222222222222"}}},"payload":{"signature":"0x00","authorization":{"from":"0x0000000000000000000000000000000000000003","to":"0x0000000000000000000000000000000000000002","value":"5000000","validAfter":"0","validBefore":"9999999999","nonce":"0x0000000000000000000000000000000000000000000000000000000000000001"}}}`))
	authCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	authCtx = context.WithValue(authCtx, ctxkeys.KeyTenantID, "tenant-1")
	authCtx = context.WithValue(authCtx, ctxkeys.KeyRole, "owner")
	decision := EvaluateAccess(authCtx, AccessRequest{
		TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "graphql://createClip",
		OperationName: "createClip", OperationType: "mutation", XPayment: payment,
	}, rl, func(string) (int, int) { return 10, 2 }, nil, nil,
		fakeX402Settler{settle: &purserpb.SettleX402PaymentResponse{
			Success: false, Error: "awaiting canonical receipt", ErrorCode: "SETTLEMENT_PENDING",
			TxHash: "0xabc", Network: "eip155:8453",
		}}, nil, nil)
	if decision.Allowed || decision.Status != http.StatusServiceUnavailable ||
		decision.Body["code"] != "SETTLEMENT_PENDING" || decision.Body["transaction"] != "0xabc" ||
		decision.Body["network"] != "eip155:8453" || decision.Body["retry_same_payment"] != true {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestEvaluateAccessCatalogAllowsUnfundedControlAndRecovery(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	getLimits := func(string) (int, int) { return 100, 100 }
	billing := fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true}

	for _, tt := range []struct {
		operationType string
		operation     string
	}{
		{operationType: "query", operation: "billingStatus"},
		{operationType: "mutation", operation: "createDeveloperToken"},
		{operationType: "mutation", operation: "setAutomaticTopup"},
		{operationType: "mutation", operation: "previewFreeCancellation"},
		{operationType: "mutation", operation: "confirmFreeCancellation"},
		{operationType: "mutation", operation: "platformPreviewBillingTier"},
		{operationType: "mutation", operation: "platformAssignBillingTierWithReview"},
		{operationType: "mutation", operation: "platformRefundInvoice"},
		{operationType: "mutation", operation: "platformDisableAutomaticTopup"},
		{operationType: "query", operation: "developerTokensConnection"},
		{operation: "mcp:tools/call:list_linked_wallets"},
		{operation: "mcp:tools/call:link_wallet"},
		{operation: "mcp:tools/call:unlink_wallet"},
		{operation: "mcp:resources/read:billing://documents"},
		{operation: "mcp:resources/read:billing://documents/credit_note/doc-1"},
	} {
		t.Run(tt.operation, func(t *testing.T) {
			decision := EvaluateAccess(context.Background(), AccessRequest{
				TenantID:      "tenant-1",
				ClientIP:      "10.0.0.1",
				Path:          "/graphql",
				OperationName: tt.operation,
				OperationType: tt.operationType,
			}, rl, getLimits, billing, nil, nil, nil, nil)

			if !decision.Allowed {
				t.Fatalf("expected allowlisted prepaid request to be allowed, got status %d", decision.Status)
			}
		})
	}
}

func TestEvaluateAccessPrepaidOperationPolicy(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	billing := fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true}

	t.Run("authenticated query is non-rated", func(t *testing.T) {
		decision := EvaluateAccess(context.Background(), AccessRequest{
			TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
			OperationName: "Dashboard", OperationNames: []string{"streamsConnection", "billingStatus"}, OperationType: "query",
		}, rl, func(string) (int, int) { return 10, 2 }, billing, nil, nil, nil, nil)
		if !decision.Allowed {
			t.Fatalf("non-rated query denied: %+v", decision)
		}
	})

	t.Run("client operation name cannot disguise rated mutation", func(t *testing.T) {
		decision := EvaluateAccess(context.Background(), AccessRequest{
			TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
			OperationName: "billingStatus", OperationNames: []string{"createClip"}, OperationType: "mutation",
		}, rl, func(string) (int, int) { return 10, 2 }, billing, nil, nil, nil, nil)
		if decision.Allowed || decision.Status != http.StatusPaymentRequired {
			t.Fatalf("rated mutation should be denied: %+v", decision)
		}
	})

	t.Run("mixed mutation fails closed", func(t *testing.T) {
		decision := EvaluateAccess(context.Background(), AccessRequest{
			TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
			OperationNames: []string{"updateBillingDetails", "startDVR"}, OperationType: "mutation",
		}, rl, func(string) (int, int) { return 10, 2 }, billing, nil, nil, nil, nil)
		if decision.Allowed {
			t.Fatalf("mixed rated mutation should be denied: %+v", decision)
		}
	})
}

func TestEvaluateAccessBillingStatusOutageOnlyBlocksRatedWork(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	billing := fakeBillingChecker{err: context.DeadlineExceeded}
	evaluate := func(name string) AccessDecision {
		return EvaluateAccess(context.Background(), AccessRequest{
			TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
			OperationName: name, OperationType: "mutation",
		}, rl, func(string) (int, int) { return 10, 2 }, billing, nil, nil, nil, nil)
	}

	if decision := evaluate("createStream"); !decision.Allowed {
		t.Fatalf("safe control must remain available during billing outage: %+v", decision)
	}
	if decision := evaluate("createClip"); decision.Allowed || decision.Status != http.StatusServiceUnavailable || decision.Body["code"] != "BILLING_STATUS_UNAVAILABLE" {
		t.Fatalf("rated work must fail retryably during billing outage: %+v", decision)
	}
}

func TestEvaluateAccountSecurityAdmission(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	for _, billing := range []fakeBillingChecker{
		{billingModel: "prepaid", isBalanceNegative: true},
		{billingModel: "prepaid", isBalanceNegative: true, isSuspended: true},
		{err: context.DeadlineExceeded},
	} {
		for _, operation := range []string{"authSessionsConnection", "securityActivityConnection", "renameAuthSession", "revokeAuthSession", "revokeOtherAuthSessions", "changePassword"} {
			kind := "mutation"
			if operation == "authSessionsConnection" || operation == "securityActivityConnection" {
				kind = "query"
			}
			decision := EvaluateAccess(context.Background(), AccessRequest{
				TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
				OperationNames: []string{operation}, OperationType: kind,
			}, rl, func(string) (int, int) { return 100, 100 }, billing, nil, nil, nil, nil)
			if !decision.Allowed {
				t.Errorf("account security %s unavailable for billing state %+v: status=%d body=%+v", operation, billing, decision.Status, decision.Body)
			}
		}
	}
	for _, tc := range []struct {
		kind  string
		names []string
	}{
		{"mutation", []string{"revokeAuthSession", "createClip"}},
		{"query", []string{"authSessionsConnection", "streamsConnection"}},
	} {
		decision := EvaluateAccess(context.Background(), AccessRequest{
			TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
			OperationNames: tc.names, OperationType: tc.kind,
		}, rl, func(string) (int, int) { return 100, 100 }, fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true, isSuspended: true}, nil, nil, nil, nil)
		if decision.Allowed {
			t.Fatalf("security batch bypassed suspension for unrelated work: %+v", tc.names)
		}
	}
}

func TestEvaluateAccessDistinguishesFreeFromPaidPostpaid(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	req := AccessRequest{
		TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
		OperationName: "createClip", OperationType: "mutation",
	}
	evaluate := func(billing fakeBillingChecker) AccessDecision {
		return EvaluateAccess(context.Background(), req, rl, func(string) (int, int) { return 100, 10 }, billing, nil, nil, nil, nil)
	}

	if decision := evaluate(fakeBillingChecker{billingModel: "postpaid", tierName: "free"}); !decision.Allowed {
		t.Fatalf("Free rated admission belongs to allowance/load policy, not provider collection: %+v", decision)
	}
	if decision := evaluate(fakeBillingChecker{billingModel: "postpaid", tierName: "pro"}); decision.Allowed || decision.Status != http.StatusPaymentRequired || decision.Body["code"] != "PAYMENT_SETUP_REQUIRED" {
		t.Fatalf("uncollectible paid postpaid tier must be blocked: %+v", decision)
	}
	if decision := evaluate(fakeBillingChecker{billingModel: "postpaid", tierName: "pro", collectionReady: true}); !decision.Allowed {
		t.Fatalf("provider-confirmed paid tier should be admitted: %+v", decision)
	}
	if decision := evaluate(fakeBillingChecker{billingModel: "postpaid"}); decision.Allowed || decision.Status != http.StatusServiceUnavailable {
		t.Fatalf("unknown postpaid tier identity must fail rated work retryably: %+v", decision)
	}
}

func TestEvaluateAccessSuspensionPolicyIsNarrowerThanZeroBalance(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	billing := fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true, isSuspended: true}
	evaluate := func(operationType string, names ...string) AccessDecision {
		return EvaluateAccess(context.Background(), AccessRequest{
			TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
			OperationNames: names, OperationType: operationType,
		}, rl, func(string) (int, int) { return 10, 2 }, billing, nil, nil, nil, nil)
	}

	if decision := evaluate("query", "billingStatus", "prepaidBalance"); !decision.Allowed {
		t.Fatalf("billing recovery reads must remain available: %+v", decision)
	}
	if decision := evaluate("mutation", "createCryptoTopup"); !decision.Allowed {
		t.Fatalf("top-up recovery must remain available: %+v", decision)
	}
	if decision := evaluate("query", "streamsConnection"); decision.Allowed || decision.Status != http.StatusPaymentRequired {
		t.Fatalf("suspension must block unrelated reads: %+v", decision)
	}
	if decision := evaluate("mutation", "createStream"); decision.Allowed || decision.Status != http.StatusPaymentRequired {
		t.Fatalf("suspension must block otherwise non-rated configuration: %+v", decision)
	}
}

func TestEvaluateAccessPublicTenantRequiresPayment(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()

	decision := EvaluateAccess(context.Background(), AccessRequest{
		TenantID:      "",
		ClientIP:      "203.0.113.10",
		Path:          "/graphql",
		OperationName: "streamsConnection",
	}, rl, nil, nil, nil, nil, nil, nil)

	if decision.Allowed {
		t.Fatal("expected public request without allowlist to be blocked")
	}
	if decision.Status != http.StatusPaymentRequired {
		t.Fatalf("expected 402, got %d", decision.Status)
	}
}

func TestPublicOperationRateLimitMiddlewareNeverReturnsPaymentChallenge(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
	defer rl.Stop()

	router := gin.New()
	router.POST("/auth/wallet-challenge", PublicOperationRateLimitMiddleware(rl, nil, "walletChallenge"), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	first := httptest.NewRecorder()
	firstReq := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/auth/wallet-challenge", nil)
	firstReq.RemoteAddr = "203.0.113.20:1234"
	router.ServeHTTP(first, firstReq)
	if first.Code != http.StatusNoContent {
		t.Fatalf("first request status = %d", first.Code)
	}

	burst := httptest.NewRecorder()
	burstReq := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/auth/wallet-challenge", nil)
	burstReq.RemoteAddr = "203.0.113.20:1235"
	router.ServeHTTP(burst, burstReq)
	if burst.Code != http.StatusNoContent {
		t.Fatalf("burst request status = %d", burst.Code)
	}

	limited := httptest.NewRecorder()
	limitedReq := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/auth/wallet-challenge", nil)
	limitedReq.RemoteAddr = "203.0.113.20:1236"
	router.ServeHTTP(limited, limitedReq)
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("limited request status = %d, want 429", limited.Code)
	}
	if limited.Header().Get(x402.PaymentRequiredHeader) != "" {
		t.Fatal("authentication throttling must never emit a payment challenge")
	}
}

func TestPublicOperationRateLimitMiddlewareWithLimitsUsesIsolatedOperationBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.POST("/forgot", PublicOperationRateLimitMiddlewareWithLimits(rl, nil, "forgotPassword", 1, 1), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.POST("/resend", PublicOperationRateLimitMiddlewareWithLimits(rl, nil, "resendVerification", 1, 1), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	for requestNumber := 1; requestNumber <= 3; requestNumber++ {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/forgot", nil)
		request.RemoteAddr = "203.0.113.9:1234"
		router.ServeHTTP(recorder, request)
		if requestNumber <= 2 && recorder.Code != http.StatusNoContent {
			t.Fatalf("forgot request %d status = %d", requestNumber, recorder.Code)
		}
		if requestNumber == 3 && recorder.Code != http.StatusTooManyRequests {
			t.Fatalf("forgot request %d status = %d, want 429", requestNumber, recorder.Code)
		}
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/resend", nil)
	request.RemoteAddr = "203.0.113.9:1234"
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("isolated resend bucket status = %d", recorder.Code)
	}
}

// onePublicRequestSettings allows an unauthenticated caller one request per
// minute plus a burst of one.
func onePublicRequestSettings() AccessSettings {
	return AccessSettings{PublicLimitPerMinute: 1, PublicBurst: 1}
}

func TestPublicRateLimitsUseDefaultsForNonPositiveSettings(t *testing.T) {
	tests := []struct {
		name      string
		settings  func() AccessSettings
		wantLimit int
		wantBurst int
	}{
		{name: "nil settings", settings: nil, wantLimit: defaultPublicRateLimitPerMinute, wantBurst: defaultPublicRateLimitBurst},
		{name: "zero values", settings: func() AccessSettings { return AccessSettings{} }, wantLimit: defaultPublicRateLimitPerMinute, wantBurst: defaultPublicRateLimitBurst},
		{name: "negative values", settings: func() AccessSettings { return AccessSettings{PublicLimitPerMinute: -5, PublicBurst: -1} }, wantLimit: defaultPublicRateLimitPerMinute, wantBurst: defaultPublicRateLimitBurst},
		{name: "positive values", settings: func() AccessSettings { return AccessSettings{PublicLimitPerMinute: 7, PublicBurst: 3} }, wantLimit: 7, wantBurst: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rl := NewRateLimiter(RateLimitConfig{Settings: tc.settings})
			defer rl.Stop()
			limit, burst := rl.publicRateLimits()
			if limit != tc.wantLimit || burst != tc.wantBurst {
				t.Fatalf("publicRateLimits() = (%d,%d), want (%d,%d)", limit, burst, tc.wantLimit, tc.wantBurst)
			}
		})
	}
}

// Settings are read on every decision, so a changed value applies without
// rebuilding the limiter.
func TestEvaluateAccessReadsSettingsPerDecision(t *testing.T) {
	docsURL := ""
	rl := NewRateLimiter(RateLimitConfig{Settings: func() AccessSettings { return AccessSettings{DocsPublicURL: docsURL} }})
	defer rl.Stop()
	getLimits := func(string) (int, int) { return 1, 1 }
	req := AccessRequest{TenantID: "tenant-1", ClientIP: "10.0.0.2", Path: "/graphql", OperationName: "streamsConnection"}

	EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	denied := EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	if denied.Allowed {
		t.Fatal("expected rate limit to deny request")
	}
	if _, ok := denied.Body["documentation"]; ok {
		t.Fatalf("expected no documentation link without DocsPublicURL, got %#v", denied.Body["documentation"])
	}

	docsURL = "https://docs.example.com"
	denied = EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	if denied.Body["documentation"] != "https://docs.example.com/api/rate-limits" {
		t.Fatalf("expected documentation URL after settings change, got %#v", denied.Body["documentation"])
	}
}

func TestEvaluateAccessRateLimitAddsDocumentation(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{Settings: func() AccessSettings {
		return AccessSettings{DocsPublicURL: "https://docs.example.com"}
	}})
	defer rl.Stop()

	getLimits := func(string) (int, int) { return 1, 1 }

	req := AccessRequest{
		TenantID:      "tenant-1",
		ClientIP:      "10.0.0.2",
		Path:          "/graphql",
		OperationName: "streamsConnection",
	}

	EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)
	decision := EvaluateAccess(context.Background(), req, rl, getLimits, nil, nil, nil, nil, nil)

	if decision.Allowed {
		t.Fatal("expected rate limit to deny request")
	}
	if decision.Body["documentation"] != "https://docs.example.com/api/rate-limits" {
		t.Fatalf("expected documentation URL, got %#v", decision.Body["documentation"])
	}
}

// GraphQL over WebSocket cannot use the HTTP rate-limit middleware (it
// authenticates later, in the connection InitFunc), so it throttles at the
// operation level instead. It must bucket callers exactly as the HTTP path
// does, or the two transports would maintain separate allowances for the same
// caller.
func TestRateLimitBucketKeyMatchesHTTPConvention(t *testing.T) {
	cases := []struct {
		name     string
		tenantID string
		clientIP string
		want     string
	}{
		{"authenticated caller buckets on tenant", "tenant-abc", "203.0.113.9", "tenant-abc"},
		{"anonymous caller buckets per IP", "", "203.0.113.9", "public:203.0.113.9"},
		{"unknown IP still lands in a public bucket", "", "", "public:unknown"},
	}
	for _, tc := range cases {
		if got := RateLimitBucketKey(tc.tenantID, tc.clientIP); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}

	// The anonymous keys must be the ones isPublicTenant recognises, otherwise
	// they would silently escape the public throttle.
	if !isPublicTenant(RateLimitBucketKey("", "203.0.113.9")) {
		t.Error("anonymous bucket not classified as public")
	}
	if isPublicTenant(RateLimitBucketKey("tenant-abc", "203.0.113.9")) {
		t.Error("tenant bucket misclassified as public")
	}
}

func TestPaidHTTPMutationResultIsReplayedWithoutExecutingAgain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var mu sync.Mutex
	var fingerprint string
	var storedResult []byte
	var storedStatus int32
	var executions int
	store := fakeX402Settler{
		claimFn: func(req *purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			if fingerprint == "" {
				fingerprint = req.GetRequestFingerprint()
				return &purserpb.ClaimX402MutationResultResponse{State: "claimed"}, nil
			}
			if fingerprint != req.GetRequestFingerprint() {
				return nil, status.Error(codes.AlreadyExists, "key collision")
			}
			return &purserpb.ClaimX402MutationResultResponse{
				State: "completed", Result: append([]byte(nil), storedResult...),
				StatusCode: storedStatus, ContentType: "application/json",
			}, nil
		},
		completeFn: func(req *purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			storedResult = append([]byte(nil), req.GetResult()...)
			storedStatus = req.GetStatusCode()
			return &purserpb.CompleteX402MutationResultResponse{Completed: true}, nil
		},
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		if handlePaidHTTPMutationIdempotency(c, store, "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "createStream", nil) {
			return
		}
	})
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.JSON(http.StatusCreated, gin.H{"id": "stream-1"})
	})

	request := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "mutation-123")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	first := request(`{"query":"mutation { createStream { id } }"}`)
	second := request(`{"query":"mutation { createStream { id } }"}`)
	if first.Code != http.StatusCreated || second.Code != http.StatusCreated || first.Body.String() != second.Body.String() {
		t.Fatalf("responses differ: first=%d %q second=%d %q", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	if executions != 1 {
		t.Fatalf("mutation executed %d times, want exactly once", executions)
	}
	collision := request(`{"query":"mutation { createStream(input:{name:\"different\"}) { id } }"}`)
	if collision.Code != http.StatusConflict || executions != 1 {
		t.Fatalf("collision status=%d executions=%d, want 409 and one execution", collision.Code, executions)
	}
}

func TestPaidHTTPMutationInProgressDoesNotExecute(t *testing.T) {
	store := fakeX402Settler{
		claimFn: func(*purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
			return &purserpb.ClaimX402MutationResultResponse{State: "in_progress"}, nil
		},
	}
	executions := 0
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if handlePaidHTTPMutationIdempotency(c, store, "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "createStream", nil) {
			return
		}
	})
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.Status(http.StatusCreated)
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"mutation { createStream { id } }"}`))
	req.Header.Set("Idempotency-Key", "mutation-123")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)

	if response.Code != http.StatusConflict || response.Header().Get("Retry-After") != "2" {
		t.Fatalf("response status=%d retry-after=%q, want 409 and 2", response.Code, response.Header().Get("Retry-After"))
	}
	if executions != 0 {
		t.Fatalf("mutation executed %d times while the durable claim was in progress", executions)
	}
}

func TestCompletePaidMutationRetriesTimeoutAfterCommit(t *testing.T) {
	calls := 0
	store := fakeX402Settler{completeFn: func(*purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("reply lost after commit")
		}
		return &purserpb.CompleteX402MutationResultResponse{Completed: true}, nil
	}}
	if err := completePaidMutationResult(store, &purserpb.CompleteX402MutationResultRequest{}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("completion calls=%d want=2", calls)
	}
}

func TestPaidHTTPMutationConcurrentRetryDoesNotExecuteTwice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var mu sync.Mutex
	state := ""
	entered := make(chan struct{})
	release := make(chan struct{})
	executions := 0
	store := fakeX402Settler{
		claimFn: func(*purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			if state == "" {
				state = "claimed"
				return &purserpb.ClaimX402MutationResultResponse{State: "claimed"}, nil
			}
			if state == "completed" {
				return &purserpb.ClaimX402MutationResultResponse{State: "completed", StatusCode: http.StatusCreated}, nil
			}
			return &purserpb.ClaimX402MutationResultResponse{State: "in_progress"}, nil
		},
		completeFn: func(*purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
			mu.Lock()
			state = "completed"
			mu.Unlock()
			return &purserpb.CompleteX402MutationResultResponse{Completed: true}, nil
		},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if handlePaidHTTPMutationIdempotency(c, store, "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "createStream", nil) {
			return
		}
	})
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		close(entered)
		<-release
		c.Status(http.StatusCreated)
	})
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"mutation { createStream { id } }"}`))
		req.Header.Set("Idempotency-Key", "mutation-concurrent")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- request() }()
	<-entered
	second := request()
	if second.Code != http.StatusConflict || executions != 1 {
		t.Fatalf("concurrent response=%d executions=%d, want 409 and one execution", second.Code, executions)
	}
	close(release)
	if first := <-firstDone; first.Code != http.StatusCreated {
		t.Fatalf("first response=%d, want 201", first.Code)
	}
}

func TestPaidHTTPMutationOversizedResultBecomesReplayableTerminalEnvelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var stored *purserpb.CompleteX402MutationResultRequest
	claimed := false
	executions := 0
	store := fakeX402Settler{
		claimFn: func(*purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
			if !claimed {
				claimed = true
				return &purserpb.ClaimX402MutationResultResponse{State: "claimed"}, nil
			}
			return &purserpb.ClaimX402MutationResultResponse{
				State: "completed", Result: stored.GetResult(), ContentType: stored.GetContentType(), StatusCode: stored.GetStatusCode(),
			}, nil
		},
		completeFn: func(req *purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
			stored = req
			return &purserpb.CompleteX402MutationResultResponse{Completed: true}, nil
		},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if handlePaidHTTPMutationIdempotency(c, store, "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "createStream", nil) {
			return
		}
	})
	router.POST("/graphql", func(c *gin.Context) {
		executions++
		c.Data(http.StatusOK, "application/json", bytes.Repeat([]byte("x"), maxPaidMutationCaptureBytes+1))
	})
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"mutation { createStream { id } }"}`))
		req.Header.Set("Idempotency-Key", "mutation-oversized")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	if first := request(); first.Code != http.StatusOK {
		t.Fatalf("first response=%d", first.Code)
	}
	if stored == nil || len(stored.GetResult()) >= maxPaidMutationCaptureBytes || !bytes.Contains(stored.GetResult(), []byte("PAID_MUTATION_RESULT_NOT_REPLAYABLE")) {
		t.Fatalf("stored terminal envelope=%q", stored.GetResult())
	}
	if second := request(); second.Code != http.StatusConflict || executions != 1 {
		t.Fatalf("replay response=%d executions=%d", second.Code, executions)
	}
}

type refreshingBillingChecker struct {
	cached, fresh BillingAccessStatus
	refreshes     int
}

func (c *refreshingBillingChecker) GetBillingAccessStatus(string) (BillingAccessStatus, error) {
	return c.cached, nil
}

func (c *refreshingBillingChecker) RefreshBillingAccessStatus(string) (BillingAccessStatus, error) {
	c.refreshes++
	return c.fresh, nil
}

func TestEvaluateAccessRereadsBillingBeforeRefusing(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	req := AccessRequest{
		TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
		OperationName: "createClip", OperationType: "mutation",
	}
	billing := &refreshingBillingChecker{
		cached: BillingAccessStatus{BillingModel: "postpaid", TierName: "supporter"},
		fresh:  BillingAccessStatus{BillingModel: "prepaid", TierName: "payg"},
	}
	if decision := EvaluateAccess(context.Background(), req, rl, func(string) (int, int) { return 100, 10 }, billing, nil, nil, nil, nil); !decision.Allowed {
		t.Fatalf("a tenant whose tier changed since the cached refusal must be admitted: %+v", decision)
	}
	if billing.refreshes != 1 {
		t.Fatalf("refreshes = %d, want 1", billing.refreshes)
	}

	admitted := &refreshingBillingChecker{cached: BillingAccessStatus{BillingModel: "prepaid", TierName: "payg"}}
	if decision := EvaluateAccess(context.Background(), req, rl, func(string) (int, int) { return 100, 10 }, admitted, nil, nil, nil, nil); !decision.Allowed || admitted.refreshes != 0 {
		t.Fatalf("an admitted request must not re-read billing: %+v refreshes=%d", decision, admitted.refreshes)
	}
}

func TestViewerRushHasIndependentResolutionCapacity(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	for i := 0; i < 100; i++ {
		decision := EvaluateAccess(context.Background(), AccessRequest{
			ClientIP: "198.51.100.42", Path: "viewer://popular", OperationName: "resolveViewerEndpoint", PublicAllowlisted: true,
		}, rl, nil, nil, nil, nil, nil, nil)
		if !decision.Allowed {
			t.Fatalf("viewer %d refused: status %d", i+1, decision.Status)
		}
	}
}

func TestIntegrationCannotExhaustDashboardBucket(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	limits := func(string) (int, int) { return 1, 1 }
	request := AccessRequest{TenantID: "tenant-a", ClientIP: "198.51.100.42", Path: "graphql://me"}
	tokenCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "api_token")
	tokenCtx = context.WithValue(tokenCtx, ctxkeys.KeyAPITokenHash, uint64(42))
	for i := 0; i < 3; i++ {
		EvaluateAccess(tokenCtx, request, rl, limits, nil, nil, nil, nil, nil)
	}
	sessionCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "session")
	sessionCtx = context.WithValue(sessionCtx, ctxkeys.KeySessionID, "session-a")
	if decision := EvaluateAccess(sessionCtx, request, rl, limits, nil, nil, nil, nil, nil); !decision.Allowed {
		t.Fatalf("dashboard blocked by integration: %d", decision.Status)
	}
}

func TestTokensOfOneTenantShareACeiling(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	limits := func(string) (int, int) { return 1, 1 }
	call := func(tenant string, token uint64) AccessDecision {
		ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "api_token")
		ctx = context.WithValue(ctx, ctxkeys.KeyAPITokenHash, token)
		return EvaluateAccess(ctx, AccessRequest{TenantID: tenant, ClientIP: "198.51.100.42", Path: "graphql://me"}, rl, limits, nil, nil, nil, nil, nil)
	}
	admitted := 0
	for token := range uint64(50) {
		if call("tenant-a", token).Allowed {
			admitted++
		}
	}
	if admitted < tokenTotalFactor || admitted > 2*tokenTotalFactor {
		t.Fatalf("50 tokens admitted %d requests, want between %d and %d", admitted, tokenTotalFactor, 2*tokenTotalFactor)
	}
	if decision := call("tenant-b", 1); !decision.Allowed {
		t.Fatalf("another tenant was refused: %d", decision.Status)
	}
}

func TestAuthenticatedViewerRushDoesNotConsumeDashboardLimit(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	limits := func(string) (int, int) { return 1, 1 }
	request := AccessRequest{TenantID: "tenant-a", ClientIP: "198.51.100.42", Path: "viewer://popular", OperationName: "resolveViewerEndpoint"}
	for i := 0; i < 10; i++ {
		if decision := EvaluateAccess(ctx, request, rl, limits, nil, nil, nil, nil, nil); !decision.Allowed {
			t.Fatalf("viewer %d refused: %d", i+1, decision.Status)
		}
	}
	dashboard := request
	dashboard.OperationName = "me"
	dashboard.Path = "graphql://me"
	if decision := EvaluateAccess(ctx, dashboard, rl, limits, nil, nil, nil, nil, nil); !decision.Allowed {
		t.Fatalf("viewer rush exhausted dashboard bucket: %d", decision.Status)
	}
}

// Purser's uncoded refusal names wallet and configuration state; the public
// 402 carries a generic message instead. A coded refusal is a public reason
// and is passed through with its fields.
func TestBuild402ResponseHidesUncodedRequirementRefusals(t *testing.T) {
	internal := "x402 not ready: base gas balance 0 wei is below 50000000000000 wei"
	response := build402Response(context.Background(), "tenant-1", "op", "/path", fakeX402Provider{
		requirements: &purserpb.PaymentRequirements{X402Version: 2, Error: internal, TopupUrl: "/account/billing"},
	}, nil)
	body, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if response["message"] != "x402 payments are temporarily unavailable" || strings.Contains(string(body), "wei") {
		t.Fatalf("public 402 = %s, want the generic unavailable message", body)
	}
	if response["code"] != "INSUFFICIENT_BALANCE" {
		t.Fatalf("code = %v, want INSUFFICIENT_BALANCE", response["code"])
	}

	coded := build402Response(context.Background(), "tenant-1", "op", "/path", fakeX402Provider{
		requirements: &purserpb.PaymentRequirements{
			X402Version: 2, Error: "Complete your billing country before paying.", ErrorCode: "BILLING_PROFILE_REQUIRED",
			RequiredFields: []string{"country"},
		},
	}, nil)
	if coded["message"] != "Complete your billing country before paying." || coded["code"] != "BILLING_PROFILE_REQUIRED" ||
		!reflect.DeepEqual(coded["required_fields"], []string{"country"}) {
		t.Fatalf("coded refusal = %#v", coded)
	}
}
