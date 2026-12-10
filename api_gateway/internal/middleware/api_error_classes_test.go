package middleware

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// An MCP tool call's error is classed by its gRPC status or the gateway's own
// refusal; anything else is no class.
func TestGRPCErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want APIErrorClasses
	}{
		{nil, APIErrorClasses{}},
		{status.Error(codes.NotFound, "x"), APIErrorClasses{NotFound: 1}},
		{fmt.Errorf("stream: %w", ErrNotFound), APIErrorClasses{NotFound: 1}},
		{status.Error(codes.PermissionDenied, "x"), APIErrorClasses{Forbidden: 1}},
		{ErrForbidden, APIErrorClasses{Forbidden: 1}},
		{status.Error(codes.OutOfRange, "x"), APIErrorClasses{InvalidArgument: 1}},
		{ErrInvalidInput, APIErrorClasses{InvalidArgument: 1}},
		{auth.ErrUnauthenticated, APIErrorClasses{Unauthenticated: 1}},
		{status.Error(codes.Unavailable, "x"), APIErrorClasses{}},
		{errors.New("plain"), APIErrorClasses{}},
	} {
		if got := GRPCErrorClasses(tc.err); got != tc.want {
			t.Errorf("GRPCErrorClasses(%v) = %+v, want %+v", tc.err, got, tc.want)
		}
	}
}
