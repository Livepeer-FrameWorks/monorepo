package errors

import (
	"context"
	"errors"
	"strings"

	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultPublicMessage = "request failed"

var grpcCodeMessages = map[codes.Code]string{
	codes.InvalidArgument:    "invalid request",
	codes.NotFound:           "resource not found",
	codes.PermissionDenied:   "permission denied",
	codes.Unauthenticated:    "authentication required",
	codes.Unavailable:        "service temporarily unavailable",
	codes.DeadlineExceeded:   "request timed out",
	codes.AlreadyExists:      "resource already exists",
	codes.FailedPrecondition: "request not allowed in the current state",
	codes.ResourceExhausted:  "rate limit exceeded",
	codes.Internal:           "internal error",
}

// clientFault reports errors caused by the request rather than by the
// platform: an invalid document, a resolver's own refusal (missing identity,
// authorization, invalid arguments; see middleware.Forbidden,
// middleware.Unauthenticated and middleware.InvalidInput), or a gRPC status
// that describes the caller's input or state.
func clientFault(err error) bool {
	var gqlErr *gqlerror.Error
	if errors.As(err, &gqlErr) {
		if code, ok := gqlErr.Extensions["code"].(string); ok && (code == errcode.ValidationFailed || code == errcode.ParseFailed) {
			return true
		}
	}
	// A request whose caller went away is cancelled; the cancellation reaches
	// the resolver either as the context error or as a downstream Canceled
	// status.
	if errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, middleware.ErrForbidden) || errors.Is(err, middleware.ErrInvalidInput) ||
		errors.Is(err, middleware.ErrNotFound) || errors.Is(err, context.Canceled) {
		return true
	}
	if st, ok := status.FromError(err); ok {
		switch presentedCode(st) {
		case codes.Canceled, codes.InvalidArgument, codes.OutOfRange, codes.NotFound, codes.AlreadyExists, codes.Aborted,
			codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition, codes.ResourceExhausted:
			return true
		}
	}
	return false
}

// presentedCode is the code a status is classified and presented as. gRPC
// reports a message over a size limit as ResourceExhausted, but that limit is
// the platform's own response bound, not a caller's quota, so it is an
// internal fault.
func presentedCode(st *status.Status) codes.Code {
	if st.Code() == codes.ResourceExhausted && strings.Contains(st.Message(), "message larger than max") {
		return codes.Internal
	}
	return st.Code()
}

// LogLevel is the level Bridge logs err at: info for a client fault, error
// for a platform fault. The presenter logs every error a resolver returns;
// a resolver logs an error itself only when it handles the error instead of
// returning it, and then at this level.
func LogLevel(err error) logging.Level {
	if clientFault(err) {
		return logging.InfoLevel
	}
	return logging.ErrorLevel
}

func ErrorPresenter(logger logging.Logger) graphql.ErrorPresenterFunc {
	return func(ctx context.Context, err error) *gqlerror.Error {
		if err != nil {
			entry := logger.WithError(err)
			if graphql.HasOperationContext(ctx) {
				if name := graphql.GetOperationContext(ctx).OperationName; name != "" {
					entry = entry.WithField("operation", name)
				}
			}
			if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
				entry = entry.WithField("tenant_id", tenantID)
			}
			if requestID := ctxkeys.GetRequestID(ctx); requestID != "" {
				entry = entry.WithField("request_id", requestID)
			}
			if clientFault(err) {
				entry.Info("GraphQL request rejected")
			} else {
				entry.Error("GraphQL request failed")
			}
		}
		presented := graphql.DefaultErrorPresenter(ctx, err)
		if reference := Reference(ctx, err); reference != "" {
			if presented.Extensions == nil {
				presented.Extensions = map[string]any{}
			}
			presented.Extensions["request_id"] = reference
		}
		if message, extensions, ok := PublicGRPCError(err); ok {
			presented.Message = message
			if presented.Extensions == nil {
				presented.Extensions = map[string]any{}
			}
			for key, value := range extensions {
				presented.Extensions[key] = value
			}
			return presented
		}
		presented.Message = SanitizeErrorMessage(err, presented.Message)
		if localCode := localErrorCode(err); localCode != "" {
			if presented.Extensions == nil {
				presented.Extensions = map[string]any{}
			}
			if _, hasCode := presented.Extensions["code"]; !hasCode {
				presented.Extensions["code"] = localCode
			}
		}
		// Like GitHub's X-Accepted-OAuth-Scopes, a scope refusal names the
		// scope that would have admitted the request.
		if scope, ok := middleware.RequiredScope(err); ok {
			presented.Extensions["required_scope"] = scope
		}
		if st, ok := status.FromError(err); ok && err != nil {
			if presented.Extensions == nil {
				presented.Extensions = map[string]any{}
			}
			if _, hasCode := presented.Extensions["code"]; !hasCode {
				presented.Extensions["code"] = PublicCode(presentedCode(st))
			}
			if reason := ingestDenialReason(st); reason != "" {
				presented.Extensions["reason"] = reason
			}
		}
		return presented
	}
}

