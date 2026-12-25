package grpc

import (
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var nodeFingerprintColumns = []string{"tenant_id", "node_id", "public_key", "status", "cluster_active", "suspended"}

func TestResolveNodeFingerprint(t *testing.T) {
	t.Run("refuses an ambiguous durable fingerprint without falling back", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("machine-clone").
			WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).
				AddRow("tenant-1", "node-1", testNodeIdentityPublicKey(), "active", true, false).
				AddRow("tenant-1", "node-2", testNodeIdentityPublicKey(), "active", true, false))

		_, err = server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp:          "203.0.113.10",
			MachineIdSha256: strPtr("machine-clone"),
			MacsSha256:      strPtr("macs-must-not-be-used"),
		})
		if status.Code(err) != codes.Aborted {
			t.Fatalf("ambiguous fingerprint code = %s, want Aborted", status.Code(err))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("requires token-authorized enrollment for an existing keyless fingerprint", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		publicKey := testNodeIdentityPublicKey()
		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("machine-hash").
			WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).AddRow("tenant-1", "node-1", nil, "active", true, false))
		_, err = server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp: "203.0.113.10", MachineIdSha256: strPtr("machine-hash"),
			NodeIdentityPublicKeyEd25519: publicKey,
		})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("keyless fingerprint code = %s, want FailedPrecondition", status.Code(err))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("peer IP knowledge cannot authenticate a keyless node", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		publicKey := testNodeIdentityPublicKey()
		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("203.0.113.10").
			WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).AddRow("tenant-1", "node-1", nil, "active", true, false))

		_, err = server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp:                       "203.0.113.10",
			NodeIdentityPublicKeyEd25519: publicKey,
		})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("keyless seen-IP fingerprint code = %s, want FailedPrecondition", status.Code(err))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unexpected write or unmet expectation: %v", err)
		}
	})

	t.Run("refuses to replace an existing fingerprint key", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		presented := testNodeIdentityPublicKey()
		existing := append([]byte(nil), presented...)
		existing[0] ^= 0xff
		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("machine-hash").
			WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).AddRow("tenant-1", "node-1", existing, "active", true, false))
		_, err = server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp: "203.0.113.10", MachineIdSha256: strPtr("machine-hash"),
			NodeIdentityPublicKeyEd25519: presented,
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("key replacement code = %s, want PermissionDenied", status.Code(err))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("resolves machine id with active node mapping", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("machine-hash").
			WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).AddRow("tenant-1", "node-1", testNodeIdentityPublicKey(), "active", true, false))
		// Every registration records its time, also from an address seen before,
		// and moves that address to the end of seen_ips.
		mock.ExpectExec(`(?s)UPDATE quartermaster\.node_fingerprints\s+SET last_seen = NOW\(\), seen_ips = array_append\(array_remove\(seen_ips, \$1::inet\), \$1::inet\)\s+WHERE node_id = \$2\s*$`).
			WithArgs("203.0.113.10", "node-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		resp, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp:          "203.0.113.10",
			MachineIdSha256: strPtr("machine-hash"),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.GetTenantId() != "tenant-1" || resp.GetCanonicalNodeId() != "node-1" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if resp.GetMatchSource() != quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_MACHINE_ID {
			t.Fatalf("expected machine-id match provenance, got %s", resp.GetMatchSource())
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("labels peer IP fallback as non-durable provenance", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("203.0.113.11").
			WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).AddRow("tenant-1", "node-1", testNodeIdentityPublicKey(), "active", true, false))
		mock.ExpectExec("UPDATE quartermaster.node_fingerprints").
			WithArgs("203.0.113.11", "node-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		resp, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{PeerIp: "203.0.113.11"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.GetMatchSource() != quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_PEER_IP {
			t.Fatalf("expected peer-IP match provenance, got %s", resp.GetMatchSource())
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("returns not found when mapping points to stale or inactive assignment", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		defer db.Close()

		server := &QuartermasterServer{db: db, logger: logrus.New()}
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("machine-stale").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
			WithArgs("198.51.100.4").
			WillReturnError(sql.ErrNoRows)

		_, err = server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp:          "198.51.100.4",
			MachineIdSha256: strPtr("machine-stale"),
		})
		if err == nil {
			t.Fatal("expected not found error")
		}
		st, ok := status.FromError(err)
		if !ok || st.Code() != codes.NotFound {
			t.Fatalf("expected NotFound, got %v", err)
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

func TestResolveNodeFingerprintRefusesUnusableMatch(t *testing.T) {
	for _, test := range []struct {
		name, nodeStatus string
		clusterActive    bool
		want             codes.Code
	}{
		{"evicted node", quartermasterpb.NodeStatusEvicted, true, codes.PermissionDenied},
		{"retired node", quartermasterpb.NodeStatusRetired, true, codes.PermissionDenied},
		{"node in a disabled cluster", quartermasterpb.NodeStatusActive, false, codes.PermissionDenied},
		{"offline node", quartermasterpb.NodeStatusOffline, true, codes.OK},
		{"maintenance node", quartermasterpb.NodeStatusMaintenance, true, codes.OK},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _, mock := newMockQuartermasterServer(t)
			// Only the machine-ID lookup is expected: a refused match must not
			// continue to the MAC or address lookup.
			mock.ExpectQuery("FROM quartermaster.node_fingerprints nf").
				WithArgs("machine-hash").
				WillReturnRows(sqlmock.NewRows(nodeFingerprintColumns).
					AddRow("tenant-1", "node-1", testNodeIdentityPublicKey(), test.nodeStatus, test.clusterActive, false))
			if test.want == codes.OK {
				mock.ExpectExec("UPDATE quartermaster.node_fingerprints").
					WithArgs("203.0.113.10", "node-1").
					WillReturnResult(sqlmock.NewResult(0, 1))
			}
			_, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
				PeerIp: "203.0.113.10", MachineIdSha256: strPtr("machine-hash"), MacsSha256: strPtr("macs-hash"),
				NodeIdentityPublicKeyEd25519: testNodeIdentityPublicKey(),
			})
			if status.Code(err) != test.want {
				t.Fatalf("resolve = %v, want %v", err, test.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}
