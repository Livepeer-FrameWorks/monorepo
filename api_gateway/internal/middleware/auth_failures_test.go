package middleware

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/gin-gonic/gin"
)

// A WebSocket checks its credential in connection_init, after the HTTP guard
// saw a 101, so without the reporter every socket could guess one token.
func TestWebsocketInitChargesRejectedCredentialsToTheGuard(t *testing.T) {
	var charged []string
	ctx := context.WithValue(context.Background(), authFailureReporterKey{}, func(reason string) { charged = append(charged, reason) })
	initFn := GraphQLWebsocketInit(nil, []byte("test-secret"), nil)
	for _, header := range []string{"Bearer fw_guess", "Basic Zm9v"} {
		if _, _, err := initFn(ctx, transport.InitPayload{"Authorization": header}); err == nil {
			t.Fatalf("%q authenticated", header)
		}
	}
	if len(charged) != 2 || charged[0] != AuthFailureInvalidCredential {
		t.Fatalf("charged %v, want two invalid_credential failures", charged)
	}
}

type recordedAuthFailure struct{ ip, surface, reason string }

type authFailureRecorder struct {
	mu      sync.Mutex
	records []recordedAuthFailure
}

func (r *authFailureRecorder) RecordAuthFailure(clientIP, surface, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, recordedAuthFailure{clientIP, surface, reason})
}

func (r *authFailureRecorder) count(reason string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, rec := range r.records {
		if rec.reason == reason {
			n++
		}
	}
	return n
}

// guardedRouter serves /graphql behind AuthFailureGuard and PublicOrJWTAuth,
// as Bridge does. Commodore is absent, so every bearer token that is not a
// valid session JWT is rejected with 401; checks counts the credential checks
// that reached the handler chain.
func guardedRouter(t *testing.T, sink AuthFailureSink) (*gin.Engine, *int) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rl := NewRateLimiter(RateLimitConfig{})
	t.Cleanup(rl.Stop)
	checks := 0
	router := gin.New()
	group := router.Group("/graphql", AuthFailureGuard(rl, nil, sink), func(c *gin.Context) {
		checks++
		c.Next()
	}, PublicOrJWTAuth([]byte("test-secret"), nil))
	group.POST("", func(c *gin.Context) { c.Status(http.StatusOK) })
	return router, &checks
}

func postWithToken(router *gin.Engine, remote, token string) int {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql",
		strings.NewReader(`{"query":"{ streamsConnection { totalCount } }"}`))
	request.RemoteAddr = remote
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	router.ServeHTTP(recorder, request)
	return recorder.Code
}

// Guessing API tokens costs Bridge a Commodore lookup per guess and was
// limited only by the tenant bucket the guesser never reaches. A client
// network is refused once its failure budget is spent, before any check.
func TestAuthFailureGuardRefusesANetworkThatKeepsFailing(t *testing.T) {
	sink := &authFailureRecorder{}
	router, checks := guardedRouter(t, sink)

	for i := 0; i < 200; i++ {
		_ = postWithToken(router, fmt.Sprintf("[2001:db8:5:5::%x]:443", i+1), fmt.Sprintf("fw_guess_%d", i))
	}
	if *checks > authFailurePerMinute+authFailureBurst+1 {
		t.Fatalf("%d of 200 guesses from one /64 reached the credential check, want at most %d", *checks, authFailurePerMinute+authFailureBurst+1)
	}
	if code := postWithToken(router, "[2001:db8:5:5::1]:443", "fw_guess_more"); code != http.StatusTooManyRequests {
		t.Fatalf("throttled network got %d, want 429", code)
	}
	if sink.count(AuthFailureInvalidCredential) == 0 || sink.count(AuthFailureIPThrottled) == 0 {
		t.Fatalf("failures and refusals were not recorded: %+v", sink.records)
	}
	// Another network still reaches the check.
	if code := postWithToken(router, "198.51.100.4:443", "fw_other"); code != http.StatusUnauthorized {
		t.Fatalf("unrelated network got %d, want its own 401", code)
	}
}

// A missing or lapsed credential is not a guess: browsers returning after
// their session expired must never be throttled by it.
func TestAuthFailureGuardIgnoresMissingCredentials(t *testing.T) {
	sink := &authFailureRecorder{}
	router, checks := guardedRouter(t, sink)
	for i := 0; i < 100; i++ {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql",
			strings.NewReader(`{"query":"{ streamsConnection { totalCount } }"}`))
		request.RemoteAddr = "203.0.113.50:443"
		request.AddCookie(&http.Cookie{Name: "refresh_token", Value: "r"})
		router.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("request %d got %d, want TOKEN_EXPIRED 401", i, recorder.Code)
		}
	}
	if *checks != 100 || len(sink.records) != 0 {
		t.Fatalf("expired sessions were charged: checks=%d records=%+v", *checks, sink.records)
	}
}

