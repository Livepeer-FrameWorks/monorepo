package erasure

import (
	"context"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"

	"google.golang.org/grpc"
)

// Authority asks Commodore, which owns the closed state of accounts and the
// erasure requests.
type Authority struct {
	config GRPCConfig

	mu     sync.Mutex
	conn   *grpc.ClientConn
	client erasurepb.TenantErasureAuthorityServiceClient
}

// authorityTimeout bounds one call to Commodore, which reads a few rows.
const authorityTimeout = 10 * time.Second

// NewAuthority returns a client that connects on its first call, so a setting or
// certificate that it cannot use fails that call and not the start of the
// service. Calls always carry the service token, also when the context has a user
// session. Service and Timeout of the config are set here.
func NewAuthority(config GRPCConfig) *Authority {
	config.Service, config.Timeout = "commodore", authorityTimeout
	return &Authority{config: config}
}

func (a *Authority) connected() (erasurepb.TenantErasureAuthorityServiceClient, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client != nil {
		return a.client, nil
	}
	authorize := authInterceptor(a.config.ServiceToken)
	conn, err := dial(a.config, func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return authorize(context.WithValue(ctx, ctxkeys.KeyJWTToken, ""), method, req, reply, cc, invoker, opts...)
	})
	if err != nil {
		return nil, err
	}
	a.conn, a.client = conn, erasurepb.NewTenantErasureAuthorityServiceClient(conn)
	return a.client, nil
}

// Close closes the connection.
func (a *Authority) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn == nil {
		return nil
	}
	return a.conn.Close()
}

// Confirm confirms that the request to erase the account is open, and returns
// what stands against carrying it out now.
func (a *Authority) Confirm(ctx context.Context, requestID, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	client, err := a.connected()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, authorityTimeout)
	defer cancel()
	response, err := client.ConfirmErasure(ctx, &erasurepb.ConfirmErasureRequest{RequestId: requestID, TenantId: tenantID})
	return response.GetBlockers(), err
}

// ErasedTenants lists the accounts whose events must be refused.
func (a *Authority) ErasedTenants(ctx context.Context) ([]string, error) {
	client, err := a.connected()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, authorityTimeout)
	defer cancel()
	response, err := client.ListErasedTenants(ctx, &erasurepb.ListErasedTenantsRequest{})
	return response.GetTenantIds(), err
}
