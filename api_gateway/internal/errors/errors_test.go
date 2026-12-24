package errors

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestErrorPresenterMapsLocalAuthorizationErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{auth.ErrUnauthenticated, "UNAUTHORIZED"},
		{middleware.ErrForbidden, "FORBIDDEN"},
	} {
		presented := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("tenant events: %w", tc.err))
		if presented.Extensions["code"] != tc.code {
			t.Errorf("%v: got code %v, want %s", tc.err, presented.Extensions["code"], tc.code)
		}
	}
}

// ErrorClasses counts the errors the presenter gave a public class code, from
// a resolver's gRPC status or the gateway's own refusal, and nothing else.
func TestErrorClassesCountsPresentedErrorsByPublicCode(t *testing.T) {
	present := ErrorPresenter(logging.NewLogger())
	var list gqlerror.List
	for _, err := range []error{
		status.Error(codes.NotFound, "stream not found"),
		fmt.Errorf("clip: %w", middleware.ErrNotFound),
		status.Error(codes.PermissionDenied, "not yours"),
		middleware.ErrForbidden,
		status.Error(codes.InvalidArgument, "bad id"),
		status.Error(codes.OutOfRange, "page too large"),
		auth.ErrUnauthenticated,
		status.Error(codes.Internal, "boom"),
		errors.New("plain"),
	} {
		list = append(list, present(context.Background(), err))
	}
	got := ErrorClasses(list)
	want := middleware.APIErrorClasses{NotFound: 2, Forbidden: 2, InvalidArgument: 2, Unauthenticated: 1}
	if got != want {
		t.Fatalf("classes = %+v, want %+v", got, want)
	}
}