// PublicOrJWTAuth reads the whole body before it knows who is calling.
func TestPublicOrJWTAuthBoundsTheUnauthenticatedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	reached := false
	router.POST("/graphql", PublicOrJWTAuth([]byte("test-secret"), nil), func(c *gin.Context) { reached = true })
	body := `{"query":"{ serverInfo { version } }","variables":{"pad":"` + strings.Repeat("a", MaxGraphQLRequestBytes) + `"}}`
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", bytes.NewReader([]byte(body)))
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusRequestEntityTooLarge || reached {
		t.Fatalf("oversized anonymous body: status %d, reached handler %v; want 413", recorder.Code, reached)
	}
}

// The public allowlist check parses the document before authentication; it
// must not parse more than the executor would.
func TestAllowlistCheckStopsAtTheTokenLimit(t *testing.T) {
	query := "{ serverInfo { " + strings.Repeat("version ", MaxGraphQLQueryTokens) + "} }"
	start := time.Now()
	if isAllowlistedOperation(query, "") {
		t.Fatal("document over the token limit was allowlisted")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("allowlist check took %s", elapsed)
	}
}

func TestUsageTrackerFlushesAuthFailuresAsAPlatformEventWithoutAddresses(t *testing.T) {
	dl := &recordingDecklog{}
	tracker := NewUsageTracker(UsageTrackerConfig{Decklog: dl, FlushInterval: time.Hour, ServiceTenantID: "00000000-0000-0000-0000-000000000001"})
	defer tracker.Stop()

	tracker.RecordAuthFailure("203.0.113.7", "/auth/login", AuthFailureInvalidCredential)
	tracker.RecordAuthFailure("203.0.113.99", "/auth/login", AuthFailureInvalidCredential)
	tracker.RecordAuthFailure("2001:db8:1:2::5", "/graphql", AuthFailureIPThrottled)
	tracker.flush()

	var batch *ipcpb.APIAuthFailureBatch
	for _, event := range dl.delivered {
		if event.GetEventType() != serviceevents.APIAuthFailureBatch {
			continue
		}
		if event.GetTenantId() != "" {
			t.Fatalf("auth failure batch carries tenant %q", event.GetTenantId())
		}
		if !serviceevents.PlatformScoped(event.GetEventType()) {
			t.Fatal("Decklog would refuse the tenantless batch")
		}
		batch = event.GetApiAuthFailureBatch()
	}
	if batch == nil {
		t.Fatalf("no api_auth_failure_batch among %d events", len(dl.delivered))
	}
	got := map[string]uint32{}
	for _, agg := range batch.GetAggregates() {
		got[agg.GetIpPrefix()+" "+agg.GetSurface()+" "+agg.GetReason()] = agg.GetCount()
		if agg.GetFirstSeen() == 0 || agg.GetLastSeen() < agg.GetFirstSeen() {
			t.Fatalf("aggregate times not set: %+v", agg)
		}
	}
	want := map[string]uint32{
		"203.0.113.0/24 /auth/login invalid_credential": 2,
		"2001:db8:1::/48 /graphql ip_throttled":         1,
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("aggregates = %v, want %v", got, want)
	}

	dl.delivered = nil
	tracker.flush()
	for _, event := range dl.delivered {
		if event.GetEventType() == serviceevents.APIAuthFailureBatch {
			t.Fatal("an empty window sent another batch")
		}
	}
}

func TestUsageTrackerBoundsAuthFailureNetworksPerWindow(t *testing.T) {
	tracker := NewUsageTracker(UsageTrackerConfig{FlushInterval: time.Hour})
	defer tracker.Stop()
	for i := 0; i < maxAuthFailureKeys+500; i++ {
		tracker.RecordAuthFailure(fmt.Sprintf("10.%d.%d.1", i/256, i%256), "/auth/login", AuthFailureInvalidCredential)
	}
	tracker.authFailuresMu.Lock()
	defer tracker.authFailuresMu.Unlock()
	if len(tracker.authFailures) > maxAuthFailureKeys+1 {
		t.Fatalf("window holds %d rows", len(tracker.authFailures))
	}
	if agg := tracker.authFailures[authFailureKey{Surface: "/auth/login", Reason: AuthFailureInvalidCredential}]; agg == nil || agg.Count != 500 {
		t.Fatalf("overflow networks not counted under the empty prefix: %+v", agg)
	}
}
