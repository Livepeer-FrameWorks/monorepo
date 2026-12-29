package grpc

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"

	"frameworks/api_billing/internal/handlers"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cryptosweep"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// openTransactionProbe counts how often a service was asked, and how often
// while db had a transaction open.
type openTransactionProbe struct {
	db            *sql.DB
	asked, inside atomic.Int64
}

func (p *openTransactionProbe) call() {
	p.asked.Add(1)
	if p.db.Stats().InUse > 0 {
		p.inside.Add(1)
	}
}

func (p *openTransactionProbe) check(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if p.asked.Load() == 0 || p.inside.Load() != 0 {
		t.Fatalf("asked %d times, %d of them inside a transaction", p.asked.Load(), p.inside.Load())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// unavailableChain is a chain endpoint that has no answer.
func (p *openTransactionProbe) unavailableChain(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.call()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	for _, network := range handlers.Networks {
		appconfigtest.Set(t, network.RPCEndpointEnv, server.URL)
	}
}

// The invoice's payment lock is not held while the chain answers with a price.
func TestCreatePaymentQuotesOutsideItsTransaction(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	appconfigtest.Set(t, "CRYPTO_DEPOSITS_ENABLED", "true")
	mock.MatchExpectationsInOrder(false)
	probe := &openTransactionProbe{db: db}
	probe.unavailableChain(t)
	mock.ExpectQuery("FROM purser.hd_wallet_state").WillReturnRows(sqlmock.NewRows([]string{"xpub"}).AddRow("xpub"))
	expectInvoicePaymentExpiration(mock)
	expectInvoicePaymentLockAndBalance(mock, "20.00", "5.00")
	mock.ExpectQuery("-- name: GetActiveInvoicePayment").WithArgs(paymentInvoiceID, paymentTenantID).WillReturnError(sql.ErrNoRows)
	expectInvoicePaymentFXBasis(mock)
	mock.ExpectRollback()
	mock.ExpectQuery("-- name: GetFXRateOnOrBefore").WillReturnRows(sqlmock.NewRows([]string{"currency", "reference_date", "units_per_eur", "source", "fetched_at"}).
		AddRow("USD", time.Now().UTC(), "1.25", "ecb", time.Now()))
	server := &PurserServer{db: db, logger: logging.NewLogger(), rpcClient: handlers.NewRPCClient()}
	server.priceFeed = handlers.NewPriceFeed(server.rpcClient, server.logger)
	if _, err = server.CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "crypto_eth"}); err == nil {
		t.Fatal("a payment without a price succeeded")
	}
	t.Log(err)
	probe.check(t, mock)
}

// The sweep item and the relayer's nonce are not locked while the chain
// answers with the nonce and fees.
func TestReserveRelayerTransactionReadsTheChainOutsideItsTransaction(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	probe := &openTransactionProbe{db: db}
	probe.unavailableChain(t)
	appconfigtest.Set(t, "CRYPTO_SWEEP_RELAYER_PRIVATE_KEY_BASE", strings.Repeat("1", 64))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT relay_transaction, tx_hash, status`).WithArgs("item-1").
		WillReturnRows(sqlmock.NewRows([]string{"relay_transaction", "tx_hash", "status"}).AddRow(nil, nil, "planned"))
	mock.ExpectRollback()
	server := &PurserServer{db: db, rpcClient: handlers.NewRPCClient()}
	item := cryptosweep.ManifestItem{ItemID: "item-1", Asset: "USDC", AmountBaseUnits: "5000000", SourceAddress: "0x2222222222222222222222222222222222222222",
		DestinationAddress: "0x1111111111111111111111111111111111111111", AuthorizationNonce: "0x" + strings.Repeat("3", 64), AuthorizationAfter: 1, AuthorizationBefore: 2}
	if _, _, err = server.reserveRelayerTransaction(context.Background(), handlers.Networks["base"], item, "0x"+strings.Repeat("11", 65)); err == nil {
		t.Fatal("reserved a transaction without a chain nonce")
	}
	probe.check(t, mock)
}

type probingIdentity struct {
	freeTierIdentity
	probe *openTransactionProbe
}

func (p *probingIdentity) GetTenantPrimaryUser(ctx context.Context, tenant string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	p.probe.call()
	return p.freeTierIdentity.GetTenantPrimaryUser(ctx, tenant)
}

// Commodore confirms the identity of a tenant moving to Free with the tenant's
// subscription free for others.
func TestPromoteToFreeAsksForTheIdentityOutsideItsTransaction(t *testing.T) {
	s, mock := newReadServer(t, true)
	s.billing = handlers.NewService(s.db, s.logger, nil, nil, nil, nil, nil)
	probe := &openTransactionProbe{db: s.db}
	s.commodoreClient = &probingIdentity{probe: probe}
	expectFreeIdentityQuestion(mock)
	if _, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1", TierId: someFreeTierID}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Free promotion err = %v, want the identity refusal", err)
	}
	probe.check(t, mock)
}
