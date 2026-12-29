//nolint:errcheck // Response replay writes to Gin's already-owned writer; transport errors terminate the request.
package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/accesspolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	x402 "github.com/Livepeer-FrameWorks/monorepo/pkg/x402"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// RateLimitConfig configures the rate limiter
type RateLimitConfig struct {
	// BurstIsCapacity uses burst as the bucket capacity, with limit as the
	// per-minute refill rate. Existing admission limits use limit + burst.
	BurstIsCapacity bool
	// Logger for rate limit events
	Logger logging.Logger
	// CleanupInterval is how often to clean up expired entries (default: 1 minute)
	CleanupInterval time.Duration
	// Settings is read on every access decision, so an env-file reload takes
	// effect. Nil uses the default public limits and no documentation link.
	Settings func() AccessSettings
}

// AccessSettings are the rate-limit settings read on each access decision.
type AccessSettings struct {
	// PublicLimitPerMinute and PublicBurst bound unauthenticated callers per
	// client IP. Values below 1 use the defaults.
	PublicLimitPerMinute int
	PublicBurst          int
	// DocsPublicURL links 429 responses to the rate-limit documentation when
	// non-empty.
	DocsPublicURL string
}

// RateLimiter implements a sliding window rate limiter
type RateLimiter struct {
	config  RateLimitConfig
	buckets sync.Map // map[tenantID]*tokenBucket
	stopCh  chan struct{}
}

// tokenBucket tracks request counts for a tenant
type tokenBucket struct {
	mu          sync.Mutex
	tokens      float64   // Current available tokens
	lastUpdate  time.Time // Last time tokens were updated
	limit       int       // Requests per minute
	burst       int       // Burst allowance
	lastRequest time.Time // For cleanup
}

// NewRateLimiter creates a new rate limiter
func NewRateLimiter(config RateLimitConfig) *RateLimiter {
	if config.CleanupInterval <= 0 {
		config.CleanupInterval = time.Minute
	}

	rl := &RateLimiter{
		config: config,
		stopCh: make(chan struct{}),
	}

	// Start cleanup goroutine
	go rl.cleanupLoop()

	return rl
}

// Stop stops the rate limiter cleanup goroutine
func (rl *RateLimiter) Stop() {
	close(rl.stopCh)
}

// cleanupLoop periodically removes stale buckets
func (rl *RateLimiter) cleanupLoop() {
	ticker := time.NewTicker(rl.config.CleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			rl.cleanup()
		case <-rl.stopCh:
			return
		}
	}
}

// cleanup removes buckets that haven't been used in 5 minutes
func (rl *RateLimiter) cleanup() {
	threshold := time.Now().Add(-5 * time.Minute)
	rl.buckets.Range(func(key, value interface{}) bool {
		bucket := value.(*tokenBucket) //nolint:errcheck // type guaranteed by sync.Map usage
		bucket.mu.Lock()
		if bucket.lastRequest.Before(threshold) {
			bucket.mu.Unlock()
			rl.buckets.Delete(key)
		} else {
			bucket.mu.Unlock()
		}
		return true
	})
}

// Allow checks if a request is allowed for the given tenant
// Returns: allowed, remaining tokens, reset time (seconds until bucket refills)
// IMPORTANT: limit and burst must be provided by the caller from the billing tier policy.
func (rl *RateLimiter) Allow(tenantID string, limit, burst int) (allowed bool, remaining int, resetSeconds int) {
	return rl.AllowN(tenantID, limit, burst, 1)
}

// AllowN is Allow for a request that spends cost tokens. A request that costs
// more than the bucket holds is always refused.
func (rl *RateLimiter) AllowN(tenantID string, limit, burst, cost int) (allowed bool, remaining int, resetSeconds int) {
	// A missing policy never creates an accidental deny-all bucket.
	if limit <= 0 || burst <= 0 {
		// This should never happen if properly configured
		// Log and allow the request rather than block incorrectly
		if rl.config.Logger != nil {
			rl.config.Logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"limit":     limit,
				"burst":     burst,
			}).Error("Rate limit called with invalid limits - check Quartermaster integration")
		}
		return true, 0, 0
	}

	capacity := limit + burst
	if rl.config.BurstIsCapacity {
		capacity = burst
	}
	// Get or create bucket for tenant
	bucketI, _ := rl.buckets.LoadOrStore(tenantID, &tokenBucket{
		tokens:      float64(capacity), // Start with full bucket
		lastUpdate:  time.Now(),
		limit:       limit,
		burst:       burst,
		lastRequest: time.Now(),
	})
	bucket := bucketI.(*tokenBucket) //nolint:errcheck // type guaranteed by sync.Map usage

	bucket.mu.Lock()
	defer bucket.mu.Unlock()

	now := time.Now()
	bucket.lastRequest = now

	// Update limit/burst if changed
	if bucket.limit != limit || bucket.burst != burst {
		bucket.limit = limit
		bucket.burst = burst
	}

	// Calculate tokens to add since last update (token bucket algorithm)
	// Rate: limit tokens per minute = limit/60 tokens per second
	elapsed := now.Sub(bucket.lastUpdate).Seconds()
	tokensToAdd := elapsed * float64(limit) / 60.0
	bucket.tokens += tokensToAdd
	bucket.lastUpdate = now

	maxTokens := float64(capacity)
	if bucket.tokens > maxTokens {
		bucket.tokens = maxTokens
	}

	// Check if we have tokens available
	needed := float64(cost)
	if bucket.tokens >= needed {
		bucket.tokens -= needed
		remaining = int(bucket.tokens)
		// Calculate reset time (time until bucket is full again)
		tokensNeeded := maxTokens - bucket.tokens
		resetSeconds = int(tokensNeeded * 60.0 / float64(limit))
		return true, remaining, resetSeconds
	}

	// Rate limited - calculate when tokens will be available
	tokensNeeded := needed - bucket.tokens
	secondsUntilToken := tokensNeeded * 60.0 / float64(limit)
	resetSeconds = int(secondsUntilToken) + 1

	return false, 0, resetSeconds
}

// Peek reports whether Allow would admit one request for key now, without
// spending a token or creating a bucket. It returns the seconds until a
// token is available when it would not.
func (rl *RateLimiter) Peek(key string, limit, burst int) (allowed bool, resetSeconds int) {
	if rl == nil || limit <= 0 || burst <= 0 {
		return true, 0
	}
	bucketI, ok := rl.buckets.Load(key)
	if !ok {
		return true, 0
	}
	bucket := bucketI.(*tokenBucket) //nolint:errcheck // type guaranteed by sync.Map usage
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	capacity := limit + burst
	if rl.config.BurstIsCapacity {
		capacity = burst
	}
	tokens := min(bucket.tokens+time.Since(bucket.lastUpdate).Seconds()*float64(limit)/60.0, float64(capacity))
	if tokens >= 1.0 {
		return true, 0
	}
	return false, int((1.0-tokens)*60.0/float64(limit)) + 1
}

// BillingAccessStatus is the one coherent billing snapshot used for an access
// decision. Fetching its fields independently can mix cache generations and,
// on lookup failure, used to turn an unknown tenant into implicit postpaid.
type BillingAccessStatus struct {
	BillingModel       string
	TierName           string
	CollectionReady    bool
	CollectionProvider string
	IsBalanceNegative  bool
	// IsSuspended is the billing suspension, which a payment lifts.
	IsSuspended bool
	// GrantExpired marks a billing suspension because a trial or an arranged
	// plan ended. A top-up does not lift it.
	GrantExpired bool
	// OperatorSuspended is a platform operator's suspension of the tenant. It
	// refuses every operation, and no payment lifts it.
	OperatorSuspended bool
}

// BillingChecker provides billing status checks for the rate limit middleware.
type BillingChecker interface {
	GetBillingAccessStatus(tenantID string) (BillingAccessStatus, error)
}

// BillingRefresher re-reads a tenant's billing status past its cache.
type BillingRefresher interface {
	RefreshBillingAccessStatus(tenantID string) (BillingAccessStatus, error)
}

// billingStatusRefuses reports whether a billing snapshot refuses the request.
func billingStatusRefuses(status BillingAccessStatus, req AccessRequest, unfundedAllowed bool) bool {
	if status.OperatorSuspended {
		return true
	}
	if status.IsSuspended && !suspendedRequestAllowed(req) {
		return true
	}
	if unfundedAllowed {
		return false
	}
	switch status.BillingModel {
	case "prepaid":
		return status.IsBalanceNegative
	case "postpaid":
		return !strings.EqualFold(status.TierName, "free") && !status.CollectionReady
	}
	return false
}

