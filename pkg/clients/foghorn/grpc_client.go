package foghorn

import (
	"context"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	configpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const InternalServerName = "foghorn.internal"

// GRPCClient is the gRPC client for Foghorn control plane services
type GRPCClient struct {
	conn      *grpc.ClientConn
	clip      foghornpb.ClipControlServiceClient
	dvr       foghornpb.DVRControlServiceClient
	viewer    foghornpb.ViewerControlServiceClient
	vod       foghornpb.VodControlServiceClient
	tenant    foghornpb.TenantControlServiceClient
	authority foghornpb.MediaAuthorityControlServiceClient
	placement foghornpb.MediaPlacementControlServiceClient
	edge      foghornpb.EdgeProvisioningServiceClient
	nodeMgmt  foghornpb.NodeControlServiceClient
	relay     foghornrelaypb.FoghornRelayClient
	logger    logging.Logger
	timeout   time.Duration
	bootstrap bool
}

// GRPCConfig represents the configuration for the Foghorn gRPC client
type GRPCConfig struct {
	// GRPCAddr is the gRPC server address (host:port, no scheme)
	GRPCAddr string
	// Timeout for gRPC calls
	Timeout time.Duration
	// Logger for the client
	Logger logging.Logger
	// ServiceToken for service-to-service authentication.
	ServiceToken string
	// CircuitBreakerName identifies this destination in breaker metrics. Pooled
	// cross-cell clients set a stable cell-specific value.
	CircuitBreakerName string
	// UseTLS enables TLS transport. Uses system CA pool for validation.
	UseTLS     bool
	CACertFile string
	CACertPEM  string
	ServerName string
	// ClientCertFile and ClientKeyFile are the caller's internal-CA leaf,
	// presented when the Foghorn asks for one. A peer Foghorn authenticates a
	// federation PeerChannel by it.
	ClientCertFile string
	ClientKeyFile  string
	// AllowInsecure disables TLS for operator-local/debug gRPC paths.
	AllowInsecure bool
	// Bootstrap uses the public replica pool without queueing an interactive RPC
	// behind an unusable TLS channel. Durable callers retain wait-for-ready.
	Bootstrap bool
	// KeepConnected stops the channel from going idle and closing its
	// transport between calls, so a call does not pay a TCP and TLS
	// handshake inside its own deadline. The owner closes the client.
	KeepConnected bool
}

// authInterceptor propagates service authentication to Foghorn. Commodore has
// already authorized and tenant-bound these calls, so caller identity metadata
// must not cross this service boundary beside the service bearer.
func authInterceptor(serviceToken string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = grpcutil.WithOutgoingRequestID(ctx)
		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Delete("x-user-id")
		md.Delete("x-tenant-id")

		if token := outgoingAuthToken(ctx, serviceToken); token != "" {
			md.Set("authorization", "Bearer "+token)
		}

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func streamAuthInterceptor(serviceToken string) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Delete("x-user-id")
		md.Delete("x-tenant-id")

		if token := outgoingAuthToken(ctx, serviceToken); token != "" {
			md.Set("authorization", "Bearer "+token)
		}

		ctx = metadata.NewOutgoingContext(ctx, md)
		return streamer(ctx, desc, cc, method, opts...)
	}
}

