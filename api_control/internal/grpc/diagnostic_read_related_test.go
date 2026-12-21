package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTenantRelatedReadNeedsATenantTarget(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAsOperator("operator", watchedTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	_, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-related", TargetId: "owner@example.com"})
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "target must be a tenant UUID" {
		t.Fatalf("err = %v, want a tenant UUID required", err)
	}
}