// localErrorCode is the public code of a refusal Bridge made itself, or "".
func localErrorCode(err error) string {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		return PublicCode(codes.Unauthenticated)
	case errors.Is(err, middleware.ErrForbidden):
		return PublicCode(codes.PermissionDenied)
	case errors.Is(err, middleware.ErrInvalidInput):
		return PublicCode(codes.InvalidArgument)
	case errors.Is(err, middleware.ErrNotFound):
		return PublicCode(codes.NotFound)
	}
	return ""
}

// ErrorCode is the public code of any error: the one of its gRPC status or of
// Bridge's own refusal, and INTERNAL_ERROR for everything else.
func ErrorCode(err error) string {
	if code := localErrorCode(err); code != "" {
		return code
	}
	if st, ok := status.FromError(err); ok {
		return PublicCode(presentedCode(st))
	}
	return PublicCode(codes.Internal)
}

// ingestDenialDomain is the ErrorInfo domain Foghorn sets on a refused
// ingest resolution.
const ingestDenialDomain = "ingest.frameworks.network"

// ingestDenialReason is the reason of a refused ingest resolution, such as
// PAYMENT_REQUIRED or ACCOUNT_SUSPENDED. It is presented as
// extensions.reason beside the gRPC-derived extensions.code.
func ingestDenialReason(st *status.Status) string {
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == ingestDenialDomain {
			return info.GetReason()
		}
	}
	return ""
}

// PublicCode is the extensions.code a gRPC status code is presented as. The
// set is part of the public API contract documented in api-reference.mdx.
func PublicCode(code codes.Code) string {
	switch code {
	case codes.Unauthenticated:
		return "UNAUTHORIZED"
	case codes.PermissionDenied:
		return "FORBIDDEN"
	case codes.NotFound:
		return "NOT_FOUND"
	case codes.InvalidArgument, codes.OutOfRange:
		return "VALIDATION_ERROR"
	case codes.AlreadyExists, codes.Aborted:
		return "CONFLICT"
	case codes.FailedPrecondition:
		return "FAILED_PRECONDITION"
	case codes.ResourceExhausted:
		return "RATE_LIMITED"
	case codes.Unavailable, codes.DeadlineExceeded:
		return "UNAVAILABLE"
	default:
		return "INTERNAL_ERROR"
	}
}

// ErrorClasses counts presented GraphQL errors by the public extensions.code
// ErrorPresenter gave them. Codes outside the four classes are not counted.
func ErrorClasses(errs gqlerror.List) middleware.APIErrorClasses {
	var classes middleware.APIErrorClasses
	for _, err := range errs {
		if err == nil {
			continue
		}
		code, ok := err.Extensions["code"].(string)
		if !ok {
			continue
		}
		switch code {
		case PublicCode(codes.NotFound):
			classes.NotFound++
		case PublicCode(codes.PermissionDenied):
			classes.Forbidden++
		case PublicCode(codes.InvalidArgument):
			classes.InvalidArgument++
		case PublicCode(codes.Unauthenticated):
			classes.Unauthenticated++
		}
	}
	return classes
}

