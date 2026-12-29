package control

import (
	"context"
	"crypto/ed25519"
	"errors"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupTerminalNodeDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := db
	db = mockDB
	t.Cleanup(func() {
		db = previous
		_ = mockDB.Close()
	})
	return mock
}

// An operator evicts a node that holds a stream here and another that is only
// admitted from an earlier connection. Neither may keep what it had: the stream
// ends, and no saved admission is left to use while Quartermaster is down.
func TestTerminalNodesLoseStreamAndSavedAdmission(t *testing.T) {
	_, connected, store, _ := setupOwnedSeedConn(t)
	mock := setupTerminalNodeDB(t)
	connected.identityDigest = nodeIdentityDigest([]byte("connected"))
	healthy := &conn{stream: &mockStream{}, canonicalID: "edge-healthy", fence: 1, identityDigest: nodeIdentityDigest([]byte("healthy")), release: make(chan struct{})}
	registry.conns["edge-healthy"] = healthy
	savedKey := make([]byte, ed25519.PublicKeySize)
	mock.ExpectQuery("FROM foghorn.node_admissions").WillReturnRows(sqlmock.NewRows([]string{"canonical_node_id", "public_key_ed25519"}).
		AddRow("edge-healthy", []byte("healthy")).AddRow("edge-saved", savedKey))
	mock.MatchExpectationsInOrder(false)
	for _, nodeID := range []string{connected.canonicalID, "edge-saved"} {
		mock.ExpectExec("DELETE FROM foghorn.node_admissions").WithArgs(nodeID).WillReturnResult(sqlmock.NewResult(0, 1))
	}

	err := endTerminalNodes(t.Context(), func(_ context.Context, nodeIDs []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
		for _, want := range []string{connected.canonicalID, "edge-saved", "edge-healthy"} {
			if !slices.Contains(nodeIDs, want) {
				t.Errorf("asked about %v, want %s included", nodeIDs, want)
			}
		}
		return &quartermasterpb.ListTerminalNodesResponse{NodeIds: []string{connected.canonicalID, "edge-saved"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !connected.superseded.Load() {
		t.Error("evicted node kept its control stream")
	}
	if healthy.superseded.Load() || registry.conns["edge-healthy"] != healthy {
		t.Error("another node lost its control stream")
	}
	for name, digest := range map[string]string{"connected": connected.identityDigest, "saved": nodeIdentityDigest(savedKey)} {
		if _, refused, readErr := store.GetConnAuthority(t.Context(), "any", digest); readErr != nil || !refused {
			t.Errorf("%s key refused in the cell = %v, %v; want true", name, refused, readErr)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A lookup that fails says nothing about any node, and a Quartermaster without
// the call answers Unimplemented.
func TestTerminalNodeLookupFailureChangesNothing(t *testing.T) {
	for _, lookupErr := range []error{errors.New("unavailable"), status.Error(codes.Unimplemented, "unknown method")} {
		_, connected, _, _ := setupOwnedSeedConn(t)
		connected.identityDigest = nodeIdentityDigest([]byte("connected"))
		mock := setupTerminalNodeDB(t)
		mock.ExpectQuery("FROM foghorn.node_admissions").WillReturnRows(sqlmock.NewRows([]string{"canonical_node_id", "public_key_ed25519"}))
		err := endTerminalNodes(t.Context(), func(context.Context, []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
			return &quartermasterpb.ListTerminalNodesResponse{NodeIds: []string{connected.canonicalID}}, lookupErr
		})
		if (err == nil) != (status.Code(lookupErr) == codes.Unimplemented) {
			t.Errorf("lookup error %v: endTerminalNodes = %v", lookupErr, err)
		}
		if connected.superseded.Load() {
			t.Errorf("lookup error %v ended a stream", lookupErr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
}
