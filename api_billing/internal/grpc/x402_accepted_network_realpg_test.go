//go:build schema_verify

package grpc

import (
	"crypto/ecdsa"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/handlers"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	x402TestTenant = "11111111-1111-1111-1111-111111111111"
	x402TestPayTo  = "0x2222222222222222222222222222222222222222"
	x402TestAmount = "5000000"
	x402Arbitrum   = "eip155:42161"
	x402Base       = "eip155:8453"
)

// signedX402Payment stores a quote on Arbitrum that another attempt is already
// settling, and returns a valid payment for it.
func signedX402Payment(t *testing.T, db *sql.DB, key *ecdsa.PrivateKey) *x402pb.X402PaymentPayload {
	t.Helper()
	return signedX402PaymentForQuote(t, db, key, "settling")
}

func signedX402PaymentForQuote(t *testing.T, db *sql.DB, key *ecdsa.PrivateKey, quoteStatus string) *x402pb.X402PaymentPayload {
	t.Helper()
	network := handlers.Networks["arbitrum"]
	quoteID := uuid.NewString()
	extra := map[string]any{"name": "USD Coin", "version": "2", "quoteId": quoteID}
	extraJSON, err := json.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}
	requirements, err := json.Marshal(map[string]any{
		"scheme": "exact", "network": x402Arbitrum, "asset": network.USDCContract, "amount": x402TestAmount,
		"payTo": x402TestPayTo, "maxTimeoutSeconds": 60, "extra": extra,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.x402_payment_quotes (
			id, tenant_id, resource, resource_class, network, asset, pay_to, amount_atomic, credit_amount_cents,
			requirements_json, status, expires_at, original_amount_cents, original_currency, eur_amount_cents,
			fx_units_per_eur, fx_source, fx_reference_date
		) VALUES ($1, $2, 'graphql', 'graphql', $3, $4, $5, $6, 500, $7, $8, NOW() + INTERVAL '10 minutes',
			500, 'EUR', 500, 1, 'identity', CURRENT_DATE)`,
		quoteID, x402TestTenant, x402Arbitrum, network.USDCContract, x402TestPayTo, x402TestAmount, requirements, quoteStatus); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	auth := &x402pb.X402Authorization{
		From: strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()), To: x402TestPayTo, Value: x402TestAmount,
		ValidAfter: strconv.FormatInt(now-60, 10), ValidBefore: strconv.FormatInt(now+600, 10),
		Nonce: "0x" + strings.Repeat(strings.ReplaceAll(uuid.NewString(), "-", ""), 2),
	}
	digest, _, err := apitypes.TypedDataAndHash(apitypes.TypedData{
		Types: apitypes.Types{
			"EIP712Domain": {{Name: "name", Type: "string"}, {Name: "version", Type: "string"}, {Name: "chainId", Type: "uint256"}, {Name: "verifyingContract", Type: "address"}},
			"TransferWithAuthorization": {
				{Name: "from", Type: "address"}, {Name: "to", Type: "address"}, {Name: "value", Type: "uint256"},
				{Name: "validAfter", Type: "uint256"}, {Name: "validBefore", Type: "uint256"}, {Name: "nonce", Type: "bytes32"},
			},
		},
		PrimaryType: "TransferWithAuthorization",
		Domain:      apitypes.TypedDataDomain{Name: "USD Coin", Version: "2", ChainId: math.NewHexOrDecimal256(network.ChainID), VerifyingContract: network.USDCContract},
		Message: apitypes.TypedDataMessage{
			"from": auth.From, "to": auth.To, "value": auth.Value,
			"validAfter": auth.ValidAfter, "validBefore": auth.ValidBefore, "nonce": auth.Nonce,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	signature, err := crypto.Sign(digest, key)
	if err != nil {
		t.Fatal(err)
	}
	return &x402pb.X402PaymentPayload{
		X402Version: 2, Scheme: "exact", Network: x402Arbitrum, QuoteId: quoteID,
		Accepted: &x402pb.X402AcceptedRequirements{
			Scheme: "exact", Network: x402Arbitrum, Asset: network.USDCContract, Amount: x402TestAmount,
			PayTo: x402TestPayTo, MaxTimeoutSeconds: 60, ExtraJson: extraJSON,
		},
		Payload: &x402pb.X402ExactPayload{Signature: "0x" + hex.EncodeToString(signature), Authorization: auth},
	}
}

func x402SettleServer(t *testing.T) (*PurserServer, *sql.DB, *ecdsa.PrivateKey) {
	t.Helper()
	db := startPurserTransitionRealPG(t)
	configureReadinessNetworks(t, nil)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.hd_wallet_state (id, xpub, next_index) VALUES (1, 'xpub-x402', 1) ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	server := newReadinessServer(db)
	server.x402handler.SetTenantStates(new(tenantstatetest.Reader).Guard())
	return server, db, key
}

func settleX402(t *testing.T, server *PurserServer, payment *x402pb.X402PaymentPayload) *purserpb.SettleX402PaymentResponse {
	t.Helper()
	settled, err := server.SettleX402Payment(t.Context(), &purserpb.SettleX402PaymentRequest{
		TenantId: x402TestTenant, Payment: payment, ClientIp: "203.0.113.1",
	})
	if err != nil {
		t.Fatalf("settle with top-level network %q: %v", payment.GetNetwork(), err)
	}
	return settled
}

// What a sender writes into the top-level network and scheme, which are no
// fields of an x402 v2 payment, changes neither the limit an attempt counts
// against nor the network in the answer.
func TestX402SettleLimitFollowsTheAcceptedNetwork_RealPG(t *testing.T) {
	server, db, key := x402SettleServer(t)
	topLevel := []string{x402Arbitrum, x402Base, "", "eip155:1 "}
	for _, network := range topLevel {
		payment := signedX402Payment(t, db, key)
		payment.Network = network
		if network == "" {
			payment.Scheme = ""
		}
		settled := settleX402(t, server, payment)
		if settled.GetErrorCode() != "SETTLEMENT_PENDING" || settled.GetNetwork() != x402Arbitrum {
			t.Errorf("top-level network %q: answer %+v, want a pending settlement on %s", network, settled, x402Arbitrum)
		}
	}
	var payers, attempts int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT identity_hash), COALESCE(SUM(request_count), 0)
		FROM purser.x402_rate_limit_windows WHERE scope = 'settle_payer'`).Scan(&payers, &attempts); err != nil {
		t.Fatal(err)
	}
	if payers != 1 || attempts != len(topLevel) {
		t.Errorf("%d attempts of one payer count against %d limits, want %d against one", attempts, payers, len(topLevel))
	}
}

