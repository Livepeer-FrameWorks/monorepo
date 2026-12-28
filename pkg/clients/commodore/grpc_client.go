package commodore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const DefaultServerName = "commodore.internal"

// GRPCClient is the gRPC client for Commodore
type GRPCClient struct {
	conn         *grpc.ClientConn
	internal     commodorepb.InternalServiceClient
	stream       commodorepb.StreamServiceClient
	streamKey    commodorepb.StreamKeyServiceClient
	user         commodorepb.UserServiceClient
	developer    commodorepb.DeveloperServiceClient
	clip         commodorepb.ClipServiceClient
	dvr          commodorepb.DVRServiceClient
	viewer       commodorepb.ViewerServiceClient
	vod          commodorepb.VodServiceClient
	nodeMgmt     commodorepb.NodeManagementServiceClient
	pushTarget   commodorepb.PushTargetServiceClient
	playbackAuth commodorepb.PlaybackAccessControlServiceClient
	logger       logging.Logger
	cache        *cache.Cache
}

// GRPCConfig represents the configuration for the gRPC client
type GRPCConfig struct {
	// GRPCAddr is the gRPC server address (host:port, no scheme), or a
	// comma-separated list of replica addresses. RPCs are balanced across
	// every healthy replica (grpcutil.ReplicaTarget).
	GRPCAddr string
	// Timeout for gRPC calls
	Timeout time.Duration
	// Logger for the client
	Logger logging.Logger
	// Cache for caching responses
	Cache *cache.Cache
	// ServiceToken for service-to-service authentication (fallback when no user JWT)
	ServiceToken string
	// DelegatedJWTSecret mints a fresh API-token assertion for each RPC attempt.
	DelegatedJWTSecret []byte
	// TLS configuration for the gRPC connection.
	AllowInsecure bool
	CACertFile    string
	CACertPEM     string
	ServerName    string
}

type serviceAuthContextKey struct{}

func withServiceAuth(ctx context.Context) context.Context {
	return context.WithValue(ctx, serviceAuthContextKey{}, struct{}{})
}

// timeoutInterceptor bounds every call at the configured timeout.
//
// Calls dial with WaitForReady(true), so without a deadline an unreachable
// Commodore parks a caller without a deadline indefinitely. The SDK maximum
// bounds such callers; publisher admission supplies its own shorter lifetime.
//
// The effective deadline is the sooner of the caller's and the configured
// maximum: a caller may ask for less time, never more.
func timeoutInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if timeout <= 0 {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// authInterceptor propagates authentication to gRPC metadata.
// This reads user_id, tenant_id, and jwt_token from the Go context (set by Gateway middleware)
// and adds them to outgoing gRPC metadata for downstream services.
// If no user JWT is available, it falls back to the service token for service-to-service calls.
func authInterceptor(serviceToken string, delegatedJWTSecret ...[]byte) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		forceServiceAuth := ctx.Value(serviceAuthContextKey{}) != nil
		if forceServiceAuth && serviceToken == "" {
			return status.Error(codes.Unauthenticated, "service token not configured")
		}
		// Preserve unrelated outgoing metadata, then replace authentication fields
		// from the validated Go context. Joining would retain a stale credential
		// alongside the delegated assertion and make server-side selection depend
		// on metadata ordering.
		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Delete("x-user-id")
		md.Delete("x-tenant-id")
		clientInfo := ctxkeys.GetAuthClientMetadata(ctx)
		if clientInfo.IP == "" {
			clientInfo.IP = ctxkeys.GetClientIP(ctx)
		}
		for key, value := range map[string]string{
			"x-client-ip": clientInfo.IP, "x-client-user-agent-bin": clientInfo.UserAgent,
			"x-device-label-bin": clientInfo.DeviceLabel, "x-client-version-bin": clientInfo.Version,
		} {
			md.Delete(key)
			if value != "" {
				md.Set(key, value)
			}
		}
		for _, key := range []string{"x-client-user-agent", "x-device-label", "x-client-version"} {
			md.Delete(key)
		}

		if userID := ctxkeys.GetUserID(ctx); userID != "" && !forceServiceAuth {
			md.Set("x-user-id", userID)
		}
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" && !forceServiceAuth {
			md.Set("x-tenant-id", tenantID)
		}
		if ctxkeys.IsDemoMode(ctx) {
			md.Set("x-demo-mode", "true")
		}

		// API-token calls use an audience-bound assertion minted by Gateway. This
		// keeps delegated credentials distinguishable from interactive sessions
		// at Commodore's authorization boundary.
		var signingSecret []byte
		if len(delegatedJWTSecret) != 0 {
			signingSecret = delegatedJWTSecret[0]
		}
		if forceServiceAuth {
			md.Set("authorization", "Bearer "+serviceToken)
		} else {
			delegatedToken, err := clients.DelegatedJWTForRPC(ctx, "commodore", signingSecret)
			if err != nil {
				return fmt.Errorf("mint Commodore API-token delegation: %w", err)
			}
			if delegatedToken != "" {
				md.Set("authorization", "Bearer "+delegatedToken)
			} else if jwtToken := ctxkeys.GetJWTToken(ctx); jwtToken != "" {
				md.Set("authorization", "Bearer "+jwtToken)
			} else if serviceToken != "" {
				md.Set("authorization", "Bearer "+serviceToken)
			}
		}

		// Forward X-PAYMENT header for x402 settlement (viewer-pays flows)
		if xPayment, ok := ctx.Value(ctxkeys.KeyXPayment).(string); ok && xPayment != "" {
			md.Set("x-payment", xPayment)
		}

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// NewGRPCClient creates a new gRPC client for Commodore
func NewGRPCClient(config GRPCConfig) (*GRPCClient, error) {
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}

	tlsCfg := grpcutil.ClientTLSConfig{
		CACertFile:        config.CACertFile,
		CACertPEM:         config.CACertPEM,
		ServerName:        config.ServerName,
		DefaultServerName: DefaultServerName,
		AllowInsecure:     config.AllowInsecure,
	}
	transport, err := grpcutil.ClientTLS(tlsCfg, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Commodore gRPC TLS: %w", err)
	}

	// Connect to gRPC server with auth interceptor for user context and service token fallback
	target, opts := grpcutil.ReplicaTarget(config.GRPCAddr)
	opts = append(opts,
		transport,
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithChainUnaryInterceptor(
			clients.MediaRequestObserverInterceptor("commodore"),
			timeoutInterceptor(config.Timeout),
			clients.FailsafeUnaryInterceptor("commodore", config.Logger, clients.WithRPCTimeout(config.Timeout)),
			authInterceptor(config.ServiceToken, config.DelegatedJWTSecret),
		),
	)
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Commodore gRPC: %w", err)
	}

	return &GRPCClient{
		conn:         conn,
		internal:     commodorepb.NewInternalServiceClient(conn),
		stream:       commodorepb.NewStreamServiceClient(conn),
		streamKey:    commodorepb.NewStreamKeyServiceClient(conn),
		user:         commodorepb.NewUserServiceClient(conn),
		developer:    commodorepb.NewDeveloperServiceClient(conn),
		clip:         commodorepb.NewClipServiceClient(conn),
		dvr:          commodorepb.NewDVRServiceClient(conn),
		viewer:       commodorepb.NewViewerServiceClient(conn),
		vod:          commodorepb.NewVodServiceClient(conn),
		nodeMgmt:     commodorepb.NewNodeManagementServiceClient(conn),
		pushTarget:   commodorepb.NewPushTargetServiceClient(conn),
		playbackAuth: commodorepb.NewPlaybackAccessControlServiceClient(conn),
		logger:       config.Logger,
		cache:        config.Cache,
	}, nil
}

// Close closes the gRPC connection
func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// InvalidateTenantCacheKeys removes tenant-scoped Commodore resolver entries.
func (c *GRPCClient) InvalidateTenantCacheKeys(tenantID string) {
	if c.cache == nil || tenantID == "" {
		return
	}
	for _, entry := range c.cache.Snapshot() {
		// Globally keyed negative internal-name entries carry no response tenant
		// to match. Any tenant authority change may make one newly resolvable, so
		// evict these bounded negatives conservatively.
		matchesGlobalNegative := entry.Negative && strings.HasPrefix(entry.Key, "commodore:internal:")
		matchesResolvedInternalName := false
		if resolved, ok := entry.Value.(*commodorepb.ResolveInternalNameResponse); ok {
			matchesResolvedInternalName = resolved.GetTenantId() == tenantID
		}
		matchesValidatedStreamKey := false
		if validated, ok := entry.Value.(*commodorepb.ValidateStreamKeyResponse); ok {
			matchesValidatedStreamKey = validated.GetTenantId() == tenantID
		}
		if strings.HasPrefix(entry.Key, tenantID+":") || matchesGlobalNegative || matchesResolvedInternalName || matchesValidatedStreamKey {
			c.cache.Delete(entry.Key)
		}
	}
}

func buildValidateStreamKeyCacheKey(streamKey, clusterID string) string {
	cacheKey := "commodore:validate:" + streamKey
	if clusterID == "" {
		return cacheKey
	}
	return cacheKey + ":cluster:" + clusterID
}

func buildCheckStreamKeyCacheKey(streamKey, tenantID string) string {
	if tenantID = strings.TrimSpace(tenantID); tenantID != "" {
		return tenantID + ":commodore:check-stream-key:" + streamKey
	}
	return buildValidateStreamKeyCacheKey(streamKey, "")
}

// ============================================================================
// INTERNAL SERVICE OPERATIONS (Foghorn, Sidecar → Commodore)
// ============================================================================

// RequestMediaAuthorityRefresh hands one durable source outbox event to
// Commodore. Accepted=false is an idempotent duplicate and remains success.
func (c *GRPCClient) RequestMediaAuthorityRefresh(ctx context.Context, sourceService, sourceEventID, tenantID, reason string) (*commodorepb.RequestMediaAuthorityRefreshResponse, error) {
	return c.internal.RequestMediaAuthorityRefresh(withServiceAuth(ctx), &commodorepb.RequestMediaAuthorityRefreshRequest{
		SourceService: sourceService,
		SourceEventId: sourceEventID,
		TenantId:      tenantID,
		Reason:        reason,
	})
}

// RequestMediaAuthorityReplayIfDrifted is the replay of a cell that knows what
// it holds. Commodore requeues nothing when the summary matches what it has on
// record as acknowledged by the cell.
func (c *GRPCClient) RequestMediaAuthorityReplayIfDrifted(ctx context.Context, req *commodorepb.RequestMediaAuthorityReplayRequest) (*commodorepb.RequestMediaAuthorityReplayResponse, error) {
	return c.internal.RequestMediaAuthorityReplay(ctx, req)
}

// FetchMediaAuthority returns current object and tenant envelopes for this cell,
// compiling them when the current pair is missing or expired.
func (c *GRPCClient) FetchMediaAuthority(ctx context.Context, req *commodorepb.FetchMediaAuthorityRequest) (*commodorepb.FetchMediaAuthorityResponse, error) {
	return c.internal.FetchMediaAuthority(ctx, req)
}

// ReportMediaAuthorityUse reports the authorities this cell decided on.
func (c *GRPCClient) ReportMediaAuthorityUse(ctx context.Context, controlCellID string, uses []*commodorepb.MediaAuthorityUse) error {
	_, err := c.internal.ReportMediaAuthorityUse(ctx, &commodorepb.ReportMediaAuthorityUseRequest{ControlCellId: controlCellID, Uses: uses})
	return err
}

// ReportMediaCellPlacementCapability asks Commodore to record this cell's
// placement capability now. Commodore reads the attestation back from the cell;
// Unimplemented means a Commodore release without the report.
func (c *GRPCClient) ReportMediaCellPlacementCapability(ctx context.Context, controlCellID string) error {
	_, err := c.internal.ReportMediaCellPlacementCapability(ctx, &commodorepb.ReportMediaCellPlacementCapabilityRequest{ControlCellId: controlCellID})
	return err
}

// ValidateStreamKey checks a stream key and takes NO placement claim — the
// GraphQL and MCP key checks, which only ask whether a key is usable.
//
// Claiming placement is ValidateStreamKeyForClaim, deliberately a separate
// call: naming a cluster is what claims, and a claim needs an owner, so the two
// arguments are not independently optional.
func (c *GRPCClient) ValidateStreamKey(ctx context.Context, streamKey string) (*commodorepb.ValidateStreamKeyResponse, error) {
	tenantID := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
	if tenantID == "" {
		return nil, status.Error(codes.Unauthenticated, "tenant-scoped stream-key validation requires tenant identity")
	}
	cacheKey := buildCheckStreamKeyCacheKey(streamKey, tenantID)
	req := &commodorepb.ValidateStreamKeyRequest{StreamKey: streamKey}
	resp, err := c.internal.CheckStreamKey(ctx, req)
	if status.Code(err) == codes.Unimplemented {
		// An older Commodore has no tenant-scoped key-check surface. Retrying its
		// tenant-unaware RPC with a service credential would turn this user request
		// into a cross-tenant stream-key oracle during a rolling upgrade.
		if c.logger != nil {
			c.logger.WithField("rpc", "CheckStreamKey").Warn("Commodore is too old for tenant-scoped stream-key validation")
		}
		if c.cache != nil {
			c.cache.Delete(cacheKey)
		}
		return nil, status.Error(codes.Unavailable, "tenant-scoped stream-key validation unavailable during rolling upgrade")
	}
	if err == nil && c.cache != nil && resp != nil && resp.GetValid() {
		c.cache.SetDefault(cacheKey, proto.CloneOf(resp))
		return resp, nil
	}
	if isStreamKeyCacheFallbackError(err) && c.cache != nil {
		if cached, ok := c.cache.Peek(cacheKey); ok {
			if cachedResp, ok := cached.(*commodorepb.ValidateStreamKeyResponse); ok && cachedResp.GetValid() {
				return cachedResp, nil
			}
		}
	}
	return resp, err
}

