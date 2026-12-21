package middleware

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
)

func refusalCaller(authType, tenantID, userID string, tokenHash uint64) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, userID)
	if tokenHash != 0 {
		ctx = context.WithValue(ctx, ctxkeys.KeyAPITokenHash, tokenHash)
	}
	return ctx
}

func evaluateFor(ctx context.Context, rl *RateLimiter, operation string) AccessDecision {
	return EvaluateAccess(ctx, AccessRequest{
		TenantID: ctxkeys.GetTenantID(ctx), ClientIP: "192.0.2.1", OperationName: operation, PublicAllowlisted: true,
	}, rl, func(string) (int, int) { return 1000, 1000 }, nil, nil, nil, nil, nil)
}

func TestRefusalSlowdownIsPerCallerAndRecovers(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	token := refusalCaller("api_token", "tenant", "user", 7)
	for range 200 {
		rl.ChargeRefusal(token)
		rl.ChargeRefusal(refusalCaller("", "", "", 0))
	}
	decision := evaluateFor(token, rl, "streamsConnection")
	if decision.Allowed || decision.Status != http.StatusTooManyRequests || decision.Headers["Retry-After"] == "" {
		t.Fatalf("exhausted token decision = %+v, want 429 with Retry-After", decision)
	}
	for name, ctx := range map[string]context.Context{
		"another token":    refusalCaller("api_token", "tenant", "user", 8),
		"the user session": refusalCaller("jwt", "tenant", "user", 0),
		"another tenant":   refusalCaller("api_token", "other", "user", 7),
		"anonymous":        refusalCaller("", "", "", 0),
	} {
		if got := evaluateFor(ctx, rl, "streamsConnection"); !got.Allowed {
			t.Errorf("%s was slowed: %+v", name, got)
		}
	}
	if got := evaluateFor(token, rl, "resolveViewerEndpoint"); !got.Allowed {
		t.Errorf("playback resolution was slowed: %+v", got)
	}

	value, ok := rl.buckets.Load(refusalKey(token))
	if !ok {
		t.Fatal("no refusal bucket")
	}
	bucket := value.(*tokenBucket) //nolint:errcheck // type guaranteed by the limiter
	bucket.mu.Lock()
	bucket.lastUpdate = bucket.lastUpdate.Add(-time.Minute)
	bucket.mu.Unlock()
	if got := evaluateFor(token, rl, "streamsConnection"); !got.Allowed {
		t.Fatalf("caller still slowed after a quiet minute: %+v", got)
	}
}

// Several forbidden fields on one page are one refused request.
func TestRefusedQueryCountsOnce(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	caller := refusalCaller("jwt", "tenant", "user", 0)
	for range (refusalsPerMinute + refusalBurst) / 2 {
		GraphQLRefusalScope()(caller, func(ctx context.Context) graphql.ResponseHandler {
			for range 10 {
				fieldCtx := graphql.WithFieldContext(ctx, &graphql.FieldContext{
					Object: "Query", Field: graphql.CollectedField{Field: &ast.Field{Name: "billingStatus"}},
				})
				_, _ = GraphQLFieldRefusals(rl)(fieldCtx, func(context.Context) (any, error) { return nil, ErrForbidden })
			}
			return nil
		})
	}
	if _, throttled := rl.refusalThrottled(caller); throttled {
		t.Fatal("fields of one query were counted separately")
	}
}

func TestRefusedCallerIsSlowedOverWebSocket(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	caller := graphql.WithOperationContext(refusalCaller("jwt", "tenant", "user", 0), &graphql.OperationContext{})
	served := 0
	run := func() *graphql.Response {
		handler := GraphQLOperationRateLimit(rl, func(string) (int, int) { return 1000, 1000 })
		return handler(caller, func(ctx context.Context) graphql.ResponseHandler {
			served++
			return graphql.OneShot(&graphql.Response{})
		})(caller)
	}
	if run(); served != 1 {
		t.Fatal("a caller without refusals was not served")
	}
	for range refusalsPerMinute + refusalBurst {
		rl.ChargeRefusal(caller)
	}
	response := run()
	if served != 1 || len(response.Errors) != 1 || response.Errors[0].Extensions["code"] != refusalThrottledCode {
		t.Fatalf("exhausted WebSocket caller: served=%d response=%+v", served, response)
	}
}
