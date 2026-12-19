package grpc

import (
	"context"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"strings"
	"testing"
)

func TestDiagnosticAccessHistory(t *testing.T) {
	tenant, actor, target := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ctx := context.WithValue(ctxAsOperator(actor, tenant, "owner"), ctxkeys.KeyAuthType, "jwt")
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, target, "diagnose.billing", `CLI diagnostic access requested; service="purser"`).WillReturnResult(sqlmock.NewResult(0, 1))
	s := &CommodoreServer{db: db}
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "billing", TargetId: target, Service: "purser"}); err != nil {
		t.Fatal(err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, "rebuild", "diagnose.media-index", `CLI diagnostic access requested; service=""`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "media-index", TargetId: "rebuild"}); err != nil {
		t.Fatal(err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, "dvr-hash-1", "diagnose.dvr-refinalize", `CLI diagnostic access requested; service="foghorn-eu"`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "dvr-refinalize", TargetId: "dvr-hash-1", Service: "foghorn-eu"}); err != nil {
		t.Fatalf("dvr-refinalize record: %v", err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, "dvr-hash-1/chapter-1", "diagnose.dvr-chapter-reset", `CLI diagnostic access requested; service="foghorn-eu"`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "dvr-chapter-reset", TargetId: "dvr-hash-1/chapter-1", Service: "foghorn-eu"}); err != nil {
		t.Fatalf("dvr-chapter-reset record: %v", err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, "all-cells", "diagnose.inventory", `CLI diagnostic access requested; service=""`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "inventory", TargetId: "all-cells"}); err != nil {
		t.Fatalf("inventory read: %v", err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, "pbabc", "diagnose.playback", `CLI diagnostic access requested; service=""`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "playback", TargetId: "pbabc"}); err != nil {
		t.Fatal(err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, target, "diagnose.runtime-totals", `CLI diagnostic access requested; service="periscope"`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "runtime-totals", TargetId: target, Service: "periscope"}); err != nil {
		t.Fatalf("runtime-totals read: %v", err)
	}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, "platform", "diagnose.platform-signals", `CLI diagnostic access requested; service=""`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "platform-signals", TargetId: "platform"}); err != nil {
		t.Fatalf("platform-signals read: %v", err)
	}
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "runtime-totals", TargetId: "all"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("runtime-totals without a tenant UUID: %v", err)
	}
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "media", TargetId: "rebuild"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown kind: %v", err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	for _, auth := range []string{"service", "api_token", "jwt"} {
		denied := context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, auth), ctxkeys.KeyUserID, actor)
		if _, err := s.AdminRecordDiagnosticRead(denied, &commodorepb.AdminRecordDiagnosticReadRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: %v", auth, err)
		}
		if _, err := s.DiagnoseStream(denied, &commodorepb.DiagnoseStreamRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("stream %s: %v", auth, err)
		}
	}
}

func TestAssetShareAuditRecordsTheGrantDetail(t *testing.T) {
	tenant, actor, owner := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ctx := context.WithValue(ctxAsOperator(actor, tenant, "owner"), ctxkeys.KeyAuthType, "jwt")
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &CommodoreServer{db: db}
	target := owner + "/chapter-hash"
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, target, "diagnose.asset-share",
		`CLI diagnostic access requested; service="foghorn-eu"; detail="lifetime=168h0m0s push=s3://customer/copy.mkv"`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{
		Kind: "asset-share", TargetId: target, Service: "foghorn-eu", Detail: "lifetime=168h0m0s push=s3://customer/copy.mkv",
	}); err != nil {
		t.Fatalf("asset-share record: %v", err)
	}
	for _, detail := range []string{"line\nbreak", strings.Repeat("x", 257)} {
		if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "asset-share", TargetId: target, Detail: detail}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("detail %q accepted: %v", detail, err)
		}
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
