package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/nodeidentity"
)

var controlStreamTestPrivateKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x51}, ed25519.SeedSize))

// stubFingerprintResolves makes the Connect handler resolve a node's canonical identity + tenant from its
// fingerprint, so registration reaches the POST-resolution ownership/marker acquisition with an authenticated
// identity (ownership is no longer acquired on the raw, self-asserted id).
func stubFingerprintResolves(t *testing.T, canonical, tenant string) {
	t.Helper()
	prev := resolveNodeFingerprintFn
	resolveNodeFingerprintFn = func(_ context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		wantKey := controlStreamTestPrivateKey.Public().(ed25519.PublicKey)
		if !bytes.Equal(req.GetNodeIdentityPublicKeyEd25519(), wantKey) {
			t.Fatalf("fingerprint resolution omitted the locally verified node identity key")
		}
		return &quartermasterpb.ResolveNodeFingerprintResponse{
			CanonicalNodeId: canonical, TenantId: tenant,
			NodeIdentityPublicKeyEd25519: wantKey,
		}, nil
	}
	previousConsume := consumeNodeIdentityProofFn
	consumeNodeIdentityProofFn = func(context.Context, *ipcpb.Register) error { return nil }
	t.Cleanup(func() {
		resolveNodeFingerprintFn = prev
		consumeNodeIdentityProofFn = previousConsume
	})
}

// registerOnceStream is a fake HelmsmanControl_ConnectServer that yields a single Register message then
// EOF, enough to drive the Connect handler's registration prologue.
type registerOnceStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	msgs          []*ipcpb.ControlMessage
	sent          []*ipcpb.ControlMessage
	idx           int
	beforeRecv    func(int, *ipcpb.ControlMessage)
	afterMessages <-chan struct{}
}

func (s *registerOnceStream) Recv() (*ipcpb.ControlMessage, error) {
	if s.idx >= len(s.msgs) {
		if s.afterMessages != nil {
			<-s.afterMessages
			s.afterMessages = nil
		}
		return nil, io.EOF
	}
	m := s.msgs[s.idx]
	if s.beforeRecv != nil {
		s.beforeRecv(s.idx, m)
	}
	s.idx++
	if register := m.GetRegister(); register != nil && register.GetControlProtocolVersion() >= MinControlProtocolVersion && len(register.GetNodeIdentityProofEd25519()) == 0 {
		if register.GetFingerprint() == nil {
			machineID := strings.Repeat("a", 64)
			register.Fingerprint = &ipcpb.NodeFingerprint{MachineIdSha256: &machineID}
		}
		if err := nodeidentity.SignRegistration(register, controlStreamTestPrivateKey, time.Now()); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (s *registerOnceStream) Send(msg *ipcpb.ControlMessage) error {
	s.sent = append(s.sent, msg)
	return nil
}
func (s *registerOnceStream) Context() context.Context { return context.Background() }

func TestConnectKeylessFingerprintUsesTokenAuthorizedRecoveryPath(t *testing.T) {
	ensureRegistry(t)
	previousResolve := resolveNodeFingerprintFn
	previousBootstrap := bootstrapEdgeNodeFn
	resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		return nil, status.Error(codes.FailedPrecondition, "enrollment_token_required")
	}
	bootstrapCalled := false
	bootstrapEdgeNodeFn = func(_ context.Context, req *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
		bootstrapCalled = true
		if req.GetToken() != "recovery-token" || req.GetHostname() != "edge-legacy" {
			t.Fatalf("unexpected recovery request: %+v", req)
		}
		return nil, status.Error(codes.PermissionDenied, "node identity key does not match enrollment; explicit rotation is required")
	}
	t.Cleanup(func() {
		resolveNodeFingerprintFn = previousResolve
		bootstrapEdgeNodeFn = previousBootstrap
	})

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
			NodeId: "edge-legacy", EnrollmentToken: "recovery-token", ControlProtocolVersion: MinControlProtocolVersion,
		}}},
	}}
	if err := (&Server{}).Connect(stream); err != nil {
		t.Fatalf("Connect returned transport error: %v", err)
	}
	if !bootstrapCalled {
		t.Fatal("keyless fingerprint did not reach token-authorized bootstrap")
	}
	if len(stream.sent) == 0 || stream.sent[len(stream.sent)-1].GetError().GetCode() != "IDENTITY_ROTATION_REQUIRED" {
		t.Fatalf("control errors = %+v, want IDENTITY_ROTATION_REQUIRED", stream.sent)
	}
}

// A registration that LOSES the fenced conn-owner CAS (a strictly-higher fence already owns the node on
// a peer) must be rejected AND must never appear in the dispatchable registry: ownership is won before
// the connection is published, so concurrent command dispatch can never select a superseded connection.
func TestConnectRejectsAndHidesConnectionWhenOwnershipLost(t *testing.T) {
	ensureRegistry(t)
	stubFingerprintResolves(t, "node-x", "tenant-x")

	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))

	// A peer with a HIGHER fence already owns the node in Redis.
	if acquired, err := store.AcquireConnOwnerFenced(context.Background(), "node-x", "inst-peer", "10.0.0.2:9090", 5); err != nil || !acquired {
		t.Fatalf("seed higher-fence owner: acquired=%v err=%v", acquired, err)
	}

	// Fence allocation issues this connection a LOWER fence (2) than the incumbent (5).
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs("node-x").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(2)))

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-x", ControlProtocolVersion: MinControlProtocolVersion}}},
	}}

	srv := &Server{}
	if cerr := srv.Connect(stream); status.Code(cerr) != codes.Aborted {
		t.Fatalf("expected Aborted on lost ownership, got %v", cerr)
	}

	registry.mu.RLock()
	got := registry.conns["node-x"]
	registry.mu.RUnlock()
	if got != nil {
		t.Fatal("connection that lost the fenced ownership race must NOT be dispatch-visible in registry.conns")
	}
}

