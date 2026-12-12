package grpc

import (
	"context"
	"errors"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logFoghornCallFailure logs a failed Foghorn RPC at the level its gRPC status class deserves, and is the one place
// Commodore classifies those failures. A missing resource (NotFound) is the normal answer to a client that names
// something that does not exist, which API clients ask at a high rate, and a request whose caller went away
// (Canceled) is no fault of either service: both log at debug. Foghorn's other refusals of a request (a clip with no
// start, a precondition the artifact does not meet) are decisions about the request that Commodore propagates to the
// caller unchanged, logged at info. Unavailability that a retry may clear logs at warn. Everything else is a fault in
// Foghorn or in this call and logs at error.
func logFoghornCallFailure(entry *logrus.Entry, err error, msg string) {
	code := failureCode(err)
	entry = entry.WithError(err).WithField("grpc_code", code.String())
	switch code {
	case codes.NotFound, codes.Canceled:
		entry.Debug(msg)
	case codes.InvalidArgument, codes.AlreadyExists, codes.FailedPrecondition,
		codes.OutOfRange, codes.PermissionDenied, codes.Unauthenticated:
		entry.Info(msg)
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
		entry.Warn(msg)
	default:
		entry.Error(msg)
	}
}

// failureCode is the gRPC code of a failed call or query. Clients with a failsafe layer and database drivers return
// the bare context error when the caller's context ends, which status.Code reads as Unknown; such an error is
// classified by the context condition it carries.
func failureCode(err error) codes.Code {
	if _, ok := status.FromError(err); !ok {
		switch {
		case errors.Is(err, context.Canceled):
			return codes.Canceled
		case errors.Is(err, context.DeadlineExceeded):
			return codes.DeadlineExceeded
		}
	}
	return status.Code(err)
}

// callerCanceled reports whether a failure is the caller going away: the error says so, or the request's own context
// was canceled, in which case whatever error the driver returned for the interrupted query is a consequence of that.
func callerCanceled(ctx context.Context, err error) bool {
	return failureCode(err) == codes.Canceled || errors.Is(ctx.Err(), context.Canceled)
}

// logRequestFailure logs a failed step of a request at level, or at debug when the caller went away, and reports
// whether it did.
func logRequestFailure(ctx context.Context, entry *logrus.Entry, err error, level logrus.Level, msg string) (canceled bool) {
	entry = entry.WithError(err)
	if callerCanceled(ctx, err) {
		entry.Debug(msg)
		return true
	}
	entry.Log(level, msg)
	return false
}

// failRequest logs a failed step of a request at error and returns failure as the RPC's answer. A caller that went
// away gets Canceled instead, logged at debug, so neither the log nor the status reports a server fault for a client
// that left.
func failRequest(ctx context.Context, entry *logrus.Entry, err error, msg string, failure error) error {
	if logRequestFailure(ctx, entry, err, logrus.ErrorLevel, msg) {
		return status.Error(codes.Canceled, "request canceled")
	}
	return failure
}
