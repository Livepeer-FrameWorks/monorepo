package quartermaster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const DefaultServerName = "quartermaster.internal"

// SetNodeCapacity atomically replaces both directional overrides using the expected revision.
func (c *GRPCClient) SetNodeCapacity(ctx context.Context, req *quartermasterpb.SetNodeCapacityRequest) (*quartermasterpb.NodeCapacity, error) {
	return c.node.SetNodeCapacity(ctx, req)
}

func (c *GRPCClient) GetNodeCapacity(ctx context.Context, nodeID string) (*quartermasterpb.NodeCapacity, error) {
	return c.node.GetNodeCapacity(ctx, &quartermasterpb.GetNodeCapacityRequest{NodeId: nodeID})
}

// GetNodeCapacityForOwner keeps a proxy's ownership snapshot valid through the read.
func (c *GRPCClient) GetNodeCapacityForOwner(ctx context.Context, nodeID, ownerTenantID string) (*quartermasterpb.NodeCapacity, error) {
	return c.node.GetNodeCapacity(ctx, &quartermasterpb.GetNodeCapacityRequest{NodeId: nodeID, ExpectedOwnerTenantId: &ownerTenantID})
}

func (c *GRPCClient) ListNodeCapacities(ctx context.Context, req *quartermasterpb.ListNodeCapacitiesRequest) (*quartermasterpb.ListNodeCapacitiesResponse, error) {
	return c.node.ListNodeCapacities(ctx, req)
}

// GRPCClient is the gRPC client for Quartermaster
type GRPCClient struct {
	conn            *grpc.ClientConn
	tenant          quartermasterpb.TenantServiceClient
	cluster         quartermasterpb.ClusterServiceClient
	node            quartermasterpb.NodeServiceClient
	bootstrap       quartermasterpb.BootstrapServiceClient
	mesh            quartermasterpb.MeshServiceClient
	serviceRegistry quartermasterpb.ServiceRegistryServiceClient
	ingress         quartermasterpb.IngressServiceClient
	logger          logging.Logger

	clusterAccessMaterializationSecret string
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
	// ServiceToken for service-to-service authentication (fallback when no user JWT)
	ServiceToken string
	// DelegatedJWTSecret mints a fresh API-token assertion for each RPC attempt.
	DelegatedJWTSecret []byte
	// PreferServiceToken sends a pure service identity, without caller identity
	// metadata, even when the context carries a user JWT.
	PreferServiceToken bool
	// ClusterAccessMaterializationSecret signs MaterializeClusterAccess and
	// RevokeMaterializedClusterAccess envelopes. Those calls fail before any
	// RPC when it is empty.
	ClusterAccessMaterializationSecret string
	AllowInsecure                      bool
	CACertFile                         string
	CACertPEM                          string
	ServerName                         string
}

type serviceAuthContextKey struct{}

func withServiceAuth(ctx context.Context) context.Context {
	return context.WithValue(ctx, serviceAuthContextKey{}, struct{}{})
}

// AsService marks a call the calling service makes on its own behalf: it is
// sent with the service token, never with credentials the context carries
// from a caller. Only a call whose decision belongs to the service itself,
// not to the caller, may use it.
func AsService(ctx context.Context) context.Context {
	return withServiceAuth(ctx)
}

// timeoutInterceptor bounds every call at the configured timeout while
// preserving a caller's shorter deadline.
func timeoutInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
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
func authInterceptor(serviceToken string, preferServiceToken bool, delegatedJWTSecret ...[]byte) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		forceServiceAuth := ctx.Value(serviceAuthContextKey{}) != nil || preferServiceToken
		if forceServiceAuth && serviceToken == "" {
			return status.Error(codes.Unauthenticated, "service token not configured")
		}
		// Preserve unrelated outgoing metadata, then replace authentication fields
		// from the validated Go context. Joining would leave duplicate authorization
		// values and let an older value win at the server.
		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Delete("x-user-id")
		md.Delete("x-tenant-id")

		if !forceServiceAuth {
			if userID := ctxkeys.GetUserID(ctx); userID != "" {
				md.Set("x-user-id", userID)
			}
			if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
				md.Set("x-tenant-id", tenantID)
			}
		}
		if ctxkeys.IsDemoMode(ctx) {
			md.Set("x-demo-mode", "true")
		}

		authToken := ""
		if forceServiceAuth {
			authToken = serviceToken
		} else {
			var signingSecret []byte
			if len(delegatedJWTSecret) != 0 {
				signingSecret = delegatedJWTSecret[0]
			}
			var err error
			authToken, err = outgoingAuthTokenForRPC(ctx, serviceToken, signingSecret)
			if err != nil {
				return err
			}
		}
		if authToken != "" {
			md.Set("authorization", "Bearer "+authToken)
		}

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// streamAuthInterceptor carries the service identity onto long-lived streams.
// Unary interceptors never run for a stream, so without this a subscription
// would reach Quartermaster unauthenticated and be refused. Streams here are
// control-plane subscriptions, so they always present the service token rather
// than a caller's delegated identity, and they carry no per-call timeout: a
// subscription's lifetime is its context's.
func streamAuthInterceptor(serviceToken string) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		if serviceToken == "" {
			return nil, status.Error(codes.Unauthenticated, "service token not configured")
		}
		md := metadata.MD{}
		if existing, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existing.Copy()
		}
		md.Delete("authorization")
		md.Set("authorization", "Bearer "+serviceToken)
		return streamer(metadata.NewOutgoingContext(ctx, md), desc, cc, method, opts...)
	}
}

func outgoingAuthTokenForRPC(ctx context.Context, configuredServiceToken string, delegatedJWTSecret []byte) (string, error) {
	delegatedToken, err := clients.DelegatedJWTForRPC(ctx, "quartermaster", delegatedJWTSecret)
	if err != nil {
		return "", status.Errorf(codes.Unauthenticated, "mint Quartermaster API-token delegation: %v", err)
	}
	if delegatedToken != "" {
		return delegatedToken, nil
	}
	if jwtToken := ctxkeys.GetJWTToken(ctx); jwtToken != "" {
		return jwtToken, nil
	}
	if contextServiceToken := ctxkeys.GetServiceToken(ctx); contextServiceToken != "" {
		return contextServiceToken, nil
	}
	return configuredServiceToken, nil
}