// A sidecar declaring a control-protocol version BELOW the minimum is rejected at registration with
// FailedPrecondition at the EARLIEST point — before fence allocation, fingerprint authentication, ownership
// acquisition, or registry publication. It mutates no state: the fingerprint resolver fatals if called, and the DB
// mock expects no query, so a fence allocation (SELECT nextval) would surface as Unavailable, not FailedPrecondition.
func TestConnectRejectsSubMinimumProtocolBeforeAnyMutation(t *testing.T) {
	ensureRegistry(t)

	// Authentication (fingerprint resolution) must NOT be reached.
	prevResolve := resolveNodeFingerprintFn
	resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		t.Fatal("fingerprint resolution must not run for a sub-minimum registration")
		return nil, nil
	}
	t.Cleanup(func() { resolveNodeFingerprintFn = prevResolve })

	// No DB mutation (e.g. the fence-allocation nextval) must run: the mock expects no query.
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-old", ControlProtocolVersion: MinControlProtocolVersion - 1}}},
	}}

	srv := &Server{}
	if cerr := srv.Connect(stream); status.Code(cerr) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition for a sub-minimum protocol, got %v", cerr)
	}

	registry.mu.RLock()
	got := registry.conns["node-old"]
	registry.mu.RUnlock()
	if got != nil {
		t.Fatal("a rejected sub-minimum registration must never be published to registry.conns")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("no DB mutation expected for a sub-minimum registration: %v", err)
	}
}

// A registration that WINS conn-owner ownership but then LOSES the fenced takeover-marker CAS (a
// strictly-higher fence won the node's artifact inventory on a peer in the window after acquisition)
// must be rejected with Aborted, must release the ownership it just acquired, and must never appear in
// the dispatchable registry — otherwise a superseded connection would cordon nothing yet still be
// routable.
func TestConnectRejectsWhenTakeoverMarkerSuperseded(t *testing.T) {
	ensureRegistry(t)
	stubFingerprintResolves(t, "node-y", "tenant-y")

	store, mr := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))

	// The Connect handler's RecordNodeArtifactFence publishes through the state DefaultManager's Redis
	// tier: wire it to the SAME miniredis so the marker CAS sees the seeded higher watermark.
	sm := freshStateManager(t)
	if err := sm.EnableRedisSync(context.Background(), store, "inst-self", logging.NewLogger()); err != nil {
		t.Fatalf("EnableRedisSync: %v", err)
	}
	t.Cleanup(func() { sm.Shutdown() })

	// A peer already advanced the shared artifact (fence, seq) watermark to a HIGHER fence (5) for this
	// node. conn_owner is left unseeded, so the LOWER-fence (2) acquisition below still WINS ownership —
	// isolating the marker-CAS loss.
	if err := mr.Set("{test-cluster}:artifacts_wm:node-y", "5-1"); err != nil {
		t.Fatalf("seed higher-fence artifact watermark: %v", err)
	}

	// Fence allocation issues this connection fence 2 (below the incumbent artifact fence 5).
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs("node-y").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(2)))

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-y", ControlProtocolVersion: MinControlProtocolVersion}}},
	}}

	srv := &Server{}
	if cerr := srv.Connect(stream); status.Code(cerr) != codes.Aborted {
		t.Fatalf("expected Aborted on lost takeover marker, got %v", cerr)
	}

	// Not dispatch-visible.
	registry.mu.RLock()
	got := registry.conns["node-y"]
	registry.mu.RUnlock()
	if got != nil {
		t.Fatal("connection that lost the takeover-marker CAS must NOT be in registry.conns")
	}

	// Ownership released: the conn_owner acquired before the marker write must not linger.
	owner, err := store.GetConnOwner(context.Background(), "node-y")
	if err != nil {
		t.Fatalf("GetConnOwner: %v", err)
	}
	if owner.InstanceID != "" {
		t.Fatalf("ownership must be released after a superseded registration, still held by %q", owner.InstanceID)
	}

	// Inventory never became locally ready.
	snap := sm.GetAllNodesSnapshot()
	for _, n := range snap.Nodes {
		if n.NodeID == "node-y" && n.ArtifactInventoryReady {
			t.Fatal("a superseded registration must not lift the artifact readiness cordon")
		}
	}
}

