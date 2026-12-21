package grpc

import (
	"bytes"
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const lockEdgeEnrollmentNodeQuery = `SELECT cluster_id, COALESCE\(status, ''\)\s+FROM quartermaster\.infrastructure_nodes\s+WHERE node_id = \$1\s+FOR SHARE`

// expectActiveEnrollmentScope expects the cluster lock, the tenant lock and the
// token's owner check, all accepting the token.
func expectActiveEnrollmentScope(mock sqlmock.Sqlmock, clusterID, tenantID string) {
	expectEnrollmentLocks(mock, clusterID, tenantID)
	expectSuspension(mock, false)
}

func expectEnrollmentLocks(mock sqlmock.Sqlmock, clusterID, tenantID string) {
	mock.ExpectQuery(`FROM quartermaster\.infrastructure_clusters\s+WHERE cluster_id = \$1\s+FOR SHARE`).
		WithArgs(clusterID).WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
	mock.ExpectQuery(`FROM quartermaster\.tenants\s+WHERE id = \$1::uuid\s+FOR SHARE`).
		WithArgs(tenantID).WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
	expectTokenOwnerUnchanged(mock)
}

func expectTokenOwnerUnchanged(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`(?s)FROM quartermaster\.bootstrap_tokens token.*IS DISTINCT FROM token\.tenant_id`).
		WillReturnRows(sqlmock.NewRows([]string{"lost"}).AddRow(false))
}

