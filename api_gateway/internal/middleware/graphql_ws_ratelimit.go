package middleware

import (
	"context"
	"fmt"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gin-gonic/gin"
)

// RateLimitsForBucket resolves the limits for a bucket key produced by
// RateLimitBucketKey.
//
// Anonymous callers are bucketed as "public:<ip>", which is not a tenant:
// asking Quartermaster to validate it returns (0, 0), and RateLimiter.Allow
// treats a nonpositive limit as "misconfigured, allow" — so routing an
// anonymous caller through tenant lookup silently disables the limit it was
// meant to enforce, and costs a validation RPC per operation. Public buckets
// therefore use rl's public limits, exactly as the HTTP path does.
func RateLimitsForBucket(rl *RateLimiter, bucket string, tenantLimits func(string) (int, int)) (limit, burst int) {
	if isPublicTenant(bucket) {
		return rl.publicRateLimits()
	}
	if tenantLimits == nil {
		return 0, 0
	}
	return tenantLimits(bucket)
}

// GraphQLOperationRateLimit throttles GraphQL operations that did not pass
// through the HTTP rate-limit middleware.
//
// The HTTP middleware cannot cover WebSocket traffic: a WS connection
// authenticates later, in the transport's InitFunc, so limiting at upgrade time
// would bucket every caller as anonymous. But GraphQL over WS executes queries
// — including the public allowlisted ones — so without a check here an
// anonymous socket can call an uncached resolver without limit.
//
// Operations carrying a gin context arrived over HTTP and were already charged.
func GraphQLOperationRateLimit(rl *RateLimiter, tenantLimits func(string) (int, int)) graphql.OperationMiddleware {
	return func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		if ginCtx, ok := ctx.Value(ctxkeys.KeyGinContext).(*gin.Context); ok && ginCtx != nil {
			return next(ctx)
		}
		if rl == nil || !graphql.HasOperationContext(ctx) {
			return next(ctx)
		}
		if retryAfter, throttled := rl.refusalThrottled(ctx); throttled {
			return TerminalGraphQLError(ctx, refusalMessage(retryAfter), refusalThrottledCode)
		}
		bucket := RateLimitBucketKey(ctxkeys.GetTenantID(ctx), ctxkeys.GetClientIP(ctx))
		limit, burst := RateLimitsForBucket(rl, bucket, tenantLimits)
		if allowed, _, resetSeconds := rl.AllowN(bucket, limit, burst, graphQLContextCost(ctx)); !allowed {
			return TerminalGraphQLError(ctx, fmt.Sprintf("rate limit exceeded, retry in %ds", resetSeconds), "")
		}
		return next(ctx)
	}
}

func graphQLContextCost(ctx context.Context) int {
	opCtx := graphql.GetOperationContext(ctx)
	if opCtx == nil || opCtx.Operation == nil {
		return 1
	}
	return graphQLOperationCost(string(opCtx.Operation.Operation), GraphQLRootFields(ctx))
}
