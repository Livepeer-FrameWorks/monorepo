package grpc

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	grpcpkg "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// A viewer who paid for another tenant's stream is let in on that tenant's
// admission. The previous gateway release asks for it with the viewer's token,
// this one with the service token. Both must get an answer they can admit the
// viewer on, and the viewer's token must not show the owner's balance or plan.
func TestAdmissionStatusForAPayingViewer(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	compat := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "compat"}, []string{"method"})
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(purserUnaryInterceptors(GRPCServerConfig{
		DB: mockDB, Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(),
		ValidateSession: methodaccess.ValidateSession, TenantStates: new(tenantstatetest.Reader).Guard(),
	})...))
	registerPurserServices(server, &PurserServer{db: mockDB, logger: logging.NewLogger(), metrics: &ServerMetrics{ForeignTenantCompatReads: compat}})
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	session, err := auth.GenerateNamedSessionJWT("dddddddd-0000-4000-8000-00000000000d", methodaccess.TenantA, "viewer@example.com", "owner", nil,
		"eeeeeeee-0000-4000-8000-00000000000e", time.Now(), time.Now().Add(time.Hour), methodaccess.JWTSecret())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpcpkg.NewClient(listener.Addr().String(), grpcpkg.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	gateway, err := purserclient.NewGRPCClient(purserclient.GRPCConfig{GRPCAddr: listener.Addr().String(), ServiceToken: methodaccess.ServiceToken(), Logger: logging.NewLogger(), AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gateway.Close() })

	previousGateway := func(tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+session)
		return purserpb.NewBillingServiceClient(conn).GetTenantAdmissionStatus(ctx, &purserpb.GetTenantAdmissionStatusRequest{TenantId: tenantID})
	}
	thisGateway := func(tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
		ctx := context.WithValue(t.Context(), ctxkeys.KeyJWTToken, session)
		return gateway.GetTenantAdmissionStatus(context.WithValue(ctx, ctxkeys.KeyTenantID, methodaccess.TenantA), tenantID)
	}
	expect := func(tenantID, tier string) {
		mock.ExpectQuery("GetTenantAdmissionStatus").WithArgs("EUR", tenantID).WillReturnRows(sqlmock.NewRows([]string{
			"billing_model", "subscription_status", "balance_cents", "reserved_balance_cents", "payment_method",
			"stripe_subscription_id", "mollie_subscription_id", "tier_name", "tier_level", "stripe_customer_id",
			"has_valid_mollie_mandate", "grant_collection", "grant_waive_usage", "effective_base_price", "grant_expires_at",
			"grace_ends_at", "grace_credit_cents", "free_recovery_until", "account_verified",
		}).AddRow("prepaid", "active", int64(1234), int64(100), nil, nil, nil, tier, int32(3), nil, false, nil, false, "49.00", nil, nil, int64(0), nil, true))
	}

	for tier, want := range map[string]string{"developer": "paid", "Free": "free"} {
		expect(methodaccess.TenantB, tier)
		got, err := previousGateway(methodaccess.TenantB)
		if err != nil {
			t.Fatalf("previous gateway cannot admit the paying viewer: %v", err)
		}
		if !proto.Equal(got, &purserpb.GetTenantAdmissionStatusResponse{BillingModel: "prepaid", TierName: want, CollectionReady: got.GetCollectionReady()}) {
			t.Errorf("the viewer's token shows %v, want the admission facts only", got)
		}
	}
	if count := testutil.ToFloat64(compat.WithLabelValues("GetTenantAdmissionStatus")); count != 2 {
		t.Errorf("compatibility answers counted = %v, want 2", count)
	}
	for name, call := range map[string]func() (*purserpb.GetTenantAdmissionStatusResponse, error){
		"this gateway for the paid stream's owner": func() (*purserpb.GetTenantAdmissionStatusResponse, error) {
			expect(methodaccess.TenantB, "developer")
			return thisGateway(methodaccess.TenantB)
		},
		"previous gateway for the caller's own tenant": func() (*purserpb.GetTenantAdmissionStatusResponse, error) {
			expect(methodaccess.TenantA, "developer")
			return previousGateway(methodaccess.TenantA)
		},
	} {
		got, err := call()
		if err != nil || got.GetBalanceCents() != 1234 || got.GetTierName() != "developer" {
			t.Errorf("%s: %v, %v; want the full answer", name, got, err)
		}
	}
	if count := testutil.ToFloat64(compat.WithLabelValues("GetTenantAdmissionStatus")); count != 2 {
		t.Errorf("compatibility answers counted = %v after full answers, want still 2", count)
	}
}
