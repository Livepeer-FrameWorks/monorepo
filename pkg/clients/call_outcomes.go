package clients

import (
	"context"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CallOutcomes collects how the unary calls made with one context ended. It
// tells a request a service refused from one that failed on the platform's
// side, which an error reworded for the end user no longer shows.
type CallOutcomes struct {
	refused, faulted atomic.Bool
}

// Refused reports whether a service rejected a call as invalid or not
// permitted.
func (o *CallOutcomes) Refused() bool { return o.refused.Load() }

// Faulted reports whether a call failed for a reason the end user did not
// cause.
func (o *CallOutcomes) Faulted() bool { return o.faulted.Load() }

func (o *CallOutcomes) record(err error) {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.PermissionDenied:
		o.refused.Store(true)
	case codes.Internal, codes.Unavailable, codes.DeadlineExceeded, codes.Unknown, codes.DataLoss, codes.Unimplemented:
		o.faulted.Store(true)
	}
}

type callOutcomesKey struct{}

// WithCallOutcomes returns a context whose calls through the failsafe
// interceptor are collected in the returned CallOutcomes.
func WithCallOutcomes(ctx context.Context) (context.Context, *CallOutcomes) {
	outcomes := &CallOutcomes{}
	return context.WithValue(ctx, callOutcomesKey{}, outcomes), outcomes
}

func recordCallOutcome(ctx context.Context, err error) {
	if outcomes, ok := ctx.Value(callOutcomesKey{}).(*CallOutcomes); ok && err != nil {
		outcomes.record(err)
	}
}
