package mediakeys

import (
	"errors"
	"net/http"
)

// StoreRefused reports whether an object-store request failed because the store answered this instance with a
// refusal: a 4xx API error (AccessDenied, InvalidAccessKeyId, SignatureDoesNotMatch, NoSuchBucket, NoSuchKey).
// Those come from this instance's credentials, bucket or prefix. Everything else (deadline exceeded, a transport
// error, a body cut off mid-read, a 5xx, throttling or request timeout) is the store being slow or unreachable,
// which every replica sharing it sees at once. It matches the S3 client's typed errors, never their text.
func StoreRefused(err error) bool {
	var apiErr interface {
		error
		ErrorCode() string
	}
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "SlowDown", "Throttling", "ThrottlingException", "RequestTimeout", "RequestTimeTooSkewed", "ServiceUnavailable", "InternalError":
		return false
	}
	var respErr interface {
		error
		HTTPStatusCode() int
	}
	if !errors.As(err, &respErr) {
		return true
	}
	code := respErr.HTTPStatusCode()
	return code >= 400 && code < 500 && code != http.StatusTooManyRequests && code != http.StatusRequestTimeout
}