// NewGRPCClient creates a new gRPC client for Quartermaster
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
		return nil, fmt.Errorf("configure Quartermaster gRPC TLS: %w", err)
	}

	// Connect to gRPC server with auth interceptor for user context and service token fallback.
	// WatchPeers is idle for as long as the peer census is unchanged, which is
	// most of the time. ReplicaTarget's keepalive pings are what notice a
	// connection black-holed by a NAT or load balancer, so the stream context
	// cancels and the server-side subscription is released.
	target, opts := grpcutil.ReplicaTarget(config.GRPCAddr)
	opts = append(opts,
		transport,
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithChainUnaryInterceptor(
			clients.MediaRequestObserverInterceptor("quartermaster"),
			timeoutInterceptor(config.Timeout),
			clients.FailsafeUnaryInterceptor("quartermaster", config.Logger, clients.WithRPCTimeout(config.Timeout)),
			authInterceptor(config.ServiceToken, config.PreferServiceToken, config.DelegatedJWTSecret),
		),
		grpc.WithChainStreamInterceptor(streamAuthInterceptor(config.ServiceToken)),
	)
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Quartermaster gRPC: %w", err)
	}

	return &GRPCClient{
		conn:            conn,
		tenant:          quartermasterpb.NewTenantServiceClient(conn),
		cluster:         quartermasterpb.NewClusterServiceClient(conn),
		node:            quartermasterpb.NewNodeServiceClient(conn),
		bootstrap:       quartermasterpb.NewBootstrapServiceClient(conn),
		mesh:            quartermasterpb.NewMeshServiceClient(conn),
		serviceRegistry: quartermasterpb.NewServiceRegistryServiceClient(conn),
		ingress:         quartermasterpb.NewIngressServiceClient(conn),
		logger:          config.Logger,

		clusterAccessMaterializationSecret: config.ClusterAccessMaterializationSecret,
	}, nil
}

// Conn exposes the underlying connection for satellite clients (e.g. the
// service-event producer in pkg/clients/quartermaster/events) to share.
func (c *GRPCClient) Conn() *grpc.ClientConn {
	return c.conn
}

// Close closes the gRPC connection
func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// CheckHealth verifies that the Quartermaster gRPC endpoint is reachable and
// serving through this client's configured transport and interceptors.
func (c *GRPCClient) CheckHealth(ctx context.Context) error {
	resp, err := healthpb.NewHealthClient(c.conn).Check(ctx, &healthpb.HealthCheckRequest{}, grpc.WaitForReady(false))
	if err != nil {
		return err
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("quartermaster health status is %s", resp.GetStatus().String())
	}
	return nil
}

// ============================================================================
// TENANT OPERATIONS
// ============================================================================

// ValidateTenant validates a tenant
func (c *GRPCClient) ValidateTenant(ctx context.Context, tenantID, userID string) (*quartermasterpb.ValidateTenantResponse, error) {
	return c.tenant.ValidateTenant(ctx, &quartermasterpb.ValidateTenantRequest{
		TenantId: tenantID,
		UserId:   userID,
	})
}

// GetTenant gets a tenant by ID
func (c *GRPCClient) GetTenant(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error) {
	return c.tenant.GetTenant(ctx, &quartermasterpb.GetTenantRequest{
		TenantId: tenantID,
	})
}

// GetClusterRouting gets cluster routing for a tenant
func (c *GRPCClient) GetClusterRouting(ctx context.Context, req *quartermasterpb.GetClusterRoutingRequest) (*quartermasterpb.ClusterRoutingResponse, error) {
	return c.tenant.GetClusterRouting(ctx, req)
}

// GetTenantClusterCapabilities reads the tenant's custom domain eligibility and
// per-cluster media capabilities.
func (c *GRPCClient) GetTenantClusterCapabilities(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantClusterCapabilitiesResponse, error) {
	return c.tenant.GetTenantClusterCapabilities(ctx, &quartermasterpb.GetTenantClusterCapabilitiesRequest{TenantId: tenantID})
}

// ResolveTenantAliases asks Quartermaster to map bootstrap aliases to tenant
// UUIDs. Used by sibling services' bootstrap subcommands so they don't read
// quartermaster.bootstrap_tenant_aliases directly. Aliases without a mapping
// arrive in resp.Unknown rather than as an error so the caller can render a
// precise message naming every missing alias.
func (c *GRPCClient) ResolveTenantAliases(ctx context.Context, aliases []string) (*quartermasterpb.ResolveTenantAliasesResponse, error) {
	return c.tenant.ResolveTenantAliases(ctx, &quartermasterpb.ResolveTenantAliasesRequest{Aliases: aliases})
}

// BootstrapClusterAccess grants a tenant access to a platform-official cluster
// from a service-token caller. Used by sibling services' bootstrap subcommands
// (Purser today) instead of SubscribeToCluster, which is tenant-context-only.
// Idempotent at the server: re-running upserts the same row.
//
// resourceLimits is optional; when non-nil, Quartermaster seeds an
// access-specific override onto tenant_cluster_access.resource_limits via
// COALESCE. Plan-level Free caps are resolved by Purser tier entitlements, so
// normal platform bootstrap passes nil.
//
// actor names the principal tenant.cluster_assigned is attributed to; nil
// attributes it to the calling service.
func (c *GRPCClient) BootstrapClusterAccess(ctx context.Context, tenantID, clusterID string, resourceLimits *tenantlimitspb.TenantResourceLimits, actor *commonpb.RequestActor) error {
	_, err := c.cluster.BootstrapClusterAccess(ctx, &quartermasterpb.BootstrapClusterAccessRequest{
		TenantId:       tenantID,
		ClusterId:      clusterID,
		ResourceLimits: resourceLimits,
		Actor:          actor,
	})
	return err
}

// DeactivateClusterAccess soft-suspends a tenant_cluster_access row. Used by
// Purser's tier reconciliation on downgrade. Idempotent.
func (c *GRPCClient) DeactivateClusterAccess(ctx context.Context, tenantID, clusterID, reason string) error {
	_, err := c.cluster.DeactivateClusterAccess(ctx, &quartermasterpb.DeactivateClusterAccessRequest{
		TenantId:  tenantID,
		ClusterId: clusterID,
		Reason:    reason,
	})
	return err
}

// ListTenantClusterAccess returns every tenant_cluster_access row with the
// fields needed for tier reconciliation diffs. Service-token only; distinct
// from ListClustersForTenant which is a user-facing minimal-entry RPC.
func (c *GRPCClient) ListTenantClusterAccess(ctx context.Context, tenantID string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
	return c.cluster.ListTenantClusterAccess(ctx, &quartermasterpb.ListTenantClusterAccessRequest{
		TenantId: tenantID,
	})
}

// GetTenantEntitlement returns the tenant's active+subscribed cluster IDs and
// coarse plan class. Service-token only; owns the entitlement predicates so
// Commodore can compile media authority without reading quartermaster.*.
func (c *GRPCClient) GetTenantEntitlement(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantEntitlementResponse, error) {
	return c.cluster.GetTenantEntitlement(ctx, &quartermasterpb.GetTenantEntitlementRequest{
		TenantId: tenantID,
	})
}

func (c *GRPCClient) GetMediaPlacementInventory(ctx context.Context, req *quartermasterpb.GetMediaPlacementInventoryRequest) (*quartermasterpb.MediaPlacementInventory, error) {
	return c.cluster.GetMediaPlacementInventory(ctx, req)
}

// GetPlacementMembership reads one control cell's complete placement
// membership.
func (c *GRPCClient) GetPlacementMembership(ctx context.Context, controlCellID string) (*quartermasterpb.PlacementMembership, error) {
	return c.cluster.GetPlacementMembership(ctx, &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: controlCellID})
}

