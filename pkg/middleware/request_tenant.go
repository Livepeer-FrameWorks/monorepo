package middleware

import (
	"context"
	"slices"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// IsOperatorSession reports whether the caller is an interactive user session
// with the platform_operator grant. Delegated credentials (API tokens, wallets)
// never count, whatever grants their owner holds.
func IsOperatorSession(ctx context.Context) bool {
	return ctxkeys.GetAuthType(ctx) == "jwt" && ctxkeys.IsPlatformOperator(ctx)
}

// RequestTenant returns the tenant a request may act on.
//
// A service call must name the tenant; its metadata tenant is no fallback. An
// operator session may name any tenant and defaults to its own. Every other
// credential is held to the tenant in its token: another requested tenant is
// refused and an omitted one resolves to the token's tenant.
func RequestTenant(ctx context.Context, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if IsOperatorSession(ctx) && requested != "" {
		return requested, nil
	}
	return OwnTenant(ctx, requested)
}

// OwnTenant is RequestTenant without the operator exemption, for data that an
// operator session reads for its own tenant only.
func OwnTenant(ctx context.Context, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if IsServiceCall(ctx) {
		if requested == "" {
			return "", status.Error(codes.InvalidArgument, "tenant_id required")
		}
		return requested, nil
	}
	own := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
	if own == "" {
		return "", status.Error(codes.PermissionDenied, "tenant context required")
	}
	if requested != "" && requested != own {
		return "", status.Error(codes.PermissionDenied, "cross-tenant access denied")
	}
	return own, nil
}

// CustomerTenant returns the tenant a lookup by object ID must be limited to.
// enforce is false for service calls and operator sessions, which may look up
// any tenant's object. The caller puts the tenant in its query and answers not
// found for an object of another tenant.
func CustomerTenant(ctx context.Context) (tenantID string, enforce bool, err error) {
	if IsServiceCall(ctx) || IsOperatorSession(ctx) {
		return "", false, nil
	}
	tenantID, err = OwnTenant(ctx, "")
	if err != nil {
		return "", false, err
	}
	return tenantID, true, nil
}

// RequestTenantInterceptor refuses a request whose tenant_id is not the tenant
// of the caller's token, for every method of the server. It runs after the auth
// interceptor. An omitted tenant_id is left to the handler, which resolves it
// with RequestTenant. So is every request of the methods named in
// handlerDecides, whose handlers answer a foreign tenant_id themselves.
func RequestTenantInterceptor(handlerDecides ...string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		// Methods that skip authentication carry no auth type.
		if ctxkeys.GetAuthType(ctx) != "" && !slices.Contains(handlerDecides, info.FullMethod) {
			if bound, ok := req.(interface{ GetTenantId() string }); ok && strings.TrimSpace(bound.GetTenantId()) != "" {
				if _, err := RequestTenant(ctx, bound.GetTenantId()); err != nil {
					return nil, err
				}
			}
		}
		return handler(ctx, req)
	}
}