// PublicGRPCError returns the safe message and structured details shared by GraphQL and MCP.
func PublicGRPCError(err error) (string, map[string]any, bool) {
	st, ok := status.FromError(err)
	if !ok {
		return "", nil, false
	}
	if reason, retryAfter, isStreamState := grpcutil.PlaybackStreamState(err); isStreamState {
		switch {
		case reason == grpcutil.StreamStartingReason && st.Code() == codes.Unavailable:
			extensions := map[string]any{"code": reason}
			if retryAfter > 0 {
				extensions["retry_after_ms"] = retryAfter.Milliseconds()
			}
			return "stream is starting", extensions, true
		case reason == grpcutil.StreamOfflineReason && st.Code() == codes.FailedPrecondition:
			return "stream is offline", map[string]any{"code": reason}, true
		case reason == grpcutil.StreamNotPublicReason && st.Code() == codes.FailedPrecondition:
			return grpcutil.StreamNotPublicMessage, map[string]any{"code": reason, "reason": grpcutil.TenantUnverifiedPlaybackReason}, true
		}
	}
	if message, verifyURL, verificationRequired := grpcutil.AccountVerificationRequired(err); verificationRequired {
		extensions := map[string]any{"code": grpcutil.AccountVerificationRequiredReason}
		if verifyURL != "" {
			extensions["verify_url"] = verifyURL
		}
		return message, extensions, true
	}
	if code, notice, refused := grpcutil.PublicRefusal(err); refused {
		return notice.Message, notice.AddTo(map[string]any{"code": code}), true
	}
	if used, additional, limit, storageLimit := grpcutil.StorageLimitState(err); storageLimit {
		return "storage limit reached", map[string]any{"code": grpcutil.StorageLimitReachedReason, "used_bytes": used, "limit_bytes": limit, "additional_bytes": additional}, true
	}
	if message, resource, limit, limited := grpcutil.ResourceLimitState(err); limited {
		return message, map[string]any{"code": grpcutil.ResourceLimitReachedReason, "resource": string(resource), "limit": limit}, true
	}
	if refusal, message, refused := grpcutil.UsageRefusalState(err); refused {
		return message, map[string]any{"code": string(refusal)}, true
	}
	for _, detail := range st.Details() {
		info, isErrorInfo := detail.(*errdetails.ErrorInfo)
		if !isErrorInfo || info.GetDomain() != "billing.frameworks.network" {
			continue
		}
		switch info.GetReason() {
		case "BILLING_PROFILE_REQUIRED":
			fields := splitMetadataList(info.GetMetadata()["required_fields"])
			message := strings.TrimSpace(info.GetMetadata()["public_message"])
			if message == "" {
				message = "Complete the listed billing fields before requesting this payment."
			}
			return message, map[string]any{
				"code":            info.GetReason(),
				"required_fields": fields,
			}, true
		case grpcutil.BalanceRefundReviewRequiredReason:
			// Only an operator credit is refused this way.
			extensions := map[string]any{"code": info.GetReason()}
			if refundID, ok := grpcutil.BalanceRefundConflict(err); ok {
				extensions["refund_id"] = refundID
			}
			return strings.TrimSpace(info.GetMetadata()["public_message"]), extensions, true
		default:
			if message := strings.TrimSpace(info.GetMetadata()["public_message"]); message != "" && info.GetReason() != "" {
				return message, map[string]any{"code": info.GetReason()}, true
			}
		}
	}
	return "", nil, false
}

func splitMetadataList(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if field := strings.TrimSpace(part); field != "" {
			result = append(result, field)
		}
	}
	return result
}

func SanitizeErrorMessage(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	if public := (*publicError)(nil); errors.As(err, &public) {
		return public.message
	}
	if st, ok := status.FromError(err); ok {
		// FromError puts the text of the wrapping errors in the message; the
		// reason is in the status itself.
		var service interface{ GRPCStatus() *status.Status }
		if errors.As(err, &service) && statusReason(service.GRPCStatus()) != "" {
			return PublicMessage(err)
		}
		return messageForCode(presentedCode(st))
	}
	message := err.Error()
	if strings.HasPrefix(message, "rpc error:") {
		return fallbackMessage(fallback)
	}
	return PublicMessage(err)
}

func SanitizeGRPCError(err error, fallback string, allowed []string) string {
	if err == nil {
		return fallbackMessage(fallback)
	}
	if st, ok := status.FromError(err); ok {
		return SanitizeMessage(st.Message(), fallback, allowed)
	}
	return fallbackMessage(fallback)
}

func SanitizeMessage(message, fallback string, allowed []string) string {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return fallbackMessage(fallback)
	}
	lowered := strings.ToLower(trimmed)
	for _, allow := range allowed {
		if allow == "" {
			continue
		}
		if strings.Contains(lowered, strings.ToLower(allow)) {
			return trimmed
		}
	}
	return fallbackMessage(fallback)
}

func messageForCode(code codes.Code) string {
	if message, ok := grpcCodeMessages[code]; ok {
		return message
	}
	return grpcCodeMessages[codes.Internal]
}

func fallbackMessage(fallback string) string {
	if fallback == "" {
		return defaultPublicMessage
	}
	return fallback
}
