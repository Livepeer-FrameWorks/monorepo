package grpcutil

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSanitizeErrorPreservesClientActionableMessages(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
		msg  string
	}{
		{name: "invalid argument", code: codes.InvalidArgument, msg: "start_ms must be before stop_ms"},
		{name: "not found", code: codes.NotFound, msg: "stream not found"},
		{name: "already exists", code: codes.AlreadyExists, msg: "stream already exists with ingest_mode=pull"},
		{name: "failed precondition", code: codes.FailedPrecondition, msg: "clip source dispatch: no finalized chapter covers requested range"},
		{name: "resource exhausted", code: codes.ResourceExhausted, msg: "storage quota exceeded"},
		{name: "aborted", code: codes.Aborted, msg: "optimistic update conflict"},
		{name: "out of range", code: codes.OutOfRange, msg: "clip start is outside DVR window"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := SanitizeError(status.Error(tc.code, tc.msg))
			st, ok := status.FromError(err)
			if !ok {
				t.Fatalf("SanitizeError returned non-status error: %v", err)
			}
			if st.Code() != tc.code {
				t.Fatalf("SanitizeError code = %v, want %v", st.Code(), tc.code)
			}
			if st.Message() != tc.msg {
				t.Fatalf("SanitizeError message = %q, want %q", st.Message(), tc.msg)
			}
		})
	}
}

func TestSanitizeErrorPreservesNormalizedStatusMessage(t *testing.T) {
	inner := status.Error(codes.FailedPrecondition, "clip source dispatch: no source covers requested range")
	err := SanitizeError(fmt.Errorf("foghorn create clip: %w", inner))

	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("SanitizeError returned non-status error: %v", err)
	}
	if st.Code() != codes.FailedPrecondition {
		t.Fatalf("SanitizeError code = %v, want %v", st.Code(), codes.FailedPrecondition)
	}
	want := "clip source dispatch: no source covers requested range"
	if st.Message() != want {
		t.Fatalf("SanitizeError message = %q, want %q", st.Message(), want)
	}
}

func TestSanitizeErrorScrubsSensitiveMessages(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code codes.Code
		want string
	}{
		{name: "plain error", err: errors.New("dial tcp yuga-eu-1.internal:5433: password leaked"), code: codes.Internal, want: "internal error"},
		{name: "internal", err: status.Error(codes.Internal, "pq: relation private.table does not exist"), code: codes.Internal, want: "internal error"},
		{name: "unknown", err: status.Error(codes.Unknown, "panic: secret stack frame"), code: codes.Unknown, want: "internal error"},
		{name: "unauthenticated", err: status.Error(codes.Unauthenticated, "jwt kid abc not accepted"), code: codes.Unauthenticated, want: "authentication required"},
		{name: "permission denied", err: status.Error(codes.PermissionDenied, "tenant ae0e... cannot access stream"), code: codes.PermissionDenied, want: "permission denied"},
		{name: "unavailable", err: status.Error(codes.Unavailable, "dial tcp yuga-eu-1.internal:5433: server misbehaving"), code: codes.Unavailable, want: "service temporarily unavailable"},
		{name: "deadline", err: status.Error(codes.DeadlineExceeded, "query SELECT * timed out"), code: codes.DeadlineExceeded, want: "request timed out"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := SanitizeError(tc.err)
			st, ok := status.FromError(err)
			if !ok {
				t.Fatalf("SanitizeError returned non-status error: %v", err)
			}
			if st.Code() != tc.code {
				t.Fatalf("SanitizeError code = %v, want %v", st.Code(), tc.code)
			}
			if st.Message() != tc.want {
				t.Fatalf("SanitizeError message = %q, want %q", st.Message(), tc.want)
			}
		})
	}
}

func TestSanitizeErrorPreservesOnlyTypedBotCheckReason(t *testing.T) {
	sanitized := SanitizeError(BotCheckFailedError())
	st, ok := status.FromError(sanitized)
	if !ok || st.Code() != codes.PermissionDenied || st.Message() != "permission denied" || !IsBotCheckFailed(sanitized) {
		t.Fatalf("sanitized bot check = %v", sanitized)
	}
	if IsBotCheckFailed(SanitizeError(status.Error(codes.PermissionDenied, "bot verification failed"))) {
		t.Fatal("plain permission denial was classified as a bot check")
	}
	other, err := status.New(codes.PermissionDenied, "sensitive").WithDetails(&errdetails.ErrorInfo{Domain: "other.frameworks.network", Reason: "BOT_CHECK_FAILED"})
	if err != nil {
		t.Fatal(err)
	}
	if IsBotCheckFailed(SanitizeError(other.Err())) {
		t.Fatal("foreign error detail was classified as a bot check")
	}
}

func TestSanitizeErrorPreservesOnlyTypedEmailNotVerifiedReason(t *testing.T) {
	sanitized := SanitizeError(EmailNotVerifiedError())
	st, ok := status.FromError(sanitized)
	if !ok || st.Code() != codes.Unauthenticated || st.Message() != "authentication required" || !IsEmailNotVerified(sanitized) {
		t.Fatalf("sanitized email verification error = %v", sanitized)
	}
	if IsEmailNotVerified(SanitizeError(status.Error(codes.Unauthenticated, "email not verified"))) {
		t.Fatal("plain unauthenticated error was classified as email not verified")
	}
	other, err := status.New(codes.Unauthenticated, "sensitive").WithDetails(&errdetails.ErrorInfo{Domain: "other.frameworks.network", Reason: "EMAIL_NOT_VERIFIED"})
	if err != nil {
		t.Fatal(err)
	}
	if IsEmailNotVerified(SanitizeError(other.Err())) {
		t.Fatal("foreign error detail was classified as email not verified")
	}
}

func TestSanitizeErrorKeepsAccountSuspended(t *testing.T) {
	err := SanitizeError(fmt.Errorf("downstream: %w", AccountSuspendedError()))
	if !IsAccountSuspended(err) {
		t.Fatalf("sanitized suspension = %v, want its typed reason kept", err)
	}
	if got := status.Convert(err).Message(); got != AccountSuspendedMessage {
		t.Fatalf("message = %q, want %q", got, AccountSuspendedMessage)
	}
	if IsAccountSuspended(SanitizeError(status.Error(codes.PermissionDenied, AccountSuspendedMessage))) {
		t.Fatal("an untyped refusal became a suspension")
	}
}

func TestSanitizeErrorKeepsAccountDeactivated(t *testing.T) {
	err := SanitizeError(fmt.Errorf("login: %w", AccountDeactivatedError()))
	if !IsAccountDeactivated(err) || status.Convert(err).Message() != AccountDeactivatedMessage {
		t.Fatalf("sanitized deactivation = %v, want its typed reason and message kept", err)
	}
	if IsAccountDeactivated(status.Error(codes.Unauthenticated, AccountDeactivatedMessage)) {
		t.Fatal("an untyped refusal became a deactivation")
	}
}