// X402Provider provides x402 payment requirements for 402 responses
type X402Provider interface {
	GetPaymentRequirements(ctx context.Context, tenantID, resource string) (*purserpb.PaymentRequirements, error)
}

// X402Settler handles x402 payment settlement
type X402Settler interface {
	VerifyX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.VerifyX402PaymentResponse, error)
	SettleX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.SettleX402PaymentResponse, error)
	GetTenantAdmissionStatus(ctx context.Context, tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error)
	ClaimX402MutationResult(ctx context.Context, req *purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error)
	CompleteX402MutationResult(ctx context.Context, req *purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error)
}

type AccessRequest struct {
	TenantID       string
	ClientIP       string
	Path           string
	OperationName  string
	OperationNames []string
	// Cost is the tokens the request spends from its rate limit; zero spends one.
	Cost              int
	OperationType     string
	XPayment          string
	PublicAllowlisted bool
	// AllowAnonymousViewerPayment preserves the public viewer-pay authorization
	// boundary when billing is attributed to the resolved content owner.
	AllowAnonymousViewerPayment bool

	// RateLimitTenantID, when non-nil, is the CALLER's own identity used solely for
	// the rate-limit bucket, decoupled from TenantID (which drives billing/owner
	// attribution). An empty string means an anonymous caller → per-IP public
	// bucket. Nil (the default) means "share TenantID for both". This exists so a
	// public caller resolving an owned resource (e.g. anonymous viewer playback)
	// is throttled on its own IP bucket and cannot exhaust the owner's tenant bucket.
	RateLimitTenantID *string
}

type AccessDecision struct {
	Allowed     bool
	Status      int
	Headers     map[string]string
	Body        map[string]any
	X402Settled bool
	X402QuoteID string
}

// Suspended tenants get only the account and payment-recovery surface. This is
// deliberately narrower than zero-balance prepaid access: suspension is an
// independent enforcement state and must not reopen control-plane mutation
// access merely because those mutations do not immediately incur usage.
var suspendedRecoveryAllowlist = map[string]bool{
	"authSessionsConnection":        true,
	"securityActivityConnection":    true,
	"renameAuthSession":             true,
	"revokeAuthSession":             true,
	"revokeOtherAuthSessions":       true,
	"changePassword":                true,
	"prepaidBalance":                true,
	"balanceTransactionsConnection": true,
	"createCardTopup":               true,
	"createCryptoTopup":             true,
	"billingDetails":                true,
	"updateBillingDetails":          true,
	"billingStatus":                 true,
	"invoicesConnection":            true,
	"billingTiers":                  true,
	"mollieMandates":                true,
	"cryptoTopupStatus":             true,
	"createPayment":                 true,
	"createStripeCheckout":          true,
	"createStripeBillingPortal":     true,
	"createMollieFirstPayment":      true,
	"createMollieSubscription":      true,
	"submitX402Payment":             true,
	"changeBillingTier":             true,
	"me":                            true,
	"tenant":                        true,
	"logout":                        true,
	"linkEmail":                     true,
	"promoteToPaid":                 true,

	"mcp:initialize":                            true,
	"mcp:tools/list":                            true,
	"mcp:resources/list":                        true,
	"mcp:resources/templates/list":              true,
	"mcp:prompts/list":                          true,
	"mcp:prompts/get":                           true,
	"mcp:tools/call:update_billing_details":     true,
	"mcp:tools/call:topup_balance":              true,
	"mcp:tools/call:check_topup":                true,
	"mcp:tools/call:pay_invoice":                true,
	"mcp:tools/call:get_payment_options":        true,
	"mcp:tools/call:submit_payment":             true,
	"mcp:resources/read:account://status":       true,
	"mcp:resources/read:billing://balance":      true,
	"mcp:resources/read:billing://pricing":      true,
	"mcp:resources/read:billing://transactions": true,
	"mcp:resources/read:billing://invoices":     true,
	"mcp:resources/read:billing://payments":     true,
	"mcp:resources/read:billing://documents":    true,
}

// RateLimitMiddlewareWithX402 combines billing enforcement, payment
// requirements, and x402 payment-signature settlement.
func RateLimitMiddlewareWithX402(rl *RateLimiter, getLimits func(tenantID string) (limit, burst int), billingChecker BillingChecker, x402Provider X402Provider, x402Settler X402Settler, x402Resolver x402.CommodoreClient, tp *TrustedProxies) gin.HandlerFunc {
	return rateLimitMiddlewareInternal(rl, getLimits, billingChecker, x402Provider, x402Settler, x402Resolver, tp)
}

// PublicOperationRateLimitMiddleware applies the shared per-IP public bucket to
// non-GraphQL endpoints that must remain reachable without authentication.
func PublicOperationRateLimitMiddleware(rl *RateLimiter, tp *TrustedProxies, operation string) gin.HandlerFunc {
	return func(c *gin.Context) {
		clientIP := ClientIPFromRequestWithTrust(c.Request, tp)
		var logger logging.Logger
		if rl != nil {
			logger = rl.config.Logger
		}
		decision := EvaluateAccess(c.Request.Context(), AccessRequest{
			ClientIP:          clientIP,
			Path:              c.Request.URL.Path,
			OperationName:     operation,
			PublicAllowlisted: true,
		}, rl, nil, nil, nil, nil, nil, logger)
		for key, value := range decision.Headers {
			c.Header(key, value)
		}
		if !decision.Allowed {
			c.AbortWithStatusJSON(decision.Status, decision.Body)
			return
		}
		c.Next()
	}
}

// PublicOperationRateLimitMiddlewareWithLimits applies an isolated per-IP
// bucket to a sensitive public operation such as password recovery. Keeping
// the operation in the bucket key prevents unrelated public traffic from
// consuming recovery capacity while still bounding each abuse surface.
func PublicOperationRateLimitMiddlewareWithLimits(rl *RateLimiter, tp *TrustedProxies, operation string, limit, burst int) gin.HandlerFunc {
	return func(c *gin.Context) {
		if rl == nil {
			c.Next()
			return
		}
		clientIP := ClientIPFromRequestWithTrust(c.Request, tp)
		bucket := "public:" + operation + ":" + sharedmw.IPRateLimitKey(clientIP)
		allowed, remaining, resetSeconds := rl.Allow(bucket, limit, burst)
		headers := map[string]string{
			"X-RateLimit-Limit":     strconv.Itoa(limit),
			"X-RateLimit-Remaining": strconv.Itoa(remaining),
			"X-RateLimit-Reset":     strconv.Itoa(resetSeconds),
		}
		if !allowed {
			decision := rateLimitExceededDecision(limit, resetSeconds, headers, rl.settings().DocsPublicURL)
			for key, value := range decision.Headers {
				c.Header(key, value)
			}
			c.AbortWithStatusJSON(decision.Status, decision.Body)
			return
		}
		for key, value := range headers {
			c.Header(key, value)
		}
		c.Next()
	}
}

// graphqlRequest represents a minimal GraphQL request for operation extraction
type graphqlRequest struct {
	Query         string                 `json:"query"`
	OperationName string                 `json:"operationName"`
	Variables     map[string]interface{} `json:"variables"`
}

type graphqlAccess struct {
	OperationName string
	OperationType string
	Fields        []string
	// Cost is the operation's graphQLOperationCost.
	Cost      int
	Variables map[string]interface{}
}

// graphQLX402HeaderPolicy classifies the selected root fields themselves. The
// client-declared operation keyword is not an authorization boundary: a query
// document can name a mutation-root field and must not reach resource
// resolution before GraphQL rejects the malformed document.
func graphQLX402HeaderPolicy(access graphqlAccess) (stripPayment, reject bool) {
	if access.OperationType == "subscription" {
		// Over plain HTTP a subscription starts its work for every request, and a
		// payment sent again is answered with its first settlement.
		return false, true
	}
	names := access.Fields
	if len(names) == 0 && access.OperationName != "" {
		names = []string{access.OperationName}
	}
	var paymentRecovery, otherMutation bool
	for _, name := range names {
		class, isMutation := accesspolicy.GraphQLMutationClass(name)
		if !isMutation {
			continue
		}
		if class == accesspolicy.PaymentRecovery {
			paymentRecovery = true
			continue
		}
		otherMutation = true
		strategy, registered := accesspolicy.GraphQLX402MutationStrategy(name)
		if !registered || strategy != accesspolicy.X402OwnerIdempotency {
			return false, true
		}
	}
	if paymentRecovery && otherMutation {
		return false, true
	}
	if paymentRecovery {
		// Payment-recovery resolvers consume their explicit payment input. The
		// transport header must not settle that payment a second time first.
		return true, false
	}
	if access.OperationType == "mutation" && !otherMutation {
		// Unknown mutations fail closed until they are classified.
		return false, true
	}
	return false, false
}

