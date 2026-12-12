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
	code := foghornCallCode(err)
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

// foghornCallCode is the gRPC code of a failed Foghorn call. The Foghorn client's failsafe layer returns the bare
// context error when the caller's context ends, which status.Code reads as Unknown; such an error is classified by
// the context condition it carries.
func foghornCallCode(err error) codes.Code {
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