// SECURITY: a connection that asserts an EXISTING node's id but fails to authenticate (no fingerprint
// match, no enrollment token) must be rejected WITHOUT touching that node's ownership or artifact readiness —
// otherwise it could cordon/steal a live node by naming it. Ownership is acquired only post-resolution.
func TestConnectRejectedRegistrationDoesNotStealAssertedNodeOwnership(t *testing.T) {
	ensureRegistry(t)
	sm := freshStateManager(t)
	// Fingerprint does NOT resolve (no match) and no enrollment token is provided → rejected before ownership.
	prevFP := resolveNodeFingerprintFn
	resolveNodeFingerprintFn = func(_ context.Context, _ *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		return nil, nil
	}
	t.Cleanup(func() { resolveNodeFingerprintFn = prevFP })

	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))

	// The legitimate node "victim" is owned by its real connection (fence 3).
	if acquired, err := store.AcquireConnOwnerFenced(context.Background(), "victim", "inst-victim", "10.0.0.9:9090", 3); err != nil || !acquired {
		t.Fatalf("seed victim owner: %v", err)
	}

	// The attacker's connection carries a HIGHER fence (9); ownership is acquired only AFTER identity resolution and
	// enrollment, so a higher fence cannot steal ownership ahead of authentication.
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs("victim").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(9)))

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "victim", ControlProtocolVersion: MinControlProtocolVersion}}},
	}}
	srv := &Server{}
	_ = srv.Connect(stream) // rejected with an ENROLLMENT_REQUIRED control error (returns nil), before ownership

	// The victim's ownership must be INTACT — the rejected registration never acquired it.
	owner, err := store.GetConnOwner(context.Background(), "victim")
	if err != nil {
		t.Fatalf("GetConnOwner: %v", err)
	}
	if owner.InstanceID != "inst-victim" {
		t.Fatalf("a rejected registration must NOT steal the asserted node's ownership; owner is now %q", owner.InstanceID)
	}

	// Nor may it create/mutate the asserted node's connection-info state (BinHost/liveness/routing/DNS): that
	// write is deferred to AFTER authentication, on the canonical id. A pre-resolution write would let an
	// unauthenticated connection perturb a victim node by naming it.
	snap := sm.GetAllNodesSnapshot()
	for _, n := range snap.Nodes {
		if n.NodeID == "victim" {
			t.Fatal("a rejected registration must not write node connection-info state for the asserted id")
		}
	}
}

