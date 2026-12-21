package grpc

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	containedTenant = "10000000-0000-4000-8000-000000000001"
	containedObject = "10000000-0000-4000-8000-000000000002"
	invitingTenant  = "10000000-0000-4000-8000-000000000003"
)

type infrastructureChange func(context.Context, *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error)

func infrastructureChanges(s *QuartermasterServer) map[string]infrastructureChange {
	return map[string]infrastructureChange{
		"enrollment token": s.AdminRevokeTenantEnrollmentToken,
		"invite":           s.AdminRevokeTenantClusterInvite,
		"cluster":          s.AdminDeactivateTenantCluster,
		"node":             s.AdminAuthorizeTenantNodeEviction,
	}
}

func expectContainmentTenant(mock sqlmock.Sqlmock, system bool) {
	mock.ExpectBegin()
	mock.ExpectQuery(`GetContainmentTenant`).WithArgs(containedTenant).
		WillReturnRows(sqlmock.NewRows([]string{"name", "is_system"}).AddRow("Contained", system))
}

func expectContainmentAudit(mock sqlmock.Sqlmock, target, action, detail string) {
	mock.ExpectExec(`RecordOperatorTenantAudit`).
		WithArgs(containedTenant, "operator-user", target, action, "abuse", detail).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
}

func infrastructureRequest(target string) *quartermasterpb.AdminTenantInfrastructureChangeRequest {
	return &quartermasterpb.AdminTenantInfrastructureChangeRequest{TenantId: containedTenant, TargetId: target, Reason: "abuse"}
}

