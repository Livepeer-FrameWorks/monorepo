package federation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornfed "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn/federation"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
)

// BulkListTimeout is the end-to-end budget for tenant artifact census calls.
// The backing pool must use a ceiling at least this large or its interceptor
// would truncate the operation before this wrapper's deadline.
const BulkListTimeout = 60 * time.Second

// federationContext strips user JWT from the context so the client interceptor
// falls through to the service token for service-to-service federation RPCs.
func federationContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxkeys.KeyJWTToken, "")
}

// callContext bounds one federation call at timeout and tells the pooled
// connection's breaker that timeout is the call's full budget, so expiry of a
// shorter deadline inherited from ctx is not counted against the peer cell.
func (c *FederationClient) callContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(clients.WithCallRPCTimeout(federationContext(ctx), timeout), timeout)
}

// foghornPool is the subset of *foghorn.FoghornPool the federation wrappers
// depend on. Defined as an interface so tests can supply a fake pool; the real
// *foghorn.FoghornPool satisfies it.
type foghornPool interface {
	GetOrCreate(clusterID, addr string) (*foghorn.GRPCClient, error)
}

// FederationClient wraps FoghornPool to provide federation-specific calls.
// Each method fetches (or lazily creates) the GRPCClient for the target
// cluster, then invokes the corresponding FoghornFederation RPC.
type FederationClient struct {
	pool    foghornPool
	logger  logging.Logger
	timeout time.Duration
}

// FederationClientConfig holds dependencies for the federation client.
type FederationClientConfig struct {
	Pool    foghornPool
	Logger  logging.Logger
	Timeout time.Duration // per-call timeout (default 10s)
}

// NewFederationClient creates a new federation client backed by the pool.
func NewFederationClient(cfg FederationClientConfig) *FederationClient {
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	return &FederationClient{
		pool:    cfg.Pool,
		logger:  cfg.Logger,
		timeout: cfg.Timeout,
	}
}

// QueryStream asks a peer cluster whether it has a stream and returns scored candidates.
func (c *FederationClient) QueryStream(ctx context.Context, clusterID, addr string, req *foghornfederationpb.QueryStreamRequest) (*foghornfederationpb.QueryStreamResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().QueryStream(ctx, req)
}

func (c *FederationClient) QueryPlacementCandidates(ctx context.Context, cellID, addr string, req *placementpb.CandidateQuery) (*placementpb.CandidateObservation, error) {
	client, err := c.pool.GetOrCreate(cellID, addr)
	if err != nil {
		return nil, err
	}
	if err := awaitReplicaConnection(ctx, client); err != nil {
		return nil, err
	}
	callOptions := replicaCallOptions(ctx)
	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()
	return foghornfed.For(client).Federation().QueryPlacementCandidates(ctx, req, callOptions...)
}

func (c *FederationClient) PreparePlacement(ctx context.Context, cellID, addr string, req *placementpb.PreparePlacementRequest) (*placementpb.Preparation, error) {
	client, err := c.pool.GetOrCreate(cellID, addr)
	if err != nil {
		return nil, err
	}
	if err := awaitReplicaConnection(ctx, client); err != nil {
		return nil, err
	}
	callOptions := replicaCallOptions(ctx)
	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()
	return foghornfed.For(client).Federation().PreparePlacement(ctx, req, callOptions...)
}

// NotifyOriginPull tells the origin cluster that we intend to pull a stream.
func (c *FederationClient) NotifyOriginPull(ctx context.Context, clusterID, addr string, req *foghornfederationpb.OriginPullNotification) (*foghornfederationpb.OriginPullAck, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}
	if err := awaitReplicaConnection(ctx, client); err != nil {
		return nil, err
	}

	callOptions := replicaCallOptions(ctx)
	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().NotifyOriginPull(ctx, req, callOptions...)
}

type replicaFailFastKey struct{}

// replicaCallOptions makes a call fail fast on a replica whose connection is
// down when another replica is still available to try. The pooled connection
// otherwise waits for readiness until the deadline, which would spend the
// whole budget on a dead replica.
func replicaCallOptions(ctx context.Context) []grpc.CallOption {
	if failFast, ok := ctx.Value(replicaFailFastKey{}).(bool); ok && failFast {
		return []grpc.CallOption{grpc.WaitForReady(false)}
	}
	return nil
}

// replicaConnectBudget bounds how long a replica that another replica backs
// up may take to become connected. A running replica connects well within it;
// a stopped or unreachable one never does, and waiting for it until the hedge
// fires would spend the reserve the next replica needs to answer.
const replicaConnectBudget = time.Second

