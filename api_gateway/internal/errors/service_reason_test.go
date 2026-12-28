package errors

import (
	"fmt"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Every resolver answers through the presenter, so a refusal carries the
// owning service's reason whichever resolver returned it.
func TestPresenterGivesTheServicesReason(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		want, code string
	}{
		"bare":                 {status.Error(codes.InvalidArgument, "title is too long"), "title is too long", "VALIDATION_ERROR"},
		"wrapped":              {fmt.Errorf("failed to create stream: %w", status.Error(codes.AlreadyExists, "a stream with this name exists")), "failed to create stream: a stream with this name exists", "CONFLICT"},
		"state":                {status.Error(codes.FailedPrecondition, "finish the open upload first"), "finish the open upload first", "FAILED_PRECONDITION"},
		"missing":              {status.Error(codes.NotFound, "webhook endpoint not found"), "webhook endpoint not found", "NOT_FOUND"},
		"conflict":             {status.Error(codes.Aborted, "the plan changed; reload it"), "the plan changed; reload it", "CONFLICT"},
		"permission":           {status.Error(codes.PermissionDenied, "tenant 7 has no role on cluster x"), "permission denied", "FORBIDDEN"},
		"platform fault":       {fmt.Errorf("failed to list: %w", status.Error(codes.Internal, "pq: no such column")), "internal error", "INTERNAL_ERROR"},
		"unknown fault":        {fmt.Errorf("failed to list: %w", status.Error(codes.Unknown, "panic")), "internal error", "INTERNAL_ERROR"},
		"without a reason":     {status.Error(codes.InvalidArgument, " "), "invalid request", "VALIDATION_ERROR"},
		"response over a size": {status.Error(codes.ResourceExhausted, "grpc: received message larger than max (9 vs. 4)"), "internal error", "INTERNAL_ERROR"},
	} {
		presented := ErrorPresenter(logging.NewLogger())(t.Context(), tc.err)
		if presented.Message != tc.want || presented.Extensions["code"] != tc.code {
			t.Errorf("%s = %q %v, want %q %s", name, presented.Message, presented.Extensions["code"], tc.want, tc.code)
		}
	}
}

func TestPresenterHidesPlatformDetailInARefusal(t *testing.T) {
	for _, detail := range []string{
		"tenant 7 not found in Quartermaster: rpc error: code = Unavailable desc = down",
		"clip source route unavailable: rpc error: code = NotFound desc = no route",
		"cannot validate source: dial tcp 10.0.0.7:9003: connect: connection refused",
		"cannot validate source: lookup cell-eu.internal: no such host",
		"cannot reach node at 203.0.113.9",
		"cannot reach node at [2001:db8::7]:18019",
		"no such stream: sql: no rows in result set",
		"stream limit: pq: deadlock detected",
		"commodore client not configured",
		"no foghorn instance discovered for cluster eu",
		"timed out: context deadline exceeded",
		"certificate refused: x509: unknown authority",
	} {
		for _, err := range []error{
			status.Error(codes.FailedPrecondition, detail),
			fmt.Errorf("failed to create clip: %w", status.Error(codes.FailedPrecondition, detail)),
		} {
			presented := ErrorPresenter(logging.NewLogger())(t.Context(), err)
			if presented.Message != "request not allowed in the current state" || presented.Extensions["code"] != "FAILED_PRECONDITION" {
				t.Errorf("%q answered %q %v", detail, presented.Message, presented.Extensions["code"])
			}
		}
		if got := PublicMessage(status.Error(codes.FailedPrecondition, detail)); got != "request not allowed in the current state" {
			t.Errorf("PublicMessage(%q) = %q", detail, got)
		}
	}
}