// WatchPlacementMembership subscribes to one control cell's placement
// membership. The first message is the current membership; later messages
// arrive only when its revision changes. The caller owns the context and keeps
// its own periodic GetPlacementMembership reconciliation.
func (c *GRPCClient) WatchPlacementMembership(ctx context.Context, controlCellID string) (quartermasterpb.ClusterService_WatchPlacementMembershipClient, error) {
	return c.cluster.WatchPlacementMembership(ctx, &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: controlCellID})
}

func (c *GRPCClient) GetClusterMediaConsent(ctx context.Context, req *quartermasterpb.GetClusterMediaConsentRequest) (*quartermasterpb.ClusterMediaConsentState, error) {
	return c.cluster.GetClusterMediaConsent(ctx, req)
}

func (c *GRPCClient) ReviewClusterMediaConsentChange(ctx context.Context, req *quartermasterpb.ReviewClusterMediaConsentRequest) (*placementpb.Review, error) {
	return c.cluster.ReviewClusterMediaConsentChange(ctx, req)
}

func (c *GRPCClient) ApplyClusterMediaConsentChange(ctx context.Context, req *quartermasterpb.ApplyClusterMediaConsentRequest) (*quartermasterpb.ClusterMediaConsentChange, error) {
	return c.cluster.ApplyClusterMediaConsentChange(ctx, req)
}

func (c *GRPCClient) GetClusterMediaConsentChange(ctx context.Context, req *quartermasterpb.GetClusterMediaConsentChangeRequest) (*quartermasterpb.ClusterMediaConsentChange, error) {
	return c.cluster.GetClusterMediaConsentChange(ctx, req)
}

// ListTenants lists tenants with cursor pagination
func (c *GRPCClient) ListTenants(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error) {
	return c.tenant.ListTenants(ctx, &quartermasterpb.ListTenantsRequest{
		Pagination: pagination,
	})
}

// GetTenantsByCluster lists the tenants assigned to a cluster.
func (c *GRPCClient) GetTenantsByCluster(ctx context.Context, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.GetTenantsByClusterResponse, error) {
	return c.tenant.GetTenantsByCluster(ctx, &quartermasterpb.GetTenantsByClusterRequest{
		ClusterId:  clusterID,
		Pagination: pagination,
	})
}

// CreateTenant creates a new tenant
func (c *GRPCClient) CreateTenant(ctx context.Context, req *quartermasterpb.CreateTenantRequest) (*quartermasterpb.CreateTenantResponse, error) {
	return c.tenant.CreateTenant(ctx, req)
}

// UpdateTenant updates a tenant
func (c *GRPCClient) UpdateTenant(ctx context.Context, req *quartermasterpb.UpdateTenantRequest) (*quartermasterpb.Tenant, error) {
	return c.tenant.UpdateTenant(ctx, req)
}

// ApplyTenantBillingEntitlements materializes Purser-owned DNS entitlement
// state through Quartermaster's service-only, stale-write-fenced RPC.
func (c *GRPCClient) ApplyTenantBillingEntitlements(ctx context.Context, req *quartermasterpb.ApplyTenantBillingEntitlementsRequest) (*quartermasterpb.ApplyTenantBillingEntitlementsResponse, error) {
	return c.tenant.ApplyTenantBillingEntitlements(ctx, req)
}

// CompleteTenantDNSEntitlementHandoff publishes the durable release handoff
// only after Purser has completed an error-free full subscription sweep.
func (c *GRPCClient) CompleteTenantDNSEntitlementHandoff(ctx context.Context, subscriptionCount int64) (*quartermasterpb.CompleteTenantDNSEntitlementHandoffResponse, error) {
	return c.tenant.CompleteTenantDNSEntitlementHandoff(ctx, &quartermasterpb.CompleteTenantDNSEntitlementHandoffRequest{SubscriptionCount: subscriptionCount})
}

// ResolveTenant resolves tenant context from various identifiers
func (c *GRPCClient) ResolveTenant(ctx context.Context, req *quartermasterpb.ResolveTenantRequest) (*quartermasterpb.ResolveTenantResponse, error) {
	return c.tenant.ResolveTenant(ctx, req)
}

// ListActiveTenants returns all active tenant IDs for billing batch processing.
// Called by Purser billing job to avoid cross-service DB access.
func (c *GRPCClient) ListActiveTenants(ctx context.Context) ([]string, error) {
	resp, err := c.tenant.ListActiveTenants(ctx, &quartermasterpb.ListActiveTenantsRequest{})
	if err != nil {
		return nil, err
	}
	return resp.GetTenantIds(), nil
}

// ListActiveTenantsWithMonitoring returns active tenants paired with their
// tenant-wide Skipper monitoring switch. Called by Skipper's heartbeat so the
// master switch rides the same per-cycle call that yields the tenant set.
func (c *GRPCClient) ListActiveTenantsWithMonitoring(ctx context.Context) ([]*quartermasterpb.ActiveTenant, error) {
	resp, err := c.tenant.ListActiveTenants(ctx, &quartermasterpb.ListActiveTenantsRequest{})
	if err != nil {
		return nil, err
	}
	if len(resp.GetTenantIds()) != len(resp.GetTenants()) {
		return nil, fmt.Errorf("quartermaster ListActiveTenants response mismatch: tenant_ids=%d tenants=%d", len(resp.GetTenantIds()), len(resp.GetTenants()))
	}
	return resp.GetTenants(), nil
}

// ============================================================================
// CLUSTER OPERATIONS
// ============================================================================

// GetCluster gets a cluster by ID
func (c *GRPCClient) GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error) {
	return c.cluster.GetCluster(ctx, &quartermasterpb.GetClusterRequest{
		ClusterId: clusterID,
	})
}

// GetClusterAsService is for downstream services that must authorize a
// caller-owned mutation against Quartermaster's authoritative ownership row.
// It must not be used to return private cluster data directly to the caller.
func (c *GRPCClient) GetClusterAsService(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error) {
	return c.cluster.GetCluster(withServiceAuth(ctx), &quartermasterpb.GetClusterRequest{
		ClusterId: clusterID,
	})
}

// ListAliasedTenantsForCluster returns paid-tier tenants with active
// access + a subdomain in this cluster. Used by Foghorn to know which
// per-tenant TLS bundles to include in ConfigSeed for edges in the
// cluster.
func (c *GRPCClient) ListAliasedTenantsForCluster(ctx context.Context, clusterID string) (*quartermasterpb.ListAliasedTenantsForClusterResponse, error) {
	return c.tenant.ListAliasedTenantsForCluster(ctx, &quartermasterpb.ListAliasedTenantsForClusterRequest{
		ClusterId: clusterID,
	})
}

// ListClusters lists clusters with cursor pagination
func (c *GRPCClient) ListClusters(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	return c.cluster.ListClusters(ctx, &quartermasterpb.ListClustersRequest{
		Pagination: pagination,
	})
}

// ListClustersByOwner lists clusters owned by a specific tenant.
func (c *GRPCClient) ListClustersByOwner(ctx context.Context, ownerTenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	return c.cluster.ListClusters(ctx, &quartermasterpb.ListClustersRequest{
		Pagination:    pagination,
		OwnerTenantId: &ownerTenantID,
	})
}