// rateLimitMiddlewareInternal is the internal implementation with optional x402 support
func rateLimitMiddlewareInternal(rl *RateLimiter, getLimits func(tenantID string) (limit, burst int), billingChecker BillingChecker, x402Provider X402Provider, x402Settler X402Settler, x402Resolver x402.CommodoreClient, tp *TrustedProxies) gin.HandlerFunc {
	return func(c *gin.Context) {
		tenantID, _ := c.Get(string(ctxkeys.KeyTenantID))
		tenantIDStr, _ := tenantID.(string)
		publicAllowlisted := false
		if v, ok := c.Get(string(ctxkeys.KeyPublicAllowlisted)); ok {
			if allowed, ok := v.(bool); ok {
				publicAllowlisted = allowed
			}
		}
		access := extractGraphQLAccess(c)
		opName, variables := access.OperationName, access.Variables
		resourceOperation := ""
		if len(access.Fields) == 1 {
			opName = access.Fields[0]
			resourceOperation = access.Fields[0]
		}
		resourcePath := c.Request.URL.Path
		if strings.Contains(strings.ToLower(resourcePath), "graphql") {
			if resource := graphqlResourcePath(resourceOperation, variables); resource != "" {
				resourcePath = resource
			} else if resourceOperation != "" {
				resourcePath = "graphql://" + resourceOperation
			} else {
				resourcePath = "graphql://document"
			}
		}
		xPayment := GetX402PaymentHeader(c.Request)
		stripPayment := false
		// ViewerX402Middleware resolves the playback owner and settles after this
		// middleware has consumed the caller's rate-limit token. Leave the header
		// on the request, but do not settle it against an unresolved public tenant.
		viewerPaymentHandledDownstream := resourceOperation == "resolveViewerEndpoint"
		if xPayment != "" && viewerPaymentHandledDownstream {
			xPayment = ""
		} else if xPayment != "" {
			var reject bool
			stripPayment, reject = graphQLX402HeaderPolicy(access)
			if reject {
				c.AbortWithStatusJSON(http.StatusConflict, gin.H{
					"error": "x402_mutation_requires_topup", "code": "X402_MUTATION_DIRECT_EXECUTION_UNSUPPORTED",
					"message": "this operation does not have owner-level idempotency; use x402 to top up, then retry without the payment header",
				})
				return
			}
			if stripPayment {
				xPayment = ""
			} else if len(access.Fields) != 1 {
				c.AbortWithStatusJSON(http.StatusConflict, gin.H{
					"error": "x402_payment_resource_ambiguous", "code": "X402_PAYMENT_RESOURCE_AMBIGUOUS",
					"message": "a payment header requires exactly one selected GraphQL root field",
				})
				return
			}
		}

		// Resolved once and published on the context so downstream resolvers
		// score the same address this request is limited by. Reading gin's
		// ClientIP() later would reintroduce a spoofable second identity.
		clientIP := ClientIPFromRequestWithTrust(c.Request, tp)
		if clientIP != "" {
			c.Set(string(ctxkeys.KeyClientIP), clientIP)
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyClientIP, clientIP))
		}

		decision := EvaluateAccess(c.Request.Context(), AccessRequest{
			TenantID:          tenantIDStr,
			ClientIP:          clientIP,
			Path:              resourcePath,
			OperationName:     opName,
			OperationNames:    access.Fields,
			Cost:              access.Cost,
			OperationType:     access.OperationType,
			XPayment:          xPayment,
			PublicAllowlisted: publicAllowlisted,
		}, rl, getLimits, billingChecker, x402Provider, x402Settler, x402Resolver, rl.config.Logger)

		for key, value := range decision.Headers {
			c.Header(key, value)
		}

		if !decision.Allowed {
			c.AbortWithStatusJSON(decision.Status, decision.Body)
			return
		}

		// Settlement and operation execution are separate failure domains. For a
		// paid GraphQL mutation, claim a durable result slot before handing the
		// request to any resolver. A retry either replays that exact result or
		// stops at an in-progress/unknown claim; it never invokes the mutation a
		// second time.
		if decision.X402Settled && access.OperationType == "mutation" && !stripPayment {
			if handled := handlePaidHTTPMutationIdempotency(c, x402Settler, tenantIDStr, decision.X402QuoteID, opName, rl.config.Logger); handled {
				return
			}
		}

		c.Next()
	}
}

// RefusalBody is the HTTP answer to a request whose caller is refused: its
// account is suspended, its user is deactivated or its wallet is blocked.
func RefusalBody(err error) (map[string]any, bool) {
	code, notice, refused := grpcutil.PublicRefusal(err)
	if !refused {
		return nil, false
	}
	return notice.AddTo(map[string]any{"error": strings.ToLower(code), "message": notice.Message, "code": code}), true
}

// callerOwnsTenant reports whether the request acts as req.TenantID, rather
// than resolving content of that tenant for someone else, who must not learn
// the state of the owner's account.
func callerOwnsTenant(req AccessRequest) bool {
	return req.RateLimitTenantID == nil || *req.RateLimitTenantID == req.TenantID
}

// operatorSuspended reports a known operator suspension. An unreadable state
// is not one: the services that perform privileged work refuse it themselves.
// A cached suspension is read again first, so an unsuspended tenant is not
// refused for the rest of the cache lifetime.
func operatorSuspended(checker BillingChecker, tenantID string) bool {
	if checker == nil {
		return false
	}
	status, err := checker.GetBillingAccessStatus(tenantID)
	if err != nil || !status.OperatorSuspended {
		return false
	}
	if refresher, ok := checker.(BillingRefresher); ok {
		if fresh, refreshErr := refresher.RefreshBillingAccessStatus(tenantID); refreshErr == nil {
			return fresh.OperatorSuspended
		}
	}
	return true
}

