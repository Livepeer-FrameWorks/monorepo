package grpc

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/handlers"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const readinessTestKey = "0x4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318"

// serveReadinessChain answers the reads that decide whether a network can take
// payments. A network without a gas balance cannot settle x402 payments.
func serveReadinessChain(t *testing.T, chainID int64, gasBalance string, down bool) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var call struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.Unmarshal(body, &call)
		var result any = "0x1"
		switch call.Method {
		case "eth_chainId":
			result = fmt.Sprintf("0x%x", chainID)
		case "eth_getBlockByNumber":
			result = map[string]string{"number": "0x64", "hash": "0x" + strings.Repeat("ab", 32)}
		case "eth_getBalance":
			result = gasBalance
		case "eth_call":
			// USDC balanceOf answers a large balance, authorizationState "unused".
			result = "0x" + strings.Repeat("0", 64)
			if strings.Contains(fmt.Sprint(call.Params...), "0x70a08231") {
				result = "0x" + strings.Repeat("0", 48) + "00000001" + strings.Repeat("0", 8)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

type readinessNetwork struct {
	down      bool
	noGas     bool
	scanError string
}

func readinessServer(t *testing.T, networks map[string]readinessNetwork) (*PurserServer, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.MatchExpectationsInOrder(false)
	configureReadinessNetworks(t, networks)
	for _, name := range []string{"ethereum", "base", "arbitrum"} {
		var scanError any
		if refused := networks[name].scanError; refused != "" {
			scanError = refused
		}
		for range 3 {
			mock.ExpectQuery("GetCryptoScannerReadiness").WithArgs(name).
				WillReturnRows(sqlmock.NewRows([]string{"scanned_at", "last_error", "lag_blocks"}).AddRow(time.Now(), scanError, 0))
		}
	}
	for range 6 {
		mock.ExpectQuery(`FROM purser\.hd_wallet_state`).WillReturnRows(sqlmock.NewRows([]string{"xpub"}).AddRow("xpub-readiness"))
	}
	return newReadinessServer(db), mock
}

func newReadinessServer(db *sql.DB) *PurserServer {
	logger, rpc := logging.NewLogger(), handlers.NewRPCClient()
	return &PurserServer{
		db: db, logger: logger, rpcClient: rpc, priceFeed: handlers.NewPriceFeed(rpc, logger),
		x402handler: handlers.NewX402Handler(db, logger, handlers.NewHDWallet(db, logger), rpc, nil, nil),
	}
}

// configureReadinessNetworks configures every production network with its own
// fake chain and everything else crypto payments need.
func configureReadinessNetworks(t *testing.T, networks map[string]readinessNetwork) {
	t.Helper()
	settings := map[string]string{
		"BUILD_ENV": "production", "X402_INCLUDE_TESTNETS": "false", "GATEWAY_PUBLIC_URL": "https://gateway.example",
		"SUPPLIER_NAME": "Supplier", "SUPPLIER_ADDRESS": "Street 1", "SUPPLIER_VAT_NUMBER": "NL123456789B01",
		"SUPPLIER_REGISTRATION_NUMBER": "12345678", "SUPPLIER_COUNTRY": "NL",
		"X402_GAS_WALLET_PRIVKEY": readinessTestKey, "STRIPE_SECRET_KEY": "", "MOLLIE_API_KEY": "",
	}
	for name, env := range map[string]string{"ethereum": "ETH_RPC_ENDPOINT", "base": "BASE_RPC_ENDPOINT", "arbitrum": "ARBITRUM_RPC_ENDPOINT"} {
		network := networks[name]
		gas := "0xde0b6b3a7640000"
		if network.noGas {
			gas = "0x0"
		}
		settings[env] = serveReadinessChain(t, handlers.Networks[name].ChainID, gas, network.down)
		settings["CRYPTO_TREASURY_"+strings.ToUpper(name)] = "0x1111111111111111111111111111111111111111"
		settings["CRYPTO_SWEEP_RELAYER_PRIVATE_KEY_"+strings.ToUpper(name)] = readinessTestKey
	}
	for key, value := range settings {
		appconfigtest.Set(t, key, value)
	}
}

// A network whose scan is stuck, or whose endpoint is down, stops deposits on
// that network only.
func TestCryptoDepositsDependOnTheirOwnNetwork(t *testing.T) {
	const tenant = "11111111-1111-1111-1111-111111111111"
	for name, tc := range map[string]struct {
		networks map[string]readinessNetwork
		ready    bool
	}{
		"every network healthy":        {ready: true},
		"another network's scan stuck": {networks: map[string]readinessNetwork{"base": {scanError: "block_batch: refused"}}, ready: true},
		"another network down":         {networks: map[string]readinessNetwork{"ethereum": {down: true}}, ready: true},
		"the deposit network's scan stuck": {
			networks: map[string]readinessNetwork{"arbitrum": {scanError: "block_batch: refused"}},
		},
		"the deposit network down": {networks: map[string]readinessNetwork{"arbitrum": {down: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			server, mock := readinessServer(t, tc.networks)
			methods := server.getAvailablePaymentMethods(t.Context())
			for _, method := range []string{"crypto_eth", "crypto_usdc"} {
				if slices.Contains(methods, method) != tc.ready {
					t.Errorf("methods = %q, want %s offered: %t", methods, method, tc.ready)
				}
			}
			mock.ExpectQuery("GetTenantCollectionProfile").WillReturnRows(sqlmock.NewRows([]string{
				"presentment_currency", "status", "billing_model", "payment_method", "stripe_customer_id",
				"stripe_subscription_id", "mollie_subscription_id", "billing_period_start", "billing_period_end", "tier_id",
			}).AddRow("EUR", "active", "prepaid", nil, nil, nil, nil, nil, nil, tenant))
			_, err := server.CreateCryptoTopup(t.Context(), &purserpb.CreateCryptoTopupRequest{
				TenantId: tenant, ExpectedAmountCents: 1000, Asset: purserpb.CryptoAsset_CRYPTO_ASSET_USDC,
			})
			// Past the readiness check the top-up needs a rate this test does not store.
			if refused := strings.Contains(status.Convert(err).Message(), "not ready"); refused == tc.ready {
				t.Errorf("top-up: %v, want accepted for its network: %t", err, tc.ready)
			}
		})
	}
}

// x402 payments are offered and settled on every network that can settle them,
// whatever the state of the others.
func TestX402DependsOnThePaymentsNetwork(t *testing.T) {
	const tenant = "11111111-1111-1111-1111-111111111111"
	payment := func(network string) *x402pb.X402PaymentPayload {
		return &x402pb.X402PaymentPayload{
			X402Version: 2, Scheme: "exact", Network: network, QuoteId: "22222222-2222-2222-2222-222222222222",
			Accepted: &x402pb.X402AcceptedRequirements{Scheme: "exact", Network: network},
		}
	}
	for name, base := range map[string]readinessNetwork{"no gas": {noGas: true}, "endpoint down": {down: true}} {
		t.Run(name, func(t *testing.T) {
			server, _ := readinessServer(t, map[string]readinessNetwork{"base": base})
			requirements, err := server.GetPaymentRequirements(t.Context(), &purserpb.GetPaymentRequirementsRequest{TenantId: tenant})
			if err != nil || strings.Contains(requirements.GetError(), "not ready") {
				t.Errorf("requirements withheld although one network can settle: %q, %v", requirements.GetError(), err)
			}
			for network, wantRefused := range map[string]bool{"eip155:8453": true, "eip155:42161": false} {
				_, err := server.VerifyX402Payment(t.Context(), &purserpb.VerifyX402PaymentRequest{TenantId: tenant, Payment: payment(network)})
				if (status.Code(err) == codes.Unavailable && strings.Contains(err.Error(), "x402 not ready")) != wantRefused {
					t.Errorf("verify on %s: %v, want refused: %t", network, err, wantRefused)
				}
				_, err = server.SettleX402Payment(t.Context(), &purserpb.SettleX402PaymentRequest{TenantId: tenant, Payment: payment(network)})
				if (status.Code(err) == codes.Unavailable && strings.Contains(err.Error(), "x402 not ready")) != wantRefused {
					t.Errorf("settle on %s: %v, want refused: %t", network, err, wantRefused)
				}
			}
		})
	}
	t.Run("no network can settle", func(t *testing.T) {
		server, _ := readinessServer(t, map[string]readinessNetwork{"base": {noGas: true}, "arbitrum": {down: true}})
		requirements, err := server.GetPaymentRequirements(t.Context(), &purserpb.GetPaymentRequirementsRequest{TenantId: tenant})
		if err != nil || !strings.Contains(requirements.GetError(), "not ready") {
			t.Errorf("requirements = %q, %v, want them withheld", requirements.GetError(), err)
		}
	})
}

// The network a payment settles on is the one of its accepted requirements,
// which the quote is bound to. The top-level network does not choose the gate,
// and a network that is not on offer never passes it.
func TestX402GateFollowsTheAcceptedNetwork(t *testing.T) {
	const (
		tenant   = "11111111-1111-1111-1111-111111111111"
		base     = "eip155:8453"
		arbitrum = "eip155:42161"
	)
	for name, tc := range map[string]struct {
		network  string
		accepted string
		refused  bool
	}{
		"ready top-level, unready accepted":      {network: arbitrum, accepted: base, refused: true},
		"no top-level, unready accepted":         {accepted: base, refused: true},
		"unready top-level, ready accepted":      {network: base, accepted: arbitrum},
		"unknown network":                        {network: "eip155:999", accepted: "eip155:999", refused: true},
		"network without x402":                   {network: arbitrum, accepted: "eip155:1", refused: true},
		"accepted requirement without a network": {network: arbitrum, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := readinessServer(t, map[string]readinessNetwork{"base": {noGas: true}})
			payment := &x402pb.X402PaymentPayload{
				X402Version: 2, Scheme: "exact", Network: tc.network, QuoteId: "22222222-2222-2222-2222-222222222222",
				Accepted: &x402pb.X402AcceptedRequirements{Scheme: "exact", Network: tc.accepted},
			}
			_, verifyErr := server.VerifyX402Payment(t.Context(), &purserpb.VerifyX402PaymentRequest{TenantId: tenant, Payment: payment})
			_, settleErr := server.SettleX402Payment(t.Context(), &purserpb.SettleX402PaymentRequest{TenantId: tenant, Payment: payment})
			for call, err := range map[string]error{"verify": verifyErr, "settle": settleErr} {
				if refused := status.Code(err) == codes.Unavailable && strings.Contains(err.Error(), "x402 not ready"); refused != tc.refused {
					t.Errorf("%s: %v, want refused: %t", call, err, tc.refused)
				}
			}
		})
	}
}

// A payment without accepted requirements has no network to judge; it gets the
// answer about its own shape.
func TestX402PaymentWithoutAcceptedRequirements(t *testing.T) {
	const tenant = "11111111-1111-1111-1111-111111111111"
	server, _ := readinessServer(t, nil)
	verified, err := server.VerifyX402Payment(t.Context(), &purserpb.VerifyX402PaymentRequest{TenantId: tenant, Payment: &x402pb.X402PaymentPayload{
		X402Version: 2, Scheme: "exact", Network: "eip155:8453", QuoteId: "22222222-2222-2222-2222-222222222222",
		Payload: &x402pb.X402ExactPayload{Signature: "0x", Authorization: &x402pb.X402Authorization{}},
	}})
	if err != nil || verified.GetValid() || verified.GetError() != "accepted requirements are required" {
		t.Errorf("payment without accepted requirements: %+v, %v", verified, err)
	}
	if _, err := server.VerifyX402Payment(t.Context(), &purserpb.VerifyX402PaymentRequest{TenantId: tenant}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("verify without a payment: %v, want InvalidArgument", err)
	}
	if _, err := server.SettleX402Payment(t.Context(), &purserpb.SettleX402PaymentRequest{TenantId: tenant}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("settle without a payment: %v, want InvalidArgument", err)
	}
}
