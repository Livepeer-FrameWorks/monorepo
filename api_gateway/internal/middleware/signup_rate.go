package middleware

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
)

// WriteSignupRateLimited answers 429 when err refuses creating an account for
// a new wallet because its network created too many. The wallet's signature
// was valid, so callers do not count it as a failed authentication.
func WriteSignupRateLimited(w http.ResponseWriter, err error) bool {
	delay, limited := grpcutil.SignupRateLimited(err)
	if !limited {
		return false
	}
	retryAfter := int(math.Ceil(delay.Seconds()))
	body, marshalErr := json.Marshal(map[string]any{
		"error":       grpcutil.SignupRateLimitedMessage,
		"code":        grpcutil.SignupRateLimitedReason,
		"retry_after": retryAfter,
	})
	if marshalErr != nil {
		body = []byte(`{"code":"` + grpcutil.SignupRateLimitedReason + `"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(body) //nolint:errcheck // a failed write means the client has gone
	return true
}