// ListOfficialClusters lists ALL platform-official clusters, following pagination to completion — a single
// request would return only the first page (default page size), silently truncating the authority/entitlement
// set for consumers (Foghorn platform-shared authority, Purser tier access). The aggregated clusters are
// returned in one response with no pagination cursor.
func (c *GRPCClient) ListOfficialClusters(ctx context.Context) (*quartermasterpb.ListClustersResponse, error) {
	t := true
	const pageSize = 200
	var all []*quartermasterpb.InfrastructureCluster
	after := ""
	for {
		req := &quartermasterpb.ListClustersRequest{
			IsPlatformOfficial: &t,
			Pagination:         &commonpb.CursorPaginationRequest{First: pageSize},
		}
		if after != "" {
			a := after
			req.Pagination.After = &a
		}
		resp, err := c.cluster.ListClusters(ctx, req)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.GetClusters()...)
		p := resp.GetPagination()
		if p == nil || !p.GetHasNextPage() {
			break
		}
		// hasNextPage=true but no advancing cursor is an INCONSISTENT page: silently stopping here would
		// publish a truncated authority/entitlement set. Fail the whole refresh instead.
		end := p.GetEndCursor()
		if end == "" || end == after {
			return nil, fmt.Errorf("list official clusters: inconsistent pagination (has_next_page but cursor %q did not advance)", end)
		}
		after = end
	}
	return &quartermasterpb.ListClustersResponse{Clusters: all}, nil
}

// ListPublicTopologyClusters lists clusters visible on public topology maps.
func (c *GRPCClient) ListPublicTopologyClusters(ctx context.Context) (*quartermasterpb.ListClustersResponse, error) {
	t := true
	return c.cluster.ListClusters(ctx, &quartermasterpb.ListClustersRequest{
		PublicTopology: &t,
	})
}

// CreateCluster creates a new cluster
func (c *GRPCClient) CreateCluster(ctx context.Context, req *quartermasterpb.CreateClusterRequest) (*quartermasterpb.ClusterResponse, error) {
	return c.cluster.CreateCluster(ctx, req)
}

// UpdateCluster updates a cluster
func (c *GRPCClient) UpdateCluster(ctx context.Context, req *quartermasterpb.UpdateClusterRequest) (*quartermasterpb.ClusterResponse, error) {
	return c.cluster.UpdateCluster(ctx, req)
}

// UpdateClusterMeshConfig stores the cluster's WireGuard mesh CIDR and
// default listen port in Quartermaster. Sourced from the manifest during
// cluster provision; used later by BootstrapInfrastructureNode.
func (c *GRPCClient) UpdateClusterMeshConfig(ctx context.Context, req *quartermasterpb.UpdateClusterMeshConfigRequest) (*quartermasterpb.UpdateClusterMeshConfigResponse, error) {
	return c.cluster.UpdateClusterMeshConfig(ctx, req)
}

// SetNodeEnrollmentOrigin flips a node's enrollment_origin. Used by
// `frameworks mesh reconcile` to promote enrolled nodes into GitOps.
func (c *GRPCClient) SetNodeEnrollmentOrigin(ctx context.Context, req *quartermasterpb.SetNodeEnrollmentOriginRequest) (*quartermasterpb.SetNodeEnrollmentOriginResponse, error) {
	return c.node.SetNodeEnrollmentOrigin(ctx, req)
}

// ListClustersForTenant lists clusters accessible to a tenant
func (c *GRPCClient) ListClustersForTenant(ctx context.Context, tenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ClustersAccessResponse, error) {
	return c.cluster.ListClustersForTenant(ctx, &quartermasterpb.ListClustersForTenantRequest{
		TenantId:   tenantID,
		Pagination: pagination,
	})
}

// ListClustersAvailable lists all clusters available in the system
func (c *GRPCClient) ListClustersAvailable(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ClustersAvailableResponse, error) {
	return c.cluster.ListClustersAvailable(ctx, &quartermasterpb.ListClustersAvailableRequest{
		Pagination: pagination,
	})
}

// GrantClusterAccess grants cluster access to a tenant
func (c *GRPCClient) GrantClusterAccess(ctx context.Context, req *quartermasterpb.GrantClusterAccessRequest) error {
	_, err := c.cluster.GrantClusterAccess(ctx, req)
	return err
}

func (c *GRPCClient) MaterializeClusterAccess(ctx context.Context, req *quartermasterpb.MaterializeClusterAccessRequest) error {
	if req == nil {
		return fmt.Errorf("materialize cluster access request required")
	}
	subscriptionStatus := strings.TrimSpace(req.GetSubscriptionStatus())
	if subscriptionStatus == "" {
		subscriptionStatus = "active"
		req.SubscriptionStatus = subscriptionStatus
	}
	authorizedAt := time.Now().UTC().Truncate(time.Second)
	proof, err := auth.MintClusterAccessMaterializationProof(
		c.clusterAccessMaterializationSecret,
		req.GetTenantId(), req.GetClusterId(), int32(req.GetAccessSource()),
		req.GetAuthorizationReference(), subscriptionStatus, authorizedAt,
	)
	if err != nil {
		return fmt.Errorf("authorize cluster access materialization: %w", err)
	}
	req.AuthorizedAt = timestamppb.New(authorizedAt)
	req.AuthorizationProof = proof
	_, err = c.cluster.MaterializeClusterAccess(ctx, req)
	return err
}

func (c *GRPCClient) RevokeMaterializedClusterAccess(ctx context.Context, req *quartermasterpb.RevokeMaterializedClusterAccessRequest) error {
	if req == nil {
		return fmt.Errorf("revoke materialized cluster access request required")
	}
	authorizedAt := time.Now().UTC().Truncate(time.Second)
	proof, err := auth.MintClusterAccessRevocationProof(
		c.clusterAccessMaterializationSecret,
		req.GetTenantId(), req.GetClusterId(), int32(req.GetAccessSource()),
		req.GetAuthorizationReference(), authorizedAt,
	)
	if err != nil {
		return fmt.Errorf("authorize cluster access revocation: %w", err)
	}
	req.AuthorizedAt = timestamppb.New(authorizedAt)
	req.AuthorizationProof = proof
	_, err = c.cluster.RevokeMaterializedClusterAccess(ctx, req)
	return err
}

// SubscribeToCluster subscribes a tenant to a cluster
func (c *GRPCClient) SubscribeToCluster(ctx context.Context, req *quartermasterpb.SubscribeToClusterRequest) (*emptypb.Empty, error) {
	return c.cluster.SubscribeToCluster(ctx, req)
}

// UnsubscribeFromCluster unsubscribes a tenant from a cluster
func (c *GRPCClient) UnsubscribeFromCluster(ctx context.Context, req *quartermasterpb.UnsubscribeFromClusterRequest) (*emptypb.Empty, error) {
	return c.cluster.UnsubscribeFromCluster(ctx, req)
}

// ListMySubscriptions lists clusters the tenant is subscribed to
func (c *GRPCClient) ListMySubscriptions(ctx context.Context, req *quartermasterpb.ListMySubscriptionsRequest) (*quartermasterpb.ListClustersResponse, error) {
	return c.cluster.ListMySubscriptions(ctx, req)
}

