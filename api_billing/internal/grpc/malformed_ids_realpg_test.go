//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
)

func TestPurserMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "purser")
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(append(purserUnaryInterceptors(GRPCServerConfig{
		DB: db, Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(),
		ValidateSession: methodaccess.ValidateSession, TenantStates: new(tenantstatetest.Reader).Guard(),
	}), methodaccess.Recover)...))
	registerPurserServices(server, &PurserServer{db: db, logger: logging.NewLogger()})
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}