func EvaluateAccess(ctx context.Context, req AccessRequest, rl *RateLimiter, getLimits func(tenantID string) (limit, burst int), billingChecker BillingChecker, x402Provider X402Provider, x402Settler X402Settler, x402Resolver x402.CommodoreClient, logger logging.Logger) AccessDecision {
	// Normalize the client IP BEFORE building any "public:<ip>" bucket key, so an
	// empty IP yields "public:unknown" (still classified public) rather than a bare
	// "public:" that isPublicTenant would reject — which would drop the caller out
	// of the public throttle.
	if req.ClientIP == "" {
		req.ClientIP = "unknown"
	}
	tenantID := req.TenantID
	if tenantID == "" {
		tenantID = "public:" + req.ClientIP
	}

	headers := map[string]string{}
	tenantIDStr := tenantID
	isPublic := isPublicTenant(tenantIDStr)
	x402Processed := false
	x402Settled := false
	x402QuoteID := ""

	// Rate-limit identity is separate from the billing/owner identity (tenantIDStr):
	// a caller can supply its own tenant (empty → per-IP public bucket) so an
	// anonymous request resolving an OWNED resource is bucketed on its own IP, not
	// the resource owner's tenant. Defaults to the billing identity when unset.
	rlTenant := tenantIDStr
	if req.RateLimitTenantID != nil {
		rlTenant = *req.RateLimitTenantID
		if rlTenant == "" {
			rlTenant = "public:" + req.ClientIP
		}
	}
	rlIsPublic := isPublicTenant(rlTenant)
	rateLimitChecked := false
	applyRateLimit := func() *AccessDecision {
		rateLimitChecked = true
		if rl == nil {
			return nil
		}
		limit, burst := 0, 0
		if rlIsPublic {
			limit, burst = rl.publicRateLimits()
		} else if getLimits != nil {
			limit, burst = getLimits(rlTenant)
		}
		resolution := isResolution(req.OperationName)
		if resolution {
			limit, burst = 12000, 2000
		}
		bucket, tokenTotal := rlTenant, ""
		if rlIsPublic {
			bucket = "public:" + sharedmw.IPRateLimitKey(req.ClientIP)
		} else {
			switch ctxkeys.GetAuthType(ctx) {
			case "api_token":
				tokenTotal = rlTenant + ":tokens"
				if tokenHash, ok := ctx.Value(ctxkeys.KeyAPITokenHash).(uint64); ok {
					bucket = fmt.Sprintf("%s:token:%x", rlTenant, tokenHash)
				} else {
					bucket = rlTenant + ":token"
				}
			case "jwt", "wallet", "session":
				bucket = rlTenant + ":interactive"
			}
		}
		if resolution {
			tokenTotal = ""
			bucket = "resolution:" + req.OperationName + ":" + sharedmw.IPRateLimitKey(req.ClientIP)
		}
		allowed, remaining, resetSeconds := rl.AllowN(bucket, limit, burst, max(req.Cost, 1))
		if allowed && tokenTotal != "" {
			var totalReset int
			if allowed, _, totalReset = rl.AllowN(tokenTotal, limit*tokenTotalFactor, burst*tokenTotalFactor, max(req.Cost, 1)); !allowed {
				remaining, resetSeconds = 0, totalReset
			}
		}
		headers["X-RateLimit-Limit"] = strconv.Itoa(limit)
		headers["X-RateLimit-Remaining"] = strconv.Itoa(remaining)
		headers["X-RateLimit-Reset"] = strconv.Itoa(resetSeconds)
		if allowed {
			return nil
		}
		if logger != nil {
			fields := logging.Fields{
				"limit": limit, "reset_seconds": resetSeconds, "path": req.Path,
			}
			if rlIsPublic {
				fields["client_ip"] = req.ClientIP
			} else {
				fields["tenant_id"] = rlTenant
			}
			logger.WithFields(fields).Warn("Rate limit exceeded")
		}
		decision := rateLimitExceededDecision(limit, resetSeconds, headers, rl.settings().DocsPublicURL)
		return &decision
	}

	// A suspended tenant is refused before a payment could be settled for it.
	if !isPublic && callerOwnsTenant(req) && operatorSuspended(billingChecker, tenantIDStr) {
		body, _ := RefusalBody(grpcutil.AccountSuspendedError())
		return AccessDecision{Status: http.StatusForbidden, Body: body, Headers: headers}
	}
	if !isResolution(req.OperationName) {
		if denied := rl.RefusalDecision(ctx); denied != nil {
			return *denied
		}
	}

	if req.XPayment != "" && x402Settler != nil {
		// Consume the abuse-control token before quote resolution, verification,
		// or settlement can spend time in upstream services.
		if denied := applyRateLimit(); denied != nil {
			return *denied
		}
		authorizeTarget := func(authCtx context.Context, resourceKind, targetTenantID string) error {
			return RequireX402Target(authCtx, resourceKind, targetTenantID, isPublic || req.AllowAnonymousViewerPayment)
		}
		settleResult, settleErr := x402.SettleX402Payment(ctx, x402.SettlementOptions{
			PaymentHeader:          req.XPayment,
			Resource:               req.Path,
			AuthTenantID:           tenantIDStr,
			ClientIP:               req.ClientIP,
			Purser:                 x402Settler,
			Commodore:              x402Resolver,
			AllowUnresolvedCreator: true,
			Logger:                 logger,
			AuthorizeTarget:        authorizeTarget,
		})
		if settleErr != nil {
			if settleErr.Code == x402.ErrSettlementPending {
				headers["Retry-After"] = "3"
				return AccessDecision{
					Allowed: false,
					Status:  http.StatusServiceUnavailable,
					Body: map[string]any{
						"error": "settlement_pending", "code": "SETTLEMENT_PENDING",
						"message": settleErr.Message, "transaction": settleErr.TxHash,
						"network": settleErr.Network, "retry_same_payment": true,
					},
					Headers: headers,
				}
			}
			if settleErr.Code == x402.ErrBillingDetailsRequired {
				return AccessDecision{
					Allowed: false,
					Status:  http.StatusPaymentRequired,
					Body: map[string]any{
						"error":           "billing_details_required",
						"message":         settleErr.Message,
						"code":            "BILLING_DETAILS_REQUIRED",
						"topup_url":       "/account/billing",
						"required_fields": []string{"name", "email", "street", "city", "postal_code", "country"},
					},
					Headers: headers,
				}
			}
			message := settleErr.Message
			if message == "" {
				message = "payment failed"
			}
			return AccessDecision{
				Allowed: false,
				Status:  http.StatusPaymentRequired,
				Body: map[string]any{
					"error":     "payment_failed",
					"message":   message,
					"code":      settleErr.MachineCode(),
					"topup_url": "/account/billing",
				},
				Headers: headers,
			}
		}
		if settleResult != nil && settleResult.Settle != nil && settleResult.Settle.Success {
			x402Processed = true
			x402Settled = true
			x402QuoteID = settleResult.QuoteID
			if settleResult.X402Version == 2 {
				if paymentResponse, encodeErr := x402.EncodePaymentResponseHeader(settleResult, settleResult.Network); encodeErr == nil {
					headers[x402.PaymentResponseHeader] = paymentResponse
				} else if logger != nil {
					logger.WithError(encodeErr).Warn("Failed to encode x402 payment response header")
				}
			}
		}
	}

	if isPublic && !req.PublicAllowlisted {
		response, paymentRequired := build402ResponseWithHeader(ctx, "", req.OperationName, req.Path, x402Provider, logger)
		if paymentRequired != "" {
			headers[x402.PaymentRequiredHeader] = paymentRequired
		}
		return AccessDecision{
			Allowed: false,
			Status:  http.StatusPaymentRequired,
			Body:    response,
			Headers: headers,
		}
	}

	if !isPublic {
		billingModel := ""
		tierName := ""
		collectionReady := false
		isBalanceNegative := false
		isSuspended := false
		grantExpired := false
		unfundedAllowed, accessClassKnown := requestAllowedWithoutFunds(req)

		// refuse logs why rated work is refused with a 503 before answering.
		refuse := func(reason string, decision AccessDecision) AccessDecision {
			if logger != nil {
				logger.WithFields(logging.Fields{
					"tenant_id":     tenantIDStr,
					"operation":     req.OperationName,
					"billing_model": billingModel,
					"code":          decision.Body["code"],
				}).Warn(reason)
			}
			return decision
		}

		if x402Processed {
			if x402Settler == nil {
				return refuse("No billing authority to recheck status after x402 settlement; rated work refused", billingStatusUnavailableDecision(headers))
			}
			statusCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			freshStatus, err := x402Settler.GetTenantAdmissionStatus(statusCtx, tenantIDStr)
			cancel()
			if err != nil || freshStatus == nil {
				if logger != nil {
					logger.WithFields(logging.Fields{
						"tenant_id": tenantIDStr,
						"error":     err,
					}).Warn("Failed to recheck billing status after x402 settlement")
				}
				return billingStatusUnavailableDecision(headers)
			}
			billingModel = freshStatus.GetBillingModel()
			tierName = freshStatus.GetTierName()
			collectionReady = freshStatus.GetCollectionReady()
			isBalanceNegative = freshStatus.GetIsBalanceNegative()
			isSuspended = freshStatus.GetIsSuspended()
			grantExpired = freshStatus.GetGrantExpired()
		} else if billingChecker != nil {
			status, err := billingChecker.GetBillingAccessStatus(tenantIDStr)
			if err != nil {
				if logger != nil {
					logger.WithFields(logging.Fields{
						"tenant_id": tenantIDStr,
						"operation": req.OperationName,
						"error":     err,
					}).Warn("Failed to resolve billing status")
				}
				// Billing dependency failure must never create implicit postpaid
				// access to rated work. Reads and safe control remain usable.
				if !accessClassKnown || !unfundedAllowed {
					return billingStatusUnavailableDecision(headers)
				}
			} else {
				// The snapshot is cached for minutes, so a tier change or credit
				// would keep being refused until it expires. A refusal asks the
				// billing authority again first, bypassing both gateway and
				// Quartermaster caches. Repeated refreshes are throttled here.
				if refresher, ok := billingChecker.(BillingRefresher); ok && billingStatusRefuses(status, req, unfundedAllowed) {
					if fresh, refreshErr := refresher.RefreshBillingAccessStatus(tenantIDStr); refreshErr == nil {
						status = fresh
					}
				}
				billingModel = status.BillingModel
				tierName = status.TierName
				collectionReady = status.CollectionReady
				isBalanceNegative = status.IsBalanceNegative
				isSuspended = status.IsSuspended
				grantExpired = status.GrantExpired
			}
		}

		blockedBySuspension := isSuspended && !suspendedRequestAllowed(req)
		if billingModel == "prepaid" && isBalanceNegative && !accessClassKnown {
			return refuse("Unclassified operation on a negative prepaid balance; rated work refused", accessPolicyUnavailableDecision(headers, req))
		}
		blockedByBalance := billingModel == "prepaid" && isBalanceNegative && !unfundedAllowed
		if billingModel == "postpaid" && !unfundedAllowed {
			if tierName == "" {
				return refuse("Postpaid billing status has no tier; rated work refused", billingStatusUnavailableDecision(headers))
			}
			if !strings.EqualFold(tierName, "free") && !collectionReady {
				return postpaidCollectionRequiredDecision(headers)
			}
		}
		if blockedBySuspension || blockedByBalance {
			if logger != nil {
				logger.WithFields(logging.Fields{
					"tenant_id":     tenantIDStr,
					"billing_model": billingModel,
					"is_suspended":  isSuspended,
					"operation":     req.OperationName,
					"path":          req.Path,
				}).Warn("Insufficient balance (402 Payment Required)")
			}

			response, paymentRequired := build402ResponseWithHeader(ctx, tenantIDStr, req.OperationName, req.Path, x402Provider, logger)
			if grantExpired {
				response["message"] = "Your trial or arranged plan has ended - choose a plan to continue"
			}
			if paymentRequired != "" {
				headers[x402.PaymentRequiredHeader] = paymentRequired
			}
			return AccessDecision{
				Allowed: false,
				Status:  http.StatusPaymentRequired,
				Body:    response,
				Headers: headers,
			}
		}
	}

	// Requests without a payment are charged here. Paid requests already spent
	// their token before any x402 upstream call and must not be charged twice.
	if !rateLimitChecked {
		if denied := applyRateLimit(); denied != nil {
			return *denied
		}
	}

	return AccessDecision{
		Allowed:     true,
		Headers:     headers,
		X402Settled: x402Settled,
		X402QuoteID: x402QuoteID,
	}
}

