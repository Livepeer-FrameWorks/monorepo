package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// rpcError is a failure an endpoint reported: a non-2xx HTTP status, a JSON-RPC
// error, or both.
type rpcError struct {
	status     int   // HTTP status, 200 for a JSON-RPC error in a successful response
	code       int64 // JSON-RPC code, 0 when the endpoint sent none
	message    string
	retryAfter time.Duration
	text       string
}

func (e *rpcError) Error() string { return e.text }

// JSON-RPC codes with which providers refuse a request for the caller's rate:
// 429 (Alchemy, Arbitrum's public endpoint) and QuickNode's -32007, -32008,
// -32011 and -32029.
var rpcRateLimitCodes = []int64{http.StatusTooManyRequests, -32007, -32008, -32011, -32029}

// JSON-RPC codes that refuse a read for its size. go-ethereum and Arbitrum
// Nitro answer the calls left in a batch with -32003 once its results exceed
// the response limit; EIP-1474 calls that code "transaction rejected", which a
// read cannot be. -32005 is EIP-1474's "limit exceeded".
var rpcSizeRefusalCodes = []int64{http.StatusRequestEntityTooLarge, -32003, -32005}

// Wording of refusals that carry only a generic code: go-ethereum's "batch too
// large" (-32600) and "exceed maximum block range" (-32000), and block-range,
// result-count and batch-count limits sent as -32602, -32600 or -32000.
var (
	rpcSizeRefusalWords = []string{"too large", "too many", "exceed", "more than", "block range", "range limit", "ranges over", "size limit"}
	rpcTimeoutWords     = []string{"timeout", "timed out", "deadline"}
	rpcRateLimitWords   = []string{"rate limit", "request rate", "request count", "requests per", "too many requests", "compute units per"}
)

func containsAny(message string, words []string) bool {
	message = strings.ToLower(message)
	return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(message, word) })
}

// rateLimited reports a refusal for the caller's request rate or quota. It has
// priority over sizeRefused: providers use -32005 for both.
func (e *rpcError) rateLimited() bool {
	return e.status == http.StatusTooManyRequests || slices.Contains(rpcRateLimitCodes, e.code) || containsAny(e.message, rpcRateLimitWords)
}

func (e *rpcError) accessRefused() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden
}

// sizeRefused reports a refusal that a smaller request avoids. An endpoint that
// ran out of time is not one: several smaller requests at once cost it more.
func (e *rpcError) sizeRefused() bool {
	if e.rateLimited() || e.accessRefused() || containsAny(e.message, rpcTimeoutWords) {
		return false
	}
	return e.status == http.StatusRequestEntityTooLarge || slices.Contains(rpcSizeRefusalCodes, e.code) ||
		(e.code != 0 && containsAny(e.message, rpcSizeRefusalWords))
}

func isSizeRefusal(err error) bool {
	var refusal *rpcError
	return errors.As(err, &refusal) && refusal.sizeRefused()
}

// endpointFailures returns what the endpoints of a failed read reported: every
// failure of a quorum read, or the error itself.
func endpointFailures(err error) []error {
	var quorum *rpcQuorumError
	if errors.As(err, &quorum) {
		return quorum.failures
	}
	return []error{err}
}

// rateLimitOf reports whether an endpoint refused the read for its request
// rate, and the longest wait an endpoint asked for.
func rateLimitOf(err error) (time.Duration, bool) {
	var wait time.Duration
	limited := false
	for _, failure := range endpointFailures(err) {
		var refusal *rpcError
		if errors.As(failure, &refusal) && refusal.rateLimited() {
			limited = true
			wait = max(wait, refusal.retryAfter)
		}
	}
	return wait, limited
}

type rpcErrorObject struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

func newRPCResponseError(text string, raw json.RawMessage) *rpcError {
	var object rpcErrorObject
	_ = json.Unmarshal(raw, &object) //nolint:errcheck // An error of another shape keeps code 0 and its raw text.
	return &rpcError{status: http.StatusOK, code: object.Code, message: object.Message, text: text}
}

func newRPCStatusError(status int, header http.Header, body []byte) *rpcError {
	text := strings.TrimSpace(string(body))
	failure := &rpcError{status: status, message: text, text: "RPC HTTP " + strconv.Itoa(status) + ": " + text}
	var response struct {
		Error rpcErrorObject `json:"error"`
	}
	if json.Unmarshal(body, &response) == nil && response.Error.Code != 0 {
		failure.code, failure.message = response.Error.Code, response.Error.Message
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(header.Get("Retry-After"))); err == nil && seconds > 0 {
		failure.retryAfter = time.Duration(seconds) * time.Second
	}
	return failure
}
