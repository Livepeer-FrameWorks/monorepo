package control

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// serveAssignments points the served-cluster refresh at a Quartermaster stub.
func serveAssignments(t *testing.T, registry *peerAssignmentRegistry) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	quartermasterpb.RegisterServiceRegistryServiceServer(server, registry)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := qmclient.NewGRPCClient(qmclient.GRPCConfig{
		GRPCAddr: listener.Addr().String(), AllowInsecure: true,
		Logger: logging.NewLogger(), ServiceToken: "assignment-test", Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	prevClient := servedClustersClient.Swap(client)
	t.Cleanup(func() { servedClustersClient.Store(prevClient) })
}

// enrollAgainstQuartermaster drives one Register with an enrollment token. Bootstrap behaves like
// Quartermaster: a token bound to a cluster absent from the request's served set is refused, a
// served one is answered with Unavailable so the handler stops before admission.
func enrollAgainstQuartermaster(t *testing.T, tokenCluster string) (requests [][]string, sent []*ipcpb.ControlMessage) {
	t.Helper()
	previousResolve, previousBootstrap := resolveNodeFingerprintFn, bootstrapEdgeNodeFn
	resolveNodeFingerprintFn = func(context.Context, *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
		return nil, status.Error(codes.FailedPrecondition, "enrollment_token_required")
	}
	var mu sync.Mutex
	bootstrapEdgeNodeFn = func(_ context.Context, req *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
		mu.Lock()
		requests = append(requests, slices.Clone(req.GetServedClusterIds()))
		mu.Unlock()
		if !slices.Contains(req.GetServedClusterIds(), tokenCluster) {
			return nil, status.Errorf(codes.PermissionDenied, "token is bound to cluster %s, not served by this instance", tokenCluster)
		}
		return nil, status.Error(codes.Unavailable, "admission not under test")
	}
	t.Cleanup(func() { resolveNodeFingerprintFn, bootstrapEdgeNodeFn = previousResolve, previousBootstrap })
	stream := &registerOnceStream{msgs: []*ipcpb.ControlMessage{
		{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{
			NodeId: "edge-private", EnrollmentToken: "private-token", ControlProtocolVersion: MinControlProtocolVersion,
		}}},
	}}
	if err := (&Server{}).Connect(stream); err != nil {
		t.Fatalf("Connect returned transport error: %v", err)
	}
	return requests, stream.sent
}

func useLocalCluster(t *testing.T, id string) {
	t.Helper()
	prevLocal := localClusterID
	localClusterID = id
	t.Cleanup(func() { localClusterID = prevLocal })
}

func resetEnrollmentServedRefresh(t *testing.T) {
	t.Helper()
	enrollmentServedRefresh.mu.Lock()
	prev := enrollmentServedRefresh.last
	enrollmentServedRefresh.last = time.Time{}
	enrollmentServedRefresh.mu.Unlock()
	t.Cleanup(func() {
		enrollmentServedRefresh.mu.Lock()
		enrollmentServedRefresh.last = prev
		enrollmentServedRefresh.mu.Unlock()
	})
}

// Quartermaster commits a private cluster's Foghorn assignments together with its first enrollment
// token. The served snapshot this Foghorn sends with the bootstrap request is refreshed on a timer and
// can predate the cluster; Quartermaster's refusal of a valid token for that reason must make the
// Foghorn re-read its assignments and retry, not turn the edge away until the next periodic refresh.
func TestEnrollmentRefreshesServedClustersWhenTokenClusterIsNewlyAssigned(t *testing.T) {
	ensureRegistry(t)
	resetServedClusters(t)
	resetEnrollmentServedRefresh(t)
	setInstanceID(t, "foghorn-a")
	useLocalCluster(t, "cell-a")
	servedClusters.Load().Store("cell-a", true)
	assignments := &peerAssignmentRegistry{}
	assignments.privateAssigned.Store(true)
	serveAssignments(t, assignments)

	requests, sent := enrollAgainstQuartermaster(t, "private-a")

	if len(requests) == 0 || !slices.Contains(requests[len(requests)-1], "private-a") {
		t.Fatalf("enrollment for a cluster Quartermaster assigned to this Foghorn was refused against a stale served set: requests=%v quartermaster_assignment_reads=%d",
			requests, assignments.calls.Load())
	}
	for _, msg := range sent {
		if msg.GetError().GetCode() == "ENROLLMENT_FAILED" {
			t.Fatalf("edge was told its valid token is invalid: %+v", msg.GetError())
		}
	}
	if !isServedCluster("private-a") {
		t.Fatal("served set does not include the cluster the edge enrolled into")
	}
}

// A token for a cluster another Foghorn serves stays refused, and repeated attempts within the
// refresh interval read Quartermaster's assignments at most once.
func TestEnrollmentForUnservedClusterRefreshesAtMostOncePerInterval(t *testing.T) {
	ensureRegistry(t)
	resetServedClusters(t)
	resetEnrollmentServedRefresh(t)
	setInstanceID(t, "foghorn-a")
	useLocalCluster(t, "cell-a")
	servedClusters.Load().Store("cell-a", true)
	assignments := &peerAssignmentRegistry{}
	serveAssignments(t, assignments)

	for range 5 {
		requests, sent := enrollAgainstQuartermaster(t, "foreign-b")
		if len(requests) != 1 {
			t.Fatalf("unchanged served set was retried: requests=%v", requests)
		}
		if len(sent) == 0 || sent[len(sent)-1].GetError().GetCode() != "ENROLLMENT_FAILED" {
			t.Fatalf("token for another Foghorn's cluster was not refused: %+v", sent)
		}
	}
	if got := assignments.calls.Load(); got != 1 {
		t.Fatalf("refused enrollments read Quartermaster assignments %d times, want 1", got)
	}
	if isServedCluster("foreign-b") {
		t.Fatal("a refused token conferred an assignment")
	}
}
