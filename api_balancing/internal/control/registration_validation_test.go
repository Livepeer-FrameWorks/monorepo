package control

import (
	"context"
	"crypto/ed25519"
	"net"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/nodeidentity"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type registrationContextStream struct {
	*registerOnceStream
	ctx context.Context
}

func (s *registrationContextStream) Context() context.Context { return s.ctx }

func expectSavedRegistration(mock sqlmock.Sqlmock, nodeID string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT canonical_node_id, tenant_id, cluster_id, public_key_ed25519, validated_at, valid_until")).
		WillReturnRows(sqlmock.NewRows([]string{"canonical_node_id", "tenant_id", "cluster_id", "public_key_ed25519", "validated_at", "valid_until"}).
			AddRow(nodeID, "5eed517e-ba5e-da7a-517e-ba5eda7a0001", "media-a", []byte(controlStreamTestPrivateKey.Public().(ed25519.PublicKey)), time.Now(), time.Now().Add(time.Hour)))
}

func registrationAttempt(register *ipcpb.Register, ctx context.Context) *registrationContextStream {
	return &registrationContextStream{
		registerOnceStream: &registerOnceStream{msgs: []*ipcpb.ControlMessage{{Payload: &ipcpb.ControlMessage_Register{Register: register}}}},
		ctx:                ctx,
	}
}

func TestRegistrationFingerprintFormat(t *testing.T) {
	for _, field := range []string{"machine", "MAC"} {
		for _, format := range []string{"uppercase", "leading space", "trailing space"} {
			for _, enrollment := range []bool{false, true} {
				name := field + "/" + format + "/lookup"
				if enrollment {
					name = field + "/" + format + "/enrollment"
				}
				t.Run(name, func(t *testing.T) {
					const nodeID = "edge-format"
					stubFingerprintResolves(t, nodeID, "unused")
					_, _, mock := prepareLiveControlStreams(t, nodeID, 1)
					resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
						return nil, status.Error(codes.Internal, "lookup failed")
					}
					expectSavedRegistration(mock, nodeID)
					value := strings.Repeat("a", 64)
					switch format {
					case "uppercase":
						value = strings.ToUpper(value)
					case "leading space":
						value = " " + value
					case "trailing space":
						value += " "
					}
					fingerprint := &ipcpb.NodeFingerprint{MachineIdSha256: &value}
					if field == "MAC" {
						fingerprint = &ipcpb.NodeFingerprint{MacsSha256: &value}
					}
					register := &ipcpb.Register{NodeId: nodeID, Fingerprint: fingerprint, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1}
					if enrollment {
						register.EnrollmentToken = "test-token"
					}
					ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("203.0.113.5"), Port: 443}})
					attempt := registrationAttempt(register, ctx)
					if err := (&Server{}).Connect(attempt); status.Code(err) != codes.InvalidArgument {
						t.Errorf("registration = %v, want InvalidArgument", err)
					}
					for _, msg := range attempt.sent {
						if msg.GetPublisherAdmissionSession() != nil || msg.GetConfigSeed() != nil {
							t.Errorf("registration received %T", msg.GetPayload())
						}
					}
				})
			}
		}
	}
}

func TestRegistrationPeerAddress(t *testing.T) {
	for _, ip := range []string{"203.0.113.5", "2001:db8::5"} {
		for _, forwarded := range []string{"", "198.51.100.10", "not-an-address"} {
			t.Run(ip+"/"+forwarded, func(t *testing.T) {
				stubFingerprintResolves(t, "edge-address", "unused")
				prepareLiveControlStreams(t, "edge-address")
				resolveNodeFingerprintFn = func(_ context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
					if req.GetPeerIp() != ip {
						t.Errorf("peer address = %q, want %q", req.GetPeerIp(), ip)
					}
					return nil, status.Error(codes.Unavailable, "unavailable")
				}
				ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 443}})
				if forwarded != "" {
					ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-forwarded-for", forwarded))
				}
				register := &ipcpb.Register{NodeId: "edge-address", ControlProtocolVersion: MinControlProtocolVersion}
				if err := (&Server{}).Connect(registrationAttempt(register, ctx)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestRegistrationAdmissionCapacity(t *testing.T) {
	const nodeID = "edge-capacity"
	useNodeIdentityAuthorityHealth(t)
	stubFingerprintResolves(t, nodeID, "unused")
	_, _, mock := prepareLiveControlStreams(t, nodeID, 1)
	expectSavedRegistration(mock, nodeID)
	started, release := make(chan struct{}, nodeAdmissionControlPlaneConcurrency), make(chan struct{})
	resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		started <- struct{}{}
		<-release
		return nil, status.Error(codes.PermissionDenied, "registration refused")
	}
	register := &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1,
		Fingerprint: &ipcpb.NodeFingerprint{MachineIdSha256: stringPointerForControlTest(strings.Repeat("a", 64))}}
	if err := nodeidentity.SignRegistration(register, controlStreamTestPrivateKey, time.Now()); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer func() { close(release); workers.Wait() }()
	for range nodeAdmissionControlPlaneConcurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_ = (&Server{}).Connect(registrationAttempt(register, context.Background()))
		}()
	}
	for range nodeAdmissionControlPlaneConcurrency {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("registration did not reach the resolver")
		}
	}
	attempt := registrationAttempt(register, context.Background())
	if err := (&Server{}).Connect(attempt); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("registration = %v, want ResourceExhausted", err)
	}
	for _, msg := range attempt.sent {
		if msg.GetPublisherAdmissionSession() != nil || msg.GetConfigSeed() != nil {
			t.Errorf("registration received %T", msg.GetPayload())
		}
	}
}