// ValidateStreamKeyAsService is the explicit cross-tenant discovery surface
// used only by trusted ingest and settlement paths before a tenant is known.
func (c *GRPCClient) ValidateStreamKeyAsService(ctx context.Context, streamKey string) (*commodorepb.ValidateStreamKeyResponse, error) {
	cacheKey := buildValidateStreamKeyCacheKey(streamKey, "")
	resp, err := c.internal.ValidateStreamKey(withServiceAuth(ctx), &commodorepb.ValidateStreamKeyRequest{StreamKey: streamKey})
	if err == nil && c.cache != nil && resp != nil && resp.GetValid() {
		c.cache.SetDefault(cacheKey, proto.CloneOf(resp))
		return resp, nil
	}
	if isStreamKeyCacheFallbackError(err) && c.cache != nil {
		if cached, ok := c.cache.Peek(cacheKey); ok {
			if cachedResp, ok := cached.(*commodorepb.ValidateStreamKeyResponse); ok && cachedResp.GetValid() {
				return cachedResp, nil
			}
		}
	}
	return resp, err
}

func isStreamKeyCacheFallbackError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return true
	default:
		return false
	}
}

// ValidateStreamKeyForClaim validates and claims ingest placement in cid for the
// publisher connection named by claimToken, which becomes the claim's owner and
// is what a later release must prove (see ValidateStreamKeyRequest.claim_token).
func (c *GRPCClient) ValidateStreamKeyForClaim(ctx context.Context, streamKey, cid, claimToken string) (*commodorepb.ValidateStreamKeyResponse, error) {
	cacheKey := buildValidateStreamKeyCacheKey(streamKey, cid)
	resp, err := c.internal.ValidateStreamKey(withServiceAuth(ctx), &commodorepb.ValidateStreamKeyRequest{
		StreamKey:  streamKey,
		ClusterId:  cid,
		ClaimToken: claimToken,
	})
	if err == nil {
		if c.cache != nil && resp != nil && resp.GetValid() {
			// Cache the admission, never the claim: claim_acquired describes one
			// specific call's effect on the placement row, and replaying it later
			// would tell a caller it owns a claim nothing took.
			if cached, ok := proto.Clone(resp).(*commodorepb.ValidateStreamKeyResponse); ok {
				cached.ClaimAcquired = false
				c.cache.SetDefault(cacheKey, cached)
			}
		}
		return resp, nil
	}

	// A claim-taking admission must fail closed when Commodore is unreachable: cached validation can
	// prove the key was once valid, but cannot serialize placement against another cell. Plain
	// non-claiming validation may still use the bounded cache.
	if strings.TrimSpace(cid) == "" && strings.TrimSpace(claimToken) == "" && c.cache != nil {
		if cached, ok := c.cache.Peek(cacheKey); ok {
			if cachedResp, ok := cached.(*commodorepb.ValidateStreamKeyResponse); ok && cachedResp.GetValid() {
				return cachedResp, nil
			}
		}
	}

	return nil, err
}

// ListManagedStreams returns every mist_native always_on stream eligible to
// run on the requested cluster. Foghorn's managed-stream reconciler calls
// this each tick to build desired state; per-stream admission + cache writes
// then go through ResolveStreamContext below.
func (c *GRPCClient) ListManagedStreams(ctx context.Context, clusterID string) (*commodorepb.ListManagedStreamsResponse, error) {
	return c.internal.ListManagedStreams(withServiceAuth(ctx), &commodorepb.ListManagedStreamsRequest{ClusterId: clusterID})
}

// ListStreamMonitoring returns a tenant's streams with their per-stream Skipper
// monitoring toggle. Called by Skipper each heartbeat cycle. Skipper keys its
// monitored set and scoped Periscope reads on the public stream_id UUID;
// internal_name is for logging only.
func (c *GRPCClient) ListStreamMonitoring(ctx context.Context, tenantID string) (*commodorepb.ListStreamMonitoringResponse, error) {
	return c.internal.ListStreamMonitoring(withServiceAuth(ctx), &commodorepb.ListStreamMonitoringRequest{TenantId: tenantID})
}

// RecordStreamActiveCluster pins the cluster currently serving a managed
// stream so commodore.streams.active_ingest_cluster_id reflects the
// elected placement. Called by Foghorn's reconciler after a successful
// ApplyManagedStream; routing for public playback/control consults the
// same column.
func (c *GRPCClient) RecordStreamActiveCluster(ctx context.Context, streamID, tenantID, clusterID string) (*commodorepb.RecordStreamActiveClusterResponse, error) {
	return c.internal.RecordStreamActiveCluster(ctx, &commodorepb.RecordStreamActiveClusterRequest{
		StreamId:  streamID,
		TenantId:  tenantID,
		ClusterId: clusterID,
	})
}

// RegisterStreamThumbnailServingCell durably records this cell as a thumbnail-serving cell for a live stream and
// returns whether registration succeeded (false = the stream is deleted/absent, so the caller MUST NOT mint). This is
// the fence Foghorn takes before minting a live-thumbnail upload URL.
func (c *GRPCClient) RegisterStreamThumbnailServingCell(ctx context.Context, streamID, tenantID, clusterID string) (bool, error) {
	resp, err := c.internal.RegisterStreamThumbnailServingCell(ctx, &commodorepb.RegisterStreamThumbnailServingCellRequest{
		StreamId:  streamID,
		TenantId:  tenantID,
		ClusterId: clusterID,
	})
	if err != nil {
		return false, err
	}
	return resp.GetRegistered(), nil
}

// ClearStreamActiveCluster nulls commodore.streams.active_ingest_cluster_id
// for a managed stream that has been verified retracted from Mist.
// expected_cluster_id is the cluster the caller believes is currently
// recorded; the update is conditional so a stale retract cannot wipe a
// fresher claim from a peer cluster.
func (c *GRPCClient) ClearStreamActiveCluster(ctx context.Context, streamID, expectedClusterID, tenantID string) (*commodorepb.ClearStreamActiveClusterResponse, error) {
	return c.internal.ClearStreamActiveCluster(ctx, &commodorepb.ClearStreamActiveClusterRequest{
		StreamId:          streamID,
		ExpectedClusterId: expectedClusterID,
		TenantId:          tenantID,
	})
}

// SyncActiveIngestPlacement renews the ingest claim for streams still being
// pushed to this cluster and releases the ones whose push just ended. Renewal
// follows PUSH_REWRITE's contention rule — refresh this cluster's claim, and
// acquire one only where the row holds none or a lapsed one — so it can
// establish placement for an unplaced publisher without ever moving a live
// one. Release only clears a claim this cluster still holds, so a late close
// cannot unpin a publisher who has moved on.
func (c *GRPCClient) SyncActiveIngestPlacement(ctx context.Context, clusterID string, renew, release []*commodorepb.ActiveIngestStream) (*commodorepb.SyncActiveIngestPlacementResponse, error) {
	response, err := c.internal.SyncActiveIngestPlacement(ctx, &commodorepb.SyncActiveIngestPlacementRequest{
		ClusterId: clusterID,
		Renew:     renew,
		Release:   release,
	})
	if err == nil {
		err = requirePublisherExecutionFences(response, renew)
	}
	if err == nil {
		err = requirePublisherExecutionFences(response, release)
	}
	return response, err
}

// ValidateStreamKeyForPublisherClaim is the cold configuration path for a
// node-bound execution. An older server must not silently accept unfenced work.
func (c *GRPCClient) ValidateStreamKeyForPublisherClaim(ctx context.Context, streamKey, clusterID, claimToken, nodeID, cellID string) (*commodorepb.ValidateStreamKeyResponse, error) {
	response, err := c.internal.ValidateStreamKey(withServiceAuth(ctx), &commodorepb.ValidateStreamKeyRequest{StreamKey: streamKey, ClusterId: clusterID, ClaimToken: claimToken, NodeId: nodeID, ControlCellId: cellID})
	if err == nil && response.GetValid() && !response.GetPublisherExecutionFenced() {
		return nil, status.Error(codes.Unimplemented, "publisher execution fencing unavailable")
	}
	return response, err
}

func requirePublisherExecutionFences(response *commodorepb.SyncActiveIngestPlacementResponse, entries []*commodorepb.ActiveIngestStream) error {
	for _, entry := range entries {
		if entry.GetNodeId() != "" && !response.GetExecutionFencesApplied() {
			return status.Error(codes.Unimplemented, "publisher execution renewal fencing unavailable")
		}
	}
	return nil
}

// ResolveStreamContext returns the admission/materialization fact set for a
// stream identified by stream_id, playback_id, or internal_name. Called by
// Foghorn at per-stream Apply time for ingest modes that bypass
// PUSH_REWRITE (notably mist_native), so the same admission gates and cache
// writes can happen without a stream key.
//
// Pass exactly one identifier; the others must be empty.
func (c *GRPCClient) ResolveStreamContext(ctx context.Context, streamID, playbackID, internalName, clusterID string) (*commodorepb.ResolveStreamContextResponse, error) {
	req := &commodorepb.ResolveStreamContextRequest{
		ClusterId: clusterID,
	}
	switch {
	case streamID != "":
		req.Identifier = &commodorepb.ResolveStreamContextRequest_StreamId{StreamId: streamID}
	case playbackID != "":
		req.Identifier = &commodorepb.ResolveStreamContextRequest_PlaybackId{PlaybackId: playbackID}
	case internalName != "":
		req.Identifier = &commodorepb.ResolveStreamContextRequest_InternalName{InternalName: internalName}
	default:
		return nil, fmt.Errorf("ResolveStreamContext requires exactly one of stream_id / playback_id / internal_name")
	}
	return c.internal.ResolveStreamContext(withServiceAuth(ctx), req)
}

// ResolveStreamContextByStreamKey resolves the same fact set as
// ResolveStreamContext, keyed on the publisher's stream key. It is the
// non-claiming counterpart to ValidateStreamKey: endpoint resolution must
// never take the ingest lease, which ValidateStreamKey does whenever a
// cluster resolves. Responses are deliberately not cached so a Commodore
// outage surfaces as an error rather than a stale admission.
func (c *GRPCClient) ResolveStreamContextByStreamKey(ctx context.Context, streamKey, clusterID string) (*commodorepb.ResolveStreamContextResponse, error) {
	if streamKey == "" {
		return nil, fmt.Errorf("ResolveStreamContextByStreamKey requires a stream key")
	}
	return c.internal.ResolveStreamContext(withServiceAuth(ctx), &commodorepb.ResolveStreamContextRequest{
		ClusterId:  clusterID,
		Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: streamKey},
	})
}

// ResolvePlaybackID resolves a playback ID to internal stream name
func (c *GRPCClient) ResolvePlaybackID(ctx context.Context, playbackID string) (*commodorepb.ResolvePlaybackIDResponse, error) {
	// Check cache first
	if c.cache != nil {
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
			cacheKey := tenantID + ":commodore:resolve:" + playbackID
			if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
				resp, err := c.internal.ResolvePlaybackID(ctx, &commodorepb.ResolvePlaybackIDRequest{
					PlaybackId: playbackID,
				})
				if err != nil {
					return nil, false, err
				}
				return resp, true, nil
			}); ok {
				return v.(*commodorepb.ResolvePlaybackIDResponse), nil //nolint:errcheck // type guaranteed by cache
			}
		}
	}

	return c.internal.ResolvePlaybackID(ctx, &commodorepb.ResolvePlaybackIDRequest{
		PlaybackId: playbackID,
	})
}

