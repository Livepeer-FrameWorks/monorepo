package control

import (
	"crypto/x509"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Nothing recalls a telemetry token, so the token in a node's ConfigSeed must
// expire soon after the node loses its control connection.
func TestConfigSeedTelemetryTokenExpiresWithinADay(t *testing.T) {
	ensureRegistry(t)
	previousQM, previousNav := quartermasterClient, navigatorClient
	quartermasterClient, navigatorClient = nil, nil
	t.Cleanup(func() { quartermasterClient, navigatorClient = previousQM, previousNav })
	der, err := x509.MarshalECPrivateKey(mustGenerateTelemetryTestKey(t))
	if err != nil {
		t.Fatal(err)
	}
	useFoghornConfig(t, &appconfig.Foghorn{
		PlatformRootDomain: "example.com", EdgeTelemetryJWTPrivateKeyPEMB64: encodeTelemetryTestPEM("EC PRIVATE KEY", der),
	})
	seed, _ := composeConfigSeedCandidate("edge-1", nil, "", ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL, "cluster-1")
	expiry, err := time.Parse(time.RFC3339, seed.GetTelemetry().GetExpiresAt())
	if err != nil {
		t.Fatalf("seed has no telemetry expiry: %v", err)
	}
	if life := time.Until(expiry); life > 24*time.Hour {
		t.Fatalf("the seed's telemetry token lives %s, want at most 24h", life)
	}
}