// A retry finds the settlement of its authorization whatever the top-level
// network of either attempt was; stored payloads can carry any value there.
func TestX402RetryFindsTheEarlierSettlement_RealPG(t *testing.T) {
	server, db, key := x402SettleServer(t)
	for _, stored := range []string{x402Arbitrum, x402Base, ""} {
		for _, retried := range []string{x402Arbitrum, x402Base, ""} {
			t.Run("stored "+stored+" retried "+retried, func(t *testing.T) {
				payment := signedX402Payment(t, db, key)
				accepted, auth := payment.GetAccepted(), payment.GetPayload().GetAuthorization()
				payload, err := json.Marshal(handlers.X402PaymentPayload{
					X402Version: 2, Scheme: "exact", Network: stored,
					Accepted: &handlers.X402AcceptedRequirements{
						Scheme: "exact", Network: accepted.GetNetwork(), Asset: accepted.GetAsset(), Amount: accepted.GetAmount(),
						PayTo: accepted.GetPayTo(), MaxTimeoutSeconds: int(accepted.GetMaxTimeoutSeconds()),
					},
					Payload: &handlers.X402ExactPayload{Signature: payment.GetPayload().GetSignature(), Authorization: &handlers.X402Authorization{
						From: auth.GetFrom(), To: auth.GetTo(), Value: auth.GetValue(),
						ValidAfter: auth.GetValidAfter(), ValidBefore: auth.GetValidBefore(), Nonce: auth.GetNonce(),
					}},
				})
				if err != nil {
					t.Fatal(err)
				}
				txHash := "0x" + strings.Repeat(strings.ReplaceAll(uuid.NewString(), "-", ""), 2)
				if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.x402_nonces (
						network, payer_address, nonce, tenant_id, amount_cents, tx_hash, auth_payload, status, quote_id
					) VALUES ('arbitrum', $1, $2, $3, 500, $4, $5, 'submitting', $6)`,
					auth.GetFrom(), auth.GetNonce(), x402TestTenant, txHash, payload, payment.GetQuoteId()); err != nil {
					t.Fatal(err)
				}
				payment.Network = retried
				settled := settleX402(t, server, payment)
				if settled.GetErrorCode() != "SETTLEMENT_PENDING" || settled.GetTxHash() != txHash || settled.GetNetwork() != x402Arbitrum {
					t.Errorf("answer %+v, want the pending settlement %s", settled, txHash)
				}

				// Another signature on the same nonce is another payment.
				payment.Payload.Signature = "0x" + strings.Repeat("ab", 65)
				if settled := settleX402(t, server, payment); settled.GetSuccess() || !strings.Contains(settled.GetError(), "different authorization") {
					t.Errorf("another signature on the nonce: %+v, want a conflict", settled)
				}
			})
		}
	}
}

// A settled v1 payment names its network at the top level, by its short name.
func TestX402RetryFindsASettledV1Payment_RealPG(t *testing.T) {
	server, db, key := x402SettleServer(t)
	payment := signedX402Payment(t, db, key)
	payment.X402Version, payment.Network, payment.Accepted, payment.QuoteId = 1, "arbitrum", nil, ""
	payload, err := protojson.Marshal(payment)
	if err != nil {
		t.Fatal(err)
	}
	auth := payment.GetPayload().GetAuthorization()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.x402_nonces (
			network, payer_address, nonce, tenant_id, amount_cents, tx_hash, auth_payload, status
		) VALUES ('arbitrum', $1, $2, $3, 500, '0xv1', $4, 'submitting')`,
		auth.GetFrom(), auth.GetNonce(), x402TestTenant, payload); err != nil {
		t.Fatal(err)
	}
	if settled := settleX402(t, server, payment); settled.GetErrorCode() != "SETTLEMENT_PENDING" || settled.GetTxHash() != "0xv1" {
		t.Errorf("retry of a v1 payment: %+v, want its pending settlement", settled)
	}
}
