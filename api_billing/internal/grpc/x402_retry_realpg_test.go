//go:build schema_verify

package grpc

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/handlers"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/x402"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
)

const x402OtherTenant = "33333333-3333-3333-3333-333333333333"

// settlementChain is a network that carries out the one USDC transfer sent to it.
type settlementChain struct {
	mu        sync.Mutex
	auth      *x402pb.X402Authorization
	head      int64
	gas       string
	used      bool
	reverted  bool
	hash      string
	broadcast int
}

const settlementBlock = int64(100)

func (c *settlementChain) set(change func(*settlementChain)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c)
}

func (c *settlementChain) sent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.broadcast
}

func (c *settlementChain) answer(method string, params []json.RawMessage) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	hash := func(number int64) string { return fmt.Sprintf("0x%064x", number+0xab00) }
	word := func(value int64) string { return fmt.Sprintf("0x%064x", value) }
	param := func(index int) string {
		if index >= len(params) {
			return ""
		}
		return strings.Trim(string(params[index]), `"`)
	}
	switch method {
	case "eth_chainId":
		return fmt.Sprintf("0x%x", handlers.Networks["arbitrum"].ChainID)
	case "eth_getBlockByNumber":
		number := c.head
		if tag := param(0); strings.HasPrefix(tag, "0x") {
			_, _ = fmt.Sscanf(tag, "0x%x", &number)
		}
		return map[string]string{"number": fmt.Sprintf("0x%x", number), "hash": hash(number)}
	case "eth_getBalance":
		return c.gas
	case "eth_call":
		call := param(0)
		switch {
		case strings.Contains(call, "0x70a08231"): // balanceOf
			if c.used {
				return word(0)
			}
			return word(1 << 32)
		case strings.Contains(call, "0xe94a0102") && c.used: // authorizationState
			return word(1)
		}
		return word(0)
	case "eth_sendRawTransaction":
		raw, err := hex.DecodeString(strings.TrimPrefix(param(0), "0x"))
		if err != nil {
			return nil
		}
		c.broadcast++
		c.hash = crypto.Keccak256Hash(raw).Hex()
		return c.hash
	case "eth_getTransactionReceipt":
		if (!c.used && !c.reverted) || param(0) != c.hash {
			return nil
		}
		receipt := map[string]any{
			"status": "0x1", "blockNumber": fmt.Sprintf("0x%x", settlementBlock), "blockHash": hash(settlementBlock),
			"gasUsed": "0x1", "logs": []any{},
		}
		if c.reverted {
			receipt["status"] = "0x0"
			return receipt
		}
		topic := func(address string) string {
			return "0x" + strings.Repeat("0", 24) + strings.ToLower(strings.TrimPrefix(address, "0x"))
		}
		amount, _ := new(big.Int).SetString(c.auth.GetValue(), 10)
		usdc := handlers.Networks["arbitrum"].USDCContract
		receipt["logs"] = []any{
			map[string]any{"address": usdc, "data": "0x", "topics": []string{
				crypto.Keccak256Hash([]byte("AuthorizationUsed(address,bytes32)")).Hex(), topic(c.auth.GetFrom()), c.auth.GetNonce(),
			}},
			map[string]any{"address": usdc, "data": fmt.Sprintf("0x%064x", amount), "topics": []string{
				crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")).Hex(), topic(c.auth.GetFrom()), topic(c.auth.GetTo()),
			}},
		}
		return receipt
	}
	return "0x1"
}

func (c *settlementChain) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var call struct {
			ID     int               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &call)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": c.answer(call.Method, call.Params)})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// purserConnection is the gateway's client. A settlement that is not final
// within its patience is answered as pending.
type purserConnection struct{ server *PurserServer }

func (p purserConnection) VerifyX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.VerifyX402PaymentResponse, error) {
	return p.server.VerifyX402Payment(ctx, &purserpb.VerifyX402PaymentRequest{TenantId: tenantID, Payment: payment, ClientIp: clientIP})
}

func (p purserConnection) SettleX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.SettleX402PaymentResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	return p.server.SettleX402Payment(ctx, &purserpb.SettleX402PaymentRequest{TenantId: tenantID, Payment: payment, ClientIp: clientIP})
}

type x402RetryFixture struct {
	server  *PurserServer
	db      *sql.DB
	key     *ecdsa.PrivateKey
	chain   *settlementChain
	payment *x402pb.X402PaymentPayload
}