// UpsertTLSBundle creates or updates desired ingress TLS state.
func (c *GRPCClient) UpsertTLSBundle(ctx context.Context, bundle *quartermasterpb.TLSBundle) (*quartermasterpb.TLSBundleResponse, error) {
	return c.ingress.UpsertTLSBundle(ctx, &quartermasterpb.UpsertTLSBundleRequest{Bundle: bundle})
}

// ListTLSBundles lists desired ingress TLS bundles.
func (c *GRPCClient) ListTLSBundles(ctx context.Context, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	return c.ingress.ListTLSBundles(ctx, &quartermasterpb.ListTLSBundlesRequest{
		ClusterId:  clusterID,
		Pagination: pagination,
	})
}

// UpsertIngressSite creates or updates a desired ingress site.
func (c *GRPCClient) UpsertIngressSite(ctx context.Context, site *quartermasterpb.IngressSite) (*quartermasterpb.IngressSiteResponse, error) {
	return c.ingress.UpsertIngressSite(ctx, &quartermasterpb.UpsertIngressSiteRequest{Site: site})
}

// ListIngressSites lists desired ingress sites.
func (c *GRPCClient) ListIngressSites(ctx context.Context, clusterID, nodeID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListIngressSitesResponse, error) {
	return c.ingress.ListIngressSites(ctx, &quartermasterpb.ListIngressSitesRequest{
		ClusterId:  clusterID,
		NodeId:     nodeID,
		Pagination: pagination,
	})
}

// ============================================================================
// CLUSTER MARKETPLACE OPERATIONS
// ============================================================================

// ListMarketplaceClusters lists clusters in the marketplace (respects visibility + billing tier)
func (c *GRPCClient) ListMarketplaceClusters(ctx context.Context, req *quartermasterpb.ListMarketplaceClustersRequest) (*quartermasterpb.ListMarketplaceClustersResponse, error) {
	return c.cluster.ListMarketplaceClusters(ctx, req)
}

// GetMarketplaceCluster gets a marketplace cluster (with optional invite token for unlisted)
func (c *GRPCClient) GetMarketplaceCluster(ctx context.Context, req *quartermasterpb.GetMarketplaceClusterRequest) (*quartermasterpb.MarketplaceClusterEntry, error) {
	return c.cluster.GetMarketplaceCluster(ctx, req)
}

// UpdateClusterMarketplace updates cluster marketplace settings (owner only)
func (c *GRPCClient) UpdateClusterMarketplace(ctx context.Context, req *quartermasterpb.UpdateClusterMarketplaceRequest) (*quartermasterpb.ClusterResponse, error) {
	return c.cluster.UpdateClusterMarketplace(ctx, req)
}

// GetClusterMetadataBatch fetches cluster metadata for multiple clusters at once.
// Used by Gateway to enrich marketplace pricing data from Purser with cluster details.
func (c *GRPCClient) GetClusterMetadataBatch(ctx context.Context, req *quartermasterpb.GetClusterMetadataBatchRequest) (*quartermasterpb.GetClusterMetadataBatchResponse, error) {
	return c.cluster.GetClusterMetadataBatch(ctx, req)
}

// CreatePrivateCluster creates a private cluster (self-hosted edge)
func (c *GRPCClient) CreatePrivateCluster(ctx context.Context, req *quartermasterpb.CreatePrivateClusterRequest) (*quartermasterpb.CreatePrivateClusterResponse, error) {
	return c.cluster.CreatePrivateCluster(ctx, req)
}

// AdminGetTenantInfrastructure reads a tenant's own clusters, nodes, enrollment
// tokens, invites and access. Requires a platform-operator JWT.
func (c *GRPCClient) AdminGetTenantInfrastructure(ctx context.Context, req *quartermasterpb.AdminGetTenantInfrastructureRequest) (*quartermasterpb.AdminGetTenantInfrastructureResponse, error) {
	return c.cluster.AdminGetTenantInfrastructure(ctx, req)
}

// AdminPauseEnrollment refuses new clusters and first-time machines. Requires a platform-operator JWT.
func (c *GRPCClient) AdminPauseEnrollment(ctx context.Context, req *quartermasterpb.AdminPauseEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	return c.cluster.AdminPauseEnrollment(ctx, req)
}

// AdminGetEnrollmentPause reads the enrollment pause in force. Requires a platform-operator JWT.
func (c *GRPCClient) AdminGetEnrollmentPause(ctx context.Context, req *quartermasterpb.AdminGetEnrollmentPauseRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	return c.cluster.AdminGetEnrollmentPause(ctx, req)
}

// AdminResumeEnrollment lifts the enrollment pause. Requires a platform-operator JWT.
func (c *GRPCClient) AdminResumeEnrollment(ctx context.Context, req *quartermasterpb.AdminResumeEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	return c.cluster.AdminResumeEnrollment(ctx, req)
}

// AdminRevokeTenantEnrollmentToken removes an enrollment token of a tenant. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRevokeTenantEnrollmentToken(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return c.cluster.AdminRevokeTenantEnrollmentToken(ctx, req)
}

// AdminRevokeTenantClusterInvite revokes a pending invite a tenant sent or received. Requires a platform-operator JWT.
func (c *GRPCClient) AdminRevokeTenantClusterInvite(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return c.cluster.AdminRevokeTenantClusterInvite(ctx, req)
}

// AdminDeactivateTenantCluster deactivates a cluster a tenant owns. Requires a platform-operator JWT.
func (c *GRPCClient) AdminDeactivateTenantCluster(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return c.cluster.AdminDeactivateTenantCluster(ctx, req)
}

// AdminAuthorizeTenantNodeEviction checks and records the eviction of a node a tenant owns. Requires a platform-operator JWT.
func (c *GRPCClient) AdminAuthorizeTenantNodeEviction(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return c.cluster.AdminAuthorizeTenantNodeEviction(ctx, req)
}

// CreateClusterInvite creates an invite to a cluster (cluster owner)
func (c *GRPCClient) CreateClusterInvite(ctx context.Context, req *quartermasterpb.CreateClusterInviteRequest) (*quartermasterpb.ClusterInvite, error) {
	return c.cluster.CreateClusterInvite(ctx, req)
}

// RevokeClusterInvite revokes an invite to a cluster (cluster owner)
func (c *GRPCClient) RevokeClusterInvite(ctx context.Context, req *quartermasterpb.RevokeClusterInviteRequest) error {
	_, err := c.cluster.RevokeClusterInvite(ctx, req)
	return err
}

// ListClusterInvites lists invites for a cluster (cluster owner)
func (c *GRPCClient) ListClusterInvites(ctx context.Context, req *quartermasterpb.ListClusterInvitesRequest) (*quartermasterpb.ListClusterInvitesResponse, error) {
	return c.cluster.ListClusterInvites(ctx, req)
}

// ListMyClusterInvites lists pending invites for the current tenant
func (c *GRPCClient) ListMyClusterInvites(ctx context.Context, req *quartermasterpb.ListMyClusterInvitesRequest) (*quartermasterpb.ListClusterInvitesResponse, error) {
	return c.cluster.ListMyClusterInvites(ctx, req)
}

