//go:build schema_verify

package main

import (
	"testing"

	"frameworks/api_dns/internal/logic"
	"frameworks/api_dns/internal/store"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"google.golang.org/grpc"
)

func TestNavigatorMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	certificates := logic.NewCertManager(store.NewStore(rejected.Open(t, "navigator"), nil))
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(
		middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
			ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(), ValidateSession: methodaccess.ValidateSession,
		}),
		middleware.TenantIDFormatInterceptor(), methodaccess.Recover))
	dnspb.RegisterNavigatorServiceServer(server, &NavigatorServer{
		CertManager: certificates, ApplyResultRecorder: certificates, TenantClusters: certificates, Logger: logging.NewLogger(),
	})
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}