func newX402RetryFixture(t *testing.T) *x402RetryFixture {
	t.Helper()
	server, db, key := x402SettleServer(t)
	f := &x402RetryFixture{server: server, db: db, key: key}
	f.payment = signedX402PaymentForQuote(t, db, key, "offered")
	f.chain = &settlementChain{auth: f.payment.GetPayload().GetAuthorization(), head: settlementBlock - 1, gas: "0xde0b6b3a7640000"}
	appconfigtest.Set(t, "ARBITRUM_RPC_ENDPOINT", f.chain.serve(t))
	tier := uuid.NewString()
	f.exec(t, `INSERT INTO purser.billing_tiers (id, tier_name, display_name, tier_level, currency) VALUES ($1, 'x402-retry', 'x402 retry', 0, 'EUR')`, tier)
	f.exec(t, `INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, billing_model, status) VALUES ($1, $2, 'prepaid', 'active')`, x402TestTenant, tier)
	return f
}

func (f *x402RetryFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *x402RetryFixture) count(t *testing.T, query string) (count int) {
	t.Helper()
	if err := f.db.QueryRowContext(t.Context(), query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// x402Header is the PAYMENT-SIGNATURE header a client sends for the payment.
func x402Header(t *testing.T, payment *x402pb.X402PaymentPayload) string {
	t.Helper()
	accepted, auth := payment.GetAccepted(), payment.GetPayload().GetAuthorization()
	body, err := json.Marshal(map[string]any{
		"x402Version": 2,
		"accepted": map[string]any{
			"scheme": accepted.GetScheme(), "network": accepted.GetNetwork(), "asset": accepted.GetAsset(), "amount": accepted.GetAmount(),
			"payTo": accepted.GetPayTo(), "maxTimeoutSeconds": accepted.GetMaxTimeoutSeconds(), "extra": json.RawMessage(accepted.GetExtraJson()),
		},
		"payload": map[string]any{"signature": payment.GetPayload().GetSignature(), "authorization": map[string]any{
			"from": auth.GetFrom(), "to": auth.GetTo(), "value": auth.GetValue(),
			"validAfter": auth.GetValidAfter(), "validBefore": auth.GetValidBefore(), "nonce": auth.GetNonce(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(body)
}

// x402Surfaces are the ways a payment reaches Purser through the gateway and Foghorn.
var x402Surfaces = map[string]func(*x402.SettlementOptions){
	"GraphQL request": func(o *x402.SettlementOptions) { o.Resource, o.AllowUnresolvedCreator = "graphql://streams", true },
	"MCP request":     func(o *x402.SettlementOptions) { o.Resource, o.AllowUnresolvedCreator = "mcp://list_streams", true },
	"top-up":          func(*x402.SettlementOptions) {},
	"viewer": func(o *x402.SettlementOptions) {
		o.Resolution = &x402.ResourceResolution{Resource: "viewer://playback", Kind: x402.ResourceKindViewer, TenantID: o.AuthTenantID, Resolved: true}
		o.Resource, o.AuthTenantID = "viewer://playback", ""
	},
}

func (f *x402RetryFixture) pay(t *testing.T, tenantID string, payment *x402pb.X402PaymentPayload, surface string) (*x402.SettlementResult, *x402.SettlementError) {
	t.Helper()
	options := x402.SettlementOptions{
		PaymentHeader: x402Header(t, payment), AuthTenantID: tenantID, ClientIP: "203.0.113.1", Purser: purserConnection{f.server},
	}
	x402Surfaces[surface](&options)
	return x402.SettleX402Payment(t.Context(), options)
}

// A customer who paid and lost the answer sends the same payment again, and
// gets the result of the first attempt whatever has happened since.
func TestX402RetryReturnsTheFirstResult_RealPG(t *testing.T) {
	const pending, confirmed, failed = "pending", "confirmed", "failed"
	for name, tc := range map[string]struct {
		since func(*testing.T, *x402RetryFixture)
		want  string
	}{
		"not mined": {since: func(*testing.T, *x402RetryFixture) {}, want: pending},
		"mined, not final": {since: func(_ *testing.T, f *x402RetryFixture) {
			f.chain.set(func(c *settlementChain) { c.used = true })
		}, want: pending},
		"quote expired": {since: func(t *testing.T, f *x402RetryFixture) {
			f.exec(t, `UPDATE purser.x402_payment_quotes SET expires_at = NOW() - INTERVAL '1 second'`)
		}, want: pending},
		"network takes no new payments": {since: func(_ *testing.T, f *x402RetryFixture) {
			f.chain.set(func(c *settlementChain) { c.gas = "0x0" })
		}, want: pending},
		"new payments switched off": {since: func(t *testing.T, _ *x402RetryFixture) {
			appconfigtest.Set(t, "X402_PAYMENTS_ENABLED", "false")
		}, want: pending},
		"final": {since: func(_ *testing.T, f *x402RetryFixture) {
			f.chain.set(func(c *settlementChain) { c.used, c.head = true, settlementBlock })
		}, want: confirmed},
		"reverted": {since: func(_ *testing.T, f *x402RetryFixture) {
			f.chain.set(func(c *settlementChain) { c.reverted, c.head = true, settlementBlock })
		}, want: failed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newX402RetryFixture(t)
			if _, err := f.pay(t, x402TestTenant, f.payment, "top-up"); err == nil || err.Code != x402.ErrSettlementPending || err.TxHash == "" {
				t.Fatalf("first attempt: %+v, want a pending settlement", err)
			}
			hash := f.chain.hash
			tc.since(t, f)
			for surface := range x402Surfaces {
				result, err := f.pay(t, x402TestTenant, f.payment, surface)
				switch tc.want {
				case pending:
					if err == nil || err.Code != x402.ErrSettlementPending || err.TxHash != hash {
						t.Errorf("%s: %+v, want the pending settlement %s", surface, err, hash)
					}
				case confirmed:
					if err != nil || result.Settle.GetTxHash() != hash || result.Settle.GetCreditedCents() != 500 || result.Settle.GetNewBalanceCents() != 500 {
						t.Errorf("%s: %+v, %+v, want the confirmed settlement %s", surface, result, err, hash)
					}
				case failed:
					if err == nil || err.Code != x402.ErrSettlementFailed || err.MachineCode() != "SETTLEMENT_FAILED" || err.TxHash != hash {
						t.Errorf("%s: %+v, want the failed settlement %s", surface, err, hash)
					}
				}
			}
			credits := 0
			if tc.want == confirmed {
				credits = 1
			}
			if got := f.count(t, `SELECT COUNT(*) FROM purser.balance_transactions`); got != credits {
				t.Errorf("%d credits, want %d", got, credits)
			}
			if got := f.count(t, `SELECT COUNT(*) FROM purser.x402_nonces`); got != 1 || f.chain.sent() != 1 {
				t.Errorf("%d settlements and %d submissions, want one of each", got, f.chain.sent())
			}
		})
	}
}

// otherSignature is a second valid signature of the same signer on the same
// authorization.
func otherSignature(t *testing.T, signature string) string {
	t.Helper()
	raw, err := hex.DecodeString(strings.TrimPrefix(signature, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	s := new(big.Int).Sub(crypto.S256().Params().N, new(big.Int).SetBytes(raw[32:64]))
	s.FillBytes(raw[32:64])
	raw[64] ^= 1
	return "0x" + hex.EncodeToString(raw)
}

// authorizationConflicts reads the counter the operators are alerted on.
func authorizationConflicts(t *testing.T) (count float64) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "purser_x402_authorization_conflicts_total" {
			count = family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return count
}

// Only the same signed payment of the same tenant is a retry. Everything else on
// its nonce is refused, and another tenant is told what it is told about a
// payment nobody has made.
func TestX402NonceIsRefusedToAnythingButARetry_RealPG(t *testing.T) {
	for name, final := range map[string]bool{"pending": false, "confirmed": true} {
		t.Run(name, func(t *testing.T) {
			f := newX402RetryFixture(t)
			if final {
				f.chain.set(func(c *settlementChain) { c.used = false; c.head = settlementBlock })
			}
			f.pay(t, x402TestTenant, f.payment, "top-up")
			if final {
				f.chain.set(func(c *settlementChain) { c.used = true })
				if _, err := f.pay(t, x402TestTenant, f.payment, "top-up"); err != nil {
					t.Fatalf("settlement not confirmed: %+v", err)
				}
			}
			second := signedX402PaymentForQuote(t, f.db, f.key, "offered")
			changed := func(change func(*x402pb.X402PaymentPayload)) *x402pb.X402PaymentPayload {
				payment := proto.CloneOf(f.payment)
				change(payment)
				return payment
			}
			for change, payment := range map[string]*x402pb.X402PaymentPayload{
				"another signature": changed(func(p *x402pb.X402PaymentPayload) {
					p.Payload.Signature = otherSignature(t, p.GetPayload().GetSignature())
				}),
				"another quote":   changed(func(p *x402pb.X402PaymentPayload) { p.Accepted, p.QuoteId = second.GetAccepted(), second.GetQuoteId() }),
				"another timeout": changed(func(p *x402pb.X402PaymentPayload) { p.Accepted.MaxTimeoutSeconds++ }),
				"nonce in capitals": changed(func(p *x402pb.X402PaymentPayload) {
					auth := p.GetPayload().GetAuthorization()
					auth.Nonce = "0x" + strings.ToUpper(strings.TrimPrefix(auth.GetNonce(), "0x"))
					p.Accepted, p.QuoteId = second.GetAccepted(), second.GetQuoteId()
				}),
			} {
				before := authorizationConflicts(t)
				result, err := f.pay(t, x402TestTenant, payment, "top-up")
				if err == nil || err.Code == x402.ErrSettlementPending {
					t.Errorf("%s: %+v, %+v, want a refusal", change, result, err)
				}
				// The changed signature and timeout are refused for their settled quote,
				// before the nonce is looked at.
				want := 0.0
				if change == "another quote" {
					want = 1
				}
				if counted := authorizationConflicts(t) - before; counted != want {
					t.Errorf("%s: counted as %v conflicts, want %v", change, counted, want)
				}
			}
			_, unknown := f.pay(t, x402OtherTenant, second, "top-up")
			_, taken := f.pay(t, x402OtherTenant, f.payment, "top-up")
			if unknown == nil || taken == nil || *unknown != *taken {
				t.Errorf("another tenant is told %+v about the settled payment and %+v about an unused one", taken, unknown)
			}
			if got := f.count(t, `SELECT COUNT(*) FROM purser.x402_nonces`); got != 1 || f.chain.sent() != 1 {
				t.Errorf("%d settlements and %d submissions, want one of each", got, f.chain.sent())
			}
			if got := f.count(t, `SELECT COUNT(*) FROM purser.x402_payment_quotes WHERE status = 'offered'`); got != 1 {
				t.Errorf("%d quotes still on offer, want the second one", got)
			}
		})
	}
}

// Of the same payment sent twice at once, one is settled and both get its result.
func TestX402PaymentSentTwiceAtOnce_RealPG(t *testing.T) {
	f := newX402RetryFixture(t)
	var wait sync.WaitGroup
	errs := make([]*x402.SettlementError, 4)
	for index := range errs {
		wait.Go(func() { _, errs[index] = f.pay(t, x402TestTenant, f.payment, "top-up") })
	}
	wait.Wait()
	for _, err := range errs {
		if err == nil || err.Code != x402.ErrSettlementPending {
			t.Errorf("answer %+v, want the pending settlement", err)
		}
	}
	if f.chain.sent() != 1 {
		t.Errorf("%d submissions, want one", f.chain.sent())
	}
}

// One payment pays for one change: a retry gets the stored answer, and the
// payment is no use for another request.
func TestX402RetryRunsAPaidMutationOnce_RealPG(t *testing.T) {
	f := newX402RetryFixture(t)
	f.chain.set(func(c *settlementChain) { c.head = settlementBlock })
	f.pay(t, x402TestTenant, f.payment, "GraphQL request")
	f.chain.set(func(c *settlementChain) { c.used = true })
	claim := func(key, fingerprint string) (*purserpb.ClaimX402MutationResultResponse, error) {
		settled, err := f.pay(t, x402TestTenant, f.payment, "GraphQL request")
		if err != nil {
			t.Fatalf("retry of the payment: %+v", err)
		}
		return f.server.ClaimX402MutationResult(t.Context(), &purserpb.ClaimX402MutationResultRequest{
			TenantId: x402TestTenant, QuoteId: settled.QuoteID, IdempotencyKey: key,
			RequestFingerprint: strings.Repeat(fingerprint, 64), Protocol: "http", Operation: "createStream",
		})
	}
	if first, err := claim("request-1", "a"); err != nil || first.GetState() != "claimed" {
		t.Fatalf("first run: %+v, %v", first, err)
	}
	if again, err := claim("request-1", "a"); err != nil || again.GetState() != "in_progress" {
		t.Errorf("retry while it runs: %+v, %v", again, err)
	}
	if _, err := f.server.CompleteX402MutationResult(t.Context(), &purserpb.CompleteX402MutationResultRequest{
		TenantId: x402TestTenant, QuoteId: f.payment.GetQuoteId(), IdempotencyKey: "request-1",
		RequestFingerprint: strings.Repeat("a", 64), Result: []byte(`{"id":"1"}`), ContentType: "application/json", StatusCode: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if done, err := claim("request-1", "a"); err != nil || done.GetState() != "completed" || string(done.GetResult()) != `{"id":"1"}` {
		t.Errorf("retry after it ran: %+v, %v", done, err)
	}
	for name, other := range map[string][2]string{"new key": {"request-2", "a"}, "another request": {"request-1", "b"}} {
		if response, err := claim(other[0], other[1]); err == nil {
			t.Errorf("%s with the same payment: %+v, want a refusal", name, response)
		}
	}
}
