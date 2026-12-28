package control

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

func TestPreRegisterEdgeTelemetryTokenNeedsTheNamedNode(t *testing.T) {
	const lifetime = 12 * time.Hour
	for _, test := range []struct {
		name     string
		owner    *quartermasterpb.NodeOwnerResponse
		ownerErr error
		code     codes.Code
		ttl      time.Duration
		bound    bool
	}{
		{name: "node of another cluster", owner: &quartermasterpb.NodeOwnerResponse{NodeId: "edge-named", ClusterId: "cluster-victim", NodeStatus: "active"}, code: codes.FailedPrecondition},
		{name: "evicted node", owner: &quartermasterpb.NodeOwnerResponse{NodeId: "edge-named", ClusterId: "cluster-own", NodeStatus: "evicted"}, code: codes.PermissionDenied},
		{name: "owner unreadable", ownerErr: status.Error(codes.Unavailable, "down"), code: codes.Unavailable},
		{name: "reinstall of an enrolled node", owner: &quartermasterpb.NodeOwnerResponse{NodeId: "edge-named", ClusterId: "cluster-own", NodeStatus: "active"}, ttl: lifetime},
		{name: "new node", ownerErr: status.Error(codes.NotFound, "Node not found"), ttl: lifetime},
		{name: "address-bound token gets none", ownerErr: status.Error(codes.NotFound, "Node not found"), bound: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := mustGenerateTelemetryTestKey(t)
			der, err := x509.MarshalECPrivateKey(key)
			if err != nil {
				t.Fatal(err)
			}
			useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com", EdgeTelemetryJWTPrivateKeyPEMB64: encodeTelemetryTestPEM("EC PRIVATE KEY", der)})
			setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{Valid: true, Kind: "edge_node", ClusterId: "cluster-own", TenantId: "tenant-own", AddressBound: test.bound})
			previous := getNodeOwnerFn
			t.Cleanup(func() { getNodeOwnerFn = previous })
			getNodeOwnerFn = func(context.Context, string) (*quartermasterpb.NodeOwnerResponse, error) {
				return test.owner, test.ownerErr
			}
			resp, err := (&EdgeProvisioningServer{}).PreRegisterEdge(t.Context(), &foghornpb.PreRegisterEdgeRequest{EnrollmentToken: "bt", PreferredNodeId: "edge-named"})
			if status.Code(err) != test.code {
				t.Fatalf("PreRegisterEdge error = %v, want %s", err, test.code)
			}
			if test.code != codes.OK {
				return
			}
			if test.bound {
				if resp.GetTelemetry() != nil {
					t.Fatal("an address-bound token got a telemetry credential before the machine enrolled")
				}
				return
			}
			claims := &edgeTelemetryClaims{}
			if _, err := jwt.ParseWithClaims(resp.GetTelemetry().GetBearerToken(), claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil }); err != nil {
				t.Fatal(err)
			}
			if got := claims.ExpiresAt.Sub(claims.IssuedAt.Time); got != test.ttl {
				t.Errorf("token lifetime = %s, want %s", got, test.ttl)
			}
		})
	}
}