// timeoutInterceptor bounds calls made through Conn or Relay at the configured
// transport ceiling while preserving a caller's shorter operation deadline.
func timeoutInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		// EraseTenantMedia works for as long as its caller allows.
		if timeout <= 0 || method == foghornpb.TenantControlService_EraseTenantMedia_FullMethodName {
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

type operatorBearerKey struct{}

// WithOperatorBearer makes this client send jwt instead of its service
// credential for calls made with the returned context. Only operator tooling
// holding the operator's own session sets it. A service forwarding a caller's
// context never does, so a caller JWT still never crosses into Foghorn.
func WithOperatorBearer(ctx context.Context, jwt string) context.Context {
	return context.WithValue(ctx, operatorBearerKey{}, jwt)
}

type operatorBearerSourceKey struct{}

// WithOperatorBearerSource is WithOperatorBearer for a command that can
// outlive its access token: source is read on every call and returns the
// operator's current token, renewed by the caller as it nears expiry.
func WithOperatorBearerSource(ctx context.Context, source func() string) context.Context {
	return context.WithValue(ctx, operatorBearerSourceKey{}, source)
}

// OperatorBearer is the bearer a call made with ctx sends from a client with
// no configured service token: the operator token when ctx carries one.
func OperatorBearer(ctx context.Context) string {
	return outgoingAuthToken(ctx, "")
}

func outgoingAuthToken(ctx context.Context, configuredServiceToken string) string {
	if source, ok := ctx.Value(operatorBearerSourceKey{}).(func() string); ok && source != nil {
		if bearer := source(); bearer != "" {
			return bearer
		}
	}
	if bearer, ok := ctx.Value(operatorBearerKey{}).(string); ok && bearer != "" {
		return bearer
	}
	if configuredServiceToken != "" {
		return configuredServiceToken
	}
	if contextServiceToken := ctxkeys.GetServiceToken(ctx); contextServiceToken != "" {
		return contextServiceToken
	}
	return ""
}

// NewGRPCClient creates a new gRPC client for Foghorn
func NewGRPCClient(config GRPCConfig) (*GRPCClient, error) {
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}

	tlsCfg := foghornClientTLSConfig(config)
	transport, err := grpcutil.ClientTLS(tlsCfg, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Foghorn gRPC TLS: %w", err)
	}
	breakerName := config.CircuitBreakerName
	if breakerName == "" {
		breakerName = "foghorn"
	}

	// Connect to gRPC server with auth interceptor for user context and service token fallback
	target := config.GRPCAddr
	var replicaOpts []grpc.DialOption
	if config.Bootstrap {
		target, replicaOpts = grpcutil.ReplicaTarget(config.GRPCAddr)
	}
	unaryInterceptors := []grpc.UnaryClientInterceptor{timeoutInterceptor(config.Timeout), authInterceptor(config.ServiceToken)}
	streamInterceptors := []grpc.StreamClientInterceptor{streamAuthInterceptor(config.ServiceToken)}
	if !config.Bootstrap {
		unaryInterceptors = append(unaryInterceptors, clients.FailsafeUnaryInterceptorWithMethodIsolation(
			breakerName, map[string]string{foghornpb.MediaAuthorityControlService_ApplyMediaAuthority_FullMethodName: breakerName + "-media-authority"}, config.Logger,
			clients.WithRPCTimeout(config.Timeout)))
		streamInterceptors = append(streamInterceptors, clients.FailsafeStreamInterceptor(breakerName, config.Logger))
	}
	opts := []grpc.DialOption{
		transport,
		grpc.WithDefaultCallOptions(grpc.WaitForReady(!config.Bootstrap)),
		grpc.WithChainUnaryInterceptor(unaryInterceptors...),
		grpc.WithChainStreamInterceptor(streamInterceptors...),
		// PeerChannel is open for the life of a federation peering and carries no
		// frames at all on a cluster with no live streams. Without pings a path
		// black-holed by a NAT or firewall idle reap is never noticed: the receive
		// side blocks forever, the peer still reads as connected, and the first
		// lifecycle broadcast after that is enqueued into a mailbox whose Send is
		// already doomed. PermitWithoutStream is off; the stream is always open.
		grpcutil.ReplicaClientKeepalive(),
		grpcutil.WithReconnectBackoff(),
	}
	opts = append(opts, replicaOpts...)
	if config.KeepConnected {
		opts = append(opts, grpc.WithIdleTimeout(0))
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Foghorn gRPC: %w", err)
	}

	return &GRPCClient{
		conn:      conn,
		clip:      foghornpb.NewClipControlServiceClient(conn),
		dvr:       foghornpb.NewDVRControlServiceClient(conn),
		viewer:    foghornpb.NewViewerControlServiceClient(conn),
		vod:       foghornpb.NewVodControlServiceClient(conn),
		tenant:    foghornpb.NewTenantControlServiceClient(conn),
		authority: foghornpb.NewMediaAuthorityControlServiceClient(conn),
		placement: foghornpb.NewMediaPlacementControlServiceClient(conn),
		edge:      foghornpb.NewEdgeProvisioningServiceClient(conn),
		nodeMgmt:  foghornpb.NewNodeControlServiceClient(conn),
		relay:     foghornrelaypb.NewFoghornRelayClient(conn),
		logger:    config.Logger,
		timeout:   config.Timeout,
		bootstrap: config.Bootstrap,
	}, nil
}

// ApplyMediaAuthority delivers one signed, cell-bound authority to Foghorn's
// durable local store. Duplicate versions are successful acknowledgements.
func (c *GRPCClient) ApplyMediaAuthority(ctx context.Context, authority *mediaauthoritypb.SignedAuthorityEnvelope) (*foghornpb.ApplyMediaAuthorityResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.authority.ApplyMediaAuthority(ctx, &foghornpb.ApplyMediaAuthorityRequest{Authority: authority})
}