// awaitReplicaConnection returns once the replica's connection is ready, or
// Unavailable when it cannot connect within replicaConnectBudget, so the call
// moves to the next replica. Only calls that another replica backs up wait
// here; the last replica waits for its connection for the whole deadline.
func awaitReplicaConnection(ctx context.Context, client *foghorn.GRPCClient) error {
	if failFast, ok := ctx.Value(replicaFailFastKey{}).(bool); !ok || !failFast || client == nil || client.Conn() == nil {
		return nil
	}
	return awaitConnReady(ctx, client.Conn(), replicaConnectBudget)
}

// awaitConnReady returns once conn is ready, or Unavailable when it failed or
// did not connect within budget.
func awaitConnReady(ctx context.Context, conn *grpc.ClientConn, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		state := conn.GetState()
		switch state {
		case connectivity.Ready:
			return nil
		case connectivity.Shutdown:
			return status.Error(codes.Unavailable, "replica connection is shut down")
		case connectivity.TransientFailure:
			// The channel reports failure until a reconnect succeeds, so
			// waiting here learns nothing. The reconnect starts now rather
			// than after its backoff, so a replica that is back serves the
			// next call.
			conn.ResetConnectBackoff()
			return status.Error(codes.Unavailable, "replica connection failed")
		case connectivity.Idle:
			conn.Connect()
		}
		if !conn.WaitForStateChange(ctx, state) {
			return status.Errorf(codes.Unavailable, "replica not connected within %s (%s)", budget, state)
		}
	}
}

// minRemoteAttemptBudget is the least remaining budget worth spending on a
// cross-cell call: two transatlantic round trips plus a little server work.
// Below it the call can only fail after using the caller's last moments.
const minRemoteAttemptBudget = 250 * time.Millisecond

// maxHedgeDelay caps how long a replica that has not answered holds the
// call before the next replica is asked as well. A healthy cell answers a
// placement or origin-pull call well inside it.
const maxHedgeDelay = 3 * time.Second

// hedgeDelay is how long an in-flight replica runs alone. The first replica
// gets most of the remaining budget; the rest is the reserve one backup
// attempt needs to complete.
func hedgeDelay(remaining time.Duration) time.Duration {
	reserve := max(remaining/3, minRemoteAttemptBudget)
	return max(min(remaining-reserve, maxHedgeDelay), 0)
}

func remainingBelowFloor(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < minRemoteAttemptBudget
}

type replicaOutcome[T any] struct {
	result T
	addr   string
	err    error
}

// callCellReplicas asks the replicas of one control cell until one answers.
// Every attempt runs under the caller's whole deadline; the budget is never
// divided, so a nested call made by a replica inherits it undivided too. The
// next replica is asked when the in-flight one is Unavailable, when its
// attempt expired while the caller's deadline still runs, or, as a hedge,
// when it has not answered within hedgeDelay. Any other answer, success or
// refusal, is the cell's answer and cancels the attempts still running.
// Callers must make the call idempotent, because two replicas may both act on
// it. The address that answered is returned with the result.
func callCellReplicas[T any](ctx context.Context, addrs []string, call func(context.Context, string) (T, error)) (T, string, error) {
	var zero T
	if len(addrs) == 0 {
		return zero, "", errors.New("control cell has no known replica")
	}
	if err := ctx.Err(); err != nil {
		return zero, "", err
	}
	if remainingBelowFloor(ctx) {
		return zero, "", status.Errorf(codes.DeadlineExceeded, "remaining budget is below the %s cross-cell floor", minRemoteAttemptBudget)
	}
	ctx, cancelAttempts := context.WithCancel(ctx)
	defer cancelAttempts()
	outcomes := make(chan replicaOutcome[T], len(addrs))
	next, inFlight := 0, 0
	launch := func() {
		addr := addrs[next]
		attemptCtx := ctx
		if next < len(addrs)-1 {
			attemptCtx = context.WithValue(ctx, replicaFailFastKey{}, true)
		}
		next++
		inFlight++
		go func() {
			result, err := call(attemptCtx, addr)
			outcomes <- replicaOutcome[T]{result: result, addr: addr, err: err}
		}()
	}
	hedge := time.NewTimer(time.Hour)
	defer hedge.Stop()
	armHedge := func() {
		hedge.Stop()
		if next >= len(addrs) {
			return
		}
		delay := maxHedgeDelay
		if deadline, ok := ctx.Deadline(); ok {
			delay = hedgeDelay(time.Until(deadline))
		}
		hedge.Reset(delay)
	}
	launchNext := func() {
		if next < len(addrs) && !remainingBelowFloor(ctx) {
			launch()
			armHedge()
		}
	}
	launchNext()
	var failures []error
	for inFlight > 0 {
		select {
		case <-hedge.C:
			launchNext()
		case outcome := <-outcomes:
			inFlight--
			if outcome.err == nil {
				return outcome.result, outcome.addr, nil
			}
			failures = append(failures, fmt.Errorf("replica %s: %w", outcome.addr, outcome.err))
			code := status.Code(outcome.err)
			attemptExpired := (code == codes.DeadlineExceeded || errors.Is(outcome.err, context.DeadlineExceeded)) && ctx.Err() == nil
			if code != codes.Unavailable && !attemptExpired {
				return zero, outcome.addr, outcome.err
			}
			launchNext()
		case <-ctx.Done():
			failures = append(failures, ctx.Err())
			return zero, "", errors.Join(failures...)
		}
	}
	return zero, "", errors.Join(failures...)
}