const maxPaidMutationCaptureBytes = 2 << 20

type paidMutationCaptureWriter struct {
	gin.ResponseWriter
	body     bytes.Buffer
	overflow bool
}

func (w *paidMutationCaptureWriter) Write(data []byte) (int, error) {
	if !w.overflow {
		remaining := maxPaidMutationCaptureBytes - w.body.Len()
		if len(data) <= remaining {
			_, _ = w.body.Write(data)
		} else {
			w.overflow = true
			w.body.Reset()
		}
	}
	return w.ResponseWriter.Write(data)
}

func (w *paidMutationCaptureWriter) WriteString(data string) (int, error) {
	if !w.overflow {
		remaining := maxPaidMutationCaptureBytes - w.body.Len()
		if len(data) <= remaining {
			_, _ = w.body.WriteString(data)
		} else {
			w.overflow = true
			w.body.Reset()
		}
	}
	return w.ResponseWriter.WriteString(data)
}

func paidMutationFingerprint(method, path string, body []byte) string {
	digest := sha256.Sum256(bytes.Join([][]byte{[]byte(method), []byte(path), body}, []byte{0}))
	return fmt.Sprintf("%x", digest[:])
}

// handlePaidHTTPMutationIdempotency returns true when it has already produced
// the response. A false result means the caller owns the claim and should stop
// this middleware after c.Next returns.
func handlePaidHTTPMutationIdempotency(c *gin.Context, store X402Settler, tenantID, quoteID, operation string, logger logging.Logger) bool {
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if len(key) < 8 || len(key) > 255 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error":   "idempotency_key_required",
			"code":    "IDEMPOTENCY_KEY_REQUIRED",
			"message": "paid GraphQL mutations require an Idempotency-Key containing 8-255 characters",
		})
		return true
	}
	if quoteID == "" {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error":   "paid_mutation_quote_missing",
			"code":    "PAID_MUTATION_QUOTE_MISSING",
			"message": "the settled payment is not bound to an x402 v2 quote",
		})
		return true
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "request_body_unreadable"})
		return true
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	fingerprint := paidMutationFingerprint(c.Request.Method, c.Request.URL.RequestURI(), body)
	claimCtx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	claim, err := store.ClaimX402MutationResult(claimCtx, &purserpb.ClaimX402MutationResultRequest{
		TenantId: tenantID, QuoteId: quoteID, IdempotencyKey: key,
		RequestFingerprint: fingerprint, Protocol: "http", Operation: operation,
	})
	cancel()
	if err != nil {
		statusCode, message := http.StatusServiceUnavailable, "the payment claim could not be checked; retry with the same Idempotency-Key"
		if grpcstatus.Code(err) == codes.AlreadyExists || grpcstatus.Code(err) == codes.FailedPrecondition {
			statusCode, message = http.StatusConflict, grpcstatus.Convert(err).Message()
		}
		_ = c.Error(err) //nolint:errcheck // returns err, recorded for the access log
		c.AbortWithStatusJSON(statusCode, gin.H{
			"error":   "paid_mutation_idempotency_rejected",
			"code":    "PAID_MUTATION_IDEMPOTENCY_REJECTED",
			"message": message,
		})
		return true
	}
	switch claim.GetState() {
	case "completed":
		if claim.GetContentType() != "" {
			c.Header("Content-Type", claim.GetContentType())
		}
		statusCode := int(claim.GetStatusCode())
		if statusCode < 100 {
			statusCode = http.StatusOK
		}
		c.Status(statusCode)
		_, _ = c.Writer.Write(claim.GetResult())
		c.Abort()
		return true
	case "in_progress":
		c.Header("Retry-After", "2")
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error":   "paid_mutation_in_progress",
			"code":    "PAID_MUTATION_IN_PROGRESS",
			"message": "the paid mutation outcome is still being recorded; retry with the same key",
		})
		return true
	case "operator_review":
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error": "paid_mutation_operator_review", "code": "PAID_MUTATION_OPERATOR_REVIEW",
			"message": "the mutation outcome is ambiguous and is being reviewed; do not execute it again",
		})
		return true
	case "claimed":
		capture := &paidMutationCaptureWriter{ResponseWriter: c.Writer}
		c.Writer = capture
		c.Next()
		if capture.overflow {
			envelope := []byte(`{"error":"paid_mutation_result_not_replayable","code":"PAID_MUTATION_RESULT_NOT_REPLAYABLE","message":"the original mutation completed but its response exceeded the durable replay limit; inspect the resource state"}`)
			_ = completePaidMutationResult(store, &purserpb.CompleteX402MutationResultRequest{
				TenantId: tenantID, QuoteId: quoteID, IdempotencyKey: key,
				RequestFingerprint: fingerprint, Result: envelope,
				ContentType: "application/json", StatusCode: http.StatusConflict,
			})
			if logger != nil {
				logger.WithField("operation", operation).Warn("Paid mutation response exceeded durable replay limit; stored non-replayable terminal envelope")
			}
			return true
		}
		completeErr := completePaidMutationResult(store, &purserpb.CompleteX402MutationResultRequest{
			TenantId: tenantID, QuoteId: quoteID, IdempotencyKey: key,
			RequestFingerprint: fingerprint, Result: capture.body.Bytes(),
			ContentType: c.Writer.Header().Get("Content-Type"), StatusCode: int32(c.Writer.Status()),
		})
		if completeErr != nil && logger != nil {
			logger.WithError(completeErr).WithField("operation", operation).Error("Failed to persist paid mutation result after retries; claim will enter operator review")
		}
		return true
	default:
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "invalid paid mutation claim state"})
		return true
	}
}

func completePaidMutationResult(store X402Settler, req *purserpb.CompleteX402MutationResultRequest) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		completeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, lastErr = store.CompleteX402MutationResult(completeCtx, req)
		cancel()
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

func billingStatusUnavailableDecision(headers map[string]string) AccessDecision {
	return AccessDecision{
		Allowed: false,
		Status:  http.StatusServiceUnavailable,
		Body: map[string]any{
			"error":   "billing_status_unavailable",
			"message": "billing status is temporarily unavailable; rated work was not started, retry safely",
			"code":    "BILLING_STATUS_UNAVAILABLE",
		},
		Headers: headers,
	}
}

func accessPolicyUnavailableDecision(headers map[string]string, req AccessRequest) AccessDecision {
	return AccessDecision{
		Allowed: false,
		Status:  http.StatusServiceUnavailable,
		Body: map[string]any{
			"error":     "access_policy_unclassified",
			"message":   "operation access policy is unavailable; no rated work was started",
			"code":      "ACCESS_POLICY_UNCLASSIFIED",
			"operation": req.OperationName,
		},
		Headers: headers,
	}
}

func postpaidCollectionRequiredDecision(headers map[string]string) AccessDecision {
	return AccessDecision{
		Allowed: false,
		Status:  http.StatusPaymentRequired,
		Body: map[string]any{
			"error":   "payment_setup_required",
			"message": "confirmed Stripe or Mollie collection setup is required for this paid tier",
			"code":    "PAYMENT_SETUP_REQUIRED",
		},
		Headers: headers,
	}
}

// rateLimitExceededDecision builds the shared 429 Too Many Requests response for
// both authenticated (per-tenant) and public (per-IP) rate-limit rejections.
func rateLimitExceededDecision(limit, resetSeconds int, headers map[string]string, docsURL string) AccessDecision {
	headers["Retry-After"] = strconv.Itoa(resetSeconds)
	docsURL = strings.TrimSpace(docsURL)
	response := map[string]any{
		"error":       "rate_limit_exceeded",
		"message":     "Too many requests. Please retry after the specified time.",
		"limit":       limit,
		"retry_after": resetSeconds,
	}
	if docsURL != "" {
		response["documentation"] = docsURL + "/api/rate-limits"
	}
	return AccessDecision{
		Allowed: false,
		Status:  http.StatusTooManyRequests,
		Body:    response,
		Headers: headers,
	}
}

