package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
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

func TestErasurePreviewIsAuditedForATenantTarget(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAsOperator("operator", watchedTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	_, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-erasure-preview", TargetId: "owner@example.com"})
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "target must be a tenant UUID" {
		t.Fatalf("err = %v, want a tenant UUID required", err)
	}
	const target = "10000000-0000-4000-8000-0000000000ee"
	mock.ExpectExec("INSERT INTO commodore.operator_account_audit").
		WithArgs(watchedTenantID, "operator", target, "diagnose.tenant-erasure-preview", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err = s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-erasure-preview", TargetId: target}); err != nil {
		t.Fatal(err)
	}
}