func (c *GRPCClient) GetMediaCellPlacementCapability(ctx context.Context) (*foghornpb.MediaCellPlacementCapability, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.authority.GetMediaCellPlacementCapability(ctx, &emptypb.Empty{})
}

func foghornClientTLSConfig(config GRPCConfig) grpcutil.ClientTLSConfig {
	tlsCfg := grpcutil.ClientTLSConfig{
		CACertFile:        config.CACertFile,
		CACertPEM:         config.CACertPEM,
		ServerName:        config.ServerName,
		DefaultServerName: InternalServerName,
		CertFile:          config.ClientCertFile,
		KeyFile:           config.ClientKeyFile,
	}
	if config.AllowInsecure {
		tlsCfg.AllowInsecure = true
		return tlsCfg
	}
	if config.UseTLS || config.CACertFile != "" || config.CACertPEM != "" || config.ServerName != "" || grpcutil.AddrIsFQDN(config.GRPCAddr) || configpkg.IsProduction() {
		return tlsCfg
	}
	tlsCfg.AllowInsecure = true
	return tlsCfg
}

// Conn exposes the underlying connection for satellite clients
// (pkg/clients/foghorn/federation) to share.
func (c *GRPCClient) Conn() *grpc.ClientConn {
	return c.conn
}

// Relay returns the FoghornRelay client for intra-cluster HA command forwarding.
// Kept here (unlike Federation) because control.CommandRelayClient is built on it.
func (c *GRPCClient) Relay() foghornrelaypb.FoghornRelayClient {
	return c.relay
}

// Close closes the gRPC connection
func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// =============================================================================
// CLIP OPERATIONS
// =============================================================================