// PrepareArtifact requests a cross-cluster artifact be made available.
func (c *FederationClient) PrepareArtifact(ctx context.Context, clusterID, addr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().PrepareArtifact(ctx, req)
}

// MintStorageURLs asks the storage-cluster Foghorn pool to issue presigned
// PUT URLs against its S3 backing for an upload that this cluster cannot
// mint locally.
func (c *FederationClient) MintStorageURLs(ctx context.Context, clusterID, addr string, req *foghornfederationpb.MintStorageURLsRequest) (*foghornfederationpb.MintStorageURLsResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().MintStorageURLs(ctx, req)
}

// DeleteStorageObjects asks the storage-cluster Foghorn pool to delete an
// artifact's S3 bytes from its local backing. The caller resolves the
// target (s3_key/s3_prefix) from its authoritative row and passes it on
// the wire; the callee validates ownership/tenant/shape and operates on
// exactly the supplied target.
func (c *FederationClient) DeleteStorageObjects(ctx context.Context, clusterID, addr string, req *foghornfederationpb.DeleteStorageObjectsRequest) (*foghornfederationpb.DeleteStorageObjectsResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().DeleteStorageObjects(ctx, req)
}

// CreateRemoteClip requests the origin cluster to create a clip on behalf of this cluster.
func (c *FederationClient) CreateRemoteClip(ctx context.Context, clusterID, addr string, req *foghornfederationpb.RemoteClipRequest) (*foghornfederationpb.RemoteClipResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().CreateRemoteClip(ctx, req)
}

// CreateRemoteDVR requests the origin cluster to start a DVR recording on behalf of this cluster.
func (c *FederationClient) CreateRemoteDVR(ctx context.Context, clusterID, addr string, req *foghornfederationpb.RemoteDVRRequest) (*foghornfederationpb.RemoteDVRResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().CreateRemoteDVR(ctx, req)
}

// ListTenantArtifacts asks a peer cluster for all artifact metadata belonging to a tenant.
func (c *FederationClient) ListTenantArtifacts(ctx context.Context, clusterID, addr string, req *foghornfederationpb.ListTenantArtifactsRequest) (*foghornfederationpb.ListTenantArtifactsResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := c.callContext(ctx, BulkListTimeout)
	defer cancel()

	return foghornfed.For(client).Federation().ListTenantArtifacts(ctx, req)
}

// ForwardArtifactCommand forwards an artifact lifecycle command to a peer cluster.
func (c *FederationClient) ForwardArtifactCommand(ctx context.Context, clusterID, addr string, req *foghornfederationpb.ForwardArtifactCommandRequest) (*foghornfederationpb.ForwardArtifactCommandResponse, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	fedCtx := federationContext(ctx)
	if _, hasDeadline := fedCtx.Deadline(); hasDeadline {
		return foghornfed.For(client).Federation().ForwardArtifactCommand(clients.WithCallRPCTimeout(fedCtx, c.timeout), req)
	}

	ctx, cancel := c.callContext(ctx, c.timeout)
	defer cancel()

	return foghornfed.For(client).Federation().ForwardArtifactCommand(ctx, req)
}

// OpenPeerChannel opens a bidirectional PeerChannel stream to a peer cluster.
// The caller is responsible for sending/receiving PeerMessages on the returned stream.
func (c *FederationClient) OpenPeerChannel(ctx context.Context, clusterID, addr string) (foghornfederationpb.FoghornFederation_PeerChannelClient, error) {
	client, err := c.pool.GetOrCreate(clusterID, addr)
	if err != nil {
		return nil, err
	}

	return foghornfed.For(client).Federation().PeerChannel(federationContext(ctx))
}
