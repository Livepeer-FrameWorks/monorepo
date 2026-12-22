package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"

	"github.com/gin-gonic/gin"
)

// Reasons an auth failure is recorded under.
const (
	AuthFailureInvalidCredential = "invalid_credential"
	AuthFailureInvalidToken      = "invalid_token"
	AuthFailureBotCheck          = "bot_check_failed"
	AuthFailureIPThrottled       = "ip_throttled"
	AuthFailureAccountThrottled  = "account_throttled"
	AuthFailureRateLimited       = "rate_limited"

	// AuthFailureNoCredential marks a 401 that guessed nothing: no credential
	// was sent, or a genuinely issued one has expired or was signed out. A
	// browser hits these on every return after its session lapsed, so they
	// are neither charged nor recorded.
	AuthFailureNoCredential = "no_credential"
)

// A client network may fail authentication this many times in a burst, then
// this many times per minute. Each failure costs the caller a credential
// guess and Bridge a Commodore round-trip (bcrypt for passwords); legitimate
// clients fail a handful of times, not dozens.
const (
	authFailurePerMinute = 10
	authFailureBurst     = 20
)

// One account may see this many failed password sign-ins in a burst, then one
// per minute, from any number of networks. A distributed guesser gets at most
// 1440 guesses a day against an account; the owner can always reset the
// password.
const (
	loginAccountFailuresPerMinute = 1
	loginAccountFailureBurst      = 9
)

// AuthFailureSink receives one rejected public API call: the caller's
// address, the Bridge route, and the reason. Implementations aggregate it.
type AuthFailureSink interface {
	RecordAuthFailure(clientIP, surface, reason string)
}

// MarkAuthFailure tells AuthFailureGuard that this request was a rejected
// credential when the handler answers with a status other than 401.
func MarkAuthFailure(c *gin.Context, reason string) {
	c.Set(string(ctxkeys.KeyAuthFailureReason), reason)
}

func authFailureIPKey(clientIP string) string {
	return "authfail:ip:" + sharedmw.IPRateLimitKey(clientIP)
}

// AuthFailureGuard counts the credentials a client network gets wrong on the
// routes below it and refuses that network with 429, before any credential
// check, once it exceeds the failure budget. A 401 counts as a failure, as
// does any response a handler marked with MarkAuthFailure; successes cost
// nothing, so a client that authenticates is never slowed by this guard.
// Every failure, refusal and rate-limit answer (429) is passed to sink.
//
// A WebSocket checks its credential in connection_init, after the upgrade
// answered 101, so the guard also puts a reporter on the request context that
// the WebSocket init calls when the credential it was sent does not
// authenticate.
func AuthFailureGuard(rl *RateLimiter, tp *TrustedProxies, sink AuthFailureSink) gin.HandlerFunc {
	return func(c *gin.Context) {
		if rl == nil {
			c.Next()
			return
		}
		clientIP := ClientIPFromRequestWithTrust(c.Request, tp)
		surface := c.FullPath()
		if surface == "" {
			surface = c.Request.URL.Path
		}
		key := authFailureIPKey(clientIP)
		if allowed, retryAfter := rl.Peek(key, authFailurePerMinute, authFailureBurst); !allowed {
			recordAuthFailure(sink, clientIP, surface, AuthFailureIPThrottled)
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error":       "too many failed authentication attempts",
				"code":        "AUTH_THROTTLED",
				"retry_after": retryAfter,
			})
			return
		}

		charge := func(reason string) {
			rl.Allow(key, authFailurePerMinute, authFailureBurst)
			recordAuthFailure(sink, clientIP, surface, reason)
		}
		ctx := context.WithValue(c.Request.Context(), authFailureReporterKey{}, charge)
		ctx = context.WithValue(ctx, authFailureMarkerKey{}, func(reason string) { MarkAuthFailure(c, reason) })
		c.Request = c.Request.WithContext(ctx)

		c.Next()

		reason := c.GetString(string(ctxkeys.KeyAuthFailureReason))
		status := c.Writer.Status()
		if reason == "" && status == http.StatusUnauthorized {
			reason = AuthFailureInvalidCredential
		}
		switch {
		case reason == AuthFailureNoCredential:
		case reason == AuthFailureAccountThrottled || reason == AuthFailureRateLimited:
			recordAuthFailure(sink, clientIP, surface, reason)
		case reason != "":
			charge(reason)
		case status == http.StatusTooManyRequests:
			recordAuthFailure(sink, clientIP, surface, AuthFailureRateLimited)
		}
	}
}

type (
	authFailureReporterKey struct{}
	authFailureMarkerKey   struct{}
)

// MarkRejectedCredential is MarkAuthFailure for a plain HTTP handler behind
// AuthFailureGuard, which has only the request context: a credential that was
// genuinely issued and has lapsed is not charged to the caller's network. It
// does nothing on a route without the guard.
func MarkRejectedCredential(ctx context.Context, err error) {
	if mark, ok := ctx.Value(authFailureMarkerKey{}).(func(string)); ok && lapsedCredential(err) {
		mark(AuthFailureNoCredential)
	}
}

// reportAuthFailure charges and records a credential rejected outside the
// HTTP response, such as in a WebSocket connection_init. It does nothing on a
// route without AuthFailureGuard.
func reportAuthFailure(ctx context.Context, reason string) {
	if charge, ok := ctx.Value(authFailureReporterKey{}).(func(string)); ok {
		charge(reason)
	}
}

func recordAuthFailure(sink AuthFailureSink, clientIP, surface, reason string) {
	if sink != nil {
		sink.RecordAuthFailure(clientIP, surface, reason)
	}
}

// LoginThrottle bounds failed password sign-ins per account, across every
// client network and Bridge route.
type LoginThrottle struct {
	rl *RateLimiter
}

// NewLoginThrottle returns a throttle whose buckets live in rl.
func NewLoginThrottle(rl *RateLimiter) *LoginThrottle {
	return &LoginThrottle{rl: rl}
}

// loginAccountKey is one key for every spelling of an address, because Commodore
// finds the account by any of them.
func loginAccountKey(email string) string {
	account, err := hostname.NormalizeAddress(email)
	if err != nil {
		account = strings.ToLower(strings.TrimSpace(email))
	}
	sum := sha256.Sum256([]byte(account))
	return "authfail:account:" + hex.EncodeToString(sum[:16])
}

// Blocked reports whether email has used its failure budget, and the seconds
// until it may try again.
func (t *LoginThrottle) Blocked(email string) (bool, int) {
	if t == nil || t.rl == nil {
		return false, 0
	}
	allowed, retryAfter := t.rl.Peek(loginAccountKey(email), loginAccountFailuresPerMinute, loginAccountFailureBurst)
	return !allowed, retryAfter
}

// Failed charges one failed sign-in to email.
func (t *LoginThrottle) Failed(email string) {
	if t == nil || t.rl == nil {
		return
	}
	t.rl.Allow(loginAccountKey(email), loginAccountFailuresPerMinute, loginAccountFailureBurst)
}
