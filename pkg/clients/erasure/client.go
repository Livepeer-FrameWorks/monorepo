// Package erasure is the gRPC client of TenantErasureService, which every
// service that stores account data serves.
package erasure

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// GRPCClient calls the TenantErasureService of one service.
type GRPCClient struct {
	conn    *grpc.ClientConn
	client  erasurepb.TenantErasureServiceClient
	timeout time.Duration
}

// GRPCConfig configures a GRPCClient.
type GRPCConfig struct {
	// Service is the called service. Its internal certificate is expected to
	// name <service>.internal unless ServerName is set.
	Service string
	// GRPCAddr is host:port, or a comma-separated list of replicas.
	GRPCAddr string
	// Timeout bounds one call, which counts rows in every table of the service.
	Timeout time.Duration
	Logger  logging.Logger
	// ServiceToken authenticates a call whose context carries no JWT.
	ServiceToken  string
	AllowInsecure bool
	CACertPEM     string
	CACertFile    string
	ServerName    string
}

func authInterceptor(serviceToken string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		token := ctxkeys.GetJWTToken(ctx)
		if token == "" {
			token = serviceToken
		}
		if token != "" {
			ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token))
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// NewGRPCClient dials the service.
func NewGRPCClient(config GRPCConfig) (*GRPCClient, error) {
	if config.Service == "" || config.Timeout <= 0 {
		return nil, errors.New("erasure client needs a service and a timeout")
	}
	transport, err := grpcutil.ClientTLS(grpcutil.ClientTLSConfig{
		CACertFile:        config.CACertFile,
		CACertPEM:         config.CACertPEM,
		ServerName:        config.ServerName,
		DefaultServerName: config.Service + ".internal",
		AllowInsecure:     config.AllowInsecure,
	}, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure %s gRPC TLS: %w", config.Service, err)
	}
	target, opts := grpcutil.ReplicaTarget(config.GRPCAddr)
	opts = append(opts, transport, grpcutil.WithReconnectBackoff(), grpcutil.ReplicaClientKeepalive(),
		grpc.WithChainUnaryInterceptor(
			authInterceptor(config.ServiceToken),
			clients.FailsafeUnaryInterceptor(config.Service, config.Logger, clients.WithRPCTimeout(config.Timeout)),
		))
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to %s gRPC: %w", config.Service, err)
	}
	return &GRPCClient{conn: conn, client: erasurepb.NewTenantErasureServiceClient(conn), timeout: config.Timeout}, nil
}

// Close closes the connection.
func (c *GRPCClient) Close() error { return c.conn.Close() }

// CountTenantData counts what erasing the account would do in the service.
func (c *GRPCClient) CountTenantData(ctx context.Context, tenantID string) (*erasurepb.CountTenantDataResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.client.CountTenantData(ctx, &erasurepb.CountTenantDataRequest{TenantId: tenantID})
}

// Blockers names why the service would refuse to erase the account, without
// counting its rows.
func (c *GRPCClient) Blockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	response, err := c.client.CountTenantData(ctx, &erasurepb.CountTenantDataRequest{TenantId: tenantID, BlockersOnly: true})
	return response.GetBlockers(), err
}

// EraseTenantData erases a bounded part of the account's data in the service.
// It must be repeated until the response is done.
func (c *GRPCClient) EraseTenantData(ctx context.Context, requestID, tenantID string) (*erasurepb.EraseTenantDataResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.client.EraseTenantData(ctx, &erasurepb.EraseTenantDataRequest{RequestId: requestID, TenantId: tenantID})
}

// EraseOutsideSystem erases the account in one outside system that the service
// has access to. It must be repeated until the response is done.
func (c *GRPCClient) EraseOutsideSystem(ctx context.Context, requestID, tenantID, system string, emails []string) (*erasurepb.EraseTenantDataResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.client.EraseOutsideSystem(ctx, &erasurepb.EraseOutsideSystemRequest{RequestId: requestID, TenantId: tenantID, System: system, EmailAddresses: emails})
}

// ListTenantAddresses names the e-mail addresses that the service holds for the
// account and no other, and counts those that another account also has.
func (c *GRPCClient) ListTenantAddresses(ctx context.Context, tenantID string) ([]string, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	response, err := c.client.ListTenantAddresses(ctx, &erasurepb.ListTenantAddressesRequest{TenantId: tenantID})
	return response.GetEmailAddresses(), response.GetShared(), err
}