func TestTenantInfrastructureChangesNeedOperatorTargetAndReason(t *testing.T) {
	s, _, mock := newMockQuartermasterServer(t)
	for name, call := range infrastructureChanges(s) {
		for _, caller := range []context.Context{fingerprintTenantOwnerCtx(), fingerprintServiceCtx(), context.Background()} {
			if _, err := call(caller, infrastructureRequest(containedObject)); status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s without an operator JWT: %v", name, err)
			}
		}
		for _, req := range []*quartermasterpb.AdminTenantInfrastructureChangeRequest{
			{TenantId: "nope", TargetId: containedObject, Reason: "abuse"},
			{TenantId: containedTenant, Reason: "abuse"},
			{TenantId: containedTenant, TargetId: containedObject, Reason: " "},
		} {
			if _, err := call(fingerprintOperatorCtx(), req); status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s %v: %v, want InvalidArgument", name, req, err)
			}
		}
	}
	if _, err := s.AdminGetTenantInfrastructure(fingerprintServiceCtx(), &quartermasterpb.AdminGetTenantInfrastructureRequest{TenantId: containedTenant}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("read without an operator JWT: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTenantInfrastructureChangesRefuseSystemTenant(t *testing.T) {
	s, _, mock := newMockQuartermasterServer(t)
	for name, call := range infrastructureChanges(s) {
		expectContainmentTenant(mock, true)
		mock.ExpectRollback()
		if _, err := call(fingerprintOperatorCtx(), infrastructureRequest(containedObject)); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: %v, want FailedPrecondition", name, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminDeactivateTenantCluster(t *testing.T) {
	lockColumns := []string{"is_active", "platform_owned"}
	s, _, mock := newMockQuartermasterServer(t)
	expectContainmentTenant(mock, false)
	mock.ExpectQuery(`LockContainmentCluster`).WithArgs("edge-1", containedTenant).
		WillReturnRows(sqlmock.NewRows(lockColumns).AddRow(true, false))
	mock.ExpectExec(`UPDATE quartermaster\.infrastructure_clusters`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`ListTenantIDsForCluster`).WithArgs("edge-1").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))
	expectServiceEventOutbox(mock, eventClusterUpdated, containedTenant)
	expectContainmentAudit(mock, "edge-1", auditClusterDeactivated, "{}")
	result, err := s.AdminDeactivateTenantCluster(fingerprintOperatorCtx(), infrastructureRequest("edge-1"))
	if err != nil || !result.GetChanged() {
		t.Fatalf("result=%v err=%v", result, err)
	}

	expectContainmentTenant(mock, false)
	mock.ExpectQuery(`LockContainmentCluster`).WillReturnRows(sqlmock.NewRows(lockColumns).AddRow(false, false))
	mock.ExpectCommit()
	if result, err = s.AdminDeactivateTenantCluster(fingerprintOperatorCtx(), infrastructureRequest("edge-1")); err != nil || result.GetChanged() {
		t.Fatalf("repeated: result=%v err=%v", result, err)
	}

	expectContainmentTenant(mock, false)
	mock.ExpectQuery(`LockContainmentCluster`).WillReturnRows(sqlmock.NewRows(lockColumns).AddRow(true, true))
	mock.ExpectRollback()
	if _, err = s.AdminDeactivateTenantCluster(fingerprintOperatorCtx(), infrastructureRequest("edge-1")); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("platform-owned cluster: %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminRevokeTenantEnrollmentTokenKeepsItsMetadata(t *testing.T) {
	const metadata = `{"name": "edge", "kind": "edge_node"}`
	s, _, mock := newMockQuartermasterServer(t)
	expectContainmentTenant(mock, false)
	mock.ExpectQuery(`LockContainmentEnrollmentToken`).WithArgs(containedObject, containedTenant).
		WillReturnRows(sqlmock.NewRows([]string{"metadata"}).AddRow(metadata))
	mock.ExpectExec(`DELETE FROM quartermaster\.bootstrap_tokens`).WithArgs(containedObject).WillReturnResult(sqlmock.NewResult(0, 1))
	expectContainmentAudit(mock, containedObject, auditEnrollmentTokenRevoked, metadata)
	result, err := s.AdminRevokeTenantEnrollmentToken(fingerprintOperatorCtx(), infrastructureRequest(containedObject))
	if err != nil || !result.GetChanged() {
		t.Fatalf("result=%v err=%v", result, err)
	}

	for _, revokedBefore := range []bool{true, false} {
		expectContainmentTenant(mock, false)
		mock.ExpectQuery(`LockContainmentEnrollmentToken`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`OperatorTenantAuditExists`).WithArgs(containedTenant, containedObject, auditEnrollmentTokenRevoked).
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(revokedBefore))
		want := codes.NotFound
		if revokedBefore {
			want = codes.OK
			mock.ExpectCommit()
		} else {
			mock.ExpectRollback()
		}
		result, err = s.AdminRevokeTenantEnrollmentToken(fingerprintOperatorCtx(), infrastructureRequest(containedObject))
		if status.Code(err) != want || result.GetChanged() {
			t.Fatalf("token gone, revoked before=%t: result=%v err=%v", revokedBefore, result, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A received invite belongs to another tenant's cluster, whose owner gets the event.
func TestAdminRevokeTenantClusterInviteRevokesPendingOnly(t *testing.T) {
	columns := []string{"cluster_id", "owner_tenant_id", "status"}
	s, _, mock := newMockQuartermasterServer(t)
	for _, owner := range []string{containedTenant, invitingTenant} {
		expectContainmentTenant(mock, false)
		mock.ExpectQuery(`LockContainmentInvite`).WithArgs(containedObject, containedTenant).
			WillReturnRows(sqlmock.NewRows(columns).AddRow("edge-1", owner, "pending"))
		mock.ExpectExec(`RevokeClusterInviteRecord`).WithArgs(containedObject).WillReturnResult(sqlmock.NewResult(0, 1))
		expectServiceEventOutbox(mock, eventClusterInviteRevoked, owner)
		expectContainmentAudit(mock, containedObject, auditClusterInviteRevoked, "{}")
		result, err := s.AdminRevokeTenantClusterInvite(fingerprintOperatorCtx(), infrastructureRequest(containedObject))
		if err != nil || !result.GetChanged() {
			t.Fatalf("result=%v err=%v", result, err)
		}
	}
	for _, state := range []string{"accepted", "revoked", "expired"} {
		expectContainmentTenant(mock, false)
		mock.ExpectQuery(`LockContainmentInvite`).WillReturnRows(sqlmock.NewRows(columns).AddRow("edge-1", containedTenant, state))
		mock.ExpectCommit()
		result, err := s.AdminRevokeTenantClusterInvite(fingerprintOperatorCtx(), infrastructureRequest(containedObject))
		if err != nil || result.GetChanged() {
			t.Fatalf("%s invite: result=%v err=%v", state, result, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminAuthorizeTenantNodeEviction(t *testing.T) {
	columns := []string{"node_id", "cluster_id", "status", "platform_run"}
	s, _, mock := newMockQuartermasterServer(t)
	authorize := func(nodeStatus string, platformRun bool) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
		expectContainmentTenant(mock, false)
		mock.ExpectQuery(`LockContainmentNode`).WithArgs("node-1", containedTenant).
			WillReturnRows(sqlmock.NewRows(columns).AddRow("node-1", "edge-1", nodeStatus, platformRun))
		switch {
		case platformRun:
			mock.ExpectRollback()
		case nodeStatus == "evicted" || nodeStatus == "retired":
			mock.ExpectCommit()
		default:
			expectContainmentAudit(mock, "node-1", auditNodeEvictionAuthorized, "{}")
		}
		return s.AdminAuthorizeTenantNodeEviction(fingerprintOperatorCtx(), infrastructureRequest("node-1"))
	}
	for nodeStatus, want := range map[string]bool{"active": true, "offline": true, "maintenance": true, "evicted": false, "retired": false} {
		if result, err := authorize(nodeStatus, false); err != nil || result.GetChanged() != want {
			t.Fatalf("%s node: result=%v err=%v, want changed=%t", nodeStatus, result, err, want)
		}
	}
	if _, err := authorize("active", true); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("node run by the platform: %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