// CreateClip creates a new clip from a stream.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) CreateClip(ctx context.Context, req *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.clip.CreateClip(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// DeleteClip deletes a clip. requestedBy names the user the deletion is
// attributed to, empty for a system-initiated deletion.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) DeleteClip(ctx context.Context, clipHash string, tenantID *string, requestedBy string) (*sharedpb.DeleteClipResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req := &sharedpb.DeleteClipRequest{
		ClipHash:          clipHash,
		RequestedByUserId: requestedBy,
	}
	if tenantID != nil {
		req.TenantId = *tenantID
	}
	var trailers metadata.MD
	resp, err := c.clip.DeleteClip(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// DeleteStreamThumbnails removes a live stream's thumbnail control rows + objects on Foghorn (called at stream
// deletion, since a live stream has no artifact row for the purge job and its final version is never GC'd).
func (c *GRPCClient) DeleteStreamThumbnails(ctx context.Context, streamID, tenantID string) (*sharedpb.DeleteStreamThumbnailsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.clip.DeleteStreamThumbnails(ctx, &sharedpb.DeleteStreamThumbnailsRequest{StreamId: streamID, TenantId: tenantID})
}

// =============================================================================
// DVR OPERATIONS
// =============================================================================

// StartDVR initiates DVR recording for a stream.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) StartDVR(ctx context.Context, req *sharedpb.StartDVRRequest) (*sharedpb.StartDVRResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.dvr.StartDVR(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// RetrieveDVRChapter returns the chapter row, including the canonical
// VOD playback_id once finalization has completed. UTC-only.
func (c *GRPCClient) RetrieveDVRChapter(ctx context.Context, req *foghorncontrolpb.RetrieveDVRChapterRequest) (*foghorncontrolpb.RetrieveDVRChapterResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	resp, err := c.dvr.RetrieveDVRChapter(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// ListDVRChapters paginates chapter rows for player navigation. Bounded
// by page_size (default 200, max 1000) per the bounded-operations
// invariant for unbounded artifact lifetime.
func (c *GRPCClient) ListDVRChapters(ctx context.Context, req *foghorncontrolpb.ListDVRChaptersRequest) (*foghorncontrolpb.ListDVRChaptersResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	resp, err := c.dvr.ListDVRChapters(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// FindClipChapterCoverage asks one cell which of its chapters a clip of the
// range would be cut from.
func (c *GRPCClient) FindClipChapterCoverage(ctx context.Context, req *foghornpb.FindClipChapterCoverageRequest) (*foghornpb.FindClipChapterCoverageResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.FindClipChapterCoverage(ctx, req)
}

// DiagnoseDVR reads one recording's lifecycle, segment ledger, and chapter
// finalization state. Foghorn admits only a platform-operator JWT, so callers
// pass a context built with WithOperatorBearer.
func (c *GRPCClient) DiagnoseDVR(ctx context.Context, dvrHash string) (*foghornpb.DiagnoseDVRResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.DiagnoseDVR(ctx, &foghornpb.DiagnoseDVRRequest{DvrHash: dvrHash})
}

func (c *GRPCClient) InspectAsset(ctx context.Context, req *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.InspectAsset(ctx, req)
}

func (c *GRPCClient) ListTenantMediaExport(ctx context.Context, req *foghornpb.ListTenantMediaExportRequest) (*foghornpb.ListTenantMediaExportResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.ListTenantMediaExport(ctx, req)
}

func (c *GRPCClient) RetainAsset(ctx context.Context, req *foghornpb.RetainAssetRequest) (*foghornpb.RetainAssetResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.RetainAsset(ctx, req)
}

func (c *GRPCClient) AuditStorageAttempts(ctx context.Context, req *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.AuditStorageAttempts(ctx, req)
}

func (c *GRPCClient) IssueOperatorViewerGrant(ctx context.Context, req *foghornpb.IssueOperatorViewerGrantRequest) (*foghornpb.IssueOperatorViewerGrantResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.IssueOperatorViewerGrant(ctx, req)
}

func (c *GRPCClient) ShareAsset(ctx context.Context, req *foghornpb.ShareAssetRequest) (*foghornpb.ShareAssetResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.ShareAsset(ctx, req)
}

func (c *GRPCClient) ReindexAsset(ctx context.Context, req *foghornpb.ReindexAssetRequest) (*foghornpb.ReindexAssetResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.ReindexAsset(ctx, req)
}

// UndeleteAsset checks and restores every object of a recording, so only the
// caller's own deadline ends it.
func (c *GRPCClient) UndeleteAsset(ctx context.Context, req *foghornpb.UndeleteAssetRequest) (*foghornpb.UndeleteAssetResponse, error) {
	return c.dvr.UndeleteAsset(ctx, req)
}

func (c *GRPCClient) AuditMediaRetention(ctx context.Context, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.AuditMediaRetention(ctx, req)
}

func (c *GRPCClient) BeginAssetRestore(ctx context.Context, req *foghornpb.BeginAssetRestoreRequest) (*foghornpb.BeginAssetRestoreResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.BeginAssetRestore(ctx, req)
}

func (c *GRPCClient) CompleteAssetRestore(ctx context.Context, req *foghornpb.CompleteAssetRestoreRequest) (*foghornpb.CompleteAssetRestoreResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.CompleteAssetRestore(ctx, req)
}

// PlanDVRSegmentRepair, CommitDVRSegmentRepair and SettleDVRSegmentRepairChapter
// are the operator segment-ledger repair of a recording; they need a
// platform-operator JWT.
func (c *GRPCClient) PlanDVRSegmentRepair(ctx context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.PlanDVRSegmentRepair(ctx, req)
}

func (c *GRPCClient) CommitDVRSegmentRepair(ctx context.Context, req *foghornpb.CommitDVRSegmentRepairRequest) (*foghornpb.CommitDVRSegmentRepairResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.CommitDVRSegmentRepair(ctx, req)
}

func (c *GRPCClient) SettleDVRSegmentRepairChapter(ctx context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.SettleDVRSegmentRepairChapter(ctx, req)
}

// ListUnrecordedRestoreChapters lists the cell's chapters whose media an
// operator restore replaced with no recorded provenance; it needs a
// platform-operator JWT.
func (c *GRPCClient) ListUnrecordedRestoreChapters(ctx context.Context, req *foghornpb.ListUnrecordedRestoreChaptersRequest) (*foghornpb.ListUnrecordedRestoreChaptersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.ListUnrecordedRestoreChapters(ctx, req)
}

// ResetFailedDVRChapters returns a tenant recording's failed chapters to the
// finalization queue. Like DiagnoseDVR it needs a platform-operator JWT.
func (c *GRPCClient) ResetFailedDVRChapters(ctx context.Context, req *foghornpb.ResetFailedDVRChaptersRequest) (*foghornpb.ResetFailedDVRChaptersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.ResetFailedDVRChapters(ctx, req)
}

// DiagnoseMediaIndexes lists a cell's outdated media indexes and, when asked,
// queues rebuilds. Like DiagnoseDVR it needs a platform-operator JWT.
func (c *GRPCClient) DiagnoseMediaIndexes(ctx context.Context, req *foghornpb.DiagnoseMediaIndexesRequest) (*foghornpb.DiagnoseMediaIndexesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.dvr.DiagnoseMediaIndexes(ctx, req)
}

// RefinalizeDVR finalizes again a recording that failed with no playable
// segments and now has stored segments. Like DiagnoseDVR it needs a
// platform-operator JWT. The repair waits out the recording's pending uploads,
// so it runs under the caller's deadline instead of the client timeout.
func (c *GRPCClient) RefinalizeDVR(ctx context.Context, dvrHash string) (*foghornpb.RefinalizeDVRResponse, error) {
	return c.dvr.RefinalizeDVR(ctx, &foghornpb.RefinalizeDVRRequest{DvrHash: dvrHash})
}

// OverrideArtifactRetention pushes a per-asset retention horizon onto an
// existing foghorn.artifacts row so the next RetentionJob tick uses the new
// value. Called by Commodore.UpdateAssetRetention / ResetAssetRetention.
func (c *GRPCClient) OverrideArtifactRetention(ctx context.Context, req *foghornpb.OverrideArtifactRetentionRequest) (*foghornpb.OverrideArtifactRetentionResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	resp, err := c.dvr.OverrideArtifactRetention(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// TestPlaybackAccess runs the dry-run policy evaluator against a caller-
// supplied JWT (or webhook test). Webhook mode (req.FireWebhook=true) makes
// a real outbound HTTPS call to the customer URL — Commodore validates
// tenant ownership upstream before forwarding here.
func (c *GRPCClient) TestPlaybackAccess(ctx context.Context, req *foghorncontrolpb.TestPlaybackAccessRequest) (*foghorncontrolpb.TestPlaybackAccessResponse, metadata.MD, error) {
	// Webhook mode can take up to ~10s if the customer endpoint is slow;
	// give the call its own headroom rather than tripping the default
	// client timeout.
	timeout := c.timeout
	if req.GetFireWebhook() && timeout < 15*time.Second {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var trailers metadata.MD
	resp, err := c.dvr.TestPlaybackAccess(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// StopDVR stops an active DVR recording.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) StopDVR(ctx context.Context, dvrHash string, tenantID *string, streamID *string) (*sharedpb.StopDVRResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req := &sharedpb.StopDVRRequest{
		DvrHash: dvrHash,
	}
	if tenantID != nil {
		req.TenantId = *tenantID
	}
	if streamID != nil && *streamID != "" {
		req.StreamId = streamID
	}
	var trailers metadata.MD
	resp, err := c.dvr.StopDVR(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// DeleteDVR deletes a DVR recording and its files. requestedBy names the
// user the deletion is attributed to, empty for a system-initiated deletion.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) DeleteDVR(ctx context.Context, dvrHash string, tenantID *string, requestedBy string) (*sharedpb.DeleteDVRResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req := &sharedpb.DeleteDVRRequest{
		DvrHash:           dvrHash,
		RequestedByUserId: requestedBy,
	}
	if tenantID != nil {
		req.TenantId = *tenantID
	}
	var trailers metadata.MD
	resp, err := c.dvr.DeleteDVR(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// =============================================================================
// VIEWER OPERATIONS
// =============================================================================

// ResolveViewerEndpoint resolves the best endpoint(s) for a viewer.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) ResolveViewerEndpoint(ctx context.Context, contentID string, viewerIP, viewerToken *string) (*sharedpb.ViewerEndpointResponse, metadata.MD, error) {
	return c.ResolveViewerEndpointWithProtocol(ctx, contentID, viewerIP, viewerToken, "")
}

func (c *GRPCClient) ResolveViewerEndpointWithProtocol(ctx context.Context, contentID string, viewerIP, viewerToken *string, protocol string) (*sharedpb.ViewerEndpointResponse, metadata.MD, error) {
	return c.ResolveViewer(ctx, &sharedpb.ViewerEndpointRequest{
		ContentId:   contentID,
		ViewerIp:    viewerIP,
		ViewerToken: viewerToken,
		Protocol:    protocol,
	})
}

// ResolveViewer sends a complete viewer request, including the viewer's
// Origin and Referer when the caller received them.
func (c *GRPCClient) ResolveViewer(ctx context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.viewer.ResolveViewerEndpoint(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// ResolveIngestEndpoint resolves the best ingest endpoint(s) for StreamCrafter.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) ResolveIngestEndpoint(ctx context.Context, streamKey string, viewerIP *string, protocol sharedpb.IngestProtocol) (*sharedpb.IngestEndpointResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req := &sharedpb.IngestEndpointRequest{
		StreamKey: streamKey,
		ViewerIp:  viewerIP,
		Protocol:  protocol,
	}
	var trailers metadata.MD
	resp, err := c.viewer.ResolveIngestEndpoint(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// =============================================================================
// VOD OPERATIONS
// =============================================================================

// CreateVodUpload initiates a multipart upload and returns presigned URLs.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) CreateVodUpload(ctx context.Context, req *sharedpb.CreateVodUploadRequest) (*sharedpb.CreateVodUploadResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.vod.CreateVodUpload(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// ImportVodAsset records a VOD import from a URL and queues its processing.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) ImportVodAsset(ctx context.Context, req *sharedpb.ImportVodAssetRequest) (*sharedpb.ImportVodAssetResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.vod.ImportVodAsset(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// CompleteVodUpload finalizes a multipart upload after all parts are uploaded.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) CompleteVodUpload(ctx context.Context, req *sharedpb.CompleteVodUploadRequest) (*sharedpb.CompleteVodUploadResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.vod.CompleteVodUpload(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// AbortVodUpload cancels an in-progress multipart upload. actor names the
// principal upload.aborted is attributed to, nil for none.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) AbortVodUpload(ctx context.Context, tenantID, uploadID string, actor *commonpb.RequestActor) (*sharedpb.AbortVodUploadResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.vod.AbortVodUpload(ctx, &sharedpb.AbortVodUploadRequest{
		TenantId: tenantID,
		UploadId: uploadID,
		Actor:    actor,
	}, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// GetVodUploadStatus reads server-authoritative state of an in-flight multipart upload.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) GetVodUploadStatus(ctx context.Context, tenantID, uploadID string) (*sharedpb.GetVodUploadStatusResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.vod.GetVodUploadStatus(ctx, &sharedpb.GetVodUploadStatusRequest{
		TenantId: tenantID,
		UploadId: uploadID,
	}, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// DeleteVodAsset deletes a VOD asset. requestedBy names the user the
// deletion is attributed to, empty for a system-initiated deletion.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) DeleteVodAsset(ctx context.Context, tenantID, artifactHash, requestedBy string) (*sharedpb.DeleteVodAssetResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.vod.DeleteVodAsset(ctx, &sharedpb.DeleteVodAssetRequest{
		TenantId:          tenantID,
		ArtifactHash:      artifactHash,
		RequestedByUserId: requestedBy,
	}, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// InvalidatePlaybackAuth tells Foghorn to dispatch invalidate_sessions to
// Helmsman nodes that hold the listed live streams or artifacts. Empty
// internalNames lets Foghorn fan out across the tenant's known live streams
// and artifact sessions. The re-fired USER_NEW decides allow/deny per session.
func (c *GRPCClient) InvalidatePlaybackAuth(ctx context.Context, tenantID, reason string, internalNames []string) (*foghornpb.InvalidatePlaybackAuthResponse, metadata.MD, error) {
	return c.InvalidatePlaybackAuthWithBundle(ctx, tenantID, reason, internalNames, "", 0)
}

// InvalidatePlaybackAuthWithBundle retains the legacy stream/version fields
// on the wire. Foghorn's active behavior is session invalidation; signed media
// authority replacements and tombstones own policy convergence.
func (c *GRPCClient) InvalidatePlaybackAuthWithBundle(ctx context.Context, tenantID, reason string, internalNames []string, streamID string, bundleMinVersion int64) (*foghornpb.InvalidatePlaybackAuthResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.tenant.InvalidatePlaybackAuth(ctx, &foghornpb.InvalidatePlaybackAuthRequest{
		TenantId:         tenantID,
		InternalNames:    internalNames,
		Reason:           reason,
		StreamId:         streamID,
		BundleMinVersion: bundleMinVersion,
	}, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// TerminateTenantStreams stops all active streams owned by a tenant.
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) TerminateTenantStreams(ctx context.Context, tenantID, reason string) (*foghorncontrolpb.TerminateTenantStreamsResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	response, err := c.tenant.TerminateTenantStreams(ctx, &foghorncontrolpb.TerminateTenantStreamsRequest{TenantId: tenantID, Reason: reason}, grpc.Trailer(&trailers))
	if err != nil && response == nil {
		response = grpcutil.StreamStopProgress(err)
	}
	return response, trailers, err
}

// TerminateNamedTenantStreams has no tenant-wide fallback: an older cell's
// Unimplemented response must leave the owner revocation pending.
func (c *GRPCClient) TerminateNamedTenantStreams(ctx context.Context, tenantID, reason string, streamNames []string) (*foghorncontrolpb.TerminateTenantStreamsResponse, metadata.MD, error) {
	if len(streamNames) == 0 {
		return nil, nil, status.Error(codes.InvalidArgument, "stream_names must not be empty")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	response, err := c.tenant.TerminateStreamSessions(ctx, &foghorncontrolpb.TerminateStreamSessionsRequest{TenantId: tenantID, Reason: reason, StreamNames: streamNames}, grpc.Trailer(&trailers))
	if err != nil && response == nil {
		response = grpcutil.StreamStopProgress(err)
	}
	return response, trailers, err
}

// InvalidateTenantCache clears cached suspension status for a tenant (called on reactivation).
// Returns any trailers emitted by the downstream service.
func (c *GRPCClient) InvalidateTenantCache(ctx context.Context, tenantID, reason string) (*foghorncontrolpb.InvalidateTenantCacheResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var trailers metadata.MD
	resp, err := c.tenant.InvalidateTenantCache(ctx, &foghorncontrolpb.InvalidateTenantCacheRequest{
		TenantId: tenantID,
		Reason:   reason,
	}, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// =============================================================================
// EDGE PROVISIONING
// =============================================================================

// PreRegisterEdge validates an enrollment token and returns an assigned domain for the edge.
func (c *GRPCClient) PreRegisterEdge(ctx context.Context, req *foghornpb.PreRegisterEdgeRequest) (*foghornpb.PreRegisterEdgeResponse, error) {
	callerCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if !c.bootstrap {
		return c.edge.PreRegisterEdge(ctx, req)
	}
	var lastPending error
	operationError := func() error {
		if callerCtx.Err() != nil {
			return status.FromContextError(callerCtx.Err()).Err()
		}
		if lastPending != nil {
			return lastPending
		}
		return status.FromContextError(ctx.Err()).Err()
	}
	// Preregistration does not consume the credential. Reuse its identity while
	// round robin can reach another replica, including one whose private public
	// certificate is ready before its peers. A cell move needs new owner routing.
	for {
		attemptCtx, attemptCancel := context.WithTimeout(ctx, 2*time.Second)
		resp, err := c.edge.PreRegisterEdge(attemptCtx, req, grpc.WaitForReady(false))
		attemptCancel()
		reason, _, pending := grpcutil.BootstrapState(err)
		if pending && reason == grpcutil.BootstrapPublicIdentityPending {
			lastPending = err
		}
		if ctx.Err() != nil {
			return nil, operationError()
		}
		if status.Code(err) != codes.Unavailable && status.Code(err) != codes.DeadlineExceeded {
			return resp, err
		}
		if pending && reason == grpcutil.BootstrapControlCellChanged {
			return nil, err
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, operationError()
		case <-timer.C:
		}
	}
}

// =============================================================================
// NODE MANAGEMENT
// =============================================================================

// SetNodeMode changes the operational mode of a node (normal, draining, maintenance).
func (c *GRPCClient) SetNodeMode(ctx context.Context, req *foghorncontrolpb.SetNodeModeRequest) (*foghorncontrolpb.SetNodeModeResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	resp, err := c.nodeMgmt.SetNodeOperationalMode(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

func (c *GRPCClient) PushNodeCapacity(ctx context.Context, nodeID string) (*foghornpb.PushNodeCapacityResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.nodeMgmt.PushNodeCapacity(ctx, &foghornpb.PushNodeCapacityRequest{NodeId: nodeID})
}

// GetNodeHealth returns real-time health and routing state for a node.
func (c *GRPCClient) GetNodeHealth(ctx context.Context, req *foghorncontrolpb.GetNodeHealthRequest) (*foghorncontrolpb.GetNodeHealthResponse, metadata.MD, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	resp, err := c.nodeMgmt.GetNodeHealth(ctx, req, grpc.Trailer(&trailers))
	return resp, trailers, err
}

// ListNodeUpdateStatus returns the edge release update state of every node of
// one cluster this Foghorn tracks.
func (c *GRPCClient) ListNodeUpdateStatus(ctx context.Context, clusterID string) (*foghorncontrolpb.ListNodeUpdateStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.nodeMgmt.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: clusterID})
}

// RetryNodeUpdate returns a node's named failed edge update to idle, so the
// release reconciler starts it again.
func (c *GRPCClient) RetryNodeUpdate(ctx context.Context, req *foghorncontrolpb.RetryNodeUpdateRequest) (*foghorncontrolpb.RetryNodeUpdateResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.nodeMgmt.RetryNodeUpdate(ctx, req)
}

// GetClusterUpdateCompletion answers from the cell's saved rows whether every
// named edge runs the named release with no update open.
func (c *GRPCClient) GetClusterUpdateCompletion(ctx context.Context, req *foghorncontrolpb.GetClusterUpdateCompletionRequest) (*foghorncontrolpb.GetClusterUpdateCompletionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.nodeMgmt.GetClusterUpdateCompletion(ctx, req)
}

// DiagnoseInventory returns the cell's durable node inventory state per node and per Foghorn replica.
func (c *GRPCClient) DiagnoseInventory(ctx context.Context) (*foghornpb.DiagnoseInventoryResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.nodeMgmt.DiagnoseInventory(ctx, &foghornpb.DiagnoseInventoryRequest{})
}

func (c *GRPCClient) DiagnoseOperations(ctx context.Context, req *foghornpb.DiagnoseOperationsRequest) (*foghornpb.DiagnoseOperationsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.nodeMgmt.DiagnoseOperations(ctx, req)
}

func (c *GRPCClient) DiagnoseStream(ctx context.Context, req *foghornpb.DiagnoseStreamRequest) (*foghornpb.DiagnoseStreamResponse, error) {
	return c.placement.DiagnoseStream(ctx, req)
}

func (c *GRPCClient) DiagnosePlayback(ctx context.Context, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	return c.placement.DiagnosePlayback(ctx, req)
}

func (c *GRPCClient) CreateVodOriginalDownload(ctx context.Context, req *sharedpb.CreateVodOriginalDownloadRequest) (*sharedpb.CreateVodOriginalDownloadResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.vod.CreateVodOriginalDownload(ctx, req)
}
func (c *GRPCClient) CreateMediaDownload(ctx context.Context, req *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.vod.CreateMediaDownload(ctx, req)
}
func (c *GRPCClient) DeleteVodOriginal(ctx context.Context, req *sharedpb.DeleteVodOriginalRequest) (*sharedpb.DeleteVodOriginalResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.vod.DeleteVodOriginal(ctx, req)
}

// GetStreamIngestStates reads current session state from the owning cell.
func (c *GRPCClient) GetStreamIngestStates(ctx context.Context, req *foghorncontrolpb.GetStreamIngestStatesRequest) (*foghorncontrolpb.GetStreamIngestStatesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.tenant.GetStreamIngestStates(ctx, req)
}

func (c *GRPCClient) TerminateClaimedTenantStream(ctx context.Context, tenantID, streamID, reason, internalName, claimID string) (*foghorncontrolpb.TerminateTenantStreamsResponse, metadata.MD, error) {
	if internalName == "" || claimID == "" || streamID == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "stream and publisher claim are required")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var trailers metadata.MD
	response, err := c.tenant.TerminateClaimedStreamSessions(ctx, &foghorncontrolpb.TerminateStreamSessionsRequest{TenantId: tenantID, StreamId: streamID, Reason: reason, StreamNames: []string{internalName}, ClaimFences: map[string]string{internalName: claimID}}, grpc.Trailer(&trailers))
	return response, trailers, err
}

// StopEndedTenantPublishers stops publishers a node still holds after their
// session ended. An open session of the stream keeps running.
func (c *GRPCClient) StopEndedTenantPublishers(ctx context.Context, tenantID, streamID, reason, internalName string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_, err := c.tenant.TerminateClaimedStreamSessions(ctx, &foghorncontrolpb.TerminateStreamSessionsRequest{TenantId: tenantID, StreamId: streamID, Reason: reason, StreamNames: []string{internalName}, EndedPublishersOnly: true})
	return err
}

// EraseTenantMedia does one pass that erases a closed account from the cell. A
// pass deletes for up to a minute, so the caller's deadline bounds it and not
// the client's.
func (c *GRPCClient) EraseTenantMedia(ctx context.Context, requestID, tenantID, requestedBy string, streamsPending bool) (*foghornpb.EraseTenantMediaResponse, error) {
	return c.tenant.EraseTenantMedia(ctx, &foghornpb.EraseTenantMediaRequest{RequestId: requestID, TenantId: tenantID, RequestedByUserId: requestedBy, StreamsPending: streamsPending})
}

// GetTenantMediaFootprint reads the owning cell under service authentication.
func (c *GRPCClient) GetTenantMediaFootprint(ctx context.Context, tenantID string, retentionLimitDays int32) (*foghornpb.TenantMediaFootprint, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.tenant.GetTenantMediaFootprint(ctx, &foghornpb.GetTenantMediaFootprintRequest{TenantId: tenantID, RetentionLimitDays: retentionLimitDays})
}