func TestControlPeerIP(t *testing.T) {
	for addr, want := range map[string]string{
		"203.0.113.5:443":          "203.0.113.5",
		"203.0.113.5":              "203.0.113.5",
		"[2001:db8::5]:443":        "2001:db8::5",
		"[::ffff:203.0.113.5]:443": "203.0.113.5",
		"[fe80::5%eth0]:443":       "fe80::5",
		"edge.example:443":         "",
		"not-an-address":           "",
		"":                         "",
	} {
		if got := controlPeerIP(addr); got != want {
			t.Errorf("address of %q = %q, want %q", addr, got, want)
		}
	}
}

// Full slots say nothing about the authority. Its recent lookups do: one answer
// among failures, or failures that are over, must not count as an outage.
func TestNodeIdentityAuthorityOutage(t *testing.T) {
	now := time.Now()
	for name, test := range map[string]struct {
		answered, failed time.Duration // before now, or 0 for never
		want             bool
	}{
		"no lookups":                   {0, 0, false},
		"only answers":                 {time.Second, 0, false},
		"only failures":                {0, time.Second, true},
		"failures after an old answer": {time.Minute, time.Second, true},
		"failure after a new answer":   {2 * time.Second, time.Second, false},
		"answer after a failure":       {time.Second, 2 * time.Second, false},
		"failures that ended":          {0, time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			health := &nodeIdentityAuthorityHealth{}
			if test.answered > 0 {
				health.record(nil, now.Add(-test.answered))
			}
			if test.failed > 0 {
				health.record(status.Error(codes.Unavailable, "down"), now.Add(-test.failed))
			}
			if got := health.down(now); got != test.want {
				t.Errorf("down = %v, want %v", got, test.want)
			}
		})
	}
}

// With every slot in use during an outage, known nodes still reconnect.
func TestRegistrationDuringOutageWithFullSlots(t *testing.T) {
	const nodeID = "edge-outage"
	stubFingerprintResolves(t, nodeID, "unused")
	_, _, mock := prepareLiveControlStreams(t, nodeID, 1)
	expectSavedRegistration(mock, nodeID)
	useNodeIdentityAuthorityHealth(t).record(status.Error(codes.DeadlineExceeded, "no answer"), time.Now())
	for range nodeAdmissionControlPlaneConcurrency {
		release, ok := acquireNodeAdmissionControlPlaneSlot()
		if !ok {
			t.Fatal("a slot is in use")
		}
		defer release()
	}
	register := &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1,
		Fingerprint: &ipcpb.NodeFingerprint{MachineIdSha256: stringPointerForControlTest(strings.Repeat("a", 64))}}
	if err := (&Server{}).Connect(registrationAttempt(register, context.Background())); err != nil {
		t.Fatalf("registration = %v, want the saved one to be used", err)
	}
	if got := state.DefaultManager().GetNodeState(nodeID); got == nil {
		t.Fatal("the node was not registered")
	}
}

func useNodeIdentityAuthorityHealth(t *testing.T) *nodeIdentityAuthorityHealth {
	t.Helper()
	previous := nodeIdentityAuthority
	nodeIdentityAuthority = &nodeIdentityAuthorityHealth{}
	t.Cleanup(func() { nodeIdentityAuthority = previous })
	return nodeIdentityAuthority
}