// Public (unauthenticated) request rate limits, applied per client IP. Kept low
// since legitimate public callers hit these endpoints once per ingest/playback
// start, not per frame. Operators behind shared NAT override them through
// RateLimitConfig.Settings.
const (
	defaultPublicRateLimitPerMinute = 60
	defaultPublicRateLimitBurst     = 30
)

// settings returns the current access settings; a nil limiter or getter
// yields the zero value.
func (rl *RateLimiter) settings() AccessSettings {
	if rl == nil || rl.config.Settings == nil {
		return AccessSettings{}
	}
	return rl.config.Settings()
}

// publicRateLimits returns the per-IP limit/burst for unauthenticated callers:
// the configured values when positive, otherwise the defaults.
func (rl *RateLimiter) publicRateLimits() (limit, burst int) {
	limit, burst = defaultPublicRateLimitPerMinute, defaultPublicRateLimitBurst
	s := rl.settings()
	if s.PublicLimitPerMinute > 0 {
		limit = s.PublicLimitPerMinute
	}
	if s.PublicBurst > 0 {
		burst = s.PublicBurst
	}
	return limit, burst
}

// build402Response builds the 402 Payment Required response
// Includes both human flow (topup_url) and x402 machine flow (accepts block)
func build402Response(ctx context.Context, tenantID, operationName, resourcePath string, x402Provider X402Provider, logger logging.Logger) map[string]any {
	response, _ := build402ResponseWithHeader(ctx, tenantID, operationName, resourcePath, x402Provider, logger)
	return response
}

func build402ResponseWithHeader(ctx context.Context, tenantID, operationName, resourcePath string, x402Provider X402Provider, logger logging.Logger) (map[string]any, string) {
	response := map[string]any{
		"error":     "insufficient_balance",
		"message":   "Insufficient balance - please top up to continue",
		"code":      "INSUFFICIENT_BALANCE",
		"operation": operationName,
		"topup_url": "/account/billing",
	}

	// Include x402 payment requirements if provider is available
	if x402Provider != nil {
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		requirements, err := x402Provider.GetPaymentRequirements(reqCtx, tenantID, resourcePath)
		if err != nil {
			if logger != nil {
				logger.WithFields(logging.Fields{
					"tenant_id": tenantID,
					"error":     err,
				}).Warn("Failed to get x402 payment requirements")
			}
			// Continue without x402 - human flow still works
		} else if requirements != nil {
			if requirements.Error != "" {
				applyX402RequirementsRefusal(response, requirements, "graphql", tenantID, logger)
				return response, ""
			}
			response["x402Version"] = requirements.X402Version

			// Convert accepts to map slice
			accepts := make([]map[string]any, 0, len(requirements.Accepts))
			for _, req := range requirements.Accepts {
				accepted := map[string]any{
					"scheme":            req.Scheme,
					"network":           req.Network,
					"payTo":             req.PayTo,
					"asset":             req.Asset,
					"maxTimeoutSeconds": req.MaxTimeoutSeconds,
				}
				if requirements.X402Version == 2 {
					accepted["amount"] = req.Amount
					if len(req.ExtraJson) > 0 {
						accepted["extra"] = json.RawMessage(req.ExtraJson)
					}
				} else {
					accepted["maxAmountRequired"] = req.MaxAmountRequired
					accepted["resource"] = req.Resource
					accepted["description"] = req.Description
				}
				accepts = append(accepts, accepted)
			}
			response["accepts"] = accepts
			if requirements.X402Version != 2 {
				return response, ""
			}
			response["resource"] = map[string]any{
				"url":         requirements.ResourceUrl,
				"description": requirements.ResourceDescription,
				"mimeType":    requirements.ResourceMimeType,
			}
			paymentRequired, encodeErr := x402.EncodePaymentRequiredHeader(requirements)
			if encodeErr != nil {
				if logger != nil {
					logger.WithError(encodeErr).Warn("Failed to encode x402 payment-required header")
				}
				return response, ""
			}
			return response, paymentRequired
		}
	}

	return response, ""
}

// extractGraphQLRequest reads the operationName + variables from a GraphQL request body.
// Returns empty values if not found or on error.
func extractGraphQLRequest(c *gin.Context) (string, map[string]interface{}) {
	access := extractGraphQLAccess(c)
	return access.OperationName, access.Variables
}

func extractGraphQLAccess(c *gin.Context) graphqlAccess {
	// Only process POST requests with JSON body
	if c.Request.Method != "POST" || c.Request.Body == nil {
		return graphqlAccess{}
	}

	// Read body (we need to restore it after reading)
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return graphqlAccess{}
	}
	// Restore the body for downstream handlers
	c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	var req graphqlRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		return graphqlAccess{}
	}

	operationType, fields, selections := parseGraphQLTopLevelFields(req.Query, req.OperationName)
	return graphqlAccess{
		OperationName: req.OperationName,
		OperationType: operationType,
		Fields:        fields,
		Cost:          graphQLOperationCost(operationType, selections),
		Variables:     req.Variables,
	}
}

// tokenTotalFactor bounds all API tokens of a tenant together, as a multiple of
// the budget each token has. Without it, a tenant would raise its own request
// limit by creating tokens.
const tokenTotalFactor = 5

func requestAllowedWithoutFunds(req AccessRequest) (allowed, classified bool) {
	if req.OperationType == "query" || req.OperationType == "subscription" {
		return true, true
	}
	names := req.OperationNames
	if len(names) == 0 && req.OperationName != "" {
		names = []string{req.OperationName}
	}
	if len(names) == 0 {
		return false, false
	}
	for _, name := range names {
		class, ok := accesspolicy.OperationClass(req.OperationType, name)
		if !ok {
			return false, false
		}
		if !class.UnfundedAllowed() {
			allowed = false
		} else if !classified {
			allowed = true
		}
		classified = true
	}
	return allowed, classified
}

func suspendedRequestAllowed(req AccessRequest) bool {
	names := req.OperationNames
	if len(names) == 0 && req.OperationName != "" {
		names = []string{req.OperationName}
	}
	if len(names) == 0 {
		return false
	}
	for _, name := range names {
		if !suspendedOperationAllowed(name) {
			return false
		}
	}
	return true
}

func suspendedOperationAllowed(name string) bool {
	if suspendedRecoveryAllowlist[name] {
		return true
	}
	return strings.HasPrefix(name, "mcp:resources/read:billing://invoices/") ||
		strings.HasPrefix(name, "mcp:resources/read:billing://payments/") ||
		strings.HasPrefix(name, "mcp:resources/read:billing://documents/")
}

func graphqlResourcePath(operation string, variables map[string]interface{}) string {
	if operation == "" {
		return ""
	}

	switch strings.ToLower(operation) {
	case "resolveviewerendpoint":
		if contentID := getGraphQLString(variables, "contentId", "contentID", "content_id"); contentID != "" {
			return "viewer://" + contentID
		}
	case "updatestream", "deletestream", "refreshstreamkey":
		if streamID := getGraphQLString(variables, "id", "streamId", "streamID", "stream_id"); streamID != "" {
			return "stream://" + streamID
		}
	case "createclip":
		if streamID := getGraphQLNestedString(variables, "input", "streamId", "streamID", "stream_id"); streamID != "" {
			return "stream://" + streamID
		}
	case "deleteclip":
		if clipID := getGraphQLString(variables, "id"); clipID != "" {
			if clipHash := graphqlClipResourceID(clipID); clipHash != "" {
				return "clip://" + clipHash
			}
		}
	case "startdvr":
		if streamID := getGraphQLString(variables, "streamId", "streamID", "stream_id", "id"); streamID != "" {
			return "stream://" + streamID
		}
	case "stopdvr", "deletedvr":
		if dvrHash := getGraphQLString(variables, "dvrHash", "dvr_hash"); dvrHash != "" {
			return "dvr://" + dvrHash
		}
	case "deletevodasset":
		if vodID := getGraphQLString(variables, "id", "vodId", "vodID", "vod_id"); vodID != "" {
			return "vod://" + vodID
		}
	}

	return ""
}

func getGraphQLString(variables map[string]interface{}, keys ...string) string {
	if variables == nil {
		return ""
	}
	for _, key := range keys {
		if value, ok := variables[key]; ok {
			if str, ok := value.(string); ok && str != "" {
				return str
			}
		}
	}
	return ""
}

