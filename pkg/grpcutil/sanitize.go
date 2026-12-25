package grpcutil

import (
	"context"
	"errors"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

var grpcCodeMessages = map[codes.Code]string{
	codes.InvalidArgument:    "invalid request",
	codes.NotFound:           "resource not found",
	codes.PermissionDenied:   "permission denied",
	codes.Unauthenticated:    "authentication required",
	codes.Unavailable:        "service temporarily unavailable",
	codes.DeadlineExceeded:   "request timed out",
	codes.AlreadyExists:      "resource already exists",
	codes.FailedPrecondition: "precondition failed",
	codes.ResourceExhausted:  "resource exhausted",
	codes.Aborted:            "request aborted",
	codes.OutOfRange:         "out of range",
	codes.Internal:           "internal error",
}

var preserveMessageCodes = map[codes.Code]struct{}{
	codes.InvalidArgument:    {},
	codes.NotFound:           {},
	codes.AlreadyExists:      {},
	codes.FailedPrecondition: {},
	codes.ResourceExhausted:  {},
	codes.Aborted:            {},
	codes.OutOfRange:         {},
}

const (
	botCheckErrorDomain    = "auth.frameworks.network"
	botCheckErrorReason    = "BOT_CHECK_FAILED"
	emailNotVerifiedReason = "EMAIL_NOT_VERIFIED"
)

func BotCheckFailedError() error {
	st := status.New(codes.PermissionDenied, "bot verification failed")
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: botCheckErrorReason})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

func IsBotCheckFailed(err error) bool {
	return hasAuthReason(err, codes.PermissionDenied, botCheckErrorReason)
}

func EmailNotVerifiedError() error {
	st := status.New(codes.Unauthenticated, "email not verified")
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: emailNotVerifiedReason})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

func IsEmailNotVerified(err error) bool {
	return hasAuthReason(err, codes.Unauthenticated, emailNotVerifiedReason)
}

func hasAuthReason(err error, code codes.Code, reason string) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != code {
		return false
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == botCheckErrorDomain && info.GetReason() == reason {
			return true
		}
	}
	return false
}

func SanitizeError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := statusFromError(err)
	if !ok {
		return status.Error(codes.Internal, grpcCodeMessages[codes.Internal])
	}
	if shouldPreserveMessage(st.Code()) {
		return st.Err()
	}
	if IsBotCheckFailed(st.Err()) {
		withDetails, err := status.New(codes.PermissionDenied, messageForCode(codes.PermissionDenied)).WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: botCheckErrorReason})
		if err == nil {
			return withDetails.Err()
		}
	}
	if IsEmailNotVerified(st.Err()) {
		withDetails, err := status.New(codes.Unauthenticated, messageForCode(codes.Unauthenticated)).WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: emailNotVerifiedReason})
		if err == nil {
			return withDetails.Err()
		}
	}
	if IsAccountDeactivated(st.Err()) {
		return AccountDeactivatedError()
	}
	if IsSuspendedSignIn(st.Err()) {
		return AccountSuspendedSignInError()
	}
	if reason := signupRefusal(st.Err()); reason != "" {
		return signupRefusalError(reason)
	}
	if IsAccountSuspended(st.Err()) {
		return AccountSuspendedError()
	}
	if reason := nodeIdentityRefusal(st); reason != "" {
		return nodeIdentityRefusalError(reason)
	}
	if st.Code() == codes.Unavailable {
		if progress := StreamStopProgress(st.Err()); progress != nil {
			return PendingStreamStop(progress)
		}
	}
	// Rebuilt from the reason alone so no downstream message crosses the
	// boundary, while clients keep the typed state and advised retry delay.
	if reason, retryAfter, ok := PlaybackStreamState(st.Err()); ok && reason == StreamStartingReason && st.Code() == codes.Unavailable {
		return StreamStartingError(retryAfter)
	}
	if reason, retryAfter, ok := BootstrapState(st.Err()); ok {
		return BootstrapPendingError(reason, retryAfter)
	}

	return status.Error(st.Code(), messageForCode(st.Code()))
}

func SanitizeUnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		resp, err := handler(ctx, req)
		return resp, SanitizeError(err)
	}
}

// SanitizeLoggedUnaryServerInterceptor is SanitizeUnaryServerInterceptor for a
// server that does not log its calls itself: the cause SanitizeError drops is
// recorded with the request ID the caller can quote.
func SanitizeLoggedUnaryServerInterceptor(logger logging.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		LogCall(ctx, logger, info.FullMethod, start, err)
		return resp, SanitizeError(err)
	}
}

// SanitizeLoggedStreamServerInterceptor is the stream counterpart of
// SanitizeLoggedUnaryServerInterceptor.
func SanitizeLoggedStreamServerInterceptor(logger logging.Logger) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		start := time.Now()
		err := handler(srv, stream)
		LogCall(stream.Context(), logger, info.FullMethod, start, err)
		return SanitizeError(err)
	}
}

// LogCall records one served call. A failure of the service itself is a
// warning, because SanitizeError hides its cause from the caller.
func LogCall(ctx context.Context, logger logging.Logger, method string, start time.Time, err error) {
	entry := logger.WithFields(logging.Fields{
		"method":     method,
		"duration":   time.Since(start),
		"error":      err,
		"request_id": ctxkeys.GetRequestID(ctx),
	})
	if IsServerFault(err) {
		entry.Warn("gRPC request failed")
		return
	}
	entry.Debug("gRPC request processed")
}

// IsServerFault reports whether err is a failure of the service rather than a
// refusal of the caller's request.
func IsServerFault(err error) bool {
	if err == nil {
		return false
	}
	st, ok := statusFromError(err)
	if !ok {
		return !errors.Is(err, context.Canceled)
	}
	switch st.Code() {
	case codes.Internal, codes.Unknown, codes.DataLoss, codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented:
		return true
	}
	return false
}

func messageForCode(code codes.Code) string {
	if message, ok := grpcCodeMessages[code]; ok {
		return message
	}
	return grpcCodeMessages[codes.Internal]
}

func shouldPreserveMessage(code codes.Code) bool {
	_, ok := preserveMessageCodes[code]
	return ok
}

type grpcStatusError interface {
	GRPCStatus() *status.Status
}

func statusFromError(err error) (*status.Status, bool) {
	st, ok := status.FromError(err)
	if !ok {
		return nil, false
	}
	var grpcErr grpcStatusError
	if errors.As(err, &grpcErr) && grpcErr.GRPCStatus() != nil {
		return grpcErr.GRPCStatus(), true
	}
	return st, true
}
