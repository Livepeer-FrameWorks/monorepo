package storage

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// UploadKind names the artifact a presigned PUT carries. It is a bounded metric label.
type UploadKind string

const (
	UploadKindOther      UploadKind = "other"
	UploadKindThumbnail  UploadKind = "thumbnail"
	UploadKindDVRSegment UploadKind = "dvr_segment"
	UploadKindClip       UploadKind = "clip"
	UploadKindVOD        UploadKind = "vod"
	UploadKindIndex      UploadKind = "dtsh"
)

// Outcomes of one PUT attempt.
const (
	UploadOutcomeSuccess   = "success"
	UploadOutcomeTimeout   = "timeout"
	UploadOutcomeCanceled  = "canceled"
	UploadOutcomeStatus4xx = "status_4xx"
	UploadOutcomeStatus5xx = "status_5xx"
	UploadOutcomeTransport = "transport_error"
)

// maxAttemptLabel bounds the attempt label: later attempts share the last value.
const maxAttemptLabel = 4

// UploadAttempts counts presigned PUT attempts by kind, attempt label and outcome.
var UploadAttempts = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "helmsman",
	Name:      "storage_upload_attempts_total",
	Help:      "Presigned object-storage PUT attempts by artifact kind, attempt number and outcome",
}, []string{"kind", "attempt", "outcome"})

type uploadKindKey struct{}

// WithUploadKind labels the presigned uploads made under ctx with kind.
func WithUploadKind(ctx context.Context, kind UploadKind) context.Context {
	return context.WithValue(ctx, uploadKindKey{}, kind)
}

// UploadKindFrom returns the kind WithUploadKind set on ctx, or UploadKindOther.
func UploadKindFrom(ctx context.Context) UploadKind {
	if kind, ok := ctx.Value(uploadKindKey{}).(UploadKind); ok && kind != "" {
		return kind
	}
	return UploadKindOther
}

// UploadAttemptLabel is the bounded attempt-number label: "1" to "3", then "4+".
func UploadAttemptLabel(attempt int) string {
	if attempt >= maxAttemptLabel {
		return strconv.Itoa(maxAttemptLabel) + "+"
	}
	if attempt < 1 {
		attempt = 1
	}
	return strconv.Itoa(attempt)
}

// UploadOutcome classifies the result of one PUT attempt.
func UploadOutcome(err error) string {
	if err == nil {
		return UploadOutcomeSuccess
	}
	if errors.Is(err, errAttemptTimedOut) || errors.Is(err, context.DeadlineExceeded) {
		return UploadOutcomeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return UploadOutcomeTimeout
	}
	if errors.Is(err, context.Canceled) {
		return UploadOutcomeCanceled
	}
	var statusErr *presignedStatusError
	if errors.As(err, &statusErr) {
		if statusErr.status >= http.StatusInternalServerError {
			return UploadOutcomeStatus5xx
		}
		return UploadOutcomeStatus4xx
	}
	return UploadOutcomeTransport
}

// RecordUploadAttempt counts one PUT attempt of kind and returns its outcome.
func RecordUploadAttempt(kind UploadKind, attempt int, err error) string {
	outcome := UploadOutcome(err)
	UploadAttempts.WithLabelValues(string(kind), UploadAttemptLabel(attempt), outcome).Inc()
	return outcome
}

// NewUploadStatusError reports a PUT the object store answered with a non-2xx status.
func NewUploadStatusError(status int, body string) error {
	return &presignedStatusError{status: status, body: body}
}
