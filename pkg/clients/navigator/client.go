package navigator

import (
	"context"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	// Import generated protobuf code
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
)

const DefaultServerName = "navigator.internal"

// Client represents a Navigator gRPC client
type Client struct {
	conn    *grpc.ClientConn
	service dnspb.NavigatorServiceClient
	logger  logging.Logger
}

// Config represents the configuration for the Navigator client
type Config struct {
	Addr    string
	Timeout time.Duration
	Logger  logging.Logger
	// ServiceToken for service-to-service auth (optional)
	ServiceToken  string
	AllowInsecure bool
	CACertFile    string
	CACertPEM     string
	ServerName    string
}

func authInterceptor(serviceToken string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = grpcutil.WithOutgoingRequestID(ctx)
		if serviceToken == "" {
			return invoker(ctx, method, req, reply, cc, opts...)
		}

		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Set("authorization", "Bearer "+serviceToken)

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// NewClient creates a new Navigator gRPC client with lazy connection.
// The connection is established on first RPC, not at creation time.
// Callers must handle RPC errors for unavailable Navigator gracefully.
func NewClient(config Config) (*Client, error) {
	if config.Addr == "" {
		return nil, fmt.Errorf("navigator address is required")
	}

	transport, err := grpcutil.ClientTLS(grpcutil.ClientTLSConfig{
		CACertFile:        config.CACertFile,
		CACertPEM:         config.CACertPEM,
		ServerName:        config.ServerName,
		DefaultServerName: DefaultServerName,
		AllowInsecure:     config.AllowInsecure,
	}, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Navigator gRPC TLS: %w", err)
	}

	conn, err := grpc.NewClient(
		config.Addr,
		transport,
		grpcutil.WithReconnectBackoff(),
		grpcutil.ReplicaClientKeepalive(),
		grpc.WithUnaryInterceptor(authInterceptor(config.ServiceToken)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Navigator gRPC client: %w", err)
	}

	return &Client{
		conn:    conn,
		service: dnspb.NewNavigatorServiceClient(conn),
		logger:  config.Logger,
	}, nil
}

// Close closes the gRPC client connection
func (c *Client) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// SyncDNS calls the Navigator service to synchronize DNS records
func (c *Client) SyncDNS(ctx context.Context, req *dnspb.SyncDNSRequest) (*dnspb.SyncDNSResponse, error) {
	resp, err := c.service.SyncDNS(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to sync DNS: %w", err)
	}
	return resp, nil
}

// IssueCertificate calls the Navigator service to issue or renew a certificate
func (c *Client) IssueCertificate(ctx context.Context, req *dnspb.IssueCertificateRequest) (*dnspb.IssueCertificateResponse, error) {
	resp, err := c.service.IssueCertificate(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to issue certificate: %w", err)
	}
	return resp, nil
}

// GetHealth provides a basic health check for the Navigator service

func (c *Client) GetHealth(ctx context.Context) error {

	// A simple way to check connectivity is to call a dummy RPC or ping if one existed.

	// For now, we can rely on the gRPC connection status or implement a dedicated HealthCheck RPC in Navigator.

	// Since no specific health check RPC is defined in dns.proto, we'll just check the connection.

	if c.conn.GetState() == connectivity.TransientFailure { // Or other unhealthy states

		return fmt.Errorf("navigator gRPC connection is in a transient failure state")

	}

	return nil

}

// GetTLSBundle retrieves an existing TLS bundle from Navigator.
func (c *Client) GetTLSBundle(ctx context.Context, req *dnspb.GetTLSBundleRequest) (*dnspb.GetTLSBundleResponse, error) {
	resp, err := c.service.GetTLSBundle(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to get tls bundle: %w", err)
	}
	return resp, nil
}

// GetCABundle retrieves the internal CA bundle from Navigator.
func (c *Client) GetCABundle(ctx context.Context, req *dnspb.GetCABundleRequest) (*dnspb.GetCABundleResponse, error) {
	resp, err := c.service.GetCABundle(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to get ca bundle: %w", err)
	}
	return resp, nil
}

// IssueInternalCert requests an internal certificate for a node-scoped service identity.
// EnsureTenantAlias signals Navigator that a paying tenant should have
// an alias under the configured tenant zone. Idempotent. Returns
// immediately; Navigator queues ACME work async.
func (c *Client) EnsureTenantAlias(ctx context.Context, req *dnspb.EnsureTenantAliasRequest) (*dnspb.EnsureTenantAliasResponse, error) {
	resp, err := c.service.EnsureTenantAlias(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure tenant alias: %w", err)
	}
	return resp, nil
}

// RemoveTenantAlias signals Navigator to tear down a tenant alias.
// Idempotent.
func (c *Client) RemoveTenantAlias(ctx context.Context, req *dnspb.RemoveTenantAliasRequest) (*dnspb.RemoveTenantAliasResponse, error) {
	resp, err := c.service.RemoveTenantAlias(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to remove tenant alias: %w", err)
	}
	return resp, nil
}

// GetTenantAliasStatus returns the current alias lifecycle state for a
// tenant.
func (c *Client) GetTenantAliasStatus(ctx context.Context, req *dnspb.GetTenantAliasStatusRequest) (*dnspb.GetTenantAliasStatusResponse, error) {
	resp, err := c.service.GetTenantAliasStatus(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to get tenant alias status: %w", err)
	}
	return resp, nil
}

// ReportConfigSeedApplyResult reports Helmsman's ConfigSeed apply ACK as
// observed by Foghorn. Navigator persists this as DNS readiness state.
func (c *Client) ReportConfigSeedApplyResult(ctx context.Context, req *dnspb.ReportConfigSeedApplyResultRequest) (*dnspb.ReportConfigSeedApplyResultResponse, error) {
	resp, err := c.service.ReportConfigSeedApplyResult(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to report config seed apply result: %w", err)
	}
	return resp, nil
}

// EnsureTenantAliasCluster installs an ordered positive tenant/cluster alias
// authority decision.
func (c *Client) EnsureTenantAliasCluster(ctx context.Context, req *dnspb.EnsureTenantAliasClusterRequest) (*dnspb.EnsureTenantAliasClusterResponse, error) {
	resp, err := c.service.EnsureTenantAliasCluster(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure tenant alias cluster: %w", err)
	}
	return resp, nil
}

// EnsureCustomDomain signals Navigator that a paying tenant is bringing
// their own domain. Navigator persists the row, verifies CNAMEs, and
// runs ACME-DNS-01 issuance asynchronously. Idempotent; the returned
// CNAMEs are stable across calls.
func (c *Client) EnsureCustomDomain(ctx context.Context, req *dnspb.EnsureCustomDomainRequest) (*dnspb.EnsureCustomDomainResponse, error) {
	resp, err := c.service.EnsureCustomDomain(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure custom domain: %w", err)
	}
	return resp, nil
}

// RemoveCustomDomain signals Navigator to tear down a custom domain.
// Idempotent.
func (c *Client) RemoveCustomDomain(ctx context.Context, req *dnspb.RemoveCustomDomainRequest) (*dnspb.RemoveCustomDomainResponse, error) {
	resp, err := c.service.RemoveCustomDomain(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to remove custom domain: %w", err)
	}
	return resp, nil
}

// GetCustomDomainStatus returns the lifecycle state for a (tenant_id,
// domain) pair.
func (c *Client) GetCustomDomainStatus(ctx context.Context, req *dnspb.GetCustomDomainStatusRequest) (*dnspb.GetCustomDomainStatusResponse, error) {
	resp, err := c.service.GetCustomDomainStatus(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to get custom domain status: %w", err)
	}
	return resp, nil
}

// RemoveTenantAliasCluster removes one cluster's edges from a tenant
// alias DNS pool.
func (c *Client) RemoveTenantAliasCluster(ctx context.Context, req *dnspb.RemoveTenantAliasClusterRequest) (*dnspb.RemoveTenantAliasClusterResponse, error) {
	resp, err := c.service.RemoveTenantAliasCluster(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to remove tenant alias cluster: %w", err)
	}
	return resp, nil
}

// RemoveTenantAliasSubdomain retires one specific alias label (the old
// label on a subdomain rename) without touching the active alias. Idempotent.
func (c *Client) RemoveTenantAliasSubdomain(ctx context.Context, req *dnspb.RemoveTenantAliasSubdomainRequest) (*dnspb.RemoveTenantAliasSubdomainResponse, error) {
	resp, err := c.service.RemoveTenantAliasSubdomain(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to remove tenant alias subdomain: %w", err)
	}
	return resp, nil
}

func (c *Client) IssueInternalCert(ctx context.Context, req *dnspb.IssueInternalCertRequest) (*dnspb.IssueInternalCertResponse, error) {
	resp, err := c.service.IssueInternalCert(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to issue internal certificate: %w", err)
	}
	return resp, nil
}

// ListCertificates lists every certificate Navigator holds, without key material.
func (c *Client) ListCertificates(ctx context.Context, req *dnspb.ListCertificatesRequest) (*dnspb.ListCertificatesResponse, error) {
	return c.service.ListCertificates(ctx, req)
}

// ReplaceCertificate puts a certificate on a new key.
func (c *Client) ReplaceCertificate(ctx context.Context, req *dnspb.ReplaceCertificateRequest) (*dnspb.ReplaceCertificateResponse, error) {
	return c.service.ReplaceCertificate(ctx, req)
}

// GetCertificateServing reports which key each TLS endpoint serves for a certificate.
func (c *Client) GetCertificateServing(ctx context.Context, req *dnspb.GetCertificateServingRequest) (*dnspb.GetCertificateServingResponse, error) {
	return c.service.GetCertificateServing(ctx, req)
}

// RevokeCertificate revokes a replaced certificate for key compromise.
func (c *Client) RevokeCertificate(ctx context.Context, req *dnspb.RevokeCertificateRequest) (*dnspb.RevokeCertificateResponse, error) {
	return c.service.RevokeCertificate(ctx, req)
}