// expectNoTerminalIdentity expects the identity check for a new node ID and
// reports no evicted or retired match.
func expectNoTerminalIdentity(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`(?s)FROM quartermaster\.node_fingerprints nf.*n\.status IN \('retired', 'evicted'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
}

func TestBootstrapEdgeNode_ExistingIdentityRequiresExplicitRotation(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)
	newKey := bytes.Repeat([]byte{0x24}, 32)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`)).WithArgs(hashBootstrapToken("tok-rotate")).WillReturnRows(
		sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), expiresAt, nil),
	)
	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("cluster-1", "active"))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT tenant_id::text, COALESCE(fingerprint_machine_sha256, ''),`)).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "machine", "macs", "public_key"}).
			AddRow("tenant-1", "machine-sha", "macs-sha", testNodeIdentityPublicKey()))
	mock.ExpectRollback()

	_, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:                        "tok-rotate",
		Hostname:                     "edge-existing.example.com",
		MachineIdSha256:              ptr("machine-sha"),
		MacsSha256:                   ptr("macs-sha"),
		NodeIdentityPublicKeyEd25519: newKey,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied without explicit rotation, got %v: %v", status.Code(err), err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestBootstrapEdgeNode_RotatesIdentityWithFreshTokenAndStableFingerprint(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)
	newKey := bytes.Repeat([]byte{0x24}, 32)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`)).WithArgs(hashBootstrapToken("tok-rotate")).WillReturnRows(
		sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", int32(1), int32(0), expiresAt, nil),
	)
	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("cluster-1", "active"))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT tenant_id::text, COALESCE(fingerprint_machine_sha256, ''),`)).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "machine", "macs", "public_key"}).
			AddRow("tenant-1", "machine-sha", "macs-sha", testNodeIdentityPublicKey()))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE quartermaster.node_fingerprints`)).
		WithArgs("tenant-1", "edge-existing", "machine-sha", "macs-sha", newKey).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE quartermaster.bootstrap_tokens SET usage_count = usage_count + 1, used_at = NOW() WHERE id = $1`)).
		WithArgs("token-id").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:                        "tok-rotate",
		Hostname:                     "edge-existing.example.com",
		MachineIdSha256:              ptr("machine-sha"),
		MacsSha256:                   ptr("macs-sha"),
		NodeIdentityPublicKeyEd25519: newKey,
		RotateNodeIdentity:           true,
	})
	if err != nil {
		t.Fatalf("BootstrapEdgeNode rotation returned error: %v", err)
	}
	if resp.GetNodeId() != "edge-existing" {
		t.Fatalf("expected edge-existing, got %q", resp.GetNodeId())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestBootstrapEdgeNode_IdempotentWhenExistingClusterMatches(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`)).
		WithArgs(hashBootstrapToken("tok-idempotent")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), expiresAt, nil))

	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("cluster-1", "active"))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT tenant_id::text, COALESCE(fingerprint_machine_sha256, ''),`)).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "machine", "macs", "public_key"}).
			AddRow("tenant-1", "machine-sha", "macs-sha", testNodeIdentityPublicKey()))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO quartermaster.node_fingerprints`)).
		WithArgs("tenant-1", "edge-existing", "machine-sha", "macs-sha", testNodeIdentityPublicKey(), sqlmock.AnyArg(), "{}").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:                        "tok-idempotent",
		Hostname:                     "edge-existing.example.com",
		Ips:                          []string{"203.0.113.10"},
		MachineIdSha256:              ptr("machine-sha"),
		MacsSha256:                   ptr("macs-sha"),
		NodeIdentityPublicKeyEd25519: testNodeIdentityPublicKey(),
	})
	if err != nil {
		t.Fatalf("BootstrapEdgeNode returned error: %v", err)
	}
	if resp.GetNodeId() != "edge-existing" {
		t.Fatalf("expected existing node id edge-existing, got %q", resp.GetNodeId())
	}
	if resp.GetClusterId() != "cluster-1" {
		t.Fatalf("expected cluster-1, got %q", resp.GetClusterId())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestBootstrapEdgeNode_RetriesSchemaVersionMismatch(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)

	tokenQuery := regexp.QuoteMeta(`
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`)

	mock.ExpectBegin()
	mock.ExpectQuery(tokenQuery).
		WithArgs(hashBootstrapToken("tok-retry")).
		WillReturnError(&pq.Error{Code: "40001", Message: "schema version mismatch for table x: expected 115, got 114"})
	mock.ExpectRollback()

	mock.ExpectBegin()
	mock.ExpectQuery(tokenQuery).
		WithArgs(hashBootstrapToken("tok-retry")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), expiresAt, nil))
	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
		WithArgs("edge-retry").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("cluster-1", "active"))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT tenant_id::text, COALESCE(fingerprint_machine_sha256, ''),`)).
		WithArgs("edge-retry").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "machine", "macs", "public_key"}).
			AddRow("tenant-1", "machine-sha", "", testNodeIdentityPublicKey()))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO quartermaster.node_fingerprints`)).
		WithArgs("tenant-1", "edge-retry", "machine-sha", "", testNodeIdentityPublicKey(), sqlmock.AnyArg(), "{}").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:                        "tok-retry",
		Hostname:                     "edge-retry.example.com",
		MachineIdSha256:              ptr("machine-sha"),
		NodeIdentityPublicKeyEd25519: testNodeIdentityPublicKey(),
	})
	if err != nil {
		t.Fatalf("BootstrapEdgeNode returned error after retry: %v", err)
	}
	if resp.GetNodeId() != "edge-retry" {
		t.Fatalf("expected edge-retry, got %q", resp.GetNodeId())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestBootstrapEdgeNode_RejectsWhenExistingNodeInOtherCluster(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`)).
		WithArgs(hashBootstrapToken("tok-conflict")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), expiresAt, nil))

	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
		WithArgs("edge-existing").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("cluster-2", "active"))
	mock.ExpectRollback()

	_, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:    "tok-conflict",
		Hostname: "edge-existing.example.com",
	})
	if err == nil {
		t.Fatal("expected failed precondition for conflicting cluster")
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v: %v", status.Code(err), err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestBootstrapEdgeNode_RejectsTokenWithoutCluster(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens\s+WHERE token_hash = \$1 AND kind = 'edge_node'`).
		WithArgs(hashBootstrapToken("tok-unbound")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "", nil, int32(0), time.Now().Add(time.Hour), nil))
	mock.ExpectRollback()

	// The request's target cluster does not stand in for the token's binding.
	_, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:                        "tok-unbound",
		Hostname:                     "edge-unbound.example.com",
		TargetClusterId:              ptr("cluster-1"),
		MachineIdSha256:              ptr("machine-sha"),
		NodeIdentityPublicKeyEd25519: testNodeIdentityPublicKey(),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unbound token: %v, want InvalidArgument", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}