// ResolveInternalName resolves an internal name to tenant context
func (c *GRPCClient) ResolveInternalName(ctx context.Context, internalName string) (*commodorepb.ResolveInternalNameResponse, error) {
	if c.cache != nil {
		cacheKey := "commodore:internal:" + internalName
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
			cacheKey = tenantID + ":" + cacheKey
		}
		v, ok, cacheErr := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
			resp, err := c.internal.ResolveInternalName(withServiceAuth(ctx), &commodorepb.ResolveInternalNameRequest{
				InternalName: internalName,
			})
			if err != nil {
				return nil, false, err
			}
			return resp, true, nil
		})
		if cacheErr != nil {
			return nil, cacheErr
		}
		if ok {
			if v == nil {
				return nil, fmt.Errorf("cached ResolveInternalName response is nil")
			}
			resp, ok := v.(*commodorepb.ResolveInternalNameResponse)
			if !ok {
				return nil, fmt.Errorf("cached ResolveInternalName response has unexpected type %T", v)
			}
			return resp, nil
		}
	}

	return c.internal.ResolveInternalName(withServiceAuth(ctx), &commodorepb.ResolveInternalNameRequest{
		InternalName: internalName,
	})
}

// ResolveArtifactPlaybackID resolves an artifact playback ID to artifact identity
func (c *GRPCClient) ResolveArtifactPlaybackID(ctx context.Context, playbackID string) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
	if c.cache != nil {
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
			cacheKey := tenantID + ":commodore:artifact:playback:" + playbackID
			if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
				resp, err := c.internal.ResolveArtifactPlaybackID(ctx, &commodorepb.ResolveArtifactPlaybackIDRequest{
					PlaybackId: playbackID,
				})
				if err != nil || !resp.Found {
					return nil, false, err
				}
				return resp, true, nil
			}); ok {
				return v.(*commodorepb.ResolveArtifactPlaybackIDResponse), nil //nolint:errcheck // type guaranteed by cache
			}
		}
	}

	return c.internal.ResolveArtifactPlaybackID(ctx, &commodorepb.ResolveArtifactPlaybackIDRequest{
		PlaybackId: playbackID,
	})
}

// ResolveArtifactInternalName resolves an artifact internal routing name to artifact identity
func (c *GRPCClient) ResolveArtifactInternalName(ctx context.Context, internalName string) (*commodorepb.ResolveArtifactInternalNameResponse, error) {
	if c.cache != nil {
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
			cacheKey := tenantID + ":commodore:artifact:internal:" + internalName
			if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
				resp, err := c.internal.ResolveArtifactInternalName(ctx, &commodorepb.ResolveArtifactInternalNameRequest{
					InternalName: internalName,
				})
				if err != nil || !resp.Found {
					return nil, false, err
				}
				return resp, true, nil
			}); ok {
				return v.(*commodorepb.ResolveArtifactInternalNameResponse), nil //nolint:errcheck // type guaranteed by cache
			}
		}
	}

	return c.internal.ResolveArtifactInternalName(ctx, &commodorepb.ResolveArtifactInternalNameRequest{
		InternalName: internalName,
	})
}

// ResolvePullSourceByInternalName returns the configured upstream pull URI for a
// pull-mode stream. Used by Foghorn STREAM_SOURCE handling and /source origin
// selection. No tenant-scoped caching here — the value is tenant-attributed in
// the response and Foghorn caches per process if needed.
func (c *GRPCClient) ResolvePullSourceByInternalName(ctx context.Context, internalName string) (*commodorepb.ResolvePullSourceByInternalNameResponse, error) {
	return c.internal.ResolvePullSourceByInternalName(withServiceAuth(ctx), &commodorepb.ResolvePullSourceByInternalNameRequest{
		InternalName: internalName,
	})
}

// ValidateAPIToken validates a developer API token
func (c *GRPCClient) ValidateAPIToken(ctx context.Context, token string) (*commodorepb.ValidateAPITokenResponse, error) {
	return c.internal.ValidateAPIToken(withServiceAuth(ctx), &commodorepb.ValidateAPITokenRequest{
		Token: token,
	})
}

// ValidateSession confirms the authority checked current session state, rather
// than only the user-wide cutoff implemented by older servers.
func (c *GRPCClient) ValidateSession(ctx context.Context, token string) (*commodorepb.ValidateSessionResponse, error) {
	response, err := c.internal.ValidateSession(withServiceAuth(ctx), &commodorepb.ValidateSessionRequest{
		Token: token,
	})
	if err == nil && response.GetValid() && !response.GetSessionStateChecked() {
		return nil, status.Error(codes.Unavailable, "session authority must support named-session validation")
	}
	return response, err
}

// CheckSession fails closed when the owning service cannot confirm that an
// interactive credential remains active. It never caches an accepted token.
func (c *GRPCClient) CheckSession(ctx context.Context, token string) error {
	if c == nil {
		return status.Error(codes.Unavailable, "session state unavailable")
	}
	response, err := c.ValidateSession(ctx, token)
	if err != nil {
		return status.Error(codes.Unavailable, "session state unavailable")
	}
	if !response.GetValid() {
		return fmt.Errorf("%w: %w", auth.ErrSessionRevoked, status.Error(codes.Unauthenticated, "session signed out"))
	}
	return nil
}

func (c *GRPCClient) VerifyWalletAuth(ctx context.Context, address, message, signature string, attribution *commonpb.SignupAttribution) (*commodorepb.WalletAuthResponse, error) {
	return c.internal.VerifyWalletAuth(withServiceAuth(ctx), &commodorepb.WalletLoginRequest{
		WalletAddress: address, Message: message, Signature: signature, Attribution: attribution,
	})
}

func (c *GRPCClient) ListSessions(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*commodorepb.ListSessionsResponse, error) {
	return c.user.ListSessions(ctx, &commodorepb.ListSessionsRequest{Pagination: pagination})
}

func (c *GRPCClient) ChangePassword(ctx context.Context, currentPassword, newPassword string) (*commodorepb.ChangePasswordResponse, error) {
	return c.user.ChangePassword(ctx, &commodorepb.ChangePasswordRequest{CurrentPassword: currentPassword, NewPassword: newPassword})
}

func (c *GRPCClient) RevokeSession(ctx context.Context, sessionID string) (*commodorepb.RevokeSessionResponse, error) {
	return c.user.RevokeSession(ctx, &commodorepb.RevokeSessionRequest{SessionId: sessionID})
}

func (c *GRPCClient) RevokeOtherSessions(ctx context.Context) (*commodorepb.RevokeOtherSessionsResponse, error) {
	return c.user.RevokeOtherSessions(ctx, &emptypb.Empty{})
}

func (c *GRPCClient) RenameSession(ctx context.Context, sessionID, label string) (*commodorepb.AuthSession, error) {
	return c.user.RenameSession(ctx, &commodorepb.RenameSessionRequest{SessionId: sessionID, Label: label})
}

// ListRecentSessionRevocations returns, across tenants, every user whose
// sessions were revoked after since (clamped by Commodore to a session
// token's lifetime).
func (c *GRPCClient) ListRecentSessionRevocations(ctx context.Context, since time.Time) (*commodorepb.ListRecentSessionRevocationsResponse, error) {
	if c == nil {
		return nil, status.Error(codes.Unavailable, "revocation snapshot unavailable")
	}
	return c.internal.ListRecentSessionRevocations(withServiceAuth(ctx), &commodorepb.ListRecentSessionRevocationsRequest{
		Since:               timestamppb.New(since),
		IncludeAuthSessions: true,
	})
}

// MintMistAdminSession mints a short-TTL session token bound to a single
// edge node. Caller is expected to have authorized the operator at the
// Gateway resolver level — this RPC is the mint primitive only.
func (c *GRPCClient) MintMistAdminSession(ctx context.Context, req *commodorepb.MintMistAdminSessionRequest) (*commodorepb.MintMistAdminSessionResponse, error) {
	return c.internal.MintMistAdminSession(ctx, req)
}

// ValidateMistAdminSession verifies a session token; expected_node_id MUST
// be set to the connected Helmsman's nodeID by the relay (Foghorn).
func (c *GRPCClient) ValidateMistAdminSession(ctx context.Context, req *commodorepb.ValidateMistAdminSessionRequest) (*commodorepb.ValidateMistAdminSessionResponse, error) {
	return c.internal.ValidateMistAdminSession(withServiceAuth(ctx), req)
}

// StartDVR initiates DVR recording for a stream (internal, called by Foghorn)
func (c *GRPCClient) StartDVR(ctx context.Context, req *sharedpb.StartDVRRequest) (*sharedpb.StartDVRResponse, error) {
	return c.internal.StartDVR(ctx, req)
}

// ============================================================================
// CLIP/DVR REGISTRY (Foghorn → Commodore)
// Business registry for clips and DVR recordings.
// See: docs/architecture/clips-dvr.md
// ============================================================================

// RegisterDVR registers a new DVR recording in the business registry
// Called by Foghorn during the StartDVR flow
func (c *GRPCClient) RegisterDVR(ctx context.Context, req *commodorepb.RegisterDVRRequest) (*commodorepb.RegisterDVRResponse, error) {
	return c.internal.RegisterDVR(withServiceAuth(ctx), req)
}

// UpdateArtifactCatalogSnapshot applies a whole authoritative catalog snapshot in one
// revision-guarded write (the reconciler's single-writer projection path). This is the only
// artifact-catalog projection RPC; the former per-field update RPCs were removed.
func (c *GRPCClient) UpdateArtifactCatalogSnapshot(ctx context.Context, req *commodorepb.UpdateArtifactCatalogSnapshotRequest) (*commodorepb.UpdateArtifactCatalogSnapshotResponse, error) {
	return c.internal.UpdateArtifactCatalogSnapshot(withServiceAuth(ctx), req)
}

// UpdateDVRRetention back-fills retention_until on a finalized DVR.
// Foghorn computes retention_until = ended_at + dvr_retention_days*24h
// from the persisted policy snapshot at FinalizeDVR time and pushes it
// here so commodore.dvr_recordings.retention_until reflects post-end
// retention. Active recordings carry NULL until they finalize.
func (c *GRPCClient) UpdateDVRRetention(ctx context.Context, req *commodorepb.UpdateDVRRetentionRequest) (*commodorepb.UpdateDVRRetentionResponse, error) {
	return c.internal.UpdateDVRRetention(withServiceAuth(ctx), req)
}

// ============================================================================
// MEDIA RETENTION POLICY (Bridge → Commodore)
// Customer-tunable retention defaults + per-asset overrides.
// ============================================================================

func (c *GRPCClient) GetMediaRetentionPolicy(ctx context.Context, req *commodorepb.GetMediaRetentionPolicyRequest) (*commodorepb.GetMediaRetentionPolicyResponse, error) {
	return c.internal.GetMediaRetentionPolicy(ctx, req)
}

func (c *GRPCClient) SetMediaRetentionPolicy(ctx context.Context, req *commodorepb.SetMediaRetentionPolicyRequest) (*commodorepb.SetMediaRetentionPolicyResponse, error) {
	return c.internal.SetMediaRetentionPolicy(ctx, req)
}

func (c *GRPCClient) UpdateAssetRetention(ctx context.Context, req *commodorepb.UpdateAssetRetentionRequest) (*commodorepb.UpdateAssetRetentionResponse, error) {
	return c.internal.UpdateAssetRetention(ctx, req)
}

func (c *GRPCClient) ResetAssetRetention(ctx context.Context, req *commodorepb.ResetAssetRetentionRequest) (*commodorepb.UpdateAssetRetentionResponse, error) {
	return c.internal.ResetAssetRetention(ctx, req)
}

// SetStreamRetentionOverrides writes per-stream DVR/clip retention overrides.
// Commodore clamps positive values down to the tier cap and treats -1 as a
// clear sentinel; the response reports the resolved post-write state.
func (c *GRPCClient) SetStreamRetentionOverrides(ctx context.Context, req *commodorepb.SetStreamRetentionOverridesRequest) (*commodorepb.SetStreamRetentionOverridesResponse, error) {
	return c.internal.SetStreamRetentionOverrides(ctx, req)
}

// TestPlaybackAccess facades Foghorn's dry-run evaluator. Webhook mode can
// take up to ~10s for the customer endpoint to respond — keep timeouts
// generous on the caller side.
func (c *GRPCClient) TestPlaybackAccess(ctx context.Context, req *foghorncontrolpb.TestPlaybackAccessRequest) (*foghorncontrolpb.TestPlaybackAccessResponse, error) {
	return c.internal.TestPlaybackAccess(ctx, req)
}

// RecordPullSourceEvent appends a row to commodore.pull_source_events. Used
// by Foghorn's STREAM_SOURCE handler to audit pull resolution outcomes.
func (c *GRPCClient) RecordPullSourceEvent(ctx context.Context, req *commodorepb.RecordPullSourceEventRequest) error {
	_, err := c.internal.RecordPullSourceEvent(ctx, req)
	return err
}

// ListPullSourceEvents returns the most recent N pull-source resolution
// events for a stream. Tenant-scoped via the JWT.
func (c *GRPCClient) ListPullSourceEvents(ctx context.Context, req *commodorepb.ListPullSourceEventsRequest) (*commodorepb.ListPullSourceEventsResponse, error) {
	return c.internal.ListPullSourceEvents(ctx, req)
}

