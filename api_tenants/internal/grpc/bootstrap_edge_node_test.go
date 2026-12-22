package grpc

import (
	"bytes"
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestDeriveEdgeNodeID(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
		want     string
	}{
		{name: "empty", hostname: "", want: ""},
		{name: "simple id", hostname: "abc123", want: "abc123"},
		{name: "fqdn", hostname: "edge-abc.cluster.example.com", want: "edge-abc"},
		{name: "trim and lowercase", hostname: "  EDGE-ABC  ", want: "edge-abc"},
		{name: "invalid char", hostname: "edge_abc", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveEdgeNodeID(tt.hostname); got != tt.want {
				t.Fatalf("deriveEdgeNodeID(%q) = %q, want %q", tt.hostname, got, tt.want)
			}
		})
	}
}

func TestBootstrapEdgeNode_UsesDerivedNodeIDFromHostname(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	srv := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	expiresAt := time.Now().Add(1 * time.Hour)

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id, tenant_id::text, COALESCE\(cluster_id, ''\), usage_limit, usage_count, expires_at, expected_ip::text\s+FROM quartermaster\.bootstrap_tokens\s+WHERE token_hash = \$1 AND kind = 'edge_node'`).
		WithArgs(hashBootstrapToken("tok-1")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), expiresAt, nil))
	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
		WithArgs("edge-abcd1234").
		WillReturnError(sql.ErrNoRows)
	expectNoTerminalIdentity(mock)
	expectEnrollmentPause(mock, false)
	mock.ExpectExec(`INSERT INTO quartermaster\.infrastructure_nodes \(id, node_id, cluster_id, node_name, node_type, external_ip, latitude, longitude, tags, metadata, status, enrollment_origin, created_at, updated_at\)\s+VALUES \(\$1, \$2, \$3, \$4, 'edge', \$5::inet, \$6, \$7, '\{\}', '\{\}', 'active', 'runtime_enrolled', NOW\(\), NOW\(\)\)`).
		WithArgs(sqlmock.AnyArg(), "edge-abcd1234", "cluster-1", "edge-abcd1234.example.com", nil, nil, nil).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`INSERT INTO quartermaster\.node_fingerprints`).
		WithArgs("tenant-1", "edge-abcd1234", "machine-sha", "", testNodeIdentityPublicKey(), sqlmock.AnyArg(), "{}").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`UPDATE quartermaster\.bootstrap_tokens\s+SET usage_count = usage_count \+ 1, used_at = NOW\(\)\s+WHERE id = \$1`).
		WithArgs("token-id").
		WillReturnResult(sqlmock.NewResult(1, 1))
	expectEnrollmentEvent(mock, "node_enrolled", "tenant-1")
	mock.ExpectCommit()

	resp, err := srv.BootstrapEdgeNode(t.Context(), &quartermasterpb.BootstrapEdgeNodeRequest{
		Token:                        "tok-1",
		Hostname:                     "edge-abcd1234.example.com",
		MachineIdSha256:              ptr("machine-sha"),
		NodeIdentityPublicKeyEd25519: testNodeIdentityPublicKey(),
	})
	if err != nil {
		t.Fatalf("BootstrapEdgeNode returned error: %v", err)
	}
	if resp.GetNodeId() != "edge-abcd1234" {
		t.Fatalf("expected node id edge-abcd1234, got %q", resp.GetNodeId())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func testNodeIdentityPublicKey() []byte { return bytes.Repeat([]byte{0x42}, 32) }