// RequestClusterSubscription requests subscription to a cluster (with approval workflow)
func (c *GRPCClient) RequestClusterSubscription(ctx context.Context, req *quartermasterpb.RequestClusterSubscriptionRequest) (*quartermasterpb.ClusterSubscription, error) {
	return c.cluster.RequestClusterSubscription(ctx, req)
}

// AcceptClusterInvite accepts a cluster invite
func (c *GRPCClient) AcceptClusterInvite(ctx context.Context, req *quartermasterpb.AcceptClusterInviteRequest) (*quartermasterpb.ClusterSubscription, error) {
	return c.cluster.AcceptClusterInvite(ctx, req)
}

// ListPendingSubscriptions lists pending subscription requests (cluster owner)
func (c *GRPCClient) ListPendingSubscriptions(ctx context.Context, req *quartermasterpb.ListPendingSubscriptionsRequest) (*quartermasterpb.ListPendingSubscriptionsResponse, error) {
	return c.cluster.ListPendingSubscriptions(ctx, req)
}

// ApproveClusterSubscription approves a subscription request (cluster owner)
func (c *GRPCClient) ApproveClusterSubscription(ctx context.Context, req *quartermasterpb.ApproveClusterSubscriptionRequest) (*quartermasterpb.ClusterSubscription, error) {
	return c.cluster.ApproveClusterSubscription(ctx, req)
}

// RejectClusterSubscription rejects a subscription request (cluster owner)
func (c *GRPCClient) RejectClusterSubscription(ctx context.Context, req *quartermasterpb.RejectClusterSubscriptionRequest) (*quartermasterpb.ClusterSubscription, error) {
	return c.cluster.RejectClusterSubscription(ctx, req)
}

// UpdateTenantCluster updates tenant cluster assignment (e.g. preferred cluster)
func (c *GRPCClient) UpdateTenantCluster(ctx context.Context, req *quartermasterpb.UpdateTenantClusterRequest) error {
	_, err := c.tenant.UpdateTenantCluster(ctx, req)
	return err
}

// ListPeers returns clusters that share tenants with the given cluster.
func (c *GRPCClient) ListPeers(ctx context.Context, clusterID string) (*quartermasterpb.ListPeersResponse, error) {
	return c.cluster.ListPeers(ctx, &quartermasterpb.ListPeersRequest{
		ClusterId: clusterID,
	})
}

// WatchPeers subscribes to this cluster's peer set. The first message is the
// current set; later messages arrive only when it changes. The caller owns the
// context and must keep its own periodic reconciliation, because a broken
// stream has to degrade to the slower path rather than to a stale peer set.
func (c *GRPCClient) WatchPeers(ctx context.Context, clusterID string) (quartermasterpb.ClusterService_WatchPeersClient, error) {
	return c.cluster.WatchPeers(ctx, &quartermasterpb.ListPeersRequest{
		ClusterId: clusterID,
	})
}

// ============================================================================
// NODE OPERATIONS
// ============================================================================

// GetNode gets a node by ID
func (c *GRPCClient) GetNode(ctx context.Context, nodeID string) (*quartermasterpb.NodeResponse, error) {
	return c.node.GetNode(ctx, &quartermasterpb.GetNodeRequest{
		NodeId: nodeID,
	})
}

// ListNodes lists nodes with filters and cursor pagination
func (c *GRPCClient) ListNodes(ctx context.Context, clusterID, nodeType, region string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	return c.node.ListNodes(ctx, &quartermasterpb.ListNodesRequest{
		ClusterId:  clusterID,
		NodeType:   nodeType,
		Region:     region,
		Pagination: pagination,
	})
}

// ListNodeFingerprints lists node fingerprint bindings across tenants.
// Quartermaster admits only a platform-operator JWT (ctxkeys.KeyJWTToken).
func (c *GRPCClient) ListNodeFingerprints(ctx context.Context, clusterID string, duplicatesOnly bool, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodeFingerprintsResponse, error) {
	return c.node.ListNodeFingerprints(ctx, &quartermasterpb.ListNodeFingerprintsRequest{
		ClusterId:      clusterID,
		DuplicatesOnly: duplicatesOnly,
		Pagination:     pagination,
	})
}

// UnbindNodeFingerprint deletes one node's fingerprint binding. Quartermaster
// admits only a platform-operator JWT and requires a reason.
func (c *GRPCClient) UnbindNodeFingerprint(ctx context.Context, nodeID, fingerprintID, reason string) (*quartermasterpb.UnbindNodeFingerprintResponse, error) {
	return c.node.UnbindNodeFingerprint(ctx, &quartermasterpb.UnbindNodeFingerprintRequest{
		NodeId:        nodeID,
		FingerprintId: fingerprintID,
		Reason:        reason,
	})
}

// ListHealthyNodesForDNS lists healthy nodes for DNS sync by service type.
// Quartermaster resolves edge queries (service_type "edge" or "edge-*") via
// node_type + heartbeat; all other queries use the service_instance join.
func (c *GRPCClient) ListHealthyNodesForDNS(ctx context.Context, staleThresholdSeconds int, serviceType string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	return c.ListHealthyNodesForDNSForCluster(ctx, staleThresholdSeconds, serviceType, "")
}

// ListHealthyNodesForDNSForCluster lists DNS-eligible nodes for one cluster.
// Empty clusterID leaves the request unscoped.
func (c *GRPCClient) ListHealthyNodesForDNSForCluster(ctx context.Context, staleThresholdSeconds int, serviceType, clusterID string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	req := &quartermasterpb.ListHealthyNodesForDNSRequest{
		StaleThresholdSeconds: int32(staleThresholdSeconds),
	}
	if serviceType != "" {
		req.ServiceType = &serviceType
	}
	if clusterID != "" {
		req.ClusterId = &clusterID
	}
	return c.node.ListHealthyNodesForDNS(ctx, req)
}

// CreateNode creates a new node
func (c *GRPCClient) CreateNode(ctx context.Context, req *quartermasterpb.CreateNodeRequest) (*quartermasterpb.NodeResponse, error) {
	return c.node.CreateNode(ctx, req)
}

// UpdateNodeStatus changes a node's routing-visible registry status.
func (c *GRPCClient) UpdateNodeStatus(ctx context.Context, req *quartermasterpb.UpdateNodeStatusRequest) (*quartermasterpb.NodeResponse, error) {
	return c.node.UpdateNodeStatus(ctx, req)
}

// ResolveNodeFingerprint resolves a node fingerprint
func (c *GRPCClient) ResolveNodeFingerprint(ctx context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
	return c.node.ResolveNodeFingerprint(ctx, req)
}

// GetNodeOwner gets the owner tenant for a node
func (c *GRPCClient) GetNodeOwner(ctx context.Context, nodeID string) (*quartermasterpb.NodeOwnerResponse, error) {
	return c.node.GetNodeOwner(ctx, &quartermasterpb.GetNodeOwnerRequest{
		NodeId: nodeID,
	})
}

