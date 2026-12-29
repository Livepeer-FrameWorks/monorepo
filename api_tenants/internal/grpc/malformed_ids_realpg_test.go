//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
)

func TestQuartermasterMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "quartermaster")
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(append(quartermasterUnaryInterceptors(GRPCServerConfig{
		DB: db, Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(),
		ValidateSession: methodaccess.ValidateSession, Metrics: &ServerMetrics{},
	}), methodaccess.Recover)...))
	quartermaster := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	quartermasterpb.RegisterTenantServiceServer(server, quartermaster)
	quartermasterpb.RegisterBootstrapServiceServer(server, quartermaster)
	quartermasterpb.RegisterNodeServiceServer(server, quartermaster)
	quartermasterpb.RegisterClusterServiceServer(server, quartermaster)
	quartermasterpb.RegisterMeshServiceServer(server, quartermaster)
	quartermasterpb.RegisterServiceRegistryServiceServer(server, quartermaster)
	quartermasterpb.RegisterIngressServiceServer(server, quartermaster)
	erasurepb.RegisterTenantErasureServiceServer(server, quartermaster.tenantErasure())
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}
