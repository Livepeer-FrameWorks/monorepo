package grpc

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var tenantStreamSupportColumns = []string{"id", "internal_name", "title", "playback_id", "ingest_mode", "active_cluster_id", "last_cluster_id", "node_id", "claim_updated_at", "created_at", "recording_enabled", "dvr_chapter_mode", "always_on", "operator_blocked"}

func TestAdminListTenantStreamsPagesOneTenantWithoutCredentials(t *testing.T) {
	tenant, actor := uuid.NewString(), uuid.NewString()
	op := context.WithValue(ctxAsOperator(actor, uuid.NewString(), "owner"), ctxkeys.KeyAuthType, "jwt")
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &CommodoreServer{db: db}
	first, second, third := "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rows := sqlmock.NewRows(tenantStreamSupportColumns).
		AddRow(first, "live_a", "Main", "pb-a", "push", "media-eu-1", "media-eu-1", "edge-eu-1", "2026-12-09 10:00:00", created, true, "window_sized_chapters", false, true).
		AddRow(second, "live_b", "Backup", "pb-b", "pull", "", "media-us-1", "", "", created, false, "", true, false).
		AddRow(third, "live_c", "Spare", "pb-c", "push", "", "", "", "", created, false, "", false, false)
	m.ExpectQuery("ListTenantStreamSupportPage").WithArgs(tenant, "", int32(3)).WillReturnRows(rows)
	page, err := s.AdminListTenantStreams(op, &commodorepb.AdminListTenantStreamsRequest{TenantId: tenant, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if page.GetTenantId() != tenant || !page.GetHasMore() || len(page.GetStreams()) != 2 {
		t.Fatalf("page=%v", page)
	}
	got := page.GetStreams()[0]
	if got.GetStreamId() != first || got.GetInternalName() != "live_a" || got.GetTitle() != "Main" || got.GetPlaybackId() != "pb-a" ||
		got.GetActiveClusterId() != "media-eu-1" || got.GetNodeId() != "edge-eu-1" || got.GetClaimUpdatedAt() != "2026-12-09 10:00:00" ||
		!got.GetCreatedAt().AsTime().Equal(created) || !got.GetRecordingEnabled() || got.GetDvrChapterMode() != "window_sized_chapters" || got.GetAlwaysOn() || !got.GetOperatorBlocked() {
		t.Fatalf("first stream=%v", got)
	}
	if b := page.GetStreams()[1]; b.GetIngestMode() != "pull" || b.GetActiveClusterId() != "" || b.GetLastClusterId() != "media-us-1" || !b.GetAlwaysOn() || b.GetRecordingEnabled() {
		t.Fatalf("second stream=%v", b)
	}
	m.ExpectQuery("ListTenantStreamSupportPage").WithArgs(tenant, second, int32(tenantUserPageDefault+1)).WillReturnRows(sqlmock.NewRows(tenantStreamSupportColumns))
	page, err = s.AdminListTenantStreams(op, &commodorepb.AdminListTenantStreamsRequest{TenantId: tenant, AfterStreamId: second})
	if err != nil || page.GetHasMore() || len(page.GetStreams()) != 0 {
		t.Fatalf("second page=%v err=%v", page, err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	for _, req := range []*commodorepb.AdminListTenantStreamsRequest{
		{TenantId: "not-a-uuid"},
		{TenantId: tenant, Limit: 501},
		{TenantId: tenant, Limit: -1},
		{TenantId: tenant, AfterStreamId: "nope"},
	} {
		if _, err := s.AdminListTenantStreams(op, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%v: %v", req, err)
		}
	}
	for _, auth := range []string{"service", "api_token", "jwt"} {
		denied := context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, auth), ctxkeys.KeyUserID, actor)
		if _, err := s.AdminListTenantStreams(denied, &commodorepb.AdminListTenantStreamsRequest{TenantId: tenant}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v", auth, err)
		}
	}
}

func TestSupportDiagnosticReadNeedsTenantUUID(t *testing.T) {
	tenant, actor, target := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ctx := context.WithValue(ctxAsOperator(actor, tenant, "owner"), ctxkeys.KeyAuthType, "jwt")
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &CommodoreServer{db: db}
	m.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, actor, target, "diagnose.support", `CLI diagnostic access requested; service=""`).WillReturnResult(driver.RowsAffected(1))
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "support", TargetId: target}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "support", TargetId: "owner@example.com"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("support read of an email target: %v", err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