// lookupCacheScope names whose answer a cached lookup holds. Commodore finds
// any tenant's object for a service or a platform operator, and only the
// caller's own for every other user, API or wallet credential.
func lookupCacheScope(ctx context.Context) string {
	if ctx.Value(serviceAuthContextKey{}) != nil {
		return "service"
	}
	authType := ctxkeys.GetAuthType(ctx)
	if authType != "api_token" && authType != "wallet" &&
		ctxkeys.GetDelegatedJWT(ctx, "commodore") == "" && ctxkeys.GetJWTToken(ctx) == "" {
		return "service"
	}
	if ctxkeys.IsPlatformOperator(ctx) {
		return "operator:" + authType + ":" + ctxkeys.GetTenantID(ctx)
	}
	return "customer:" + ctxkeys.GetTenantID(ctx)
}

// ResolveClipHash resolves a clip hash to tenant context
// Used for analytics enrichment and playback authorization
func (c *GRPCClient) ResolveClipHash(ctx context.Context, clipHash string) (*commodorepb.ResolveClipHashResponse, error) {
	// Use cache for context lookups (high frequency during playback/events)
	if c.cache != nil {
		cacheKey := lookupCacheScope(ctx) + ":commodore:clip:" + clipHash
		if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
			resp, err := c.internal.ResolveClipHash(ctx, &commodorepb.ResolveClipHashRequest{
				ClipHash: clipHash,
			})
			if err != nil || !resp.Found {
				return nil, false, err
			}
			return resp, true, nil
		}); ok {
			return v.(*commodorepb.ResolveClipHashResponse), nil //nolint:errcheck // type guaranteed by cache
		}
	}

	return c.internal.ResolveClipHash(ctx, &commodorepb.ResolveClipHashRequest{
		ClipHash: clipHash,
	})
}

// ResolveDVRHash resolves a DVR hash to tenant context
// Used for analytics enrichment and playback authorization
func (c *GRPCClient) ResolveDVRHash(ctx context.Context, dvrHash string) (*commodorepb.ResolveDVRHashResponse, error) {
	// Use cache for context lookups (high frequency during playback/events)
	if c.cache != nil {
		cacheKey := lookupCacheScope(ctx) + ":commodore:dvr:" + dvrHash
		if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
			resp, err := c.internal.ResolveDVRHash(ctx, &commodorepb.ResolveDVRHashRequest{
				DvrHash: dvrHash,
			})
			if err != nil || !resp.Found {
				return nil, false, err
			}
			return resp, true, nil
		}); ok {
			return v.(*commodorepb.ResolveDVRHashResponse), nil //nolint:errcheck // type guaranteed by cache
		}
	}

	return c.internal.ResolveDVRHash(ctx, &commodorepb.ResolveDVRHashRequest{
		DvrHash: dvrHash,
	})
}

// ResolveIdentifier provides unified resolution across all Commodore registries
// Checks: streams (internal_name), streams (playback_id), clips, DVR, VOD
// Used by Foghorn for analytics enrichment when local state cache misses
func (c *GRPCClient) ResolveIdentifier(ctx context.Context, identifier string) (*commodorepb.ResolveIdentifierResponse, error) {
	// Use cache for context lookups (high frequency during playback/events)
	if c.cache != nil {
		if ctxkeys.GetTenantID(ctx) != "" {
			cacheKey := lookupCacheScope(ctx) + ":commodore:id:" + identifier
			if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
				resp, err := c.internal.ResolveIdentifier(ctx, &commodorepb.ResolveIdentifierRequest{
					Identifier: identifier,
				})
				if err != nil || !resp.Found {
					return nil, false, err
				}
				return resp, true, nil
			}); ok {
				return v.(*commodorepb.ResolveIdentifierResponse), nil //nolint:errcheck // type guaranteed by cache
			}
		}
	}

	return c.internal.ResolveIdentifier(ctx, &commodorepb.ResolveIdentifierRequest{
		Identifier: identifier,
	})
}

// ResolveVodHash resolves a VOD hash to tenant context
// Used for analytics enrichment, playback authorization, and lifecycle operations
func (c *GRPCClient) ResolveVodHash(ctx context.Context, vodHash string) (*commodorepb.ResolveVodHashResponse, error) {
	// Use cache for context lookups (high frequency during playback/events)
	if c.cache != nil {
		cacheKey := lookupCacheScope(ctx) + ":commodore:vod:" + vodHash
		if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
			resp, err := c.internal.ResolveVodHash(ctx, &commodorepb.ResolveVodHashRequest{
				VodHash: vodHash,
			})
			if err != nil || !resp.Found {
				return nil, false, err
			}
			return resp, true, nil
		}); ok {
			return v.(*commodorepb.ResolveVodHashResponse), nil //nolint:errcheck // type guaranteed by cache
		}
	}

	return c.internal.ResolveVodHash(ctx, &commodorepb.ResolveVodHashRequest{
		VodHash: vodHash,
	})
}

// ResolveVodID resolves a VOD relay ID (vod_assets.id) to VOD hash + tenant context
func (c *GRPCClient) ResolveVodID(ctx context.Context, vodID string) (*commodorepb.ResolveVodIDResponse, error) {
	return c.internal.ResolveVodID(ctx, &commodorepb.ResolveVodIDRequest{
		VodId: vodID,
	})
}

// ResolveMediaRetention asks Commodore until when a tenant's assets are to be kept.
func (c *GRPCClient) ResolveMediaRetention(ctx context.Context, req *commodorepb.ResolveMediaRetentionRequest) (*commodorepb.ResolveMediaRetentionResponse, error) {
	return c.internal.ResolveMediaRetention(withServiceAuth(ctx), req)
}

// ResolveDeletedArtifact names the catalog deletions recorded for an artifact hash.
func (c *GRPCClient) ResolveDeletedArtifact(ctx context.Context, artifactHash string) (*commodorepb.ResolveDeletedArtifactResponse, error) {
	return c.internal.ResolveDeletedArtifact(withServiceAuth(ctx), &commodorepb.ResolveDeletedArtifactRequest{ArtifactHash: artifactHash})
}

// RestoreExpiredMedia registers media again that retention deleted against the customer's choice.
func (c *GRPCClient) RestoreExpiredMedia(ctx context.Context, req *commodorepb.RestoreExpiredMediaRequest) (*commodorepb.RestoreExpiredMediaResponse, error) {
	return c.internal.RestoreExpiredMedia(withServiceAuth(ctx), req)
}

// MintChapterPlaybackID asks Commodore to mint (or return the existing)
// public playback_id for a hidden chapter artifact. Idempotent on
// chapter_id.
func (c *GRPCClient) MintChapterPlaybackID(ctx context.Context, chapterID, tenantID, artifactHash, userID, filename, originClusterID, storageClusterID, streamID, dvrHash string) (*commodorepb.MintChapterPlaybackIDResponse, error) {
	return c.internal.MintChapterPlaybackID(withServiceAuth(ctx), &commodorepb.MintChapterPlaybackIDRequest{
		ChapterId:        chapterID,
		TenantId:         tenantID,
		ArtifactHash:     artifactHash,
		UserId:           userID,
		Filename:         filename,
		OriginClusterId:  originClusterID,
		StorageClusterId: storageClusterID,
		StreamId:         streamID,
		DvrHash:          dvrHash,
	})
}

// GetTenantProcessesJSON returns the tenant-level MistServer process config
// JSON for the given legacy stream type ("live" | "vod").
func (c *GRPCClient) GetTenantProcessesJSON(ctx context.Context, tenantID, streamType, clusterID string) (*commodorepb.GetTenantProcessesJSONResponse, error) {
	return c.GetTenantProcessesJSONForStream(ctx, tenantID, streamType, clusterID, "")
}

// GetTenantProcessesJSONForStream returns the stream-aware MistServer process
// config JSON for the given legacy stream type ("live" | "vod").
func (c *GRPCClient) GetTenantProcessesJSONForStream(ctx context.Context, tenantID, streamType, clusterID, streamID string) (*commodorepb.GetTenantProcessesJSONResponse, error) {
	return c.GetTenantProcessesJSONForLifecycle(ctx, tenantID, streamType, clusterID, streamID)
}

// GetTenantProcessesJSONForLifecycle returns the stream-aware MistServer
// process config JSON for a lifecycle ("live", "dvr", "clip",
// "dvr_finalize", or "vod").
func (c *GRPCClient) GetTenantProcessesJSONForLifecycle(ctx context.Context, tenantID, lifecycle, clusterID, streamID string) (*commodorepb.GetTenantProcessesJSONResponse, error) {
	return c.internal.GetTenantProcessesJSON(withServiceAuth(ctx), &commodorepb.GetTenantProcessesJSONRequest{
		TenantId:   tenantID,
		StreamType: lifecycle,
		ClusterId:  clusterID,
		StreamId:   streamID,
		Lifecycle:  lifecycle,
	})
}

// ResolveChapterPlaybackID maps a public chapter playback_id back to its
// internal identity (chapter_id, tenant_id, artifact_hash). Cached
// because chapter playback lookups happen on every viewer connect.
func (c *GRPCClient) ResolveChapterPlaybackID(ctx context.Context, playbackID string) (*commodorepb.ResolveChapterPlaybackIDResponse, error) {
	if c.cache != nil {
		cacheKey := "commodore:chapter_pb:" + playbackID
		if v, ok, _ := c.cache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) { //nolint:errcheck // miss is recovered by the direct call below
			resp, err := c.internal.ResolveChapterPlaybackID(ctx, &commodorepb.ResolveChapterPlaybackIDRequest{
				PlaybackId: playbackID,
			})
			if err != nil || !resp.GetFound() {
				return nil, false, err
			}
			return resp, true, nil
		}); ok {
			return v.(*commodorepb.ResolveChapterPlaybackIDResponse), nil //nolint:errcheck // type guaranteed by cache
		}
	}
	return c.internal.ResolveChapterPlaybackID(ctx, &commodorepb.ResolveChapterPlaybackIDRequest{
		PlaybackId: playbackID,
	})
}

// ============================================================================
// WALLET IDENTITY (x402 / Agent Access)
// ============================================================================

// GetOrCreateWalletUser looks up or creates a tenant/user for a verified wallet address.
// This is called by x402 middleware after verifying the ERC-3009 payment signature.
// If the wallet is unknown, Commodore creates: tenant (prepaid) + user (email=NULL) + wallet_identity.
func (c *GRPCClient) GetOrCreateWalletUser(ctx context.Context, chainType, walletAddress string) (*commodorepb.GetOrCreateWalletUserResponse, error) {
	return c.internal.GetOrCreateWalletUser(withServiceAuth(ctx), &commodorepb.GetOrCreateWalletUserRequest{
		ChainType:     chainType,
		WalletAddress: walletAddress,
	})
}

// ============================================================================
// STREAM OPERATIONS
// ============================================================================

// CreateStream creates a new stream
func (c *GRPCClient) CreateStream(ctx context.Context, req *commodorepb.CreateStreamRequest) (*commodorepb.CreateStreamResponse, error) {
	return c.stream.CreateStream(ctx, req)
}

// GetStream gets a stream by ID
func (c *GRPCClient) GetStream(ctx context.Context, streamID string) (*commodorepb.Stream, error) {
	return c.stream.GetStream(ctx, &commodorepb.GetStreamRequest{
		StreamId: streamID,
	})
}

// GetStreamsBatch fetches multiple streams by IDs in a single batch call
func (c *GRPCClient) GetStreamsBatch(ctx context.Context, streamIDs []string) (*commodorepb.GetStreamsBatchResponse, error) {
	return c.stream.GetStreamsBatch(ctx, &commodorepb.GetStreamsBatchRequest{StreamIds: streamIDs})
}

// ListStreams lists streams with cursor pagination
func (c *GRPCClient) ListStreams(ctx context.Context, pagination *commonpb.CursorPaginationRequest, search string) (*commodorepb.ListStreamsResponse, error) {
	return c.stream.ListStreams(ctx, &commodorepb.ListStreamsRequest{
		Pagination: pagination,
		Search:     search,
	})
}

// UpdateStream updates a stream
func (c *GRPCClient) UpdateStream(ctx context.Context, req *commodorepb.UpdateStreamRequest) (*commodorepb.Stream, error) {
	return c.stream.UpdateStream(ctx, req)
}

// DeleteStream deletes a stream
func (c *GRPCClient) DeleteStream(ctx context.Context, streamID string) (*commodorepb.DeleteStreamResponse, error) {
	return c.stream.DeleteStream(ctx, &commodorepb.DeleteStreamRequest{
		StreamId: streamID,
	})
}

// RefreshStreamKey refreshes a stream key
func (c *GRPCClient) RefreshStreamKey(ctx context.Context, streamID string) (*commodorepb.RefreshStreamKeyResponse, error) {
	return c.stream.RefreshStreamKey(ctx, &commodorepb.RefreshStreamKeyRequest{
		StreamId: streamID,
	})
}

// ============================================================================
// STREAM KEY OPERATIONS
// ============================================================================

