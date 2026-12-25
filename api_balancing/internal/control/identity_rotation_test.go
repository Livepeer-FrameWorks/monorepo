package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// A silent stream opened with the old key on another replica does not see the
// rotated registration take the node over when that registration is gone again
// before the replica's next ownership check. The stream could then restore the
// lapsed ownership and receive TLS bundles, so the rotation refuses the old key.
func TestIdentityRotationRefusesReplacedKey(t *testing.T) {
	const nodeID = "node-rotated"
	oldKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x52}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	oldDigest := nodeIdentityDigest(oldKey)

	for name, tc := range map[string]struct {
		saved     bool
		connected bool
	}{
		"key of the saved admission": {saved: true},
		"key of a local stream":      {connected: true},
	} {
		t.Run(name, func(t *testing.T) {
			stubFingerprintResolves(t, nodeID, "tenant-a")
			store, _, mock := prepareLiveControlStreams(t, nodeID, 2)
			resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
				return nil, status.Error(codes.PermissionDenied, nodeIdentityKeyMismatch)
			}
			previousBootstrap := bootstrapEdgeNodeFn
			bootstrapEdgeNodeFn = func(_ context.Context, req *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
				if !req.GetRotateNodeIdentity() {
					t.Error("enrollment did not request a rotation")
				}
				return &quartermasterpb.BootstrapEdgeNodeResponse{NodeId: nodeID, TenantId: "tenant-a", ClusterId: "cluster"}, nil
			}
			t.Cleanup(func() { bootstrapEdgeNodeFn = previousBootstrap })
			admissions := sqlmock.NewRows([]string{"canonical_node_id", "public_key_ed25519"}).AddRow("node-other", []byte("other"))
			if tc.saved {
				admissions.AddRow(nodeID, []byte(oldKey))
			}
			mock.ExpectExec(`DELETE FROM foghorn.node_admissions`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`(?s)SELECT canonical_node_id, public_key_ed25519`).WillReturnRows(admissions)

			oldStream := &captureStream{}
			oldConn := &conn{
				stream: oldStream, rawNodeID: nodeID, canonicalID: nodeID, clusterID: "cluster",
				fence: 1, identityDigest: oldDigest, release: make(chan struct{}),
			}
			if tc.connected {
				registry.conns[nodeID] = oldConn
			}

			rotated := &registerOnceStream{msgs: []*ipcpb.ControlMessage{{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
				NodeId: nodeID, EnrollmentToken: "token", NodeIdentityRotationRequested: true,
				ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1,
			}}}}}
			_ = (&Server{}).Connect(rotated)

			if tc.connected && !oldConn.superseded.Load() {
				t.Error("the local stream of the replaced key stayed open")
			}
			// The replica that holds the old stream restores the ownership.
			registry.conns[nodeID] = &conn{
				stream: oldStream, rawNodeID: nodeID, canonicalID: nodeID, clusterID: "cluster",
				fence: 1, identityDigest: oldDigest, release: make(chan struct{}),
			}
			if owner, err := store.GetConnOwner(t.Context(), nodeID); err != nil || owner.InstanceID != "" {
				t.Fatalf("owner after the rotated stream ended = %+v, %v; want none", owner, err)
			}
			if ok, err := store.AcquireConnOwnerFenced(t.Context(), nodeID, GetInstanceID(), GetAdvertiseAddr(), 1); err != nil || !ok {
				t.Fatalf("restore ownership: %v %v", ok, err)
			}
			_ = SendLocalConfigSeed(nodeID, &ipcpb.ConfigSeed{NodeId: nodeID, TlsBundles: []*ipcpb.TLSCertBundle{{BundleId: "cluster:a", CertPem: "cert", KeyPem: "key"}}})
			if sent := len(oldStream.sent); sent != 0 {
				t.Errorf("the replaced key received %d messages after the rotation", sent)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
			newDigest := nodeIdentityDigest(controlStreamTestPrivateKey.Public().(ed25519.PublicKey))
			if _, refused, err := store.GetConnAuthority(t.Context(), nodeID, newDigest); err != nil || refused {
				t.Errorf("the rotated key is refused = %v, %v", refused, err)
			}
			if _, refused, err := store.GetConnAuthority(t.Context(), "node-other", nodeIdentityDigest([]byte("other"))); err != nil || refused {
				t.Errorf("the key of another node is refused = %v, %v", refused, err)
			}
		})
	}
}
