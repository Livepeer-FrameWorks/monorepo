package control

import (
	"context"
	"crypto/ed25519"
	"net"
	"testing"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// captureRegistrationLog returns the entries that carry a registration outcome.
func captureRegistrationLog(t *testing.T) func() []*logrus.Entry {
	t.Helper()
	ensureRegistry(t)
	logger, hook := logrustest.NewNullLogger()
	previous := registry.log
	registry.log = logger
	t.Cleanup(func() { registry.log = previous })
	return func() []*logrus.Entry {
		var outcomes []*logrus.Entry
		for _, entry := range hook.AllEntries() {
			if entry.Message == "Helmsman registered" || entry.Message == "Helmsman registration refused" {
				outcomes = append(outcomes, entry)
			}
		}
		return outcomes
	}
}

func TestRegistrationOutcomeNamesPeerAndIdentityKey(t *testing.T) {
	wantKey := nodeIdentityDigest(controlStreamTestPrivateKey.Public().(ed25519.PublicKey))
	for name, tc := range map[string]struct {
		protocol   int32
		lookup     error
		message    string
		wantKey    string
		wantProven bool
	}{
		"accepted":                 {MinControlProtocolVersion, nil, "Helmsman registered", wantKey, true},
		"refused by control plane": {MinControlProtocolVersion, status.Error(codes.PermissionDenied, "node is evicted or retired"), "Helmsman registration refused", wantKey, true},
		"refused without token":    {MinControlProtocolVersion, status.Error(codes.NotFound, "fingerprint not recognized"), "Helmsman registration refused", wantKey, true},
		"refused before the proof": {MinControlProtocolVersion - 1, nil, "Helmsman registration refused", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			const nodeID = "edge-logged"
			stubFingerprintResolves(t, nodeID, "tenant-a")
			prepareLiveControlStreams(t, nodeID, 1)
			outcomes := captureRegistrationLog(t)
			if tc.lookup != nil {
				resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
					return nil, tc.lookup
				}
			}
			ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("203.0.113.5"), Port: 4433}})
			_ = (&Server{}).Connect(registrationAttempt(&ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: tc.protocol, AppliedConfigSeedVersion: 1}, ctx))

			got := outcomes()
			if len(got) != 1 {
				t.Fatalf("registration logged %d outcomes, want 1", len(got))
			}
			entry := got[0]
			if entry.Message != tc.message {
				t.Errorf("outcome = %q, want %q", entry.Message, tc.message)
			}
			if entry.Data["node_id"] != nodeID || entry.Data["peer_addr"] != "203.0.113.5:4433" {
				t.Errorf("outcome names node %v at %v", entry.Data["node_id"], entry.Data["peer_addr"])
			}
			if entry.Data["identity_key_sha256"] != tc.wantKey || entry.Data["identity_proven"] != tc.wantProven {
				t.Errorf("identity key = %v (proven %v), want %q (proven %v)", entry.Data["identity_key_sha256"], entry.Data["identity_proven"], tc.wantKey, tc.wantProven)
			}
		})
	}
}
