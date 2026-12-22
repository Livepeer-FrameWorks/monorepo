package control

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// The replica holds no connection of the tenant, and another replica already
// removed its saved admissions: only the replicated node state names it.
func TestSuspendedTenantNodesAreKnownOnEveryReplica(t *testing.T) {
	_, _, mock := prepareLiveControlStreams(t, "unused")
	previousConns := registry.conns
	t.Cleanup(func() { registry.conns = previousConns })
	registry.conns = map[string]*conn{}
	state.DefaultManager().SetNodeConnectionInfo(t.Context(), "edge-suspended", "198.51.100.4", "tenant-suspended", "cluster-shared", nil)
	state.DefaultManager().SetNodeConnectionInfo(t.Context(), "edge-other", "198.51.100.5", "tenant-other", "cluster-shared", nil)
	t.Cleanup(func() { forgetSuspendedTenant("tenant-suspended") })

	suspended, down := true, false
	quartermaster := tenantStateReaderFunc(func(tenantID string) (*quartermasterpb.ValidateTenantResponse, error) {
		if down {
			return nil, status.Error(codes.Unavailable, "down")
		}
		return &quartermasterpb.ValidateTenantResponse{Valid: true, OperatorSuspended: suspended && tenantID == "tenant-suspended"}, nil
	})
	pass := func() {
		mock.ExpectQuery("ListNodeAdmissionTenants").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))
		if suspended && !down {
			mock.ExpectExec("DeleteTenantNodeAdmissions").WithArgs("tenant-suspended").WillReturnResult(sqlmock.NewResult(0, 0))
		}
		endSuspendedTenantNodes(context.Background(), quartermaster, registry.log)
	}

	if NodeSuspended("edge-suspended") {
		t.Fatal("node refused before its tenant was suspended")
	}
	pass()
	if !NodeSuspended("edge-suspended") || NodeSuspended("edge-other") {
		t.Fatalf("suspended=%v other=%v, want only the suspended tenant's node", NodeSuspended("edge-suspended"), NodeSuspended("edge-other"))
	}
	down = true
	pass()
	if !NodeSuspended("edge-suspended") {
		t.Fatal("an outage lifted the suspension")
	}
	down, suspended = false, false
	pass()
	if NodeSuspended("edge-suspended") {
		t.Fatal("the node stayed refused after its tenant was reinstated")
	}
}
