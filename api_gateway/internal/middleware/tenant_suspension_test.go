package middleware

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gin-gonic/gin"
)

const suspensionTestPayment = `{"x402Version":2,"accepted":{"scheme":"exact","network":"eip155:8453","asset":"0x0000000000000000000000000000000000000001","amount":"5000000","payTo":"0x0000000000000000000000000000000000000002","maxTimeoutSeconds":60,"extra":{"frameworks":{"quoteId":"22222222-2222-2222-2222-222222222222"}}},"payload":{"signature":"0x00","authorization":{"from":"0x0000000000000000000000000000000000000003","to":"0x0000000000000000000000000000000000000002","value":"5000000","validAfter":"0","validBefore":"9999999999","nonce":"0x0000000000000000000000000000000000000000000000000000000000000001"}}}`

// A credential that still verifies, such as a JWT whose revocation has not
// arrived yet, reaches no operation of a suspended tenant: not a read, not a
// billing recovery operation, and no payment is settled first.
func TestEvaluateAccessRefusesOperatorSuspendedTenant(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	ctx := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	for _, tc := range []struct{ name, operation, kind, payment string }{
		{"read", "streamsConnection", "query", ""},
		{"billing recovery", "createCardTopup", "mutation", ""},
		{"rated work", "createClip", "mutation", ""},
		{"with a payment", "createClip", "mutation", base64.StdEncoding.EncodeToString([]byte(suspensionTestPayment))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settlements := 0
			decision := EvaluateAccess(ctx, AccessRequest{
				TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "graphql://" + tc.operation,
				OperationName: tc.operation, OperationType: tc.kind, XPayment: tc.payment,
			}, rl, func(string) (int, int) { return 100, 20 },
				fakeBillingChecker{billingModel: "postpaid", tierName: "free", operatorSuspended: true}, nil,
				fakeX402Settler{settleFn: func() (*purserpb.SettleX402PaymentResponse, error) {
					settlements++
					return &purserpb.SettleX402PaymentResponse{Success: true}, nil
				}}, nil, logging.NewLogger())
			if decision.Allowed || decision.Status != http.StatusForbidden || decision.Body["code"] != "ACCOUNT_SUSPENDED" {
				t.Fatalf("decision = %+v, want 403 ACCOUNT_SUSPENDED", decision)
			}
			if settlements != 0 {
				t.Fatal("a payment was settled for a suspended tenant")
			}
		})
	}
}

// A viewer resolving a suspended owner's content is not told about the owner's
// account; the media services refuse the content.
func TestEvaluateAccessDoesNotDiscloseOwnerSuspensionToOthers(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	anonymous := ""
	decision := EvaluateAccess(t.Context(), AccessRequest{
		TenantID: "owner", RateLimitTenantID: &anonymous, ClientIP: "10.0.0.1",
		OperationName: "resolveViewerEndpoint", OperationType: "query", PublicAllowlisted: true,
	}, rl, func(string) (int, int) { return 100, 20 }, fakeBillingChecker{operatorSuspended: true}, nil, nil, nil, logging.NewLogger())
	if decision.Body["code"] == "ACCOUNT_SUSPENDED" {
		t.Fatalf("decision = %+v discloses the owner's suspension", decision)
	}
}

func TestGraphQLOperationAccessRefusesOperatorSuspendedTenant(t *testing.T) {
	ctx := wsMutationContext("tenant-1", "createCardTopup")
	handler := GraphQLOperationAccess(fakeBillingChecker{operatorSuspended: true})(ctx, func(context.Context) graphql.ResponseHandler {
		t.Fatal("a suspended tenant's operation reached its resolver")
		return nil
	})
	assertTerminalGraphQLResponse(t, ctx, handler, "ACCOUNT_SUSPENDED")
}

// The suspension is Quartermaster's answer, so it outlives a Quartermaster
// outage, and it is known even while billing is unreadable.
func TestTenantCacheKeepsOperatorSuspension(t *testing.T) {
	timing := shortTenantCacheTiming()
	timing.ttlJitter = 0
	timing.staleWindow = 0
	timing.errorBackoff = 10 * time.Millisecond
	v := &countingTenantValidator{}
	v.set(&quartermasterpb.ValidateTenantResponse{Valid: false, OperatorSuspended: true, BillingStatusUnavailable: true}, nil)
	tc := newTenantCache(v, logging.NewLogger(), timing)
	if got, err := tc.GetBillingAccessStatus("t1"); err != nil || !got.OperatorSuspended {
		t.Fatalf("status = %+v, %v; want operator suspended", got, err)
	}
	v.set(nil, errors.New("quartermaster unavailable"))
	time.Sleep(timing.ttl + 5*time.Millisecond)
	if got, err := tc.GetBillingAccessStatus("t1"); err != nil || !got.OperatorSuspended {
		t.Fatalf("status during outage = %+v, %v; want operator suspended", got, err)
	}
	v.set(activeTenantResponse(), nil)
	if got, err := tc.RefreshBillingAccessStatus("t1"); err != nil || got.OperatorSuspended {
		t.Fatalf("status after unsuspend = %+v, %v; want active", got, err)
	}
}