func TestErrorPresenterNamesTheRefundThatBlocksAnOperatorCredit(t *testing.T) {
	const refund = "2f2a1b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b"
	present := func(reason, refundID string) map[string]any {
		t.Helper()
		st, err := status.New(codes.FailedPrecondition, "a refund blocks this").WithDetails(&errdetails.ErrorInfo{
			Reason: reason, Domain: "billing.frameworks.network",
			Metadata: map[string]string{"public_message": "a refund blocks this", "refund_id": refundID, "private": "value"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("credit: %w", st.Err())).Extensions
	}
	got := present("BALANCE_REFUND_REVIEW_REQUIRED", refund)
	if got["code"] != "BALANCE_REFUND_REVIEW_REQUIRED" || got["refund_id"] != refund || got["private"] != nil {
		t.Fatalf("refund refusal extensions = %v; want its code and refund ID only", got)
	}
	if got = present("BALANCE_REFUND_REVIEW_REQUIRED", "not a refund"); got["refund_id"] != nil {
		t.Fatalf("malformed refund ID was presented: %v", got)
	}
	if got = present("ACCOUNT_CLOSED", refund); got["refund_id"] != nil {
		t.Fatalf("another refusal presented a refund ID: %v", got)
	}
}

func TestErrorPresenterPreservesStructuredBillingBlocker(t *testing.T) {
	st := status.New(codes.FailedPrecondition, "add a billing email and postal address before paying")
	st, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: "BILLING_PROFILE_REQUIRED",
		Domain: "billing.frameworks.network",
		Metadata: map[string]string{
			"required_fields": "email, street,city,postal_code,country",
			"public_message":  "add a billing email and postal address before paying",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	presented := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("create top-up: %w", st.Err()))
	if presented.Message != "add a billing email and postal address before paying" {
		t.Fatalf("message = %q", presented.Message)
	}
	if presented.Extensions["code"] != "BILLING_PROFILE_REQUIRED" {
		t.Fatalf("code = %#v", presented.Extensions["code"])
	}
	fields, ok := presented.Extensions["required_fields"].([]string)
	if !ok || len(fields) != 5 || fields[0] != "email" || fields[4] != "country" {
		t.Fatalf("required_fields = %#v", presented.Extensions["required_fields"])
	}
}

func TestErrorPresenterPresentsTypedBillingRefusals(t *testing.T) {
	message := "This account is closed. Billing changes are no longer possible."
	st, err := status.New(codes.FailedPrecondition, message).WithDetails(&errdetails.ErrorInfo{
		Reason: "ACCOUNT_CLOSED", Domain: "billing.frameworks.network", Metadata: map[string]string{"public_message": message},
	})
	if err != nil {
		t.Fatal(err)
	}
	presented := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("create checkout: %w", st.Err()))
	if presented.Message != message || presented.Extensions["code"] != "ACCOUNT_CLOSED" {
		t.Fatalf("presented = %q %v, want the tenant message with code ACCOUNT_CLOSED", presented.Message, presented.Extensions)
	}
}

func TestErrorPresenterMapsGRPCStatusToExtensionCode(t *testing.T) {
	cases := []struct {
		code    codes.Code
		want    string
		message string
	}{
		{codes.Unauthenticated, "UNAUTHORIZED", "authentication required"},
		{codes.PermissionDenied, "FORBIDDEN", "permission denied"},
		{codes.NotFound, "NOT_FOUND", "resource not found"},
		{codes.InvalidArgument, "VALIDATION_ERROR", "invalid request"},
		{codes.AlreadyExists, "CONFLICT", "resource already exists"},
		{codes.FailedPrecondition, "FAILED_PRECONDITION", "request not allowed in the current state"},
		{codes.ResourceExhausted, "RATE_LIMITED", "rate limit exceeded"},
		{codes.Unavailable, "UNAVAILABLE", "service temporarily unavailable"},
		{codes.DeadlineExceeded, "UNAVAILABLE", "request timed out"},
		{codes.Internal, "INTERNAL_ERROR", "internal error"},
		{codes.Unknown, "INTERNAL_ERROR", "internal error"},
	}
	presenter := ErrorPresenter(logging.NewLogger())
	for _, tc := range cases {
		t.Run(tc.code.String(), func(t *testing.T) {
			err := fmt.Errorf("resolver: %w", status.Error(tc.code, "backend detail that must not leak"))
			presented := presenter(context.Background(), err)
			if presented.Extensions["code"] != tc.want {
				t.Fatalf("extensions.code = %#v, want %q", presented.Extensions["code"], tc.want)
			}
			if presented.Message != tc.message {
				t.Fatalf("message = %q, want %q", presented.Message, tc.message)
			}
			if presented.Message == "backend detail that must not leak" {
				t.Fatal("presenter leaked the backend status message")
			}
		})
	}
}

func TestErrorPresenterLeavesPlainErrorsWithoutCode(t *testing.T) {
	presented := ErrorPresenter(logging.NewLogger())(context.Background(), errors.New("stream name is required"))
	if _, ok := presented.Extensions["code"]; ok {
		t.Fatalf("plain resolver error gained a code: %#v", presented.Extensions)
	}
}

func TestErrorPresenterKeepsExplicitCode(t *testing.T) {
	st := status.New(codes.FailedPrecondition, "billing")
	st, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: "BILLING_PROFILE_REQUIRED",
		Domain: "billing.frameworks.network",
	})
	if err != nil {
		t.Fatal(err)
	}
	presented := ErrorPresenter(logging.NewLogger())(context.Background(), st.Err())
	if presented.Extensions["code"] != "BILLING_PROFILE_REQUIRED" {
		t.Fatalf("code = %#v, want BILLING_PROFILE_REQUIRED", presented.Extensions["code"])
	}
}