// CreateStreamKey retains the refusal contract for deprecated GraphQL fields.
func (c *GRPCClient) CreateStreamKey(ctx context.Context, streamID, keyName string) (*commodorepb.StreamKeyResponse, error) {
	//nolint:staticcheck // Live SDK lines 0.3–0.5 retain this GraphQL compatibility RPC.
	return c.streamKey.CreateStreamKey(ctx, &commodorepb.CreateStreamKeyRequest{
		StreamId: streamID,
		KeyName:  keyName,
	})
}

// ListStreamKeys reads the primary key through the deprecated compatibility RPC.
func (c *GRPCClient) ListStreamKeys(ctx context.Context, streamID string, pagination *commonpb.CursorPaginationRequest) (*commodorepb.ListStreamKeysResponse, error) {
	//nolint:staticcheck // Live SDK lines 0.3–0.5 retain this GraphQL compatibility RPC.
	return c.streamKey.ListStreamKeys(ctx, &commodorepb.ListStreamKeysRequest{
		StreamId:   streamID,
		Pagination: pagination,
	})
}

// DeactivateStreamKey retains the refusal contract for deprecated GraphQL fields.
func (c *GRPCClient) DeactivateStreamKey(ctx context.Context, streamID, keyID string) error {
	//nolint:staticcheck // Live SDK lines 0.3–0.5 retain this GraphQL compatibility RPC.
	_, err := c.streamKey.DeactivateStreamKey(ctx, &commodorepb.DeactivateStreamKeyRequest{
		StreamId: streamID,
		KeyId:    keyID,
	})
	return err
}

// ============================================================================
// USER OPERATIONS
// ============================================================================

// Login authenticates a user
func (c *GRPCClient) Login(ctx context.Context, req *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
	return c.user.Login(ctx, req)
}

// Register creates a new user
func (c *GRPCClient) Register(ctx context.Context, req *commodorepb.RegisterRequest) (*commodorepb.RegisterResponse, error) {
	return c.user.Register(ctx, req)
}

// GetMe gets the current user profile
func (c *GRPCClient) GetMe(ctx context.Context) (*commodorepb.User, error) {
	return c.user.GetMe(ctx, &commodorepb.GetMeRequest{})
}

// AdminLookupUserByEmail resolves an email to its user and tenant. Commodore
// admits only a platform-operator JWT (ctxkeys.KeyJWTToken).
func (c *GRPCClient) AdminLookupUserByEmail(ctx context.Context, email string) (*commodorepb.AdminLookupUserByEmailResponse, error) {
	return c.user.AdminLookupUserByEmail(ctx, &commodorepb.AdminLookupUserByEmailRequest{Email: email})
}

// Logout logs out a user (invalidates token)
func (c *GRPCClient) Logout(ctx context.Context, token string) (*commodorepb.LogoutResponse, error) {
	return c.user.Logout(ctx, &commodorepb.LogoutRequest{Token: token})
}

// RefreshToken refreshes an authentication token
func (c *GRPCClient) RefreshToken(ctx context.Context, refreshToken string) (*commodorepb.AuthResponse, error) {
	return c.user.RefreshToken(ctx, &commodorepb.RefreshTokenRequest{RefreshToken: refreshToken})
}

// VerifyEmail verifies a user's email with a token
func (c *GRPCClient) VerifyEmail(ctx context.Context, token string) (*commodorepb.VerifyEmailResponse, error) {
	return c.user.VerifyEmail(ctx, &commodorepb.VerifyEmailRequest{Token: token})
}

// ResendVerification resends the email verification link
func (c *GRPCClient) ResendVerification(ctx context.Context, email, turnstileToken string) (*commodorepb.ResendVerificationResponse, error) {
	return c.user.ResendVerification(ctx, &commodorepb.ResendVerificationRequest{
		Email:          email,
		TurnstileToken: turnstileToken,
	})
}

// ForgotPassword initiates password reset flow
func (c *GRPCClient) ForgotPassword(ctx context.Context, email, turnstileToken string) (*commodorepb.ForgotPasswordResponse, error) {
	return c.user.ForgotPassword(ctx, &commodorepb.ForgotPasswordRequest{Email: email, TurnstileToken: turnstileToken})
}

// ResetPassword resets a user's password with a token
func (c *GRPCClient) ResetPassword(ctx context.Context, token, password string) (*commodorepb.ResetPasswordResponse, error) {
	return c.user.ResetPassword(ctx, &commodorepb.ResetPasswordRequest{Token: token, Password: password})
}

// UpdateMe updates the current user's profile
func (c *GRPCClient) UpdateMe(ctx context.Context, req *commodorepb.UpdateMeRequest) (*commodorepb.User, error) {
	return c.user.UpdateMe(ctx, req)
}

// UpdateNewsletter updates the user's newsletter subscription
func (c *GRPCClient) UpdateNewsletter(ctx context.Context, subscribed bool) (*commodorepb.UpdateNewsletterResponse, error) {
	return c.user.UpdateNewsletter(ctx, &commodorepb.UpdateNewsletterRequest{Subscribed: subscribed})
}

// GetNewsletterStatus returns the user's current newsletter subscription status
func (c *GRPCClient) GetNewsletterStatus(ctx context.Context) (bool, error) {
	resp, err := c.user.GetNewsletterStatus(ctx, &commodorepb.GetNewsletterStatusRequest{})
	if err != nil {
		return false, err
	}
	return resp.Subscribed, nil
}

// ============================================================================
// WALLET AUTHENTICATION OPERATIONS
// ============================================================================

func (c *GRPCClient) IssueWalletChallenge(ctx context.Context, address string, chainID uint64) (*commodorepb.IssueWalletChallengeResponse, error) {
	return c.user.IssueWalletChallenge(ctx, &commodorepb.IssueWalletChallengeRequest{
		WalletAddress: address,
		ChainId:       chainID,
	})
}

// WalletLogin authenticates a user via wallet signature, auto-provisioning if new
func (c *GRPCClient) WalletLogin(ctx context.Context, address, message, signature string, attribution *commonpb.SignupAttribution) (*commodorepb.AuthResponse, error) {
	return c.user.WalletLogin(ctx, &commodorepb.WalletLoginRequest{
		WalletAddress: address,
		Message:       message,
		Signature:     signature,
		Attribution:   attribution,
	})
}

// LinkWallet links a wallet to the current user's account
func (c *GRPCClient) LinkWallet(ctx context.Context, address, message, signature string) (*commodorepb.WalletIdentity, error) {
	return c.user.LinkWallet(ctx, &commodorepb.LinkWalletRequest{
		WalletAddress: address,
		Message:       message,
		Signature:     signature,
	})
}

// UnlinkWallet removes a wallet from the current user's account
func (c *GRPCClient) UnlinkWallet(ctx context.Context, walletID string) (*commodorepb.UnlinkWalletResponse, error) {
	return c.user.UnlinkWallet(ctx, &commodorepb.UnlinkWalletRequest{
		WalletId: walletID,
	})
}

// ListWallets lists wallets linked to the current user
func (c *GRPCClient) ListWallets(ctx context.Context) (*commodorepb.ListWalletsResponse, error) {
	return c.user.ListWallets(ctx, &commodorepb.ListWalletsRequest{})
}

// LinkEmail adds an email to a wallet-only account (for postpaid upgrade path)
func (c *GRPCClient) LinkEmail(ctx context.Context, email, password string) (*commodorepb.LinkEmailResponse, error) {
	return c.user.LinkEmail(ctx, &commodorepb.LinkEmailRequest{
		Email:    email,
		Password: password,
	})
}

// CompleteAuthorization mints a single-use PKCE authorization code for the
// signed-in user. Called by the gateway on behalf of the webapp /authorize
// page; identity fields come from the gateway session, not the client body.
func (c *GRPCClient) CompleteAuthorization(ctx context.Context, req *commodorepb.CompleteAuthorizationRequest) (*commodorepb.CompleteAuthorizationResponse, error) {
	return c.user.CompleteAuthorization(ctx, req)
}

// ExchangeAuthorizationCode redeems a PKCE authorization code + verifier for
// a session (access + refresh tokens). Called from the native client's
// loopback receiver.
func (c *GRPCClient) ExchangeAuthorizationCode(ctx context.Context, req *commodorepb.ExchangeAuthorizationCodeRequest) (*commodorepb.AuthResponse, error) {
	return c.user.ExchangeAuthorizationCode(ctx, req)
}

// StartDeviceAuthorization initiates a RFC 8628 device-code grant.
func (c *GRPCClient) StartDeviceAuthorization(ctx context.Context, req *commodorepb.StartDeviceAuthorizationRequest) (*commodorepb.StartDeviceAuthorizationResponse, error) {
	return c.user.StartDeviceAuthorization(ctx, req)
}

// PollDeviceAuthorization polls for completion of a device-code grant. While
// pending, the gRPC error carries one of the RFC 8628 §3.5 markers as its
// message: AUTHORIZATION_PENDING, SLOW_DOWN, ACCESS_DENIED, EXPIRED_TOKEN.
func (c *GRPCClient) PollDeviceAuthorization(ctx context.Context, req *commodorepb.PollDeviceAuthorizationRequest) (*commodorepb.AuthResponse, error) {
	return c.user.PollDeviceAuthorization(ctx, req)
}

// LookupDeviceAuthorization returns pending device-code metadata for the
// consent page before the user approves it.
func (c *GRPCClient) LookupDeviceAuthorization(ctx context.Context, req *commodorepb.LookupDeviceAuthorizationRequest) (*commodorepb.LookupDeviceAuthorizationResponse, error) {
	return c.user.LookupDeviceAuthorization(ctx, req)
}

// ApproveDeviceAuthorization stamps the signed-in user's identity onto a
// pending device-code row. Called by the gateway on behalf of the webapp
// /device page after the user confirms the displayed user_code.
func (c *GRPCClient) ApproveDeviceAuthorization(ctx context.Context, req *commodorepb.ApproveDeviceAuthorizationRequest) (*commodorepb.ApproveDeviceAuthorizationResponse, error) {
	return c.user.ApproveDeviceAuthorization(ctx, req)
}

// ============================================================================
// DEVELOPER/API TOKEN OPERATIONS
// ============================================================================

// CreateAPIToken creates a new API token
func (c *GRPCClient) CreateAPIToken(ctx context.Context, req *commodorepb.CreateAPITokenRequest) (*commodorepb.CreateAPITokenResponse, error) {
	return c.developer.CreateAPIToken(ctx, req)
}

// ListAPITokens lists API tokens
func (c *GRPCClient) ListAPITokens(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*commodorepb.ListAPITokensResponse, error) {
	return c.developer.ListAPITokens(ctx, &commodorepb.ListAPITokensRequest{
		Pagination: pagination,
	})
}

// AdminListAPITokens lists API token metadata across tenants. Commodore admits
// only a platform-operator JWT (ctxkeys.KeyJWTToken).
func (c *GRPCClient) AdminListAPITokens(ctx context.Context, tenantID string, unsupportedScopesOnly bool, pagination *commonpb.CursorPaginationRequest) (*commodorepb.AdminListAPITokensResponse, error) {
	return c.developer.AdminListAPITokens(ctx, &commodorepb.AdminListAPITokensRequest{
		TenantId:              tenantID,
		UnsupportedScopesOnly: unsupportedScopesOnly,
		Pagination:            pagination,
	})
}

// RevokeAPIToken revokes an API token
func (c *GRPCClient) RevokeAPIToken(ctx context.Context, tokenID string) (*commodorepb.RevokeAPITokenResponse, error) {
	return c.developer.RevokeAPIToken(ctx, &commodorepb.RevokeAPITokenRequest{
		TokenId: tokenID,
	})
}

// ============================================================================
// CLIP OPERATIONS (Gateway → Commodore → Foghorn proxy)
// ============================================================================

// CreateClip creates a new clip
func (c *GRPCClient) CreateClip(ctx context.Context, req *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, error) {
	return c.clip.CreateClip(ctx, req)
}

// GetClip gets a single clip by hash
func (c *GRPCClient) GetClip(ctx context.Context, clipHash string) (*sharedpb.ClipInfo, error) {
	return c.clip.GetClip(ctx, &sharedpb.GetClipRequest{
		ClipHash: clipHash,
	})
}

// DeleteClip deletes a clip
func (c *GRPCClient) DeleteClip(ctx context.Context, clipHash string) error {
	_, err := c.clip.DeleteClip(ctx, &sharedpb.DeleteClipRequest{
		ClipHash: clipHash,
	})
	return err
}

// ============================================================================
// DVR OPERATIONS (Gateway → Commodore → Foghorn proxy)
// ============================================================================

// StopDVR stops a DVR recording
func (c *GRPCClient) StopDVR(ctx context.Context, dvrHash string) error {
	_, err := c.dvr.StopDVR(ctx, &sharedpb.StopDVRRequest{
		DvrHash: dvrHash,
	})
	return err
}