func getGraphQLNestedString(variables map[string]interface{}, parent string, keys ...string) string {
	if variables == nil {
		return ""
	}
	raw, ok := variables[parent]
	if !ok {
		return ""
	}
	nested, ok := raw.(map[string]interface{})
	if !ok {
		return ""
	}
	return getGraphQLString(nested, keys...)
}

func graphqlClipResourceID(input string) string {
	if input == "" {
		return ""
	}
	if typ, id, ok := globalid.Decode(input); ok {
		if typ != globalid.TypeClip {
			return ""
		}
		if _, err := uuid.Parse(id); err == nil {
			return ""
		}
		return id
	}
	return input
}

// isPublicTenant returns true if the tenant ID represents a public/unauthenticated request
func isPublicTenant(tenantID string) bool {
	return len(tenantID) > 7 && tenantID[:7] == "public:"
}

// RateLimitBucketKey returns the throttle identity for a caller: its tenant
// when authenticated, otherwise a per-IP public bucket. Exported so transports
// that cannot use the HTTP middleware — GraphQL over WebSocket, which
// authenticates later in the connection InitFunc — bucket callers exactly the
// same way, instead of inventing a second convention.
func RateLimitBucketKey(tenantID, clientIP string) string {
	if tenantID != "" {
		return tenantID
	}
	if clientIP == "" {
		clientIP = "unknown"
	}
	return "public:" + sharedmw.IPRateLimitKey(clientIP)
}

// =============================================================================
// TENANT RATE LIMIT CACHE
// =============================================================================
// Caches tenant rate limits fetched from Quartermaster to avoid per-request gRPC calls.
// Single source of truth: Quartermaster (which reads from quartermaster.tenants table)

// TenantValidator is the interface for validating tenants and fetching rate limits
type TenantValidator interface {
	ValidateTenant(ctx context.Context, tenantID, userID string) (*quartermasterpb.ValidateTenantResponse, error)
}

// TenantRateLimits holds cached rate limit and billing info for a tenant
type TenantRateLimits struct {
	Limit                    int
	Burst                    int
	BillingModel             string // "postpaid" or "prepaid"
	TierName                 string
	CollectionReady          bool
	CollectionProvider       string
	BillingStatusUnavailable bool
	IsSuspended              bool // true if tenant suspended (balance < -$10)
	IsBalanceNegative        bool // true if balance <= 0 (should return 402)
	GrantExpired             bool // true if suspended because an operator grant ended
	OperatorSuspended        bool // true if a platform operator suspended the tenant
	// FetchedAt is when Purser read the billing fields from its database,
	// as carried through Quartermaster, or the gateway's fetch time when the
	// answer carries no read time. A last-known state served across a failed
	// lookup keeps its original time, so its age is bounded by lastGoodMaxAge
	// from the source read however many caches it passed through.
	FetchedAt time.Time

	// freshFor is how long this answer is served before a background
	// refresh is due.
	freshFor time.Duration
}

// TenantCache caches each tenant's ValidateTenant answer, which carries both
// rate limits and the Purser admission state Quartermaster read for it.
//
// Every gateway request reads it several times (HTTP rate limit and billing
// check, GraphQL per-operation rate limit, websocket access), on every Bridge
// replica, so a lookup is shared rather than repeated:
//   - Concurrent misses for a tenant share one ValidateTenant call.
//   - An answer is fresh for the TTL with ±20% jitter so tenants, and the
//     replicas that read them at the same moment, do not all expire together.
//   - For staleWindow past freshness the cached answer is still served while
//     one background call refreshes it, so an active tenant sees a policy
//     change (an authoritative suspension included) within the jittered TTL
//     plus one lookup; only an idle tenant waits on a synchronous read.
//
// A failed lookup (transport error, timeout) is not a policy change:
//   - With a last authoritative answer no older than lastGoodMaxAge, that
//     answer keeps being served and the lookup is retried at most once per
//     errorBackoff.
//   - Without one, the error is cached for errorBackoff: callers see the
//     lookup as unavailable and rated work is refused, without each request
//     retrying Quartermaster.
//
// An operator suspension is an authoritative answer like any other, so it also
// outlives a failed lookup. Another tenant Quartermaster reports as not valid
// has its last answer dropped and the refusal cached for errorBackoff. A "billing
// status unavailable" answer keeps the last known billing fields and is
// re-read after billingUnavailableRetryAfter. Without known fields it refuses
// rated work, so it is never served past that: the next caller waits for the read.
type TenantCache struct {
	client      TenantValidator
	logger      logging.Logger
	timing      tenantCacheTiming
	entries     *cache.Cache
	lastGood    sync.Map // map[tenantID]*TenantRateLimits, last fully authoritative answer
	refreshes   singleflight.Group
	lastRefresh sync.Map // map[tenantID]time.Time of the last RefreshBillingAccessStatus fetch
}

type tenantCacheTiming struct {
	ttl                         time.Duration
	ttlJitter                   float64
	staleWindow                 time.Duration
	errorBackoff                time.Duration
	billingUnavailableRetry     time.Duration
	lastGoodMaxAge              time.Duration
	billingRefreshInterval      time.Duration
	validateTenantFetchDeadline time.Duration
}

// Operator tier changes and billing grants reach the gateway only through the
// TTL when they admit less than before, so every billing model shares it.
var defaultTenantCacheTiming = tenantCacheTiming{
	ttl:                     time.Minute,
	ttlJitter:               0.2,
	staleWindow:             30 * time.Second,
	errorBackoff:            5 * time.Second,
	billingUnavailableRetry: billingUnavailableRetryAfter,
	// Past this age a last-known answer is no longer authority to admit
	// rated work while Quartermaster stays unreachable.
	lastGoodMaxAge: 10 * time.Minute,
	// Bounds how often a refused tenant makes the gateway re-read its
	// billing status, so a client retrying a refused request cannot turn
	// every retry into a Quartermaster call.
	billingRefreshInterval:      5 * time.Second,
	validateTenantFetchDeadline: 2 * time.Second,
}

// errTenantNotValid marks Quartermaster's authoritative "not valid" answer,
// as opposed to a lookup that failed.
var errTenantNotValid = errors.New("tenant not valid")

// NewTenantCache creates a new tenant cache
func NewTenantCache(client TenantValidator, logger logging.Logger) *TenantCache {
	return newTenantCache(client, logger, defaultTenantCacheTiming)
}

func newTenantCache(client TenantValidator, logger logging.Logger, timing tenantCacheTiming) *TenantCache {
	tc := &TenantCache{client: client, logger: logger, timing: timing}
	tc.entries = cache.New(cache.Options{
		NegativeTTL: timing.errorBackoff,
		ValueLifetime: func(_ string, value interface{}) (time.Duration, time.Duration) {
			info := value.(*TenantRateLimits) //nolint:errcheck // only *TenantRateLimits is stored
			if info.BillingStatusUnavailable {
				return info.freshFor, 0
			}
			return info.freshFor, timing.staleWindow
		},
	}, cache.MetricsHooks{})
	return tc
}

// GetLimits returns the rate limits for a tenant, fetching from Quartermaster if not cached
func (tc *TenantCache) GetLimits(tenantID string) (limit, burst int) {
	info, _ := tc.getTenantInfo(tenantID)
	if info == nil {
		return 0, 0
	}
	return info.Limit, info.Burst
}

// getTenantInfo returns the cached tenant answer, sharing one Quartermaster
// lookup between concurrent callers when it is missing.
func (tc *TenantCache) getTenantInfo(tenantID string) (*TenantRateLimits, error) {
	value, ok, err := tc.entries.Get(context.Background(), tenantID, tc.load)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("tenant %q lookup returned no answer", tenantID)
	}
	return value.(*TenantRateLimits), nil //nolint:errcheck // only *TenantRateLimits is stored
}

func (tc *TenantCache) load(ctx context.Context, tenantID string) (interface{}, bool, error) {
	info, err := tc.fetchTenantInfo(ctx, tenantID)
	if err != nil {
		return nil, false, err
	}
	return info, true, nil
}

// lastKnown returns the last authoritative answer while it may still stand in
// for an unreachable Quartermaster.
func (tc *TenantCache) lastKnown(tenantID string, now time.Time) (*TenantRateLimits, bool) {
	stored, ok := tc.lastGood.Load(tenantID)
	if !ok {
		return nil, false
	}
	previous := stored.(*TenantRateLimits) //nolint:errcheck // only *TenantRateLimits is stored
	if now.Sub(previous.FetchedAt) > tc.timing.lastGoodMaxAge {
		return nil, false
	}
	return previous, true
}

