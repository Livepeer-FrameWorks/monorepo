package middleware

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	sharedclients "github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// A signed-in caller may have this many requests refused as invalid or not
// permitted at once (the per-minute rate plus the burst), then this many per
// minute. Refusals cost the platform a validation or permission lookup and
// bring a working client nothing, so only a client that repeats them runs out.
// A request that succeeds, or that fails on the platform's side, costs none.
const (
	refusalsPerMinute = 12
	refusalBurst      = 18
)

const refusalThrottledCode = "RATE_LIMITED"

// refusalKey is the caller whose refusals are counted together: one API token,
// or one user's sessions. Callers without an identity return "": they are
// limited by client network, which unrelated people share.
func refusalKey(ctx context.Context) string {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" || ctxkeys.IsDemoMode(ctx) {
		return ""
	}
	switch ctxkeys.GetAuthType(ctx) {
	case "api_token":
		if tokenHash, ok := ctx.Value(ctxkeys.KeyAPITokenHash).(uint64); ok {
			return fmt.Sprintf("refused:%s:token:%x", tenantID, tokenHash)
		}
	case "jwt", "wallet", "session":
		if userID := ctxkeys.GetUserID(ctx); userID != "" {
			return "refused:" + tenantID + ":user:" + userID
		}
	}
	return ""
}

// ChargeRefusal counts one refused request against its caller.
func (rl *RateLimiter) ChargeRefusal(ctx context.Context) {
	if key := refusalKey(ctx); rl != nil && key != "" {
		rl.Allow(key, refusalsPerMinute, refusalBurst)
	}
}

// refusalThrottled reports whether the caller spent its refusals, and the
// seconds until it may send another request.
func (rl *RateLimiter) refusalThrottled(ctx context.Context) (retryAfter int, throttled bool) {
	key := refusalKey(ctx)
	if rl == nil || key == "" {
		return 0, false
	}
	allowed, retryAfter := rl.Peek(key, refusalsPerMinute, refusalBurst)
	return retryAfter, !allowed
}

// RefusalDecision is the 429 for a caller that spent its refusals, or nil.
func (rl *RateLimiter) RefusalDecision(ctx context.Context) *AccessDecision {
	retryAfter, throttled := rl.refusalThrottled(ctx)
	if !throttled {
		return nil
	}
	if rl.config.Logger != nil {
		rl.config.Logger.WithField("tenant_id", ctxkeys.GetTenantID(ctx)).
			WithField("user_id", ctxkeys.GetUserID(ctx)).
			WithField("retry_after", retryAfter).
			Warn("Slowed a caller whose requests are repeatedly refused")
	}
	body := map[string]any{
		"error":       "too_many_refused_requests",
		"code":        refusalThrottledCode,
		"message":     refusalMessage(retryAfter),
		"retry_after": retryAfter,
	}
	if docsURL := strings.TrimSpace(rl.settings().DocsPublicURL); docsURL != "" {
		body["documentation"] = docsURL + "/api/rate-limits"
	}
	return &AccessDecision{
		Status:  http.StatusTooManyRequests,
		Headers: map[string]string{"Retry-After": strconv.Itoa(retryAfter)},
		Body:    body,
	}
}

func refusalMessage(retryAfter int) string {
	return fmt.Sprintf("too many of your recent requests were invalid or not permitted; correct them and retry in %ds", retryAfter)
}

// CallRefused reports whether a request that ended in err, or in an in-band
// error result, was refused as invalid or not permitted. Nothing counts when a
// service call failed on the platform's side.
func CallRefused(err error, errorResult bool, outcomes *sharedclients.CallOutcomes) bool {
	if outcomes.Faulted() {
		return false
	}
	classes := GRPCErrorClasses(err)
	if classes.Forbidden+classes.InvalidArgument > 0 {
		return true
	}
	return (err != nil || errorResult) && outcomes.Refused()
}

type refusedQueryKey struct{}

// GraphQLRefusalScope makes the refused root fields of one query count once: a
// page selects several fields its viewer may not read. It must run before
// GraphQLFieldRefusals.
func GraphQLRefusalScope() graphql.OperationMiddleware {
	return func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		return next(context.WithValue(ctx, refusedQueryKey{}, &sync.Once{}))
	}
}

// GraphQLFieldRefusals charges refused root fields to the caller, including a
// mutation that answers with a typed error inside data. It stops the remaining
// mutations of a document once the caller has spent its refusals, so batching
// does not avoid the limit.
func GraphQLFieldRefusals(rl *RateLimiter) graphql.FieldMiddleware {
	return func(ctx context.Context, next graphql.Resolver) (any, error) {
		field := graphql.GetFieldContext(ctx)
		if field == nil || refusalKey(ctx) == "" || isResolution(field.Field.Name) {
			return next(ctx)
		}
		switch field.Object {
		case "Mutation":
			if retryAfter, throttled := rl.refusalThrottled(ctx); throttled {
				return nil, &gqlerror.Error{
					Message:    refusalMessage(retryAfter),
					Path:       graphql.GetPath(ctx),
					Extensions: map[string]any{"code": refusalThrottledCode, "retry_after": retryAfter},
				}
			}
			callCtx, outcomes := sharedclients.WithCallOutcomes(ctx)
			result, err := next(callCtx)
			_, errorResult := result.(interface{ IsError() })
			if CallRefused(err, errorResult, outcomes) {
				rl.ChargeRefusal(ctx)
			}
			return result, err
		case "Query":
			callCtx, outcomes := sharedclients.WithCallOutcomes(ctx)
			result, err := next(callCtx)
			if once, ok := ctx.Value(refusedQueryKey{}).(*sync.Once); ok && CallRefused(err, false, outcomes) {
				once.Do(func() { rl.ChargeRefusal(ctx) })
			}
			return result, err
		}
		return next(ctx)
	}
}

// isResolution reports the operations viewers and encoders call on their way
// to media. They have their own limit and are never slowed by refusals.
func isResolution(operation string) bool {
	return operation == "resolveViewerEndpoint" || operation == "resolveIngestEndpoint"
}
