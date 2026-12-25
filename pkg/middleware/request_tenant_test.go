package middleware

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func requestTenantContext(authType, tenantID string, operator bool) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-1")
	return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
}

func TestRequestTenant(t *testing.T) {
	cases := []struct {
		name, authType, tokenTenant string
		operator                    bool
		requested, want             string
		code                        codes.Code
	}{
		{name: "service names any tenant", authType: "service", requested: "b", want: "b"},
		{name: "service metadata tenant is not a fallback", authType: "service", tokenTenant: "a", code: codes.InvalidArgument},
		{name: "operator session names any tenant", authType: "jwt", tokenTenant: "a", operator: true, requested: "b", want: "b"},
		{name: "operator session defaults to its own tenant", authType: "jwt", tokenTenant: "a", operator: true, want: "a"},
		{name: "operator session without any tenant", authType: "jwt", operator: true, code: codes.PermissionDenied},
		{name: "delegated operator token stays in its tenant", authType: "api_token", tokenTenant: "a", operator: true, requested: "b", code: codes.PermissionDenied},
		{name: "user own tenant", authType: "jwt", tokenTenant: "a", requested: "a", want: "a"},
		{name: "user omits the tenant", authType: "jwt", tokenTenant: "a", want: "a"},
		{name: "user other tenant", authType: "jwt", tokenTenant: "a", requested: "b", code: codes.PermissionDenied},
		{name: "API token other tenant", authType: "api_token", tokenTenant: "a", requested: "b", code: codes.PermissionDenied},
		{name: "wallet other tenant", authType: "wallet", tokenTenant: "a", requested: "b", code: codes.PermissionDenied},
		{name: "user without a tenant", authType: "jwt", requested: "b", code: codes.PermissionDenied},
		{name: "user without a tenant omits it", authType: "jwt", code: codes.PermissionDenied},
		{name: "unauthenticated context", requested: "b", code: codes.PermissionDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RequestTenant(requestTenantContext(tc.authType, tc.tokenTenant, tc.operator), tc.requested)
			if status.Code(err) != tc.code || got != tc.want {
				t.Fatalf("RequestTenant = %q, %v; want %q, %v", got, err, tc.want, tc.code)
			}
		})
	}
}

func TestOwnTenantGivesOperatorSessionsNoOtherTenant(t *testing.T) {
	if _, err := OwnTenant(requestTenantContext("jwt", "a", true), "b"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("operator session, other tenant: err = %v", err)
	}
	if got, err := OwnTenant(requestTenantContext("jwt", "a", true), ""); err != nil || got != "a" {
		t.Fatalf("operator session, own tenant: %q, %v", got, err)
	}
	if got, err := OwnTenant(requestTenantContext("service", "", false), "b"); err != nil || got != "b" {
		t.Fatalf("service call: %q, %v", got, err)
	}
}

func TestCustomerTenant(t *testing.T) {
	for _, authType := range []string{"jwt", "api_token", "wallet"} {
		tenant, enforce, err := CustomerTenant(requestTenantContext(authType, "a", false))
		if err != nil || !enforce || tenant != "a" {
			t.Fatalf("%s: %q, %v, %v", authType, tenant, enforce, err)
		}
	}
	for name, ctx := range map[string]context.Context{
		"service": requestTenantContext("service", "a", false), "operator": requestTenantContext("jwt", "a", true),
	} {
		if tenant, enforce, err := CustomerTenant(ctx); err != nil || enforce || tenant != "" {
			t.Fatalf("%s: %q, %v, %v", name, tenant, enforce, err)
		}
	}
	if _, _, err := CustomerTenant(requestTenantContext("jwt", "", false)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("token without a tenant: err = %v", err)
	}
}

type tenantRequest struct{ tenant string }

func (r tenantRequest) GetTenantId() string { return r.tenant }

type optionalTenantRequest struct{ tenant string }

func (r optionalTenantRequest) GetTenantId() string { return r.tenant }

func TestRequestTenantInterceptor(t *testing.T) {
	cases := []struct {
		name string
		ctx  context.Context
		req  any
		code codes.Code
	}{
		{"user other tenant", requestTenantContext("jwt", "a", false), tenantRequest{"b"}, codes.PermissionDenied},
		{"user token without tenant", requestTenantContext("jwt", "", false), tenantRequest{"b"}, codes.PermissionDenied},
		{"user own tenant", requestTenantContext("jwt", "a", false), tenantRequest{"a"}, codes.OK},
		{"user omitted tenant reaches the handler", requestTenantContext("jwt", "a", false), optionalTenantRequest{""}, codes.OK},
		{"request without a tenant field", requestTenantContext("jwt", "a", false), struct{}{}, codes.OK},
		{"operator", requestTenantContext("jwt", "a", true), tenantRequest{"b"}, codes.OK},
		{"service", requestTenantContext("service", "", false), tenantRequest{"b"}, codes.OK},
		{"method that skips authentication", context.Background(), tenantRequest{"b"}, codes.OK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			_, err := RequestTenantInterceptor()(tc.ctx, tc.req, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
				called = true
				return nil, nil
			})
			if status.Code(err) != tc.code || called != (tc.code == codes.OK) {
				t.Fatalf("err = %v, handler called = %v; want %v", err, called, tc.code)
			}
		})
	}
}

func TestRequestTenantInterceptorLeavesNamedMethodsToTheirHandler(t *testing.T) {
	intercept := RequestTenantInterceptor("/svc/Decides")
	for method, want := range map[string]codes.Code{"/svc/Decides": codes.OK, "/svc/Other": codes.PermissionDenied} {
		_, err := intercept(requestTenantContext("jwt", "a", false), tenantRequest{"b"}, &grpc.UnaryServerInfo{FullMethod: method},
			func(context.Context, any) (any, error) { return nil, nil })
		if status.Code(err) != want {
			t.Errorf("%s: %v, want %v", method, err, want)
		}
	}
}