// fetchTenantInfo reads the tenant from Quartermaster. The caller stores the
// result; a returned error is either errTenantNotValid or a failed lookup with
// no usable last-known answer.
func (tc *TenantCache) fetchTenantInfo(ctx context.Context, tenantID string) (*TenantRateLimits, error) {
	ctx, cancel := context.WithTimeout(ctx, tc.timing.validateTenantFetchDeadline)
	defer cancel()

	resp, err := tc.client.ValidateTenant(ctx, tenantID, "")
	now := time.Now()
	if err == nil && resp != nil && resp.GetOperatorSuspended() {
		suspended := &TenantRateLimits{OperatorSuspended: true, FetchedAt: now, freshFor: tc.jitteredTTL()}
		suspended.Limit, suspended.Burst = EffectiveTenantRateLimits(resp.TierName, int(resp.RateLimitPerMinute), int(resp.RateLimitBurst))
		tc.lastGood.Store(tenantID, suspended)
		return suspended, nil
	}
	if err == nil && resp != nil && !resp.Valid {
		tc.lastGood.Delete(tenantID)
		return nil, fmt.Errorf("tenant %q: %w", tenantID, errTenantNotValid)
	}
	if err != nil || resp == nil {
		if err == nil {
			err = errors.New("empty ValidateTenant response")
		}
		previous, known := tc.lastKnown(tenantID, now)
		if tc.logger != nil {
			tc.logger.WithFields(logging.Fields{
				"tenant_id":        tenantID,
				"error":            err,
				"kept_known_state": known,
				"retry_in":         tc.timing.errorBackoff.String(),
			}).Warn("Failed to fetch tenant info from Quartermaster")
		}
		if !known {
			return nil, fmt.Errorf("validate tenant: %w", err)
		}
		kept := *previous
		kept.freshFor = tc.timing.errorBackoff
		return &kept, nil
	}

	limit, burst := EffectiveTenantRateLimits(resp.TierName, int(resp.RateLimitPerMinute), int(resp.RateLimitBurst))
	limits := &TenantRateLimits{
		Limit:                    limit,
		Burst:                    burst,
		BillingModel:             resp.BillingModel,
		TierName:                 resp.TierName,
		CollectionReady:          resp.CollectionReady,
		CollectionProvider:       resp.CollectionProvider,
		BillingStatusUnavailable: resp.BillingStatusUnavailable,
		IsSuspended:              resp.IsSuspended,
		GrantExpired:             resp.GetGrantExpired(),
		IsBalanceNegative:        resp.IsBalanceNegative,
		FetchedAt:                billingReadTime(resp, now),
	}
	if !limits.BillingStatusUnavailable {
		limits.freshFor = tc.jitteredTTL()
		tc.lastGood.Store(tenantID, limits)
		return limits, nil
	}

	// An unavailable billing authority is a transient answer, not the
	// tenant's billing state: keep the last known state if there is one, and
	// ask again soon instead of refusing rated work for a full TTL. The
	// rate limits in this answer are current either way.
	if previous, known := tc.lastKnown(tenantID, now); known && !previous.OperatorSuspended {
		limits.BillingModel = previous.BillingModel
		limits.TierName = previous.TierName
		limits.CollectionReady = previous.CollectionReady
		limits.CollectionProvider = previous.CollectionProvider
		limits.BillingStatusUnavailable = false
		limits.IsSuspended = previous.IsSuspended
		limits.GrantExpired = previous.GrantExpired
		limits.IsBalanceNegative = previous.IsBalanceNegative
		limits.FetchedAt = previous.FetchedAt
	}
	limits.freshFor = tc.timing.billingUnavailableRetry
	if tc.logger != nil {
		tc.logger.WithFields(logging.Fields{
			"tenant_id":        tenantID,
			"kept_known_state": !limits.BillingStatusUnavailable,
			"retry_in":         tc.timing.billingUnavailableRetry.String(),
		}).Warn("Billing status unavailable from Quartermaster")
	}
	return limits, nil
}

// billingReadTime is when Purser read the answer's billing fields. A read time
// ahead of this host's clock is clamped to now, so clock skew cannot extend
// how long the answer may stand in for an unreachable Quartermaster.
func billingReadTime(resp *quartermasterpb.ValidateTenantResponse, now time.Time) time.Time {
	if resp.GetBillingReadAt() == nil {
		return now
	}
	readAt := resp.GetBillingReadAt().AsTime()
	if readAt.After(now) {
		return now
	}
	return readAt
}

// billingUnavailableRetryAfter is how soon a tenant whose billing status
// could not be read is asked for again.
const billingUnavailableRetryAfter = 5 * time.Second

func (tc *TenantCache) jitteredTTL() time.Duration {
	spread := tc.timing.ttlJitter * (2*rand.Float64() - 1) //nolint:gosec // jitter spreads expiry, not a secret
	return time.Duration(float64(tc.timing.ttl) * (1 + spread))
}

// GetBillingAccessStatus returns one coherent snapshot. Lookup failure is
// explicit so callers can keep safe control available without accidentally
// admitting rated work as postpaid.
func (tc *TenantCache) GetBillingAccessStatus(tenantID string) (BillingAccessStatus, error) {
	info, err := tc.getTenantInfo(tenantID)
	if err != nil {
		return BillingAccessStatus{}, err
	}
	return billingAccessStatusFrom(tenantID, info)
}

func billingAccessStatusFrom(tenantID string, info *TenantRateLimits) (BillingAccessStatus, error) {
	if info.OperatorSuspended {
		return BillingAccessStatus{OperatorSuspended: true}, nil
	}
	if info.BillingStatusUnavailable {
		return BillingAccessStatus{}, fmt.Errorf("billing authority unavailable for tenant %q", tenantID)
	}
	return BillingAccessStatus{
		BillingModel:       info.BillingModel,
		TierName:           info.TierName,
		CollectionReady:    info.CollectionReady,
		CollectionProvider: info.CollectionProvider,
		IsBalanceNegative:  info.IsBalanceNegative,
		IsSuspended:        info.IsSuspended,
		GrantExpired:       info.GrantExpired,
	}, nil
}

// RefreshBillingAccessStatus re-reads the tenant past its cache TTL, at most
// once per billingRefreshInterval across all callers; within that interval it
// answers from the cache, which the last refresh just filled.
func (tc *TenantCache) RefreshBillingAccessStatus(tenantID string) (BillingAccessStatus, error) {
	if !tc.claimRefresh(tenantID, time.Now()) {
		return tc.GetBillingAccessStatus(tenantID)
	}
	value, err, _ := tc.refreshes.Do(tenantID, func() (interface{}, error) {
		info, fetchErr := tc.fetchTenantInfo(grpcutil.WithFreshBillingAdmission(context.Background()), tenantID)
		if fetchErr != nil {
			if errors.Is(fetchErr, errTenantNotValid) {
				tc.entries.Delete(tenantID)
			}
			return nil, fetchErr
		}
		tc.entries.SetDefault(tenantID, info)
		return info, nil
	})
	if err != nil {
		return BillingAccessStatus{}, err
	}
	return billingAccessStatusFrom(tenantID, value.(*TenantRateLimits)) //nolint:errcheck // the refresh returns *TenantRateLimits
}

// claimRefresh reports whether this caller is the one to refresh tenantID now.
func (tc *TenantCache) claimRefresh(tenantID string, now time.Time) bool {
	for {
		previous, loaded := tc.lastRefresh.LoadOrStore(tenantID, now)
		if !loaded {
			return true
		}
		if now.Sub(previous.(time.Time)) < tc.timing.billingRefreshInterval { //nolint:errcheck // only time.Time is stored
			return false
		}
		if tc.lastRefresh.CompareAndSwap(tenantID, previous, now) {
			return true
		}
	}
}

// GetLimitsFunc returns a function suitable for use with RateLimitMiddleware
func (tc *TenantCache) GetLimitsFunc() func(tenantID string) (limit, burst int) {
	return tc.GetLimits
}

// EffectiveTenantRateLimits applies the tier policy. Enterprise tenants can
// carry an individually agreed allowance in their tenant row.
func EffectiveTenantRateLimits(tier string, rowLimit, rowBurst int) (int, int) {
	normalized := strings.ToLower(strings.TrimSpace(tier))
	if (normalized == "" || normalized == "enterprise") && rowLimit > 0 && rowBurst > 0 {
		return rowLimit, rowBurst
	}
	return billingTierRateLimits(normalized)
}

func billingTierRateLimits(tier string) (int, int) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "supporter":
		return 300, 60
	case "developer":
		return 600, 120
	case "production":
		return 1200, 240
	case "payg", "free", "enterprise":
		return 100, 20
	default:
		return 100, 20
	}
}