func TestPublicOrJWTAuthNamesASuspendedAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		clients *clients.ServiceClients
		headers map[string]string
	}{
		{"API token", wsInitClientsWith(t, &commodorepb.ValidateAPITokenResponse{Valid: false, AccountDeactivated: true}, nil),
			map[string]string{"Authorization": "Bearer fw_api_token_value"}},
		{"wallet", &clients.ServiceClients{Commodore: &clientstest.FakeCommodore{
			VerifyWalletAuthFn: func(context.Context, string, string, string, *commonpb.SignupAttribution) (*commodorepb.WalletAuthResponse, error) {
				return nil, grpcutil.SanitizeError(grpcutil.AccountSuspendedSignInError())
			}}}, map[string]string{"X-Wallet-Address": "0x1", "X-Wallet-Signature": "0x2", "X-Wallet-Message": "m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(PublicOrJWTAuth([]byte("secret"), tc.clients))
			r.POST("/graphql", func(*gin.Context) { t.Fatal("request must not reach the handler") })
			w := httptest.NewRecorder()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", bytes.NewReader([]byte(`{"query":"query { streamsConnection { edges { node { id } } } }"}`)))
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			r.ServeHTTP(w, req)
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusForbidden || body["code"] != "ACCOUNT_SUSPENDED" {
				t.Fatalf("answer = %d %v, want 403 ACCOUNT_SUSPENDED", w.Code, body)
			}
		})
	}
}

func TestPublicOrJWTAuthNamesARefusedCaller(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wallet := map[string]string{"X-Wallet-Address": "0x1", "X-Wallet-Signature": "0x2", "X-Wallet-Message": "m"}
	refusedWallet := func(err error) *clients.ServiceClients {
		return &clients.ServiceClients{Commodore: &clientstest.FakeCommodore{
			VerifyWalletAuthFn: func(context.Context, string, string, string, *commonpb.SignupAttribution) (*commodorepb.WalletAuthResponse, error) {
				return nil, grpcutil.SanitizeError(err)
			}}}
	}
	for name, tc := range map[string]struct {
		clients *clients.ServiceClients
		headers map[string]string
		code    string
		message string
	}{
		"API token of a deactivated user": {wsInitClientsWith(t, &commodorepb.ValidateAPITokenResponse{AccountDeactivated: true, UserDeactivated: true}, nil),
			map[string]string{"Authorization": "Bearer fw_api_token_value"}, "ACCOUNT_INACTIVE", refusal.Deactivated().Message},
		"wallet of a deactivated user": {refusedWallet(grpcutil.AccountDeactivatedError()), wallet, "ACCOUNT_INACTIVE", refusal.Deactivated().Message},
		"blocked wallet":               {refusedWallet(grpcutil.SignupRefusedError()), wallet, "SIGNUP_REFUSED", refusal.Signup().Message},
		"blocked network":              {refusedWallet(grpcutil.NetworkRefusedError()), wallet, "SIGNUP_REFUSED", refusal.Network().Message},
	} {
		t.Run(name, func(t *testing.T) {
			r := gin.New()
			r.Use(PublicOrJWTAuth([]byte("secret"), tc.clients))
			r.POST("/graphql", func(*gin.Context) { t.Fatal("request must not reach the handler") })
			w := httptest.NewRecorder()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", bytes.NewReader([]byte(`{"query":"query { streamsConnection { edges { node { id } } } }"}`)))
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			r.ServeHTTP(w, req)
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusForbidden || body["code"] != tc.code || body["message"] != tc.message {
				t.Fatalf("answer = %d %v, want 403 %s %q", w.Code, body, tc.code, tc.message)
			}
		})
	}
}

// An ended arrangement is not lifted by a top-up, so its refusal names none.
func TestEndedArrangementIsNotAskedToTopUp(t *testing.T) {
	timing := shortTenantCacheTiming()
	for ended, want := range map[bool]string{
		true:  "Your trial or arranged plan has ended - choose a plan to continue",
		false: "Insufficient balance - please top up to continue",
	} {
		answer := activeTenantResponse()
		answer.IsSuspended, answer.GrantExpired = true, ended
		v := &countingTenantValidator{}
		v.set(answer, nil)
		rl := NewRateLimiter(RateLimitConfig{Logger: logging.NewLogger()})
		tc := newTenantCache(v, logging.NewLogger(), timing)
		decision := EvaluateAccess(t.Context(), AccessRequest{TenantID: "t1", OperationName: "createClip", OperationType: "mutation", Path: "/graphql"}, rl, tc.GetLimitsFunc(), tc, nil, nil, nil, logging.NewLogger())
		rl.Stop()
		if decision.Status != http.StatusPaymentRequired || decision.Body["message"] != want {
			t.Errorf("ended=%v: %d %v, want 402 %q", ended, decision.Status, decision.Body["message"], want)
		}
	}
}
