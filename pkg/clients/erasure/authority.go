package erasure

import (
	"context"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"

	"google.golang.org/grpc"
)

// Authority asks Commodore, which owns the closed state of accounts and the
// erasure requests.
type Authority struct {
	conn   *grpc.ClientConn
	client erasurepb.TenantErasureAuthorityServiceClient
}

// authorityTimeout bounds one call to Commodore, which reads a few rows.
const authorityTimeout = 10 * time.Second

// NewAuthority dials Commodore. Calls always carry the service token, also when
// the context has a user session. Service and Timeout of the config are set here.
func NewAuthority(config GRPCConfig) (*Authority, error) {
	config.Service, config.Timeout = "commodore", authorityTimeout
	authorize := authInterceptor(config.ServiceToken)
	conn, err := dial(config, func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return authorize(context.WithValue(ctx, ctxkeys.KeyJWTToken, ""), method, req, reply, cc, invoker, opts...)
	})
	if err != nil {
		return nil, err
	}
	return &Authority{conn: conn, client: erasurepb.NewTenantErasureAuthorityServiceClient(conn)}, nil
}

// Close closes the connection.
func (a *Authority) Close() error { return a.conn.Close() }

// Confirm confirms that the request to erase the account is open, and returns
// what stands against carrying it out now.
func (a *Authority) Confirm(ctx context.Context, requestID, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	ctx, cancel := context.WithTimeout(ctx, authorityTimeout)
	defer cancel()
	response, err := a.client.ConfirmErasure(ctx, &erasurepb.ConfirmErasureRequest{RequestId: requestID, TenantId: tenantID})
	return response.GetBlockers(), err
}

// ErasedTenants lists the accounts whose events must be refused.
func (a *Authority) ErasedTenants(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, authorityTimeout)
	defer cancel()
	response, err := a.client.ListErasedTenants(ctx, &erasurepb.ListErasedTenantsRequest{})
	return response.GetTenantIds(), err
}
