package control

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type tenantStateReaderFunc func(tenantID string) (*quartermasterpb.ValidateTenantResponse, error)

func (f tenantStateReaderFunc) ValidateTenant(_ context.Context, tenantID, _ string) (*quartermasterpb.ValidateTenantResponse, error) {
	return f(tenantID)
}

func TestEndSuspendedTenantNodes(t *testing.T) {
	for _, test := range []struct {
		name  string
		reply func(tenantID string) (*quartermasterpb.ValidateTenantResponse, error)
		ends  bool
	}{
		{name: "suspended", ends: true, reply: func(tenantID string) (*quartermasterpb.ValidateTenantResponse, error) {
			suspended := tenantID == "tenant-suspended"
			return &quartermasterpb.ValidateTenantResponse{Valid: !suspended, IsActive: !suspended, OperatorSuspended: suspended}, nil
		}},
		{name: "billing suspension", reply: func(string) (*quartermasterpb.ValidateTenantResponse, error) {
			return &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, IsSuspended: true}, nil
		}},
		{name: "Quartermaster unavailable", reply: func(string) (*quartermasterpb.ValidateTenantResponse, error) {
			return nil, status.Error(codes.Unavailable, "down")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, _, mock := prepareLiveControlStreams(t, "unused")
			previousConns := registry.conns
			t.Cleanup(func() { registry.conns = previousConns })
			asked := map[string]bool{}
			quartermaster := tenantStateReaderFunc(func(tenantID string) (*quartermasterpb.ValidateTenantResponse, error) {
				asked[tenantID] = true
				return test.reply(tenantID)
			})
			mock.ExpectQuery("ListNodeAdmissionTenants").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-offline").AddRow("tenant-suspended"))
			if test.ends {
				mock.ExpectExec("DeleteTenantNodeAdmissions").WithArgs("tenant-suspended").WillReturnResult(sqlmock.NewResult(0, 1))
			}
			// All nodes are in one cluster.
			registry.conns = map[string]*conn{}
			for nodeID, tenantID := range map[string]string{"edge-suspended": "tenant-suspended", "edge-other": "tenant-other", "edge-platform": "tenant-platform", "edge-unowned": ""} {
				registry.conns[nodeID] = &conn{stream: &mockStream{}, canonicalID: nodeID, clusterID: "cluster-shared", ownerTenantID: tenantID, fence: 1, release: make(chan struct{})}
				if ok, err := store.AcquireConnOwnerFenced(t.Context(), nodeID, "inst-self", "10.0.0.1:9090", 1); err != nil || !ok {
					t.Fatalf("acquire: %v %v", ok, err)
				}
				state.DefaultManager().TouchNode(nodeID, true)
				state.DefaultManager().SetNodePendingReconnect(nodeID, time.Now().Add(time.Hour))
			}
			conns := registeredConns()

			endSuspendedTenantNodes(t.Context(), quartermaster, registry.log)

			for nodeID, c := range conns {
				ended := test.ends && nodeID == "edge-suspended"
				if connIsCurrentlyRegistered(nodeID, c) == ended || c.superseded.Load() != ended {
					t.Errorf("%s: registered=%v retired=%v, want ended=%v", nodeID, connIsCurrentlyRegistered(nodeID, c), c.superseded.Load(), ended)
				}
				if _, pending := state.DefaultManager().NodePendingReconnect(nodeID); pending == ended {
					t.Errorf("%s: restart window kept=%v, want ended=%v", nodeID, pending, ended)
				}
				if owner, err := store.GetConnOwner(t.Context(), nodeID); err != nil || (owner.Fence == 0) != ended {
					t.Errorf("%s: shared owner = %+v, %v, want ended=%v", nodeID, owner, err, ended)
				}
			}
			if asked[""] || (test.ends && !asked["tenant-offline"]) {
				t.Errorf("asked about %v", asked)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Quartermaster is down, and the node has a saved admission.
func TestConnectSavedAdmissionOfInactiveTenant(t *testing.T) {
	const nodeID = "edge-saved"
	grant := &mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a"}
	for _, test := range []struct {
		name      string
		authority func(mock sqlmock.Sqlmock)
		admitted  bool
	}{
		{name: "suspended", authority: func(mock sqlmock.Sqlmock) {
			expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE, grant), time.Now().Add(time.Hour), true)
		}},
		{name: "unreadable", authority: func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(sql.ErrConnDone)
		}},
		{name: "active", admitted: true, authority: func(mock sqlmock.Sqlmock) {
			expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE, grant), time.Now().Add(time.Hour), true)
		}},
		{name: "no authority in this cell", admitted: true, authority: func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(sql.ErrNoRows)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stubFingerprintResolves(t, nodeID, localEntitlementTenant)
			resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
				return nil, status.Error(codes.Unavailable, "down")
			}
			fences := []int64{}
			if test.admitted {
				fences = append(fences, 1)
			}
			_, _, mock := prepareLiveControlStreams(t, nodeID, fences...)
			mock.ExpectQuery("GetNodeAdmissionByFingerprint").WillReturnRows(sqlmock.NewRows([]string{"canonical_node_id", "tenant_id", "cluster_id", "public_key_ed25519", "validated_at", "valid_until"}).
				AddRow(nodeID, localEntitlementTenant, "cluster-a", []byte(controlStreamTestPrivateKey.Public().(ed25519.PublicKey)), time.Now(), time.Now().Add(time.Hour)))
			authority, _ := installLocalEntitlementAuthority(t)
			test.authority(authority)

			machineID := "abababababababababababababababababababababababababababababababab"
			stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
				NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1,
				Fingerprint: &ipcpb.NodeFingerprint{MachineIdSha256: &machineID},
			}}}}}
			if err := (&Server{}).Connect(stream); err != nil {
				t.Errorf("Connect: %v", err)
			}
			refused := false
			for _, msg := range stream.sent {
				refused = refused || msg.GetError().GetCode() == "ENROLLMENT_REQUIRED"
			}
			if refused == test.admitted {
				t.Errorf("refused = %v, want admitted = %v", refused, test.admitted)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}