// DeleteDVR deletes a DVR recording
// DeleteDVR returns (deleted, err): deleted is false when the DVR was already deleted (idempotent
// no-op) so the caller can avoid emitting a duplicate delete event.
func (c *GRPCClient) DeleteDVR(ctx context.Context, dvrHash string) (bool, error) {
	resp, err := c.dvr.DeleteDVR(ctx, &sharedpb.DeleteDVRRequest{
		DvrHash: dvrHash,
	})
	if err != nil {
		return false, err
	}
	return resp.GetSuccess(), nil
}

// RetrieveDVRChapter returns chapter metadata (state, range, public
// playback_id) for a single chapter. Customer-facing path:
// api_gateway → Commodore → Foghorn.
func (c *GRPCClient) RetrieveDVRChapter(ctx context.Context, req *foghorncontrolpb.RetrieveDVRChapterRequest) (*foghorncontrolpb.RetrieveDVRChapterResponse, error) {
	return c.internal.RetrieveDVRChapter(ctx, req)
}

// ListDVRChapters paginates chapter rows for player navigation.
func (c *GRPCClient) ListDVRChapters(ctx context.Context, req *foghorncontrolpb.ListDVRChaptersRequest) (*foghorncontrolpb.ListDVRChaptersResponse, error) {
	return c.internal.ListDVRChapters(ctx, req)
}

// ListStorageArtifacts returns the unified account storage browser projection.
func (c *GRPCClient) ListStorageArtifacts(ctx context.Context, req *commodorepb.ListStorageArtifactsRequest) (*commodorepb.ListStorageArtifactsResponse, error) {
	return c.internal.ListStorageArtifacts(ctx, req)
}

// GetPublicArtifactTotals returns platform-wide artifact counts and bytes per
// cluster. Commodore answers it only for service callers, so it always sends
// the service token, even when ctx carries a visitor's identity.
func (c *GRPCClient) GetPublicArtifactTotals(ctx context.Context, clusterIDs []string) (*commodorepb.GetPublicArtifactTotalsResponse, error) {
	return c.internal.GetPublicArtifactTotals(withServiceAuth(ctx), &commodorepb.GetPublicArtifactTotalsRequest{ClusterIds: clusterIDs})
}

// ============================================================================
// VIEWER OPERATIONS (Gateway/Player → Commodore → Foghorn proxy)
// ============================================================================

// ResolveViewerEndpoint resolves the best endpoint for a viewer
func (c *GRPCClient) ResolveViewerEndpoint(ctx context.Context, contentID, viewerIP, viewerToken string) (*sharedpb.ViewerEndpointResponse, error) {
	return c.ResolveViewerEndpointWithProtocol(ctx, contentID, viewerIP, viewerToken, "")
}

func (c *GRPCClient) ResolveViewerEndpointWithProtocol(ctx context.Context, contentID, viewerIP, viewerToken, protocol string) (*sharedpb.ViewerEndpointResponse, error) {
	req := &sharedpb.ViewerEndpointRequest{
		ContentId: contentID,
		Protocol:  protocol,
	}
	if viewerIP != "" {
		req.ViewerIp = &viewerIP
	}
	if viewerToken != "" {
		req.ViewerToken = &viewerToken
	}
	return c.ResolveViewer(ctx, req)
}

// ResolveViewer sends a complete viewer request, including the viewer's
// Origin and Referer when the caller received the viewer's HTTP request.
func (c *GRPCClient) ResolveViewer(ctx context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
	if c == nil {
		return nil, fmt.Errorf("CRITICAL: Commodore GRPCClient is nil")
	}
	if c.viewer == nil {
		return nil, fmt.Errorf("CRITICAL: Commodore.viewer client is nil - gRPC connection failed or not initialized?")
	}
	return c.viewer.ResolveViewerEndpoint(ctx, req)
}

// ResolveIngestEndpoint resolves the best ingest endpoint for StreamCrafter
func (c *GRPCClient) ResolveIngestEndpoint(ctx context.Context, streamKey, viewerIP string, protocol sharedpb.IngestProtocol) (*sharedpb.IngestEndpointResponse, error) {
	if c == nil {
		return nil, fmt.Errorf("CRITICAL: Commodore GRPCClient is nil")
	}
	if c.viewer == nil {
		return nil, fmt.Errorf("CRITICAL: Commodore.viewer client is nil - gRPC connection failed or not initialized?")
	}
	req := &sharedpb.IngestEndpointRequest{
		StreamKey: streamKey,
		Protocol:  protocol,
	}
	if viewerIP != "" {
		req.ViewerIp = &viewerIP
	}
	return c.viewer.ResolveIngestEndpoint(ctx, req)
}

// ============================================================================
// VOD OPERATIONS (Gateway → Commodore → Foghorn proxy)
// User-initiated video uploads (distinct from clips/DVR which are stream-derived)
// ============================================================================

// CreateVodUpload initiates a multipart upload for a VOD asset
func (c *GRPCClient) CreateVodUpload(ctx context.Context, req *sharedpb.CreateVodUploadRequest) (*sharedpb.CreateVodUploadResponse, error) {
	return c.vod.CreateVodUpload(ctx, req)
}

// ImportVodAsset imports a video from a URL as a VOD asset
func (c *GRPCClient) ImportVodAsset(ctx context.Context, req *sharedpb.ImportVodAssetRequest) (*sharedpb.ImportVodAssetResponse, error) {
	return c.vod.ImportVodAsset(ctx, req)
}

// CompleteVodUpload finalizes a multipart upload after all parts are uploaded
func (c *GRPCClient) CompleteVodUpload(ctx context.Context, req *sharedpb.CompleteVodUploadRequest) (*sharedpb.CompleteVodUploadResponse, error) {
	return c.vod.CompleteVodUpload(ctx, req)
}

// AbortVodUpload cancels an in-progress multipart upload
func (c *GRPCClient) AbortVodUpload(ctx context.Context, tenantID, uploadID string) (*sharedpb.AbortVodUploadResponse, error) {
	return c.vod.AbortVodUpload(ctx, &sharedpb.AbortVodUploadRequest{
		TenantId: tenantID,
		UploadId: uploadID,
	})
}

// GetVodUploadStatus reads server-authoritative state of an in-flight multipart upload.
func (c *GRPCClient) GetVodUploadStatus(ctx context.Context, tenantID, uploadID string) (*sharedpb.GetVodUploadStatusResponse, error) {
	return c.vod.GetVodUploadStatus(ctx, &sharedpb.GetVodUploadStatusRequest{
		TenantId: tenantID,
		UploadId: uploadID,
	})
}

// DeleteVodAsset deletes a VOD asset
func (c *GRPCClient) DeleteVodAsset(ctx context.Context, tenantID, artifactHash string) (*sharedpb.DeleteVodAssetResponse, error) {
	return c.vod.DeleteVodAsset(ctx, &sharedpb.DeleteVodAssetRequest{
		TenantId:     tenantID,
		ArtifactHash: artifactHash,
	})
}

// TerminateTenantStreams stops all active streams for a suspended tenant.
// Called by Purser when prepaid balance drops below threshold.
func (c *GRPCClient) TerminateTenantStreams(ctx context.Context, tenantID, reason string) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	response, err := c.internal.TerminateTenantStreams(withServiceAuth(ctx), &foghorncontrolpb.TerminateTenantStreamsRequest{
		TenantId: tenantID,
		Reason:   reason,
	})
	if err != nil && response == nil {
		response = grpcutil.StreamStopProgress(err)
	}
	return response, err
}

// InvalidateTenantCache clears cached suspension status for a tenant.
// Called by Purser when a tenant is reactivated after payment.
func (c *GRPCClient) InvalidateTenantCache(ctx context.Context, tenantID, reason string) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	return c.internal.InvalidateTenantCache(withServiceAuth(ctx), &foghorncontrolpb.InvalidateTenantCacheRequest{
		TenantId: tenantID,
		Reason:   reason,
	})
}

// ============================================================================
// CROSS-SERVICE: BILLING DATA ACCESS
// Called by Purser to avoid cross-service database access.
// ============================================================================

// GetTenantUserCount returns active and total user counts for a tenant.
// Called by Purser billing job for user-based billing calculations.
func (c *GRPCClient) GetTenantUserCount(ctx context.Context, tenantID string) (*commodorepb.GetTenantUserCountResponse, error) {
	return c.internal.GetTenantUserCount(withServiceAuth(ctx), &commodorepb.GetTenantUserCountRequest{
		TenantId: tenantID,
	})
}

// GetTenantPrimaryUser returns the primary user info for a tenant.
// Called by Purser billing job for billing notifications and invoices.
func (c *GRPCClient) GetTenantPrimaryUser(ctx context.Context, tenantID string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return c.internal.GetTenantPrimaryUser(withServiceAuth(ctx), &commodorepb.GetTenantPrimaryUserRequest{
		TenantId: tenantID,
	})
}

// CreateUserInTenant creates a user in an existing tenant.
// Used by CLI provisioning and admin operations. Requires service token auth.
func (c *GRPCClient) CreateUserInTenant(ctx context.Context, req *commodorepb.CreateUserInTenantRequest) (*commodorepb.CreateUserInTenantResponse, error) {
	return c.internal.CreateUserInTenant(ctx, req)
}

// ============================================================================
// NODE MANAGEMENT (Gateway → Commodore → Foghorn proxy)
// ============================================================================

func (c *GRPCClient) SetNodeCapacity(ctx context.Context, req *quartermasterpb.SetNodeCapacityRequest) (*quartermasterpb.NodeCapacity, error) {
	return c.nodeMgmt.SetNodeCapacity(ctx, req)
}
func (c *GRPCClient) GetNodeCapacity(ctx context.Context, req *quartermasterpb.GetNodeCapacityRequest) (*quartermasterpb.NodeCapacity, error) {
	return c.nodeMgmt.GetNodeCapacity(ctx, req)
}

// SetNodeMode sets a node's operational mode via Foghorn.
func (c *GRPCClient) SetNodeMode(ctx context.Context, req *foghorncontrolpb.SetNodeModeRequest) (*foghorncontrolpb.SetNodeModeResponse, error) {
	return c.nodeMgmt.SetNodeOperationalMode(ctx, req)
}

// GetNodeHealth returns real-time health for a node via Foghorn.
func (c *GRPCClient) GetNodeHealth(ctx context.Context, req *foghorncontrolpb.GetNodeHealthRequest) (*foghorncontrolpb.GetNodeHealthResponse, error) {
	return c.nodeMgmt.GetNodeHealth(ctx, req)
}

// ============================================================================
// PUSH TARGET SERVICE (Multistreaming)
// ============================================================================

// GetStreamPushTargets fetches enabled push targets for a stream (internal, used by Foghorn).
func (c *GRPCClient) GetStreamPushTargets(ctx context.Context, streamID, tenantID string) ([]*commodorepb.PushTargetInternal, error) {
	resp, err := c.pushTarget.GetStreamPushTargets(withServiceAuth(ctx), &commodorepb.GetStreamPushTargetsRequest{
		StreamId: streamID,
		TenantId: tenantID,
	})
	if err != nil {
		return nil, err
	}
	if resp.PushTargetsComplete != nil && !resp.GetPushTargetsComplete() {
		return nil, fmt.Errorf("commodore returned an incomplete push-target set")
	}
	return resp.GetPushTargets(), nil
}

// GetStreamAbuseContexts reads the titles and endpoint hosts of the given
// tenant-scoped streams for Foghorn's abuse evaluator.
func (c *GRPCClient) GetStreamAbuseContexts(ctx context.Context, refs []*commodorepb.StreamAbuseContextRef) ([]*commodorepb.StreamAbuseContext, error) {
	resp, err := c.internal.GetStreamAbuseContexts(withServiceAuth(ctx), &commodorepb.GetStreamAbuseContextsRequest{Streams: refs})
	if err != nil {
		return nil, err
	}
	return resp.GetStreams(), nil
}

// UpdatePushTargetStatus updates the status of a push target (internal, used by Foghorn).
func (c *GRPCClient) UpdatePushTargetStatus(ctx context.Context, id, tenantID, status, reasonCode string, lastError *string) error {
	req := &commodorepb.UpdatePushTargetStatusRequest{
		Id:       id,
		TenantId: tenantID,
		Status:   status,
		Reason:   pushTargetStatusReason(reasonCode),
	}
	if lastError != nil {
		req.LastError = lastError
	}
	_, err := c.pushTarget.UpdatePushTargetStatus(withServiceAuth(ctx), req)
	return err
}

func pushTargetStatusReason(reasonCode string) commodorepb.PushTargetStatusReason {
	switch reasonCode {
	case "connected":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CONNECTED
	case "completed":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_COMPLETED
	case "destination_rejected":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_DESTINATION_REJECTED
	case "network_error":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_NETWORK_ERROR
	case "process_error":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_PROCESS_ERROR
	case "capacity_exhausted":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CAPACITY_EXHAUSTED
	case "configuration_error":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CONFIGURATION_ERROR
	case "edge_upgrade_required":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_EDGE_UPGRADE_REQUIRED
	case "media_selection_failed":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_MEDIA_SELECTION_FAILED
	case "blocked_destination":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_BLOCKED_DESTINATION
	case "stopped":
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_STOPPED
	default:
		return commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_UNSPECIFIED
	}
}