// GetNodeByLogicalName resolves a node by its logical name (node_id string like "edge-node-1")
// Returns the full node record including the database UUID (id field)
// Used by Foghorn to enrich subscription broadcasts with database UUID
func (c *GRPCClient) GetNodeByLogicalName(ctx context.Context, nodeID string) (*quartermasterpb.InfrastructureNode, error) {
	resp, err := c.node.GetNodeByLogicalName(ctx, &quartermasterpb.GetNodeByLogicalNameRequest{
		NodeId: nodeID,
	})
	if err != nil {
		return nil, err
	}
	return resp.GetNode(), nil
}

// UpdateNodeHardware updates hardware specs for a node (detected at startup by Helmsman)
// Called by Foghorn when processing Register message with hardware info
func (c *GRPCClient) UpdateNodeHardware(ctx context.Context, req *quartermasterpb.UpdateNodeHardwareRequest) error {
	_, err := c.node.UpdateNodeHardware(ctx, req)
	return err
}

// ListTerminalNodes returns which of nodeIDs are evicted or retired and since
// when, and which were never reported by any cell. An older Quartermaster
// answers only the first.
func (c *GRPCClient) ListTerminalNodes(ctx context.Context, nodeIDs []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
	return c.node.ListTerminalNodes(ctx, &quartermasterpb.ListTerminalNodesRequest{NodeIds: nodeIDs})
}

// ReportAliveNodes pushes the current per-node DNS-relevant state (health,
// capabilities, cluster, external IP) for every connected edge. Quartermaster
// refreshes infrastructure_nodes.last_heartbeat, syncs service_instances
// health_status from capabilities, and fires Navigator wakeups for any
// (cluster, edge-service) pair whose DNS-visible set changes.
// reporterCellID is the reporting Foghorn's CLUSTER_ID; Quartermaster records
// it as each node's control cell when the node's observed_at is newest.
func (c *GRPCClient) ReportAliveNodes(ctx context.Context, reporterCellID string, nodes []*quartermasterpb.NodeAliveness) error {
	_, err := c.node.ReportAliveNodes(ctx, &quartermasterpb.ReportAliveNodesRequest{
		Nodes:          nodes,
		ReporterCellId: reporterCellID,
	})
	return err
}

// ReassignClusterControlCell moves a tenant-private cluster to another
// platform control cell.
func (c *GRPCClient) ReassignClusterControlCell(ctx context.Context, req *quartermasterpb.ReassignClusterControlCellRequest) (*quartermasterpb.ClusterControlCellReassignment, error) {
	return c.cluster.ReassignClusterControlCell(ctx, req)
}

// HoldClusterEdgeUpdates keeps every Foghorn from starting an edge update for
// a tenant-private cluster for 10 minutes, or lifts that hold.
func (c *GRPCClient) HoldClusterEdgeUpdates(ctx context.Context, req *quartermasterpb.HoldClusterEdgeUpdatesRequest) (*quartermasterpb.HoldClusterEdgeUpdatesResponse, error) {
	return c.cluster.HoldClusterEdgeUpdates(ctx, req)
}

// GetClusterControlCellReassignment returns a cluster's control cell and its
// open or failed reassignment.
func (c *GRPCClient) GetClusterControlCellReassignment(ctx context.Context, clusterID string) (*quartermasterpb.ClusterControlCellReassignment, error) {
	return c.cluster.GetClusterControlCellReassignment(ctx, &quartermasterpb.GetClusterControlCellReassignmentRequest{ClusterId: clusterID})
}

// ============================================================================
// BOOTSTRAP OPERATIONS
// ============================================================================

// BootstrapEdgeNode bootstraps an edge node
func (c *GRPCClient) BootstrapEdgeNode(ctx context.Context, req *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
	return c.bootstrap.BootstrapEdgeNode(ctx, req)
}

// BootstrapInfrastructureNode bootstraps an infrastructure node
func (c *GRPCClient) BootstrapInfrastructureNode(ctx context.Context, req *quartermasterpb.BootstrapInfrastructureNodeRequest) (*quartermasterpb.BootstrapInfrastructureNodeResponse, error) {
	return c.bootstrap.BootstrapInfrastructureNode(ctx, req)
}

// BootstrapService bootstraps a service
func (c *GRPCClient) BootstrapService(ctx context.Context, req *quartermasterpb.BootstrapServiceRequest) (*quartermasterpb.BootstrapServiceResponse, error) {
	return c.bootstrap.BootstrapService(ctx, req)
}

// DiscoverServices finds instances of a service type
func (c *GRPCClient) DiscoverServices(ctx context.Context, serviceType, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ServiceDiscoveryResponse, error) {
	return c.bootstrap.DiscoverServices(ctx, &quartermasterpb.ServiceDiscoveryRequest{
		ServiceType: serviceType,
		ClusterId:   clusterID,
		Pagination:  pagination,
	})
}

// CreateBootstrapToken creates a bootstrap token
func (c *GRPCClient) CreateBootstrapToken(ctx context.Context, req *quartermasterpb.CreateBootstrapTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
	return c.bootstrap.CreateBootstrapToken(ctx, req)
}

// ListBootstrapTokens lists bootstrap tokens
func (c *GRPCClient) ListBootstrapTokens(ctx context.Context, kind, tenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListBootstrapTokensResponse, error) {
	return c.bootstrap.ListBootstrapTokens(ctx, &quartermasterpb.ListBootstrapTokensRequest{
		Kind:       kind,
		TenantId:   tenantID,
		Pagination: pagination,
	})
}

// RevokeBootstrapToken revokes a bootstrap token
func (c *GRPCClient) RevokeBootstrapToken(ctx context.Context, tokenID string) error {
	_, err := c.bootstrap.RevokeBootstrapToken(ctx, &quartermasterpb.RevokeBootstrapTokenRequest{
		TokenId: tokenID,
	})
	return err
}

// ValidateBootstrapToken performs a read-only check on a bootstrap token.
// Returns validity status, kind, cluster_id, and tenant_id without consuming the token.
func (c *GRPCClient) ValidateBootstrapToken(ctx context.Context, token string) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
	return c.bootstrap.ValidateBootstrapToken(ctx, &quartermasterpb.ValidateBootstrapTokenRequest{
		Token: token,
	})
}

// ValidateBootstrapTokenEx validates with IP binding and optional consumption.
func (c *GRPCClient) ValidateBootstrapTokenEx(ctx context.Context, req *quartermasterpb.ValidateBootstrapTokenRequest) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
	return c.bootstrap.ValidateBootstrapToken(ctx, req)
}

// ============================================================================
// SERVICE POOL MANAGEMENT
// ============================================================================

func (c *GRPCClient) GetServicePoolStatus(ctx context.Context, serviceType string) (*quartermasterpb.GetServicePoolStatusResponse, error) {
	return c.bootstrap.GetServicePoolStatus(withServiceAuth(ctx), &quartermasterpb.GetServicePoolStatusRequest{ServiceType: serviceType})
}

func (c *GRPCClient) AddToServicePool(ctx context.Context, req *quartermasterpb.AddToServicePoolRequest) (*quartermasterpb.AddToServicePoolResponse, error) {
	return c.bootstrap.AddToServicePool(ctx, req)
}

