package grpc

import (
	"context"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The resolution's audit reason is stored under a CHECK of 1 to 1024 characters, so a longer reason is refused before
// any provider lookup. Characters are counted, not bytes, as PostgreSQL's length() counts them.
func TestAdminResolveAutomaticTopupRefusesAnOverlongReason(t *testing.T) {
	server := &PurserServer{}
	ctx := context.WithValue(context.Background(), ctxkeys.KeyPlatformOperator, true)
	resolve := func(reason string) codes.Code {
		t.Helper()
		_, err := server.AdminResolveAutomaticTopup(ctx, &purserpb.AdminResolveAutomaticTopupRequest{TenantId: "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e", Reason: reason})
		return status.Code(err)
	}
	if code := resolve(strings.Repeat("é", 1025)); code != codes.InvalidArgument {
		t.Fatalf("a 1025-character reason = %s, want InvalidArgument", code)
	}
	// 1024 two-byte characters with surrounding whitespace pass validation and reach the (absent) billing service.
	if code := resolve("  " + strings.Repeat("é", 1024) + "\n"); code != codes.Unavailable {
		t.Fatalf("a 1024-character reason = %s, want it accepted (Unavailable without billing)", code)
	}
	if code := resolve(" \t"); code != codes.InvalidArgument {
		t.Fatalf("a blank reason = %s, want InvalidArgument", code)
	}
}