func TestSanitizeMessage(t *testing.T) {
	cases := []struct {
		name     string
		message  string
		fallback string
		allowed  []string
		want     string
	}{
		{
			name:     "empty message uses fallback",
			message:  "",
			fallback: "safe fallback",
			allowed:  []string{"safe"},
			want:     "safe fallback",
		},
		{
			name:     "whitespace message uses fallback",
			message:  "   ",
			fallback: "safe fallback",
			allowed:  []string{"safe"},
			want:     "safe fallback",
		},
		{
			name:     "allowed substring preserves trimmed",
			message:  "  Permission denied  ",
			fallback: "safe fallback",
			allowed:  []string{"denied"},
			want:     "Permission denied",
		},
		{
			name:     "allowed case-insensitive match",
			message:  "Invalid Request",
			fallback: "safe fallback",
			allowed:  []string{"request"},
			want:     "Invalid Request",
		},
		{
			name:     "allowed entries ignore empty strings",
			message:  "Missing data",
			fallback: "safe fallback",
			allowed:  []string{"", "missing"},
			want:     "Missing data",
		},
		{
			name:     "no allowed match uses fallback",
			message:  "Sensitive detail",
			fallback: "safe fallback",
			allowed:  []string{"safe"},
			want:     "safe fallback",
		},
		{
			name:     "fallback uses default when empty",
			message:  "",
			fallback: "",
			allowed:  []string{"safe"},
			want:     defaultPublicMessage,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeMessage(tc.message, tc.fallback, tc.allowed)
			if got != tc.want {
				t.Fatalf("SanitizeMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeGRPCError(t *testing.T) {
	allowed := []string{"safe", "denied"}
	cases := []struct {
		name     string
		err      error
		fallback string
		allowed  []string
		want     string
	}{
		{
			name:     "nil error uses fallback",
			err:      nil,
			fallback: "safe fallback",
			allowed:  allowed,
			want:     "safe fallback",
		},
		{
			name:     "status error allowed message",
			err:      status.Error(codes.InvalidArgument, "safe detail"),
			fallback: "safe fallback",
			allowed:  allowed,
			want:     "safe detail",
		},
		{
			name:     "status error disallowed message",
			err:      status.Error(codes.InvalidArgument, "private detail"),
			fallback: "safe fallback",
			allowed:  allowed,
			want:     "safe fallback",
		},
		{
			name:     "non-status error uses fallback",
			err:      errors.New("boom"),
			fallback: "safe fallback",
			allowed:  allowed,
			want:     "safe fallback",
		},
		{
			name:     "empty fallback uses default",
			err:      nil,
			fallback: "",
			allowed:  allowed,
			want:     defaultPublicMessage,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeGRPCError(tc.err, tc.fallback, tc.allowed)
			if got != tc.want {
				t.Fatalf("SanitizeGRPCError() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeErrorMessage(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		fallback string
		want     string
	}{
		{
			name:     "nil error returns fallback",
			err:      nil,
			fallback: "safe fallback",
			want:     "safe fallback",
		},
		{
			name:     "status error maps to grpc message",
			err:      status.Error(codes.NotFound, "internal detail"),
			fallback: "safe fallback",
			want:     grpcCodeMessages[codes.NotFound],
		},
		{
			name:     "rpc error prefix returns fallback",
			err:      errors.New("rpc error: code = Unknown desc = unsafe"),
			fallback: "safe fallback",
			want:     "safe fallback",
		},
		{
			name:     "rpc error prefix uses default when fallback empty",
			err:      errors.New("rpc error: code = Unknown desc = unsafe"),
			fallback: "",
			want:     defaultPublicMessage,
		},
		{
			name:     "non-rpc error returns raw message",
			err:      errors.New("something happened"),
			fallback: "safe fallback",
			want:     "something happened",
		},
		{
			name:     "case-sensitive prefix does not match",
			err:      errors.New("RPC error: code = Unknown"),
			fallback: "safe fallback",
			want:     "RPC error: code = Unknown",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeErrorMessage(tc.err, tc.fallback)
			if got != tc.want {
				t.Fatalf("SanitizeErrorMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMessageForCode(t *testing.T) {
	for code, message := range grpcCodeMessages {
		code := code
		message := message
		t.Run(fmt.Sprintf("code_%s", code.String()), func(t *testing.T) {
			got := messageForCode(code)
			if got != message {
				t.Fatalf("messageForCode(%v) = %q, want %q", code, got, message)
			}
		})
	}

	t.Run("unknown code uses internal", func(t *testing.T) {
		got := messageForCode(codes.DataLoss)
		want := grpcCodeMessages[codes.Internal]
		if got != want {
			t.Fatalf("messageForCode() = %q, want %q", got, want)
		}
	})
}

func TestFallbackMessage(t *testing.T) {
	cases := []struct {
		name     string
		fallback string
		want     string
	}{
		{
			name:     "empty fallback uses default",
			fallback: "",
			want:     defaultPublicMessage,
		},
		{
			name:     "non-empty fallback returns fallback",
			fallback: "safe fallback",
			want:     "safe fallback",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := fallbackMessage(tc.fallback)
			if got != tc.want {
				t.Fatalf("fallbackMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestErrorPresenterMapsPlaybackStreamStateAfterPropagation(t *testing.T) {
	// Foghorn and Commodore both sanitize outbound errors and Commodore
	// propagates Foghorn's status; the typed state must survive every hop.
	across := func(err error) error {
		foghorn := grpcutil.SanitizeError(err)
		commodore := grpcutil.SanitizeError(grpcutil.PropagateError(context.Background(), foghorn, nil))
		return fmt.Errorf("failed to resolve viewer endpoints: %w", commodore)
	}

	starting := ErrorPresenter(logging.NewLogger())(context.Background(), across(grpcutil.StreamStartingError(time.Second)))
	if starting.Extensions["code"] != "STREAM_STARTING" || starting.Extensions["retry_after_ms"] != int64(1000) || starting.Message != "stream is starting" {
		t.Fatalf("starting presented as %q %#v", starting.Message, starting.Extensions)
	}

	offline := ErrorPresenter(logging.NewLogger())(context.Background(), across(grpcutil.StreamOfflineError()))
	if offline.Extensions["code"] != "STREAM_OFFLINE" || offline.Extensions["retry_after_ms"] != nil || offline.Message != "stream is offline" {
		t.Fatalf("offline presented as %q %#v", offline.Message, offline.Extensions)
	}

	generic := ErrorPresenter(logging.NewLogger())(context.Background(), across(status.Error(codes.Unavailable, "viewer placement unavailable: capacity")))
	if generic.Extensions["code"] != "UNAVAILABLE" {
		t.Fatalf("capacity refusal presented as %#v", generic.Extensions)
	}
}

// Client-caused errors are logged at info so error-level Bridge logs stay a
// signal of platform faults.
func TestClientFault(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"validation", &gqlerror.Error{Message: "Cannot query field", Extensions: map[string]any{"code": errcode.ValidationFailed}}, true},
		{"parse", &gqlerror.Error{Message: "Unexpected <EOF>", Extensions: map[string]any{"code": errcode.ParseFailed}}, true},
		{"unauthenticated", fmt.Errorf("resolve: %w", auth.ErrUnauthenticated), true},
		{"forbidden", middleware.ErrForbidden, true},
		{"resolver refusal", fmt.Errorf("platform: %w", middleware.Forbidden("platform operator access required")), true},
		{"resolver input", middleware.InvalidInput("dvr id is required"), true},
		{"not found", status.Error(codes.NotFound, "stream"), true},
		{"precondition", fmt.Errorf("commodore: %w", status.Error(codes.FailedPrecondition, "create a key first")), true},
		{"unavailable", status.Error(codes.Unavailable, "periscope down"), false},
		{"internal", status.Error(codes.Internal, "boom"), false},
		{"untyped", errors.New("nil pointer"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clientFault(tc.err); got != tc.want {
				t.Fatalf("clientFault = %v, want %v", got, tc.want)
			}
		})
	}
}

// A refused ingest resolution keeps its gRPC-derived code and adds the
// denial reason, so Go Live can tell a spent balance from other refusals.
func TestErrorPresenterAddsIngestDenialReason(t *testing.T) {
	st, err := status.New(codes.FailedPrecondition, "payment required").WithDetails(&errdetails.ErrorInfo{
		Reason: "PAYMENT_REQUIRED", Domain: "ingest.frameworks.network",
	})
	if err != nil {
		t.Fatal(err)
	}
	presented := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("failed to resolve ingest endpoints: %w", st.Err()))
	if presented.Extensions["code"] != "FAILED_PRECONDITION" || presented.Extensions["reason"] != "PAYMENT_REQUIRED" {
		t.Fatalf("extensions = %#v", presented.Extensions)
	}
	plain := ErrorPresenter(logging.NewLogger())(context.Background(), status.Error(codes.FailedPrecondition, "other"))
	if _, has := plain.Extensions["reason"]; has {
		t.Fatalf("a status without an ingest denial got a reason: %#v", plain.Extensions)
	}
}

func TestErrorPresenterPreservesStorageLimit(t *testing.T) {
	st, err := status.New(codes.ResourceExhausted, "private backend detail").WithDetails(&errdetails.ErrorInfo{
		Domain: "storage.frameworks.network", Reason: "STORAGE_LIMIT_REACHED", Metadata: map[string]string{
			"used_bytes": "11811160064", "limit_bytes": "10737418240", "additional_bytes": "0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("start DVR: %w", st.Err()))
	if got.Message != "storage limit reached" || got.Extensions["code"] != "STORAGE_LIMIT_REACHED" {
		t.Fatalf("storage refusal=%q %v; want actionable storage limit error", got.Message, got.Extensions)
	}
	if got.Extensions["used_bytes"] != int64(11811160064) || got.Extensions["limit_bytes"] != int64(10737418240) {
		t.Fatalf("storage bounds=%v", got.Extensions)
	}
}

// A resolver error is logged with the GraphQL operation and tenant that
// produced it, and a chapter miss that crossed Commodore keeps NotFound: it
// is presented as NOT_FOUND and logged as a rejection, not a failure.
func TestErrorPresenterLogsOperationAndTenantAndRejectsAMissingChapter(t *testing.T) {
	logger, logs := logtest.NewNullLogger()
	ctx := context.WithValue(context.Background(), ctxkeys.KeyTenantID, "tenant-a")
	ctx = graphql.WithOperationContext(ctx, &graphql.OperationContext{OperationName: "GetDVRChapter"})
	err := fmt.Errorf("retrieve chapter: %w", status.Error(codes.NotFound, "chapter not found"))
	presented := ErrorPresenter(logger)(ctx, err)
	if presented.Extensions["code"] != "NOT_FOUND" {
		t.Fatalf("missing chapter presented as %v, want NOT_FOUND", presented.Extensions["code"])
	}
	entry := logs.LastEntry()
	if entry == nil || entry.Message != "GraphQL request rejected" || entry.Level != logrus.InfoLevel {
		t.Fatalf("missing chapter logged as %#v, want info rejection", entry)
	}
	if entry.Data["operation"] != "GetDVRChapter" || entry.Data["tenant_id"] != "tenant-a" {
		t.Fatalf("rejection fields = %v, want operation and tenant", entry.Data)
	}
}

// A request whose client went away is not a platform failure.
func TestClientFaultCountsCancelledRequests(t *testing.T) {
	for name, err := range map[string]error{
		"context":    fmt.Errorf("failed to get tenant: %w", context.Canceled),
		"downstream": fmt.Errorf("tenant: %w", status.Error(codes.Canceled, "context canceled")),
	} {
		if !clientFault(err) {
			t.Errorf("%s cancellation counted as a platform fault", name)
		}
	}
}

// A scope refusal names the scope that would have admitted the token, and
// other refusals carry no required_scope.
func TestErrorPresenterNamesRequiredScope(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"streams:read"})
	refusal := middleware.RequirePermission(ctx, "analytics:read")
	if refusal == nil {
		t.Fatal("token without analytics:read was admitted")
	}
	presented := ErrorPresenter(logging.NewLogger())(ctx, fmt.Errorf("stream metrics: %w", refusal))
	if presented.Extensions["code"] != "FORBIDDEN" || presented.Extensions["required_scope"] != "analytics:read" {
		t.Fatalf("extensions = %v, want FORBIDDEN with required_scope analytics:read", presented.Extensions)
	}
	if presented.Message != "stream metrics: insufficient permissions: requires analytics:read scope" {
		t.Fatalf("message = %q", presented.Message)
	}
	other := ErrorPresenter(logging.NewLogger())(ctx, middleware.Forbidden("platform operator access required"))
	if _, ok := other.Extensions["required_scope"]; ok {
		t.Fatalf("non-scope refusal carries required_scope: %v", other.Extensions)
	}
}

// A response over gRPC's message size limit is the platform's fault: it is
// logged as a failure and presented as an internal error, not as a caller's
// rate limit. A real quota refusal stays a client fault.
func TestErrorPresenterTreatsOversizedResponsesAsPlatformFaults(t *testing.T) {
	logger, logs := logtest.NewNullLogger()
	oversized := fmt.Errorf("stream events: %w", status.Error(codes.ResourceExhausted, "grpc: received message larger than max (7900000 vs. 4194304)"))
	presented := ErrorPresenter(logger)(context.Background(), oversized)
	if presented.Extensions["code"] != "INTERNAL_ERROR" || presented.Message != "internal error" {
		t.Fatalf("oversized response presented as %q %v, want internal error", presented.Message, presented.Extensions)
	}
	if entry := logs.LastEntry(); entry == nil || entry.Level != logrus.ErrorLevel {
		t.Fatalf("oversized response logged as %#v, want an error", entry)
	}
	if !clientFault(status.Error(codes.ResourceExhausted, "quota exceeded")) {
		t.Fatal("quota refusal counted as a platform fault")
	}
}

// An action refused until the account is verified reaches GraphQL and MCP
// clients as ACCOUNT_VERIFICATION_REQUIRED with the page to verify on.
func TestErrorPresenterPresentsAccountVerificationRequired(t *testing.T) {
	refusal := grpcutil.AccountVerificationRequiredError(grpcutil.VerifiedRestream, "https://app.example.com/account/verify")
	got := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("create push target: %w", refusal))
	if got.Message != "Verify your account (add a card with no charge, or top up) to restream to other platforms." || got.Extensions["code"] != "ACCOUNT_VERIFICATION_REQUIRED" {
		t.Fatalf("verification refusal = %q %v", got.Message, got.Extensions)
	}
	if got.Extensions["verify_url"] != "https://app.example.com/account/verify" {
		t.Fatalf("verify_url = %v", got.Extensions["verify_url"])
	}
	message, extensions, ok := PublicGRPCError(refusal)
	if !ok || message != got.Message || extensions["code"] != "ACCOUNT_VERIFICATION_REQUIRED" {
		t.Fatalf("PublicGRPCError = %q %v %v", message, extensions, ok)
	}
}

// A public viewer of an unverified account's stream is told it is not public
// yet, with the media-plane reason, and never the owner's verification text.
func TestErrorPresenterPresentsStreamNotPublic(t *testing.T) {
	got := ErrorPresenter(logging.NewLogger())(context.Background(), fmt.Errorf("resolve: %w", grpcutil.StreamNotPublicError()))
	if got.Message != "This stream isn't public yet" || got.Extensions["code"] != "STREAM_NOT_PUBLIC" || got.Extensions["reason"] != "tenant_unverified" {
		t.Fatalf("not-public refusal = %q %v", got.Message, got.Extensions)
	}
}

func TestPublicGRPCErrorNamesAccountSuspension(t *testing.T) {
	message, extensions, ok := PublicGRPCError(fmt.Errorf("purser: %w", grpcutil.AccountSuspendedError()))
	if !ok || message != refusal.Suspended().Message || extensions["code"] != "ACCOUNT_SUSPENDED" {
		t.Fatalf("public error = %q %v %v, want ACCOUNT_SUSPENDED", message, extensions, ok)
	}
}

func TestPublicGRPCErrorNamesRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		message string
		code    string
	}{
		"deactivated user": {grpcutil.AccountDeactivatedError(), refusal.Deactivated().Message, "ACCOUNT_INACTIVE"},
		"refused sign-up":  {grpcutil.SignupRefusedError(), refusal.Signup().Message, "SIGNUP_REFUSED"},
		"refused network":  {grpcutil.NetworkRefusedError(), refusal.Network().Message, "SIGNUP_REFUSED"},
		"paused sign-ups":  {grpcutil.SignupsPausedError(), grpcutil.SignupsPausedMessage, "SIGNUPS_PAUSED"},
	} {
		message, extensions, ok := PublicGRPCError(grpcutil.SanitizeError(fmt.Errorf("commodore: %w", tc.err)))
		if !ok || message != tc.message || extensions["code"] != tc.code {
			t.Errorf("%s = %q %v %v, want %q %s", name, message, extensions, ok, tc.message, tc.code)
		}
	}
}
