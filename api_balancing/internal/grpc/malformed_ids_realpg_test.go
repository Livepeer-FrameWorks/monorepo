//go:build schema_verify

package grpc

import (
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
)

func TestFoghornMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "foghorn")
	t.Cleanup(control.SetupTestRegistry("", nil))
	previousSource := streamSourceForTenant
	streamSourceForTenant = func(string, string) (string, string, bool) { return "source-node", "https://source.example.com", true }
	t.Cleanup(func() { streamSourceForTenant = previousSource })
	cfg := methodAccessServerConfig(t)
	cfg.InternalRegistrars = []control.ServiceRegistrar{
		NewFoghornGRPCServer(db, cfg.Logger, nil, nil, nil, nil, nil, nil).RegisterServices,
		federation.NewFederationServer(federation.FederationServerConfig{Logger: cfg.Logger, DB: db}).RegisterServices,
		NewRelayServer(cfg.Logger).RegisterServices,
	}
	server, err := control.BuildInternalGRPCServer(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}