func (c *GRPCClient) DrainServiceInstance(ctx context.Context, req *quartermasterpb.DrainServiceInstanceRequest) (*quartermasterpb.DrainServiceInstanceResponse, error) {
	return c.bootstrap.DrainServiceInstance(ctx, req)
}

func (c *GRPCClient) AssignServiceToCluster(ctx context.Context, req *quartermasterpb.AssignServiceToClusterRequest) error {
	_, err := c.cluster.AssignServiceToCluster(ctx, req)
	return err
}

func (c *GRPCClient) UnassignServiceFromCluster(ctx context.Context, req *quartermasterpb.UnassignServiceFromClusterRequest) error {
	_, err := c.cluster.UnassignServiceFromCluster(ctx, req)
	return err
}

func (c *GRPCClient) EnableSelfHosting(ctx context.Context, req *quartermasterpb.EnableSelfHostingRequest) (*quartermasterpb.EnableSelfHostingResponse, error) {
	return c.cluster.EnableSelfHosting(ctx, req)
}

func (c *GRPCClient) CreateEnrollmentToken(ctx context.Context, req *quartermasterpb.CreateEnrollmentTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
	return c.cluster.CreateEnrollmentToken(ctx, req)
}

func (c *GRPCClient) ListEdgeReleases(ctx context.Context, req *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
	return c.cluster.ListEdgeReleases(ctx, req)
}

func (c *GRPCClient) UpsertEdgeRelease(ctx context.Context, req *quartermasterpb.UpsertEdgeReleaseRequest) (*quartermasterpb.EdgeReleaseResponse, error) {
	return c.cluster.UpsertEdgeRelease(ctx, req)
}

func (c *GRPCClient) GetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.GetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error) {
	return c.cluster.GetClusterReleaseTarget(ctx, req)
}

func (c *GRPCClient) ListClusterReleaseTargets(ctx context.Context, req *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
	return c.cluster.ListClusterReleaseTargets(ctx, req)
}

func (c *GRPCClient) SetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.SetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error) {
	return c.cluster.SetClusterReleaseTarget(ctx, req)
}

// ============================================================================
// MESH OPERATIONS
// ============================================================================

// SyncMesh synchronizes WireGuard mesh configuration
func (c *GRPCClient) SyncMesh(ctx context.Context, req *quartermasterpb.InfrastructureSyncRequest) (*quartermasterpb.InfrastructureSyncResponse, error) {
	return c.mesh.SyncMesh(ctx, req)
}

// ============================================================================
// SERVICE REGISTRY OPERATIONS
// ============================================================================

// ListServices lists all registered services
func (c *GRPCClient) ListServices(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServicesResponse, error) {
	return c.serviceRegistry.ListServices(ctx, &quartermasterpb.ListServicesRequest{
		Pagination: pagination,
	})
}

// ListClusterServices lists services for a specific cluster
func (c *GRPCClient) ListClusterServices(ctx context.Context, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClusterServicesResponse, error) {
	return c.serviceRegistry.ListClusterServices(ctx, &quartermasterpb.ListClusterServicesRequest{
		ClusterId:  clusterID,
		Pagination: pagination,
	})
}

// ListServiceInstances lists instances of a service
func (c *GRPCClient) ListServiceInstances(ctx context.Context, clusterID, serviceID, nodeID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
	return c.serviceRegistry.ListServiceInstances(ctx, &quartermasterpb.ListServiceInstancesRequest{
		ClusterId:  clusterID,
		ServiceId:  serviceID,
		NodeId:     nodeID,
		Pagination: pagination,
	})
}

// GetClusterGatewayPresence reports whether a cluster the caller may see runs
// a Livepeer gateway, and its owner tenant.
func (c *GRPCClient) GetClusterGatewayPresence(ctx context.Context, clusterID string) (*quartermasterpb.GetClusterGatewayPresenceResponse, error) {
	return c.serviceRegistry.GetClusterGatewayPresence(ctx, &quartermasterpb.GetClusterGatewayPresenceRequest{ClusterId: clusterID})
}

// ListServiceInstancesByType lists the physical instances of a service type,
// each carrying its node external IP and synthesized infra endpoint. Used by
// Navigator to publish per-node infra DNS records (no SCA grouping).
func (c *GRPCClient) ListServiceInstancesByType(ctx context.Context, serviceType, clusterID string, staleThresholdSeconds int32) (*quartermasterpb.ListServiceInstancesByTypeResponse, error) {
	return c.serviceRegistry.ListServiceInstancesByType(ctx, &quartermasterpb.ListServiceInstancesByTypeRequest{
		ServiceType:           serviceType,
		ClusterId:             clusterID,
		StaleThresholdSeconds: staleThresholdSeconds,
	})
}

// ListServiceClusterAssignments returns the distinct cluster IDs a running
// instance of service_type is actively assigned to serve. Service-token only;
// owns the service_cluster_assignments join so pool members (Foghorn) can load
// their served-cluster set without reading quartermaster.*.
func (c *GRPCClient) ListServiceClusterAssignments(ctx context.Context, instanceID, serviceType string) (*quartermasterpb.ListServiceClusterAssignmentsResponse, error) {
	return c.serviceRegistry.ListServiceClusterAssignments(ctx, &quartermasterpb.ListServiceClusterAssignmentsRequest{
		InstanceId:  instanceID,
		ServiceType: serviceType,
	})
}

// ListServicesHealth lists health status for all services
func (c *GRPCClient) ListServicesHealth(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServicesHealthResponse, error) {
	return c.serviceRegistry.ListServicesHealth(withServiceAuth(ctx), &quartermasterpb.ListServicesHealthRequest{
		Pagination: pagination,
	})
}

// GetServiceHealth gets health status for a specific service
func (c *GRPCClient) GetServiceHealth(ctx context.Context, serviceID string) (*quartermasterpb.ListServicesHealthResponse, error) {
	return c.serviceRegistry.GetServiceHealth(withServiceAuth(ctx), &quartermasterpb.GetServiceHealthRequest{
		ServiceId: serviceID,
	})
}

// DeleteTenant deactivates the tenant and durably queues its domain teardown.
func (c *GRPCClient) DeleteTenant(ctx context.Context, tenantID string) error {
	_, err := c.tenant.DeleteTenant(ctx, &quartermasterpb.DeleteTenantRequest{TenantId: tenantID})
	return err
}

// SetTenantOperatorSuspension delivers the suspension state Commodore owns.
func (c *GRPCClient) SetTenantOperatorSuspension(ctx context.Context, req *quartermasterpb.SetTenantOperatorSuspensionRequest) (*quartermasterpb.SetTenantOperatorSuspensionResponse, error) {
	return c.tenant.SetTenantOperatorSuspension(withServiceAuth(ctx), req)
}

// GetTenantControlRecipients resolves control delivery without admission reads.
func (c *GRPCClient) GetTenantControlRecipients(ctx context.Context, req *quartermasterpb.GetTenantControlRecipientsRequest) (*quartermasterpb.GetTenantControlRecipientsResponse, error) {
	return c.tenant.GetTenantControlRecipients(ctx, req)
}