// CreatePushTarget creates a new push target (Gateway → Commodore).
func (c *GRPCClient) CreatePushTarget(ctx context.Context, req *commodorepb.CreatePushTargetRequest) (*commodorepb.PushTarget, error) {
	return c.pushTarget.CreatePushTarget(ctx, req)
}

// ListPushTargets lists push targets for a stream (Gateway → Commodore).
func (c *GRPCClient) ListPushTargets(ctx context.Context, streamID string) (*commodorepb.ListPushTargetsResponse, error) {
	return c.pushTarget.ListPushTargets(ctx, &commodorepb.ListPushTargetsRequest{StreamId: streamID})
}

// UpdatePushTarget updates a push target (Gateway → Commodore).
func (c *GRPCClient) UpdatePushTarget(ctx context.Context, req *commodorepb.UpdatePushTargetRequest) (*commodorepb.PushTarget, error) {
	return c.pushTarget.UpdatePushTarget(ctx, req)
}

// DeletePushTarget deletes a push target (Gateway → Commodore).
func (c *GRPCClient) DeletePushTarget(ctx context.Context, id string) (*commodorepb.DeletePushTargetResponse, error) {
	return c.pushTarget.DeletePushTarget(ctx, &commodorepb.DeletePushTargetRequest{Id: id})
}

// CreateSigningKey generates a new ES256 keypair. The private PEM in the
// response is shown to the customer ONCE; FrameWorks stores only the public.
func (c *GRPCClient) CreateSigningKey(ctx context.Context, name string) (*commodorepb.CreateSigningKeyResponse, error) {
	return c.playbackAuth.CreateSigningKey(ctx, &commodorepb.CreateSigningKeyRequest{Name: name})
}

// GetSigningKey fetches a single signing key. Tenant-scoped.
func (c *GRPCClient) GetSigningKey(ctx context.Context, id string) (*commodorepb.SigningKey, error) {
	return c.playbackAuth.GetSigningKey(ctx, &commodorepb.GetSigningKeyRequest{Id: id})
}

// ListSigningKeys lists signing keys for the tenant with optional status filter.
func (c *GRPCClient) ListSigningKeys(ctx context.Context, statusFilter string, limit int32, afterID string) (*commodorepb.ListSigningKeysResponse, error) {
	return c.playbackAuth.ListSigningKeys(ctx, &commodorepb.ListSigningKeysRequest{
		StatusFilter: statusFilter,
		Limit:        limit,
		AfterId:      afterID,
	})
}

// RevokeSigningKey marks a signing key revoked. Triggers cache + session
// invalidation across the tenant's protected playback objects.
func (c *GRPCClient) RevokeSigningKey(ctx context.Context, id string) (*commodorepb.SigningKey, error) {
	return c.playbackAuth.RevokeSigningKey(ctx, &commodorepb.RevokeSigningKeyRequest{Id: id})
}

// SetPlaybackPolicy persists a per-object playback access policy and triggers
// the cache-invalidate + invalidate_sessions fanout.
func (c *GRPCClient) SetPlaybackPolicy(ctx context.Context, req *commodorepb.SetPlaybackPolicyRequest) (*commodorepb.SetPlaybackPolicyResponse, error) {
	return c.playbackAuth.SetPlaybackPolicy(ctx, req)
}

// ResolvePlaybackPolicy returns policy data for public reads. Webhook secrets
// are intentionally omitted.
func (c *GRPCClient) ResolvePlaybackPolicy(ctx context.Context, playbackID string) (*commodorepb.ResolvePlaybackPolicyResponse, error) {
	return c.internal.ResolvePlaybackPolicy(ctx, &commodorepb.ResolvePlaybackPolicyRequest{PlaybackId: playbackID})
}

// ResolvePlaybackPolicyForEnforcement returns policy data needed to make an
// allow/deny decision, including the decrypted webhook secret.
func (c *GRPCClient) ResolvePlaybackPolicyForEnforcement(ctx context.Context, playbackID string) (*commodorepb.ResolvePlaybackPolicyResponse, error) {
	return c.internal.ResolvePlaybackPolicy(withServiceAuth(ctx), &commodorepb.ResolvePlaybackPolicyRequest{
		PlaybackId:           playbackID,
		IncludeWebhookSecret: true,
	})
}

// ResolvePlaybackPolicyByInternalName is the same RPC keyed by MistServer's
// internal stream name — used by Foghorn's USER_NEW handler, which has the
// internal_name from the trigger payload but not the public playback_id.
func (c *GRPCClient) ResolvePlaybackPolicyByInternalName(ctx context.Context, internalName string) (*commodorepb.ResolvePlaybackPolicyResponse, error) {
	return c.internal.ResolvePlaybackPolicy(withServiceAuth(ctx), &commodorepb.ResolvePlaybackPolicyRequest{
		InternalName:         internalName,
		IncludeWebhookSecret: true,
	})
}

// RecordSigningKeyUse records successful JWT use for rotation/audit metadata.
func (c *GRPCClient) RecordSigningKeyUse(ctx context.Context, tenantID, kid string) error {
	_, err := c.internal.RecordSigningKeyUse(withServiceAuth(ctx), &commodorepb.RecordSigningKeyUseRequest{
		TenantId: tenantID,
		Kid:      kid,
	})
	return err
}

// AdminSetUserActive changes user access. Requires a platform-operator JWT.
func (c *GRPCClient) AdminSetUserActive(ctx context.Context, req *commodorepb.AdminSetUserActiveRequest) (*commodorepb.AdminSetUserActiveResponse, error) {
	return c.user.AdminSetUserActive(ctx, req)
}

// AdminDeactivateTenant closes account access. Requires a platform-operator JWT.
func (c *GRPCClient) AdminDeactivateTenant(ctx context.Context, req *commodorepb.AdminDeactivateTenantRequest) error {
	_, err := c.user.AdminDeactivateTenant(ctx, req)
	return err
}

// AdminEraseTenant records the request to erase a closed account. Requires a platform-operator JWT.
func (c *GRPCClient) AdminEraseTenant(ctx context.Context, req *commodorepb.AdminEraseTenantRequest) (*commodorepb.AccountErasure, error) {
	return c.user.AdminEraseTenant(ctx, req)
}

// AdminSuspendTenant refuses a tenant's access until it is unsuspended. Requires a platform-operator JWT.
func (c *GRPCClient) AdminSuspendTenant(ctx context.Context, req *commodorepb.AdminSuspendTenantRequest) (*commodorepb.AdminTenantSuspensionResponse, error) {
	return c.user.AdminSuspendTenant(ctx, req)
}

// AdminUnsuspendTenant ends a tenant's suspension. Requires a platform-operator JWT.
func (c *GRPCClient) AdminUnsuspendTenant(ctx context.Context, req *commodorepb.AdminUnsuspendTenantRequest) (*commodorepb.AdminTenantSuspensionResponse, error) {
	return c.user.AdminUnsuspendTenant(ctx, req)
}

// AdminAddBlocklistEntry adds or replaces a platform blocklist entry. Requires a platform-operator JWT.
func (c *GRPCClient) AdminAddBlocklistEntry(ctx context.Context, req *commodorepb.AdminAddBlocklistEntryRequest) (*commodorepb.AdminAddBlocklistEntryResponse, error) {
	return c.user.AdminAddBlocklistEntry(ctx, req)
}

// AdminListBlocklistEntries lists platform blocklist entries. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListBlocklistEntries(ctx context.Context, req *commodorepb.AdminListBlocklistEntriesRequest) (*commodorepb.AdminListBlocklistEntriesResponse, error) {
	return c.user.AdminListBlocklistEntries(ctx, req)
}

// AdminRemoveBlocklistEntry removes a platform blocklist entry. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRemoveBlocklistEntry(ctx context.Context, req *commodorepb.AdminRemoveBlocklistEntryRequest) (*commodorepb.AdminRemoveBlocklistEntryResponse, error) {
	return c.user.AdminRemoveBlocklistEntry(ctx, req)
}

// AdminSetSignupNetworkList replaces a named list of networks that may not create accounts. Requires a platform-operator JWT.
func (c *GRPCClient) AdminSetSignupNetworkList(ctx context.Context, req *commodorepb.AdminSetSignupNetworkListRequest) (*commodorepb.AdminSetSignupNetworkListResponse, error) {
	return c.user.AdminSetSignupNetworkList(ctx, req)
}

// AdminRemoveSignupNetworkList removes a sign-up network list. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRemoveSignupNetworkList(ctx context.Context, req *commodorepb.AdminRemoveSignupNetworkListRequest) (*commodorepb.AdminRemoveSignupNetworkListResponse, error) {
	return c.user.AdminRemoveSignupNetworkList(ctx, req)
}

// AdminListSignupNetworkLists lists the sign-up network lists. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListSignupNetworkLists(ctx context.Context, req *commodorepb.AdminListSignupNetworkListsRequest) (*commodorepb.AdminListSignupNetworkListsResponse, error) {
	return c.user.AdminListSignupNetworkLists(ctx, req)
}

// AdminPreviewAccountBlock counts the existing tenants an account blocklist entry would match. Requires a platform-operator JWT.
func (c *GRPCClient) AdminPreviewAccountBlock(ctx context.Context, req *commodorepb.AdminPreviewAccountBlockRequest) (*commodorepb.AdminPreviewAccountBlockResponse, error) {
	return c.user.AdminPreviewAccountBlock(ctx, req)
}

// AdminCreateOperatorReadToken creates a read-only credential for an external watcher. Requires a platform-operator JWT.
func (c *GRPCClient) AdminCreateOperatorReadToken(ctx context.Context, req *commodorepb.AdminCreateOperatorReadTokenRequest) (*commodorepb.AdminCreateOperatorReadTokenResponse, error) {
	return c.user.AdminCreateOperatorReadToken(ctx, req)
}

// AdminListOperatorReadTokens lists the read-only credentials without their values. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListOperatorReadTokens(ctx context.Context, req *commodorepb.AdminListOperatorReadTokensRequest) (*commodorepb.AdminListOperatorReadTokensResponse, error) {
	return c.user.AdminListOperatorReadTokens(ctx, req)
}

// AdminRevokeOperatorReadToken revokes one read-only credential. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRevokeOperatorReadToken(ctx context.Context, req *commodorepb.AdminRevokeOperatorReadTokenRequest) (*commodorepb.AdminRevokeOperatorReadTokenResponse, error) {
	return c.user.AdminRevokeOperatorReadToken(ctx, req)
}

// ValidateOperatorReadToken checks a presented read token for a scope, with
// service credentials.
func (c *GRPCClient) ValidateOperatorReadToken(ctx context.Context, req *commodorepb.ValidateOperatorReadTokenRequest) (*commodorepb.ValidateOperatorReadTokenResponse, error) {
	return c.internal.ValidateOperatorReadToken(withServiceAuth(ctx), req)
}

// AdminPauseSignups refuses new accounts of the given methods until the pause expires. Requires a platform-operator JWT.
func (c *GRPCClient) AdminPauseSignups(ctx context.Context, req *commodorepb.AdminPauseSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	return c.user.AdminPauseSignups(ctx, req)
}

// AdminListSignupPauses lists the unexpired sign-up pauses. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListSignupPauses(ctx context.Context, req *commodorepb.AdminListSignupPausesRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	return c.user.AdminListSignupPauses(ctx, req)
}

// AdminResumeSignups lifts the pauses of the given methods. Requires a platform-operator JWT.
func (c *GRPCClient) AdminResumeSignups(ctx context.Context, req *commodorepb.AdminResumeSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	return c.user.AdminResumeSignups(ctx, req)
}

// AdminWatchTenant puts a tenant under observation without affecting it. Requires a platform-operator JWT.
func (c *GRPCClient) AdminWatchTenant(ctx context.Context, req *commodorepb.AdminWatchTenantRequest) (*commodorepb.AdminWatchTenantResponse, error) {
	return c.user.AdminWatchTenant(ctx, req)
}

// AdminListWatchedTenants lists the tenants under observation. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListWatchedTenants(ctx context.Context, req *commodorepb.AdminListWatchedTenantsRequest) (*commodorepb.AdminListWatchedTenantsResponse, error) {
	return c.user.AdminListWatchedTenants(ctx, req)
}

// AdminUnwatchTenant ends a tenant's observation. Requires a platform-operator JWT.
func (c *GRPCClient) AdminUnwatchTenant(ctx context.Context, req *commodorepb.AdminUnwatchTenantRequest) (*commodorepb.AdminUnwatchTenantResponse, error) {
	return c.user.AdminUnwatchTenant(ctx, req)
}

