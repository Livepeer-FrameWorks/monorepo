//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestCommodoreMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "commodore")
	cfg := CommodoreServerConfig{
		DB: db, Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(),
		FieldEncryptionKey: []byte("0123456789abcdef0123456789abcdef"), FieldEncryptionKeyID: "test",
	}
	commodore := NewCommodoreServer(cfg)
	authCfg := commodoreAuthConfig(cfg, commodore)
	authCfg.ValidateSession = methodaccess.ValidateSession
	interceptors := commodoreAccessInterceptors(cfg, commodore)
	interceptors[0] = middleware.GRPCAuthInterceptor(authCfg)
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(append(interceptors, methodaccess.Recover)...))
	registerCommodoreServices(server, commodore)
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected, Requests: []map[string]proto.Message{commodoreRequests()}})
}