// SECURITY: a connection that AUTHENTICATES as canonical id A (via fingerprint) but ASSERTS a raw id B it
// does not own must be published ONLY under A — it must NOT retire/replace node B's live registry connection or
// mutate B's state. Only the canonical id is fenced; the raw asserted id is unverified.
func TestConnectAssertingForeignRawIDDoesNotHijackVictim(t *testing.T) {
	isolateSeedVersions(t)
	ensureRegistry(t)
	// The attacker's fingerprint resolves to its OWN canonical id, while it asserts the victim's raw id.
	stubFingerprintResolves(t, "attacker-A", "tenant-a")
	// This security regression test must exercise the real proof verifier and
	// replay fence. The shared helper stubs persistence for tests whose subject
	// is later in registration, but doing so here would bypass the identity
	// property this test claims to prove.
	consumeNodeIdentityProofFn = consumeNodeIdentityProof

	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))
	sm := freshStateManager(t)
	if err := sm.EnableRedisSync(context.Background(), store, "inst-self", logging.NewLogger()); err != nil {
		t.Fatalf("EnableRedisSync: %v", err)
	}
	t.Cleanup(func() { sm.Shutdown() })

	// The VICTIM node "victim" has a live registered connection.
	victimStream := &captureStream{}
	cleanup := SetupTestRegistry("victim", victimStream)
	t.Cleanup(cleanup)

	// The attacker's connection is issued a fresh fence; its canonical id "attacker-A" is unowned, so its
	// registration SUCCEEDS — the test is that success under A does not touch B.
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })
	mock.ExpectExec(`INSERT INTO foghorn.node_admission_proof_nonces`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`DELETE FROM foghorn.node_admission_proof_nonces`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs("attacker-A").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(7)))
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO foghorn.node_config_seeds`).
		WithArgs("attacker-A").
		WillReturnRows(sqlmock.NewRows([]string{"version_counter"}).AddRow(int64(1)))
	mock.ExpectQuery(`SELECT COALESCE\(seed_version, 0\)::bigint AS seed_version, seed_payload`).
		WithArgs("attacker-A").
		WillReturnRows(sqlmock.NewRows([]string{"seed_version", "seed_payload"}))
	mock.ExpectExec(`UPDATE foghorn.node_config_seeds`).
		WithArgs(int64(1), sqlmock.AnyArg(), "attacker-A").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "victim", ControlProtocolVersion: MinControlProtocolVersion}}},
	}}
	srv := &Server{}
	_ = srv.Connect(stream) // succeeds under canonical "attacker-A", then EOFs

	// The victim's connection MUST be intact — the attacker asserting "victim" never retired/replaced it.
	registry.mu.RLock()
	got := registry.conns["victim"]
	registry.mu.RUnlock()
	if got == nil || got.stream != victimStream {
		t.Fatal("a connection asserting a foreign raw id must NOT retire/replace the victim's registered connection")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("registration did not exercise the authenticated canonical path: %v", err)
	}
}

// SECURITY: the ArtifactDeleted DB callback (which removes a node's artifact_nodes placement) must be
// bound to the AUTHENTICATED canonical session id, not the node-asserted payload node_id — otherwise a
// connection could evict a peer's placement by naming it.
func TestArtifactDeletedCallbackUsesAuthenticatedNodeID(t *testing.T) {
	isolateSeedVersions(t)
	ensureRegistry(t)
	stubFingerprintResolves(t, "node-real", "tenant-a")

	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))
	sm := freshStateManager(t)
	if err := sm.EnableRedisSync(context.Background(), store, "inst-self", logging.NewLogger()); err != nil {
		t.Fatalf("EnableRedisSync: %v", err)
	}
	t.Cleanup(func() { sm.Shutdown() })

	got := make(chan *ipcpb.ArtifactDeleted, 1)
	prevH := artifactDeletedHandler
	artifactDeletedHandler = func(_ context.Context, del *ipcpb.ArtifactDeleted) error {
		select {
		case got <- del:
		default:
		}
		return nil
	}
	t.Cleanup(func() { artifactDeletedHandler = prevH })
	rearmed := make(chan struct {
		nodeID string
		fence  int64
	}, 1)
	previousSchedule := scheduleReconnectPushTargetRearmFn
	scheduleReconnectPushTargetRearmFn = func(nodeID string, fence int64, _ string, _ logging.Logger) {
		rearmed <- struct {
			nodeID string
			fence  int64
		}{nodeID: nodeID, fence: fence}
	}
	t.Cleanup(func() { scheduleReconnectPushTargetRearmFn = previousSchedule })

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).
		WithArgs("node-real").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(3)))
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO foghorn.node_config_seeds`).
		WithArgs("node-real").
		WillReturnRows(sqlmock.NewRows([]string{"version_counter"}).AddRow(int64(1)))
	mock.ExpectQuery(`SELECT COALESCE\(seed_version, 0\)::bigint AS seed_version, seed_payload`).
		WithArgs("node-real").
		WillReturnRows(sqlmock.NewRows([]string{"seed_version", "seed_payload"}))
	mock.ExpectExec(`UPDATE foghorn.node_config_seeds`).
		WithArgs(int64(1), sqlmock.AnyArg(), "node-real").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-real", ControlProtocolVersion: RestreamAttemptFenceProtocolMin}}},
		// A FORGED payload node_id — the callback must ignore it in favor of the authenticated session id.
		{SentAt: timestamppb.New(time.UnixMilli(1234)), Payload: &ipcpb.ControlMessage_ArtifactDeleted{ArtifactDeleted: &ipcpb.ArtifactDeleted{ArtifactHash: "h", NodeId: "victim-node", Reason: "evict"}}},
	}}
	srv := &Server{}
	_ = srv.Connect(stream)

	select {
	case deleted := <-got:
		if deleted.GetNodeId() != "node-real" {
			t.Fatalf("callback must receive the authenticated node id, got %q (a forged payload id must not reach the repository)", deleted.GetNodeId())
		}
		if deleted.GetDeletedAtMs() != 1234 {
			t.Fatalf("legacy deletion fence = %d, want envelope time 1234", deleted.GetDeletedAtMs())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("artifact-deleted callback was not invoked")
	}
	select {
	case call := <-rearmed:
		if call.nodeID != "node-real" || call.fence != 3 {
			t.Fatalf("reconnect re-arm call=%+v, want authenticated node and fence", call)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("attempt-capable registration did not schedule reconnect re-arm")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestActivatePushTargetsResultThroughConnectFencesRetiredConnection(t *testing.T) {
	isolateSeedVersions(t)
	for _, test := range []struct {
		name  string
		stale bool
	}{
		{name: "matching connection settles"},
		{name: "retired connection is ignored", stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ensureRegistry(t)
			nodeID := "node-activation-result-current"
			if test.stale {
				nodeID = "node-activation-result-stale"
			}
			stubFingerprintResolves(t, nodeID, "tenant-a")
			// Connect hands the result to a goroutine it does not wait for. Its
			// outcome metric is the last thing that goroutine does, so the test
			// waits for that metric before it returns.
			reconciled := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_restream_reconcile_total", Help: "test"}, []string{"operation", "outcome"})
			previousMetrics := controlMetrics
			controlMetrics = &ControlMetrics{RestreamReconcile: reconciled}
			t.Cleanup(func() { controlMetrics = previousMetrics })
			outcome := "converged"
			if test.stale {
				outcome = "stale_result"
			}

			store, _ := newTestStore(t)
			setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))
			sm := freshStateManager(t)
			if err := sm.EnableRedisSync(context.Background(), store, "inst-self", logging.NewLogger()); err != nil {
				t.Fatalf("EnableRedisSync: %v", err)
			}
			t.Cleanup(func() { sm.Shutdown() })

			mockDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			previousDB := db
			db = mockDB
			t.Cleanup(func() { db = previousDB; mockDB.Close() })
			mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs(nodeID).
				WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(3)))
			mock.ExpectBegin()
			mock.ExpectQuery(`INSERT INTO foghorn.node_config_seeds`).WithArgs(nodeID).
				WillReturnRows(sqlmock.NewRows([]string{"version_counter"}).AddRow(int64(1)))
			mock.ExpectQuery(`SELECT COALESCE\(seed_version, 0\)::bigint AS seed_version, seed_payload`).WithArgs(nodeID).
				WillReturnRows(sqlmock.NewRows([]string{"seed_version", "seed_payload"}))
			mock.ExpectExec(`UPDATE foghorn.node_config_seeds`).WithArgs(int64(1), sqlmock.AnyArg(), nodeID).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			if !test.stale {
				mock.ExpectExec(`UPDATE foghorn.ingest_admission_effects AS effect`).
					WithArgs(int64(3), "generation-a", nodeID, int64(7), "").
					WillReturnResult(sqlmock.NewResult(0, 1))
			}

			called := make(chan struct{}, 1)
			previousHandler := pushTargetActivationResultHandler
			pushTargetActivationResultHandler = func(gotNodeID string, result *ipcpb.ActivatePushTargetsResult) error {
				if gotNodeID != nodeID || result.GetSourceGeneration() != "generation-a" || result.GetTargetRevision() != 7 {
					t.Errorf("activation callback node=%q result=%+v", gotNodeID, result)
				}
				called <- struct{}{}
				return nil
			}
			t.Cleanup(func() { pushTargetActivationResultHandler = previousHandler })

			release := make(chan struct{})
			stream := &registerOnceStream{
				msgs: []*ipcpb.ControlMessage{
					{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: RestreamRevisionFenceProtocolMin}}},
					{Payload: &ipcpb.ControlMessage_ActivatePushTargetsResult{ActivatePushTargetsResult: &ipcpb.ActivatePushTargetsResult{
						StreamName: "live+activation-result", SourceGeneration: "generation-a", TargetRevision: 7, Converged: true,
					}}},
				},
				afterMessages: release,
			}
			if test.stale {
				stream.beforeRecv = func(index int, _ *ipcpb.ControlMessage) {
					if index != 1 {
						return
					}
					registry.mu.Lock()
					registry.conns[nodeID].fence = 4
					registry.mu.Unlock()
				}
			}
			connectDone := make(chan error, 1)
			go func() { connectDone <- (&Server{}).Connect(stream) }()

			if test.stale {
				select {
				case <-called:
					t.Fatal("retired connection reached the activation result handler")
				case <-time.After(200 * time.Millisecond):
				}
			} else {
				select {
				case <-called:
				case <-time.After(2 * time.Second):
					t.Fatal("matching connection did not settle activation result")
				}
				deadline := time.Now().Add(2 * time.Second)
				for mock.ExpectationsWereMet() != nil && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
			close(release)
			select {
			case err := <-connectDone:
				if err != nil {
					t.Fatalf("Connect: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Connect did not finish")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			outcomeDeadline := time.Now().Add(2 * time.Second)
			for testutil.ToFloat64(reconciled.WithLabelValues("activate", outcome)) != 1 {
				if time.Now().After(outcomeDeadline) {
					t.Fatalf("activation result did not end with outcome %q", outcome)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestConnectTerminatesWhenConfigSeedApplyResultCannotBePersisted(t *testing.T) {
	isolateSeedVersions(t)
	ensureRegistry(t)
	const nodeID = "node-configseed-persist-fail"
	stubFingerprintResolves(t, nodeID, "tenant-a")

	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))
	sm := freshStateManager(t)
	if err := sm.EnableRedisSync(context.Background(), store, "inst-self", logging.NewLogger()); err != nil {
		t.Fatalf("EnableRedisSync: %v", err)
	}
	t.Cleanup(func() { sm.Shutdown() })

	previousOwner := getNodeOwnerFn
	getNodeOwnerFn = func(context.Context, string) (*quartermasterpb.NodeOwnerResponse, error) {
		return &quartermasterpb.NodeOwnerResponse{ClusterId: "cluster-1"}, nil
	}
	t.Cleanup(func() { getNodeOwnerFn = previousOwner })

	persistErr := errors.New("database unavailable")
	writer := &recordingConfigSeedApplyAckWriter{err: persistErr}
	previousWriter := configSeedApplyAckWriter
	configSeedApplyAckWriter = writer
	t.Cleanup(func() { configSeedApplyAckWriter = previousWriter })

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previousDB := db
	db = mockDB
	t.Cleanup(func() { db = previousDB; mockDB.Close() })
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs(nodeID).
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(3)))
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO foghorn.node_config_seeds`).
		WithArgs(nodeID).
		WillReturnRows(sqlmock.NewRows([]string{"version_counter"}).AddRow(int64(1)))
	mock.ExpectQuery(`SELECT COALESCE\(seed_version, 0\)::bigint AS seed_version, seed_payload`).
		WithArgs(nodeID).
		WillReturnRows(sqlmock.NewRows([]string{"seed_version", "seed_payload"}))
	mock.ExpectExec(`UPDATE foghorn.node_config_seeds`).
		WithArgs(int64(1), sqlmock.AnyArg(), nodeID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	ack := &ipcpb.ConfigSeedApplyResult{SeedVersion: 1, Success: true}
	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion}}},
		{Payload: &ipcpb.ControlMessage_ConfigSeedApplyResult{ConfigSeedApplyResult: ack}},
	}}

	connectErr := (&Server{}).Connect(stream)
	if status.Code(connectErr) != codes.Unavailable {
		t.Fatalf("Connect error=%v, want Unavailable", connectErr)
	}
	if writer.nodeID != nodeID || writer.clusterID != "cluster-1" || writer.ack != ack {
		t.Fatalf("writer saw node=%q cluster=%q ack=%p", writer.nodeID, writer.clusterID, writer.ack)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupControlDisconnectDoesNotRemoveNewerLocalStream(t *testing.T) {
	currentStream := &captureStream{}
	staleStream := &captureStream{}
	cleanup := SetupTestRegistry("node-1", currentStream)
	t.Cleanup(cleanup)

	cleanupControlDisconnect("node-1", "", staleStream, logging.NewLogger())

	registry.mu.RLock()
	got := registry.conns["node-1"]
	registry.mu.RUnlock()
	if got == nil {
		t.Fatal("current stream was removed by stale cleanup")
	}
	if got.stream != currentStream {
		t.Fatal("stale cleanup replaced the current stream")
	}
}

func TestCleanupControlDisconnectRemovesOnlyCurrentStream(t *testing.T) {
	currentStream := &captureStream{}
	cleanup := SetupTestRegistry("node-1", currentStream)
	t.Cleanup(cleanup)

	cleanupControlDisconnect("node-1", "", currentStream, logging.NewLogger())

	registry.mu.RLock()
	got := registry.conns["node-1"]
	registry.mu.RUnlock()
	if got != nil {
		t.Fatal("current stream was not removed")
	}
}

func TestDrainAcknowledgementFromRetiredConnectionCannotSettleObligation(t *testing.T) {
	prevRegistry := registry
	prevDB := db
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	registry = &Registry{conns: map[string]*conn{
		"node-1": {rawNodeID: "node-1", fence: 12},
	}, log: logging.NewLogger()}
	db = mockDB
	t.Cleanup(func() {
		registry = prevRegistry
		db = prevDB
		mockDB.Close()
	})

	accepted := processDrainStreamResponse(&ipcpb.DrainStreamResponse{
		RuntimeName: "live+stream", SourceGeneration: "generation-new",
	}, NodeSession{RawNodeID: "node-1", Fence: 11}, logging.NewLogger())
	if accepted {
		t.Fatal("retired connection was accepted as the current drain acknowledger")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("retired connection reached the durable drain marker: %v", err)
	}
}

// A registration that passed Connect's entry check before shutdown began, and
// reaches the registry after BeginShutdown's snapshot, is handed off instead of
// published: it would otherwise miss the reconnect window, the going-away
// notice and the release, and its disconnect would mark a healthy node
// unhealthy. The node keeps the reconnect window and redials elsewhere.
func TestRegistrationCrossingShutdownIsHandedOff(t *testing.T) {
	ensureRegistry(t)
	stubFingerprintResolves(t, "node-late", "tenant-late")
	t.Cleanup(func() { shuttingDown.Store(false) })
	resolve := resolveNodeFingerprintFn
	resolveNodeFingerprintFn = func(ctx context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		// Shutdown begins while this registration is resolving its identity.
		shuttingDown.Store(true)
		return resolve(ctx, req)
	}

	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))
	sm := freshStateManager(t)
	if err := sm.EnableRedisSync(context.Background(), store, "inst-self", logging.NewLogger()); err != nil {
		t.Fatalf("EnableRedisSync: %v", err)
	}
	t.Cleanup(func() { sm.Shutdown() })
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() { db = prevDB; mockDB.Close() })
	mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs("node-late").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(3)))

	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-late", ControlProtocolVersion: MinControlProtocolVersion}}},
	}}
	if cerr := (&Server{}).Connect(stream); status.Code(cerr) != codes.Unavailable {
		t.Fatalf("registration crossing shutdown returned %v, want Unavailable", cerr)
	}
	registry.mu.RLock()
	published := registry.conns["node-late"]
	registry.mu.RUnlock()
	if published != nil {
		t.Fatal("a registration that crossed shutdown was published after the handoff snapshot")
	}
	if deadline, ok := sm.NodePendingReconnect("node-late"); !ok || !time.Now().Before(deadline) {
		t.Fatalf("handed-off node has no reconnect window (deadline %v, ok %v): its disconnect would mark it unhealthy", deadline, ok)
	}
	if owner, _ := store.GetConnOwner(context.Background(), "node-late"); owner.InstanceID == "inst-self" {
		t.Fatal("the handed-off registration kept this instance as the node's connection owner")
	}
}

func TestLegacyDrainAcknowledgementStillSettlesAdmission(t *testing.T) {
	previousRegistry, previousDB := registry, db
	mockConn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	registry = &Registry{conns: map[string]*conn{"node-1": {rawNodeID: "node-1", fence: 12}}, log: logging.NewLogger()}
	db = mockConn
	t.Cleanup(func() { registry = previousRegistry; db = previousDB; mockConn.Close() })
	mock.ExpectExec("UPDATE foghorn.ingest_admission_effects").WithArgs("generation", "node-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT tenant_id::text AS tenant_id").WithArgs("node-1", "generation").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))
	accepted := processDrainStreamResponse(&ipcpb.DrainStreamResponse{RuntimeName: "live+stream", SourceGeneration: "generation"}, NodeSession{RawNodeID: "node-1", Fence: 12}, logging.NewLogger())
	if !accepted {
		t.Error("legacy drain acknowledgement stopped settling the existing admission lane")
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// liveControlStream registers once and then stays silent until its context ends.
type liveControlStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	ctx        context.Context
	register   *ipcpb.Register
	mu         sync.Mutex
	registered bool
	sent       []*ipcpb.ControlMessage
	// handled, when set, closes once Connect asks for the message after the
	// Register: Connect has then finished handling the registration.
	handled chan struct{}
}

func (s *liveControlStream) Recv() (*ipcpb.ControlMessage, error) {
	s.mu.Lock()
	first := !s.registered
	s.registered = true
	s.mu.Unlock()
	if first {
		machineID := strings.Repeat("a", 64)
		s.register.Fingerprint = &ipcpb.NodeFingerprint{MachineIdSha256: &machineID}
		if err := nodeidentity.SignRegistration(s.register, controlStreamTestPrivateKey, time.Now()); err != nil {
			return nil, err
		}
		return &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_Register{Register: s.register}}, nil
	}
	s.mu.Lock()
	if s.handled != nil {
		close(s.handled)
		s.handled = nil
	}
	s.mu.Unlock()
	<-s.ctx.Done()
	return nil, io.EOF
}

func (s *liveControlStream) Send(msg *ipcpb.ControlMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, msg)
	return nil
}

func (s *liveControlStream) Context() context.Context { return s.ctx }

func (s *liveControlStream) credentials() (sessions, seeds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, msg := range s.sent {
		if msg.GetPublisherAdmissionSession() != nil {
			sessions++
		}
		if msg.GetConfigSeed() != nil {
			seeds++
		}
	}
	return sessions, seeds
}

// startLiveControlStream runs Connect until the test ends and waits for the node to be registered
// at the given fence. Connect publishes the connection before it records the Register's
// capabilities in node state, so the wait also lasts until Connect asks for the next message.
func startLiveControlStream(t *testing.T, register *ipcpb.Register, canonical string, fence int64) (*liveControlStream, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	handled := make(chan struct{})
	stream := &liveControlStream{ctx: ctx, register: register, handled: handled}
	done, exited := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(exited)
		done <- (&Server{}).Connect(stream)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Error("Connect did not exit with its stream")
		}
	})
	select {
	case <-handled:
	case err := <-done:
		t.Fatalf("Connect ended before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not finish handling the registration")
	}
	if session, ok := currentNodeSession(canonical); !ok || session.Fence != fence {
		t.Fatalf("registered session = %+v (found=%v), want fence %d", session, ok, fence)
	}
	return stream, done
}

// prepareLiveControlStreams wires shared ownership and a database that only issues fences, so each
// registration retains its applied seed.
func prepareLiveControlStreams(t *testing.T, nodeID string, fences ...int64) (*state.RedisStateStore, *miniredis.Miniredis, sqlmock.Sqlmock) {
	t.Helper()
	ensureRegistry(t)
	freshStateManager(t)
	store, redis := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{}))
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.MatchExpectationsInOrder(false)
	previousDB := db
	db = mockDB
	t.Cleanup(func() { db = previousDB; mockDB.Close() })
	for _, fence := range fences {
		mock.ExpectQuery(`INSERT INTO foghorn.node_control_fence_counter`).WithArgs(nodeID).
			WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(fence))
	}
	return store, redis, mock
}

func expectControlStreamEnded(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if status.Code(err) != codes.Aborted {
			t.Fatalf("ended stream returned %v, want Aborted", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the silent control stream stayed open")
	}
}

func TestConnectEndsReplacedSilentStream(t *testing.T) {
	const nodeID = "node-replaced"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	prepareLiveControlStreams(t, nodeID, 1, 2)
	register := func() *ipcpb.Register {
		return &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1}
	}
	_, firstDone := startLiveControlStream(t, register(), nodeID, 1)
	_, secondDone := startLiveControlStream(t, register(), nodeID, 2)

	expectControlStreamEnded(t, firstDone)
	select {
	case err := <-secondDone:
		t.Fatalf("the current stream ended with the replaced one: %v", err)
	default:
	}
	if session, ok := currentNodeSession(nodeID); !ok || session.Fence != 2 {
		t.Fatalf("current session = %+v (found=%v), want fence 2", session, ok)
	}
}

func TestConnectRepeatedRegisterKeepsItsStream(t *testing.T) {
	const nodeID = "node-repeat"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	prepareLiveControlStreams(t, nodeID, 1, 2)
	var msgs []*ipcpb.ControlMessage
	for range 2 {
		msgs = append(msgs, &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
			NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1,
		}}})
	}
	if err := (&Server{}).Connect(&registerOnceStream{msgs: msgs}); err != nil {
		t.Fatalf("repeated registration ended its own stream: %v", err)
	}
}

func TestConnectRefusedIdentityLosesAdmissionAndLiveStream(t *testing.T) {
	const nodeID = "node-refused"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	_, _, mock := prepareLiveControlStreams(t, nodeID, 1)
	mock.ExpectExec(`DELETE FROM foghorn.node_admissions`).WillReturnResult(sqlmock.NewResult(0, 1))
	resolve := resolveNodeFingerprintFn
	var refused atomic.Bool
	resolveNodeFingerprintFn = func(ctx context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		if refused.Load() {
			return nil, status.Error(codes.PermissionDenied, "node is not active")
		}
		return resolve(ctx, req)
	}
	previousBootstrap := bootstrapEdgeNodeFn
	bootstrapCalled := false
	bootstrapEdgeNodeFn = func(context.Context, *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
		bootstrapCalled = true
		return nil, status.Error(codes.Unavailable, "unused")
	}
	t.Cleanup(func() { bootstrapEdgeNodeFn = previousBootstrap })
	_, liveDone := startLiveControlStream(t, &ipcpb.Register{
		NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1,
	}, nodeID, 1)

	refused.Store(true)
	attempt := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
			NodeId: nodeID, EnrollmentToken: "token", ControlProtocolVersion: MinControlProtocolVersion,
		}}},
	}}
	err := (&Server{}).Connect(attempt)
	if bootstrapCalled {
		t.Error("an enrollment token overrode a definite identity refusal")
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("refused registration returned %v, want PermissionDenied", err)
	}
	for _, msg := range attempt.sent {
		if msg.GetConfigSeed() != nil || msg.GetPublisherAdmissionSession() != nil {
			t.Errorf("refused registration received %T", msg.GetPayload())
		}
	}
	expectControlStreamEnded(t, liveDone)
	if _, ok := currentNodeSession(nodeID); ok {
		t.Error("refused identity is still registered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Refusals act on the proven key. The asserted node ID is unverified.
func TestConnectRefusalKeepsStreamOfAssertedNode(t *testing.T) {
	_, _, mock := prepareLiveControlStreams(t, "node-named")
	stream := &captureStream{}
	registry.conns["node-named"] = &conn{stream: stream, rawNodeID: "node-named", canonicalID: "node-named", fence: 1}
	previousResolve := resolveNodeFingerprintFn
	resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		return nil, status.Error(codes.NotFound, "fingerprint not recognized")
	}
	t.Cleanup(func() { resolveNodeFingerprintFn = previousResolve })
	mock.ExpectExec(`DELETE FROM foghorn.node_admissions`).WillReturnResult(sqlmock.NewResult(0, 0))
	attempt := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-named", ControlProtocolVersion: MinControlProtocolVersion}}},
	}}
	if err := (&Server{}).Connect(attempt); err != nil {
		t.Fatal(err)
	}
	if c, ok := currentControlConn("node-named", stream); !ok || c.superseded.Load() {
		t.Fatal("a refused key ended the stream of the node it named")
	}
}

// A different key on a known fingerprint is how token-authorized rotation starts.
func TestConnectKeyMismatchStillReachesTokenRecovery(t *testing.T) {
	_, _, mock := prepareLiveControlStreams(t, "node-rotate")
	previousResolve, previousBootstrap := resolveNodeFingerprintFn, bootstrapEdgeNodeFn
	resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		return nil, status.Error(codes.PermissionDenied, "node identity key does not match enrolled fingerprint")
	}
	called := false
	bootstrapEdgeNodeFn = func(context.Context, *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
		called = true
		return nil, status.Error(codes.Unavailable, "unavailable")
	}
	t.Cleanup(func() { resolveNodeFingerprintFn, bootstrapEdgeNodeFn = previousResolve, previousBootstrap })
	mock.ExpectExec(`DELETE FROM foghorn.node_admissions`).WillReturnResult(sqlmock.NewResult(0, 0))
	attempt := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
			NodeId: "node-rotate", EnrollmentToken: "token", ControlProtocolVersion: MinControlProtocolVersion,
		}}},
	}}
	if err := (&Server{}).Connect(attempt); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("key mismatch did not reach token-authorized recovery")
	}
}

// scriptedControlStream registers once and then delivers the messages the test sends on next.
type scriptedControlStream struct {
	*liveControlStream
	next chan *ipcpb.ControlMessage
}

func (s *scriptedControlStream) Recv() (*ipcpb.ControlMessage, error) {
	s.mu.Lock()
	first := !s.registered
	s.mu.Unlock()
	if first {
		return s.liveControlStream.Recv()
	}
	select {
	case msg := <-s.next:
		return msg, nil
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

// A connected edge whose heartbeats are late keeps sending other control messages on the stream
// that owns it. Its ownership lapsing in Redis would let the lost-node pass end its live sessions
// as node_lost, so any message on the owning stream restores the ownership a heartbeat would.
func TestConnectRestoresLapsedOwnershipOnAnyMessageOfTheOwningStream(t *testing.T) {
	const nodeID = "node-busy"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	store, redis, _ := prepareLiveControlStreams(t, nodeID, 1)
	previousInterval := connOwnerMessageRefreshInterval
	connOwnerMessageRefreshInterval = 0
	t.Cleanup(func() { connOwnerMessageRefreshInterval = previousInterval })

	ctx, cancel := context.WithCancel(context.Background())
	stream := &scriptedControlStream{
		liveControlStream: &liveControlStream{ctx: ctx, register: &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1}},
		next:              make(chan *ipcpb.ControlMessage, 1),
	}
	done := make(chan error, 1)
	go func() { done <- (&Server{}).Connect(stream) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Connect did not exit with its stream")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if session, ok := currentNodeSession(nodeID); ok && session.Fence == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("node was not registered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	redis.FastForward(2 * time.Minute)
	if owner, err := store.GetConnOwner(context.Background(), nodeID); err != nil || owner.InstanceID != "" {
		t.Fatalf("conn_owner after its TTL = %+v (err %v), want it lapsed", owner, err)
	}
	stream.next <- &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DvrStartRequest{DvrStartRequest: &ipcpb.DVRStartRequest{}}}

	deadline = time.Now().Add(2 * time.Second)
	for {
		owner, err := store.GetConnOwner(context.Background(), nodeID)
		if err == nil && owner.InstanceID == "inst-self" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("conn_owner after a message on the owning stream = %+v (err %v), want it restored to inst-self", owner, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