// AdminListSharedAccountFacts answers which account facts of a tenant other tenants share. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListSharedAccountFacts(ctx context.Context, req *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error) {
	return c.user.AdminListSharedAccountFacts(ctx, req)
}

// AdminBlockTenantIdentifiers blocks a tenant's wallets, mailboxes and the
// given publisher addresses. Requires a platform-operator JWT.
func (c *GRPCClient) AdminBlockTenantIdentifiers(ctx context.Context, req *commodorepb.AdminBlockTenantIdentifiersRequest) (*commodorepb.AdminBlockTenantIdentifiersResponse, error) {
	return c.user.AdminBlockTenantIdentifiers(ctx, req)
}

// AdminStopStream blocks a stream and stops its push ingest. Requires a platform-operator JWT.
func (c *GRPCClient) AdminStopStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return c.user.AdminStopStream(ctx, req)
}

// AdminGetTenantContainment reads which credentials of a tenant still work. Requires a platform-operator JWT.
func (c *GRPCClient) AdminGetTenantContainment(ctx context.Context, req *commodorepb.AdminGetTenantContainmentRequest) (*commodorepb.AdminGetTenantContainmentResponse, error) {
	return c.user.AdminGetTenantContainment(ctx, req)
}

// AdminListTenantEnabledPushTargets pages a tenant's enabled push targets without credentials. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListTenantEnabledPushTargets(ctx context.Context, req *commodorepb.AdminListTenantEnabledPushTargetsRequest) (*commodorepb.AdminListTenantEnabledPushTargetsResponse, error) {
	return c.user.AdminListTenantEnabledPushTargets(ctx, req)
}

// AdminRevokeTenantSessions revokes the sessions and refresh tokens of a tenant's users. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRevokeTenantSessions(ctx context.Context, req *commodorepb.AdminRevokeTenantSessionsRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return c.user.AdminRevokeTenantSessions(ctx, req)
}

// AdminRevokeTenantAPIToken revokes one API token of a tenant. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRevokeTenantAPIToken(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return c.user.AdminRevokeTenantAPIToken(ctx, req)
}

// AdminRevokeTenantSigningKey revokes one playback signing key of a tenant. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRevokeTenantSigningKey(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return c.user.AdminRevokeTenantSigningKey(ctx, req)
}

// AdminDisableTenantPushTarget disables one push target of a tenant. Requires a platform-operator JWT.
func (c *GRPCClient) AdminDisableTenantPushTarget(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return c.user.AdminDisableTenantPushTarget(ctx, req)
}

// AdminBlockStream refuses a stream's ingest and playback. Requires a platform-operator JWT.
func (c *GRPCClient) AdminBlockStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return c.user.AdminBlockStream(ctx, req)
}

// AdminUnblockStream ends an operator stream block. Requires a platform-operator JWT.
func (c *GRPCClient) AdminUnblockStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return c.user.AdminUnblockStream(ctx, req)
}

// AdminInspectStream reads a stream's owner, state and operator-signed
// thumbnail links. Requires a platform-operator JWT.
func (c *GRPCClient) AdminInspectStream(ctx context.Context, req *commodorepb.AdminInspectStreamRequest) (*commodorepb.AdminInspectStreamResponse, error) {
	return c.user.AdminInspectStream(ctx, req)
}

// ListEnforcedBlocklist returns the unexpired platform blocklist entries of
// the given types, with service credentials.
func (c *GRPCClient) ListEnforcedBlocklist(ctx context.Context, entryTypes []string) (*commodorepb.ListEnforcedBlocklistResponse, error) {
	return c.internal.ListEnforcedBlocklist(withServiceAuth(ctx), &commodorepb.ListEnforcedBlocklistRequest{EntryTypes: entryTypes})
}

// ReportBlocklistHits adds refusals counted per platform blocklist entry, with
// service credentials.
func (c *GRPCClient) ReportBlocklistHits(ctx context.Context, hits []*commodorepb.BlocklistHit) error {
	_, err := c.internal.ReportBlocklistHits(withServiceAuth(ctx), &commodorepb.ReportBlocklistHitsRequest{Hits: hits})
	return err
}

// IsBlocked reports whether value is on the platform blocklist as entryType,
// such as a Stripe card fingerprint as "card_fingerprint", and returns the
// matching entry ID. Uses service credentials.
func (c *GRPCClient) IsBlocked(ctx context.Context, entryType, value string) (bool, string, error) {
	resp, err := c.internal.CheckBlocklist(withServiceAuth(ctx), &commodorepb.CheckBlocklistRequest{EntryType: entryType, Value: value})
	if err != nil {
		return false, "", err
	}
	return resp.GetBlocked(), resp.GetEntryId(), nil
}

// ListWithheldAssetKeys returns the thumbnail asset keys Chandler serves only
// to operators, with service credentials.
func (c *GRPCClient) ListWithheldAssetKeys(ctx context.Context) (*commodorepb.ListWithheldAssetKeysResponse, error) {
	return c.internal.ListWithheldAssetKeys(withServiceAuth(ctx), &commodorepb.ListWithheldAssetKeysRequest{})
}

// AdminListTenantUsers lists a tenant's users and wallet addresses. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListTenantUsers(ctx context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	return c.user.AdminListTenantUsers(ctx, req)
}

// AdminListAccountHistory reads the private audit. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListAccountHistory(ctx context.Context, req *commodorepb.AdminListAccountHistoryRequest) (*commodorepb.AdminListAccountHistoryResponse, error) {
	return c.user.AdminListAccountHistory(ctx, req)
}

// AdminGetTenantAccountState reads closure synchronization and pending session
// stops. Requires a platform-operator JWT.
func (c *GRPCClient) AdminGetTenantAccountState(ctx context.Context, tenantID string) (*commodorepb.TenantAccountState, error) {
	return c.user.AdminGetTenantAccountState(ctx, &commodorepb.AdminGetTenantAccountStateRequest{TenantId: tenantID})
}

// AdminRetireIngestCell records a permanently removed cell. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRetireIngestCell(ctx context.Context, req *commodorepb.AdminRetireIngestCellRequest) (*commodorepb.AdminRetireIngestCellResponse, error) {
	return c.user.AdminRetireIngestCell(ctx, req)
}

// AdminUnretireIngestCell removes a cell's retirement record. Requires a platform-operator JWT.
func (c *GRPCClient) AdminUnretireIngestCell(ctx context.Context, req *commodorepb.AdminUnretireIngestCellRequest) (*commodorepb.AdminUnretireIngestCellResponse, error) {
	return c.user.AdminUnretireIngestCell(ctx, req)
}

// AcquirePublisherLease takes mutable ownership under an existing signed pair.
// Lease results are never cached: configuration authority cannot prove exclusivity.
func (c *GRPCClient) AcquirePublisherLease(ctx context.Context, request *commodorepb.PublisherLeaseRequest) (*commodorepb.PublisherLeaseResponse, error) {
	return c.internal.AcquirePublisherLease(withServiceAuth(ctx), request)
}

// GetPublisherLease checks an exact execution without acquiring or renewing it.
func (c *GRPCClient) GetPublisherLease(ctx context.Context, request *commodorepb.PublisherLeaseRequest) (*commodorepb.PublisherLeaseResponse, error) {
	return c.internal.GetPublisherLease(withServiceAuth(ctx), request)
}

// RenewPublisherLeases never falls back to the claim-establishing legacy RPC.
func (c *GRPCClient) RenewPublisherLeases(ctx context.Context, streams []*commodorepb.ActiveIngestStream) (*commodorepb.SyncActiveIngestPlacementResponse, error) {
	response, err := c.internal.RenewPublisherLeases(withServiceAuth(ctx), &commodorepb.SyncActiveIngestPlacementRequest{Renew: streams})
	if err == nil {
		err = requirePublisherExecutionFences(response, streams)
	}
	return response, err
}

// AbandonPublisherLease durably fences a definitive edge refusal, including
// executions whose acquire reply never reached the cell.
func (c *GRPCClient) AbandonPublisherLease(ctx context.Context, cellID, nodeID, executionToken string) error {
	_, err := c.internal.AbandonPublisherLease(withServiceAuth(ctx), &commodorepb.AbandonPublisherLeaseRequest{ControlCellId: cellID, NodeId: nodeID, ExecutionToken: executionToken})
	return err
}

func (c *GRPCClient) AdminRecordDiagnosticRead(ctx context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
	_, err := c.user.AdminRecordDiagnosticRead(ctx, req)
	return err
}

func (c *GRPCClient) AdminResolveAsset(ctx context.Context, req *commodorepb.AdminResolveAssetRequest) (*commodorepb.AdminResolveAssetResponse, error) {
	return c.user.AdminResolveAsset(ctx, req)
}

func (c *GRPCClient) AdminListTenantMediaCatalog(ctx context.Context, req *commodorepb.AdminListTenantMediaCatalogRequest) (*commodorepb.AdminListTenantMediaCatalogResponse, error) {
	return c.user.AdminListTenantMediaCatalog(ctx, req)
}

func (c *GRPCClient) DiagnoseStream(ctx context.Context, identifier string) (*commodorepb.DiagnoseStreamResponse, error) {
	return c.stream.DiagnoseStream(ctx, &commodorepb.DiagnoseStreamRequest{Identifier: identifier})
}

// AdminListTenantStreams pages one tenant's streams without credentials. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListTenantStreams(ctx context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	return c.stream.AdminListTenantStreams(ctx, req)
}

// AdminGetTenantInventory reads a tenant's sources and push targets as scheme and host, and its stored media totals.
// Requires a platform-operator JWT.
func (c *GRPCClient) AdminGetTenantInventory(ctx context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error) {
	return c.stream.AdminGetTenantInventory(ctx, req)
}

func (c *GRPCClient) GetTranscodeLadderPolicy(ctx context.Context, req *commodorepb.GetTranscodeLadderPolicyRequest) (*commodorepb.TranscodeLadderPolicy, error) {
	return c.internal.GetTranscodeLadderPolicy(ctx, req)
}

func (c *GRPCClient) SetTenantTranscodeLadder(ctx context.Context, req *commodorepb.SetTenantTranscodeLadderRequest) (*commodorepb.TranscodeLadderPolicy, error) {
	return c.internal.SetTenantTranscodeLadder(ctx, req)
}

func (c *GRPCClient) SetVodOriginalPolicy(ctx context.Context, req *commodorepb.SetVodOriginalPolicyRequest) (*commodorepb.GetMediaRetentionPolicyResponse, error) {
	return c.internal.SetVodOriginalPolicy(ctx, req)
}

func (c *GRPCClient) CreateVodOriginalDownload(ctx context.Context, req *sharedpb.CreateVodOriginalDownloadRequest) (*sharedpb.CreateVodOriginalDownloadResponse, error) {
	return c.vod.CreateVodOriginalDownload(ctx, req)
}

func (c *GRPCClient) DeleteVodOriginal(ctx context.Context, req *sharedpb.DeleteVodOriginalRequest) (*sharedpb.DeleteVodOriginalResponse, error) {
	return c.vod.DeleteVodOriginal(ctx, req)
}

func (c *GRPCClient) CreateMediaDownload(ctx context.Context, req *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
	return c.vod.CreateMediaDownload(ctx, req)
}

func (c *GRPCClient) GetStreamIngestStates(ctx context.Context, streamIDs []string) (*foghorncontrolpb.GetStreamIngestStatesResponse, error) {
	return c.stream.GetStreamIngestStates(ctx, &foghorncontrolpb.GetStreamIngestStatesRequest{StreamIds: streamIDs})
}

func (c *GRPCClient) ListStreamArtifacts(ctx context.Context, req *commodorepb.ListStreamArtifactsRequest) (*commodorepb.ListStreamArtifactsResponse, error) {
	return c.stream.ListStreamArtifacts(ctx, req)
}
func (c *GRPCClient) GetDVRRecording(ctx context.Context, id string) (*sharedpb.DVRInfo, error) {
	return c.dvr.GetDVRRecording(ctx, &commodorepb.GetDVRRecordingRequest{Id: id})
}

func (c *GRPCClient) RefreshStreamKeyAndEndIngest(ctx context.Context, streamID string) (*commodorepb.RefreshStreamKeyResponse, error) {
	return c.stream.RefreshStreamKeyAndEndIngest(ctx, &commodorepb.RefreshStreamKeyRequest{StreamId: streamID, EndActiveSession: true})
}
func (c *GRPCClient) DisconnectIngest(ctx context.Context, streamID string) (*commodorepb.DisconnectIngestResponse, error) {
	return c.stream.DisconnectIngest(ctx, &commodorepb.DisconnectIngestRequest{StreamId: streamID})
}

// GetTenantFreeEligibility obtains a fail-closed resource proof for a Free transition.
func (c *GRPCClient) GetTenantFreeEligibility(ctx context.Context, req *commodorepb.GetTenantFreeEligibilityRequest) (*commodorepb.GetTenantFreeEligibilityResponse, error) {
	return c.internal.GetTenantFreeEligibility(withServiceAuth(ctx), req)
}
