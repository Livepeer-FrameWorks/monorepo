package handlers

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
)

type mockCommodoreClient struct {
	invalidations int
	terminations  int
}

func (m *mockCommodoreClient) TerminateTenantStreams(ctx context.Context, tenantID, reason string) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	m.terminations++
	return &foghorncontrolpb.TerminateTenantStreamsResponse{}, nil
}

func (m *mockCommodoreClient) InvalidateTenantCache(ctx context.Context, tenantID, reason string) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	m.invalidations++
	return &foghorncontrolpb.InvalidateTenantCacheResponse{}, nil
}

func (m *mockCommodoreClient) GetTenantUserCount(ctx context.Context, tenantID string) (*commodorepb.GetTenantUserCountResponse, error) {
	return &commodorepb.GetTenantUserCountResponse{}, nil
}

func (m *mockCommodoreClient) GetTenantPrimaryUser(ctx context.Context, tenantID string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return &commodorepb.GetTenantPrimaryUserResponse{}, nil
}

func TestEnforcePrepaidThresholds_ZeroCrossingInvalidatesCache(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	commodore := &mockCommodoreClient{}
	enforcer := NewThresholdEnforcer(mockDB, logging.NewLogger(), commodore, nil, nil, nil)
	tenantID := "tenant-123"

	mock.ExpectQuery(`SELECT COALESCE\(billing_model, 'postpaid'\)`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_model"}).AddRow("prepaid"))

	err = enforcer.EnforcePrepaidThresholds(context.Background(), tenantID, 100, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if commodore.invalidations != 1 {
		t.Fatalf("expected 1 cache invalidation, got %d", commodore.invalidations)
	}
	if commodore.terminations != 0 {
		t.Fatalf("expected no terminations, got %d", commodore.terminations)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestEnforcePrepaidThresholds_SuspendsBelowThreshold(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	enforcer := NewThresholdEnforcer(mockDB, logging.NewLogger(), nil, nil, nil, nil)
	tenantID := "a0000000-0000-4000-8000-000000000456"

	mock.ExpectQuery(`SELECT COALESCE\(billing_model, 'postpaid'\)`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_model"}).AddRow("prepaid"))
	mock.ExpectBegin()
	mock.ExpectQuery("-- name: LockSubscriptionForPrepaidStanding").
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"status", "billing_model"}).AddRow("active", "prepaid"))
	mock.ExpectQuery("-- name: LockPrepaidBalanceCents").
		WithArgs(tenantID, "EUR").
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(-1001)))
	mock.ExpectExec("UPDATE purser.tenant_subscriptions").
		WithArgs(tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("EnqueueSuspendedTenantStop").WithArgs(tenantID).WillReturnResult(sqlmock.NewResult(0, 1))
	expectDomainEvent(mock, "account.suspended", tenantID)
	mock.ExpectCommit()

	err = enforcer.EnforcePrepaidThresholds(context.Background(), tenantID, -500, -1001)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// The suspension and account.suspended commit together: a failed event insert
// rolls the suspension back and no external step runs.
func TestEnforcePrepaidThresholds_SuspensionRollsBackWhenEventInsertFails(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	revoker := &recordingDNSRevoker{}
	enforcer := NewThresholdEnforcer(mockDB, logging.NewLogger(), nil, nil, nil, revoker)
	tenantID := "a0000000-0000-4000-8000-000000000457"

	mock.ExpectQuery(`SELECT COALESCE\(billing_model, 'postpaid'\)`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_model"}).AddRow("prepaid"))
	mock.ExpectBegin()
	mock.ExpectQuery("-- name: LockSubscriptionForPrepaidStanding").
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"status", "billing_model"}).AddRow("active", "prepaid"))
	mock.ExpectQuery("-- name: LockPrepaidBalanceCents").
		WithArgs(tenantID, "EUR").
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(-1001)))
	mock.ExpectExec("UPDATE purser.tenant_subscriptions").
		WithArgs(tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("EnqueueSuspendedTenantStop").WithArgs(tenantID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser\.domain_event_outbox`).
		WillReturnError(errors.New("outbox unavailable"))
	mock.ExpectRollback()

	err = enforcer.EnforcePrepaidThresholds(context.Background(), tenantID, -500, -1001)
	if err == nil || !strings.Contains(err.Error(), "outbox unavailable") {
		t.Fatalf("err = %v, want the outbox failure", err)
	}
	if revoker.calls != 0 {
		t.Fatalf("DNS revocation ran %d times after a rolled-back suspension", revoker.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

type recordingDNSRevoker struct{ calls int }

func (r *recordingDNSRevoker) RevokeDNSEntitlements(context.Context, string) error {
	r.calls++
	return nil
}

func TestEnforcePrepaidThresholds_DoesNotSuspendAtThreshold(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	enforcer := NewThresholdEnforcer(mockDB, logging.NewLogger(), nil, nil, nil, nil)
	tenantID := "tenant-789"

	mock.ExpectQuery(`SELECT COALESCE\(billing_model, 'postpaid'\)`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_model"}).AddRow("prepaid"))

	err = enforcer.EnforcePrepaidThresholds(context.Background(), tenantID, -500, -1000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
