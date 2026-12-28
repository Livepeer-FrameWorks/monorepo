//go:build schema_verify

package handlers_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/database/purserdb"
	pursergrpc "frameworks/api_billing/internal/grpc"
	"frameworks/api_billing/internal/handlers"
	billingmollie "frameworks/api_billing/internal/mollie"
	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// providerAnswer is what a fake provider does with one request.
type providerAnswer int

const (
	answerCreated   providerAnswer = iota
	answerLost                     // the object is created, and the connection drops before the answer
	answerConflict                 // 409: another request with the key is still in progress
	answerKeyReused                // the key was first used with other parameters, such as another return URL
	answerDeclined
)

// checkoutProvider fakes Stripe and Mollie. Like them, it creates one object per idempotency key.
type checkoutProvider struct {
	mu                 sync.Mutex
	charges, checkouts map[string]string // idempotency key to the object created for it
	metadata           map[string]map[string]string
	statuses           map[string]string // the status of each Mollie payment
	succeeded          map[string]bool   // the objects whose payment took the money
	asyncDebit         map[string]bool   // the Stripe checkouts completed with a debit that settles later
	uncancelable       map[string]bool   // the Mollie checkouts Mollie does not let Purser cancel
	chargeStatus       string
	onCharge           func() providerAnswer
	onCheckout         func(request int) providerAnswer
	checkoutRequests   int
	checkoutParams     []string // the key and return address of each checkout request
}

func (p *checkoutProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	respond := func(code int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	isStripe := strings.HasPrefix(r.URL.Path, "/v1/")
	prefix, returnTo := "tr_", ""
	metadata := map[string]string{}
	if body, err := io.ReadAll(r.Body); err == nil && isStripe {
		form, _ := url.ParseQuery(string(body))
		for _, field := range []string{"purpose", "tenant_id", "invoice_id", "reference_id"} {
			metadata[field] = form.Get("metadata[" + field + "]")
		}
		returnTo = form.Get("success_url")
	} else if err == nil {
		var request struct {
			Metadata    map[string]string `json:"metadata"`
			RedirectURL string            `json:"redirectUrl"`
		}
		_ = json.Unmarshal(body, &request)
		metadata, returnTo = request.Metadata, request.RedirectURL
	}
	switch {
	case (r.Method == http.MethodGet || r.Method == http.MethodDelete) && strings.HasPrefix(r.URL.Path, "/v2/payments/"):
		id := strings.TrimPrefix(r.URL.Path, "/v2/payments/")
		p.mu.Lock()
		isCheckout := !slices.Contains(slices.Collect(maps.Values(p.charges)), id)
		cancelable := isCheckout && p.statuses[id] == "open" && !p.uncancelable[id]
		if r.Method == http.MethodDelete {
			if !cancelable {
				p.mu.Unlock()
				respond(http.StatusUnprocessableEntity, map[string]any{"status": 422, "title": "Unprocessable Entity", "detail": "not cancelable"})
				return
			}
			p.statuses[id], cancelable = "canceled", false
		}
		payment := map[string]any{"resource": "payment", "id": id, "status": p.statuses[id], "metadata": p.metadata[id],
			"isCancelable": cancelable, "amount": map[string]string{"currency": "USD", "value": "125.00"}}
		p.mu.Unlock()
		respond(http.StatusOK, payment)
		return
	case strings.HasPrefix(r.URL.Path, "/v1/checkout/sessions/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"), "/expire")
		p.mu.Lock()
		if r.Method == http.MethodPost && p.stripeSessionStatus(id) == "open" {
			p.statuses[id] = "expired"
		}
		session := p.stripeSession(id)
		p.mu.Unlock()
		respond(http.StatusOK, session)
		return
	case strings.HasPrefix(r.URL.Path, "/v1/payment_intents/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/payment_intents/"), "/cancel")
		p.mu.Lock()
		if r.Method == http.MethodPost {
			switch p.stripeIntentStatus(id) {
			case "succeeded", "processing":
				p.mu.Unlock()
				respond(http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "payment_intent_unexpected_state", "message": "cannot cancel"}})
				return
			}
			p.statuses[id] = "canceled"
		}
		intent := map[string]any{"id": id, "object": "payment_intent", "status": p.stripeIntentStatus(id), "currency": "usd", "metadata": p.metadata[id]}
		if intent["status"] == "succeeded" {
			intent["amount_received"] = 12500
		}
		p.mu.Unlock()
		respond(http.StatusOK, intent)
		return
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/customers/"):
		respond(http.StatusOK, map[string]any{"id": strings.TrimPrefix(r.URL.Path, "/v1/customers/"), "object": "customer",
			"invoice_settings": map[string]any{"default_payment_method": map[string]any{"id": "pm_guard", "object": "payment_method"}}})
		return
	case r.Method != http.MethodPost:
		respond(http.StatusNotFound, map[string]any{"error": map[string]any{"message": "unexpected request"}})
		return
	}
	key := r.Header.Get("Idempotency-Key")
	objects, answer := p.checkouts, answerCreated
	isCharge := r.URL.Path == "/v1/payment_intents" || strings.HasPrefix(r.URL.Path, "/v2/customers/")
	switch {
	case isCharge:
		objects = p.charges
		if isStripe {
			prefix = "pi_"
		}
		if p.onCharge != nil {
			answer = p.onCharge()
		}
	case r.URL.Path == "/v1/checkout/sessions" || r.URL.Path == "/v2/payments":
		if isStripe {
			prefix = "cs_"
		}
		p.mu.Lock()
		p.checkoutRequests++
		request := p.checkoutRequests
		p.checkoutParams = append(p.checkoutParams, key+" "+returnTo)
		p.mu.Unlock()
		if p.onCheckout != nil {
			answer = p.onCheckout(request)
		}
	default:
		respond(http.StatusNotFound, map[string]any{"error": map[string]any{"message": "unexpected request"}})
		return
	}
	switch answer {
	case answerConflict:
		respond(http.StatusConflict, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "idempotency_key_in_use", "message": "in progress"}})
		return
	case answerKeyReused:
		respond(http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "idempotency_error", "message": "key used with other parameters"}})
		return
	case answerDeclined:
		respond(http.StatusPaymentRequired, map[string]any{"error": map[string]any{"type": "card_error", "code": "card_declined", "message": "declined"}})
		return
	}
	p.mu.Lock()
	id := objects[key]
	if id == "" {
		id = prefix + uuid.NewString()
		objects[key] = id
		p.metadata[id] = metadata
		p.statuses[id] = "open"
		if isCharge {
			p.statuses[id] = p.chargeStatus
			p.succeeded[id] = p.chargeStatus == "succeeded"
		}
	}
	objectStatus := p.chargeStatus
	p.mu.Unlock()
	if answer == answerLost {
		panic(http.ErrAbortHandler)
	}
	body := map[string]any{"id": id, "url": "https://checkout.example/" + id, "expires_at": time.Now().Add(24 * time.Hour).Unix()}
	if isCharge {
		body = map[string]any{"id": id, "status": objectStatus}
	}
	if !isStripe {
		body["_links"] = map[string]any{"checkout": map[string]any{"href": "https://checkout.example/" + id}}
		delete(body, "expires_at")
		respond(http.StatusCreated, body)
		return
	}
	respond(http.StatusOK, body)
}

// stripeSessionStatus is open until the session is paid, completed with a debit that settles later, or expired.
func (p *checkoutProvider) stripeSessionStatus(id string) string {
	switch {
	case p.succeeded[id] || p.asyncDebit[id]:
		return "complete"
	case p.statuses[id] == "expired":
		return "expired"
	}
	return "open"
}

func (p *checkoutProvider) stripeSession(id string) map[string]any {
	session := map[string]any{"id": id, "object": "checkout.session", "mode": "payment", "status": p.stripeSessionStatus(id),
		"payment_status": "unpaid", "amount_total": 12500, "currency": "usd", "metadata": p.metadata[id]}
	if p.succeeded[id] {
		session["payment_status"] = "paid"
	}
	if session["status"] == "complete" {
		session["payment_intent"] = "pi_of_" + id
	}
	return session
}

// stripeIntentStatus is the status of an automatic charge, or of the PaymentIntent of a completed checkout.
func (p *checkoutProvider) stripeIntentStatus(id string) string {
	if p.statuses[id] == "canceled" {
		return "canceled"
	}
	if checkout, ok := strings.CutPrefix(id, "pi_of_"); ok {
		if p.succeeded[checkout] {
			return "succeeded"
		}
		return "processing"
	}
	if p.succeeded[id] {
		return "succeeded"
	}
	return p.statuses[id]
}

func (p *checkoutProvider) counts() (charges, checkouts, checkoutRequests int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.charges), len(p.checkouts), p.checkoutRequests
}

// succeed makes the payment of an object take the money.
func (p *checkoutProvider) succeed(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.succeeded[id], p.statuses[id] = true, "paid"
}

func (p *checkoutProvider) taken() (ids []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, taken := range p.succeeded {
		if taken {
			ids = append(ids, id)
		}
	}
	return ids
}

// only returns the one object in objects.
func (p *checkoutProvider) only(t *testing.T, objects map[string]string) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(objects) != 1 {
		t.Fatalf("the provider has %v, want one object", objects)
	}
	for _, id := range objects {
		return id
	}
	return ""
}

// redirectMollie sends the requests for Mollie to the fake.
type redirectMollie struct {
	base     http.RoundTripper
	endpoint *url.URL
}

func (tr redirectMollie) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host == "api.mollie.com" {
		request = request.Clone(request.Context())
		request.URL.Scheme, request.URL.Host, request.Host = tr.endpoint.Scheme, tr.endpoint.Host, tr.endpoint.Host
	}
	return tr.base.RoundTrip(request)
}

type checkoutGuard struct {
	db       *sql.DB
	provider *checkoutProvider
	name     string
	server   *pursergrpc.PurserServer
	service  *handlers.Service
	jobs     *handlers.JobManager
	tenant   string
	invoice  string
}

type storedPayment struct {
	ID, Status, TxID, URL string
}

// newCheckoutGuard makes a tenant whose base fee the named provider collects. Its own HTTP client never reuses a
// connection, because Go sends a request with an idempotency key again when a reused connection drops.
func newCheckoutGuard(t *testing.T, db *sql.DB, name string) *checkoutGuard {
	t.Helper()
	for key, value := range map[string]string{
		"SUPPLIER_NAME": "DDVTech B.V.", "SUPPLIER_ADDRESS": "Leiden, NL", "SUPPLIER_VAT_NUMBER": "NL123456789B01",
		"SUPPLIER_REGISTRATION_NUMBER": "12345678", "SUPPLIER_COUNTRY": "NL",
		"CRYPTO_DEPOSITS_ENABLED": "false", "PAYMENT_CARD_PROVIDER": name, "WEBAPP_PUBLIC_URL": "https://app.example.test",
		"STRIPE_SECRET_KEY": "sk_test", "STRIPE_WEBHOOK_SECRET": "whsec_test",
		"MOLLIE_API_KEY": "test_guard", "GATEWAY_PUBLIC_URL": "https://gateway.example.test",
	} {
		appconfigtest.Set(t, key, value)
	}

	chargeStatus := map[string]string{"stripe": "processing", "mollie": "open"}[name]
	provider := &checkoutProvider{charges: map[string]string{}, checkouts: map[string]string{}, metadata: map[string]map[string]string{},
		statuses: map[string]string{}, succeeded: map[string]bool{}, asyncDebit: map[string]bool{}, uncancelable: map[string]bool{},
		chargeStatus: chargeStatus}
	web := httptest.NewServer(provider)
	t.Cleanup(web.Close)
	endpoint, err := url.Parse(web.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := redirectMollie{base: &http.Transport{DisableKeepAlives: true}, endpoint: endpoint}
	// The Mollie checkout request uses the default transport.
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	previous := stripelib.GetBackend(stripelib.APIBackend)
	stripelib.SetBackend(stripelib.APIBackend, stripelib.GetBackendWithConfig(stripelib.APIBackend, &stripelib.BackendConfig{
		URL: stripelib.String(web.URL), MaxNetworkRetries: stripelib.Int64(0), HTTPClient: &http.Client{Transport: transport},
	}))
	t.Cleanup(func() { stripelib.SetBackend(stripelib.APIBackend, previous) })

	logger := logging.NewLogger()
	mollieClient, err := billingmollie.NewClient(billingmollie.Config{APIKey: "test_guard", Logger: logger, HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	stripeClient := billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test", Logger: logger})
	service := handlers.WithoutQuartermaster(handlers.NewService(db, logger, nil, nil, mollieClient, stripeClient, nil))
	g := &checkoutGuard{
		db: db, provider: provider, name: name, tenant: uuid.NewString(),
		server: pursergrpc.NewPurserServer(db, logger, nil, stripeClient, mollieClient, nil, nil, nil, service, nil), service: service,
		jobs: handlers.NewJobManager(db, logger, nil, nil, nil, nil, service, nil, nil),
	}
	tier := uuid.NewString()
	g.exec(t, `INSERT INTO purser.billing_tiers (id, tier_name, display_name, base_price, currency, metering_enabled, tier_level)
VALUES ($1::uuid, $1::text, 'Checkout guard', 100, 'EUR', false, 2)`, tier)
	start := time.Now().UTC().Add(-15 * 24 * time.Hour).Truncate(time.Second)
	g.exec(t, `INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, payment_method, stripe_customer_id,
billing_period_start, billing_period_end, next_billing_date, presentment_currency, billing_name, billing_email, billing_customer_type, billing_address)
VALUES ($1::uuid, $2::uuid, 'active', 'postpaid', $3::text, CASE WHEN $3::text = 'stripe' THEN 'cus_' || $1::text END, $4, $5, $5, 'USD',
'Checkout guard', 'billing@example.test', 'business', '{"street":"Main 1","city":"Toronto","postal_code":"M5V1A1","country":"CA"}')`,
		g.tenant, tier, name, start, start.Add(30*24*time.Hour))
	if name == "mollie" {
		g.exec(t, `INSERT INTO purser.mollie_customers (tenant_id, mollie_customer_id) VALUES ($1::uuid, 'cst_' || $1::text)`, g.tenant)
		g.exec(t, `INSERT INTO purser.mollie_mandates (tenant_id, mollie_customer_id, mollie_mandate_id, status, method)
VALUES ($1::uuid, 'cst_' || $1::text, 'mdt_' || $1::text, 'valid', 'creditcard')`, g.tenant)
	}
	return g
}

func (g *checkoutGuard) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := g.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (g *checkoutGuard) loadInvoice(t *testing.T) {
	t.Helper()
	if err := g.db.QueryRow(`SELECT id::text FROM purser.billing_invoices WHERE tenant_id = $1 AND status = 'pending'`, g.tenant).Scan(&g.invoice); err != nil {
		t.Fatalf("the base fee has no payable invoice: %v", err)
	}
}

// issueUnpaid makes the base-fee invoice through a declined automatic charge, so the customer has to pay it.
func (g *checkoutGuard) issueUnpaid(t *testing.T) {
	t.Helper()
	if g.name == "stripe" {
		g.provider.onCharge = func() providerAnswer { return answerDeclined }
	} else {
		g.exec(t, `DELETE FROM purser.mollie_mandates WHERE tenant_id = $1`, g.tenant)
	}
	if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
		t.Logf("automatic charge: %v", err)
	}
	g.provider.onCharge = nil
	g.loadInvoice(t)
	for _, payment := range g.payments(t) {
		if payment.Status != "failed" {
			t.Fatalf("the declined charge left %+v", payment)
		}
	}
}

// pay is the customer clicking Pay by card.
func (g *checkoutGuard) pay(returnPath string) (string, error) {
	response, err := g.createPayment(context.Background(), g.request(returnPath))
	return response.GetPaymentUrl(), err
}

func (g *checkoutGuard) request(returnPath string) *purserpb.PaymentRequest {
	return &purserpb.PaymentRequest{InvoiceId: g.invoice, Method: "card", ReturnUrl: "https://app.example.test" + returnPath}
}

func (g *checkoutGuard) createPayment(ctx context.Context, request *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
	ctx = context.WithValue(context.WithValue(ctx, ctxkeys.KeyTenantID, g.tenant), ctxkeys.KeyUserID, uuid.NewString())
	return g.server.CreatePayment(ctx, request)
}

func (g *checkoutGuard) payments(t *testing.T) []storedPayment {
	t.Helper()
	rows, err := g.db.Query(`SELECT id::text, status, COALESCE(tx_id, ''), COALESCE(payment_url, '')
FROM purser.billing_payments WHERE invoice_id = $1 ORDER BY created_at, id`, g.invoice)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var payments []storedPayment
	for rows.Next() {
		var p storedPayment
		if err := rows.Scan(&p.ID, &p.Status, &p.TxID, &p.URL); err != nil {
			t.Fatal(err)
		}
		payments = append(payments, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return payments
}

func (g *checkoutGuard) invoiceStatus(t *testing.T) (invoiceStatus string) {
	t.Helper()
	if err := g.db.QueryRow(`SELECT status FROM purser.billing_invoices WHERE id = $1`, g.invoice).Scan(&invoiceStatus); err != nil {
		t.Fatal(err)
	}
	return invoiceStatus
}

func (g *checkoutGuard) pending(t *testing.T) storedPayment {
	t.Helper()
	var found []storedPayment
	for _, p := range g.payments(t) {
		if p.Status == "pending" {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		t.Fatalf("pending payments = %+v, want one", found)
	}
	return found[0]
}

const (
	paymentReceivedText = "This payment has already been received. Please don't pay again."
	paymentEndedText    = "This payment can't continue. If you may already have paid, don't pay again. Contact support to check first."
)

// requireRefusal checks that a click returned no URL, and the code and text that the customer sees.
func requireRefusal(t *testing.T, paymentURL string, err error, code, text string) {
	t.Helper()
	refusal := status.Convert(err)
	var reason, shown string
	for _, detail := range refusal.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok {
			reason, shown = info.GetReason(), info.GetMetadata()["public_message"]
		}
	}
	if paymentURL != "" || refusal.Code() != codes.FailedPrecondition || reason != code || shown != text || refusal.Message() != text {
		t.Errorf("pay = %q, %s %s %q (%q), want %s %q and no URL", paymentURL, refusal.Code(), reason, shown, refusal.Message(), code, text)
	}
}

// requireProcessing clicks Pay twice while a payment that has no checkout is pending.
func (g *checkoutGuard) requireProcessing(t *testing.T) {
	t.Helper()
	before := g.pending(t)
	for range 2 {
		paymentURL, err := g.pay("/account/billing")
		if paymentURL != "" || status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "already being processed") ||
			(before.TxID != "" && strings.Contains(err.Error(), before.TxID)) {
			t.Errorf("pay = %q, %v; want a refusal that says a payment is already being processed and shows no provider ID", paymentURL, err)
		}
	}
	if after := g.payments(t); len(after) == 0 || after[len(after)-1] != before {
		t.Errorf("payments after the clicks = %+v, want %+v unchanged", after, before)
	}
	if charges, checkouts, requests := g.provider.counts(); checkouts != 0 || requests != 0 {
		t.Errorf("the provider has %d charges and %d checkouts after %d checkout requests; both can be paid", charges, checkouts, requests)
	}
}

// webhook delivers the result of a payment that took the money, and reports what Purser answered.
func (g *checkoutGuard) webhook(t *testing.T, id string) string {
	t.Helper()
	if g.name == "mollie" {
		ok, message, code := handlers.ProcessMolliePayment(g.service, id)
		return fmt.Sprintf("%s: %t %d %s", id[:3], ok, code, message)
	}
	g.provider.mu.Lock()
	metadata := g.provider.metadata[id]
	g.provider.mu.Unlock()
	kind := "payment_intent.succeeded"
	object := map[string]any{"id": id, "object": "payment_intent", "status": "succeeded", "amount_received": 12500, "currency": "usd", "metadata": metadata}
	if strings.HasPrefix(id, "cs_") {
		kind = "checkout.session.completed"
		object = map[string]any{"id": id, "object": "checkout.session", "mode": "payment", "payment_status": "paid",
			"payment_intent": "pi_of_" + id, "amount_total": 12500, "currency": "usd", "metadata": metadata}
	}
	body, err := json.Marshal(map[string]any{"id": "evt_" + uuid.NewString(), "type": kind, "created": time.Now().Unix(), "data": map[string]any{"object": object}})
	if err != nil {
		t.Fatal(err)
	}
	ok, message, code := handlers.ProcessStripeEvent(g.service, body)
	return fmt.Sprintf("%s: %t %d %s", kind, ok, code, message)
}

func TestInvoiceCheckoutNeverReplacesAnotherPayment_RealPG(t *testing.T) { //nolint:funlen,gocognit // One database serves every case.
	db := handlers.StartPaymentDatabase(t)
	handlers.StorePaymentRates(t, db, time.Now().UTC(), map[string]string{"USD": "1.2500"})

	for _, name := range []string{"stripe", "mollie"} {
		t.Run(name+"/automatic charge stopped before its provider call", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.exec(t, `CREATE FUNCTION purser.refuse_intent() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$`)
			g.exec(t, `CREATE TRIGGER refuse_intent BEFORE INSERT ON purser.payment_provider_intents FOR EACH ROW EXECUTE FUNCTION purser.refuse_intent()`)
			err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant)
			g.exec(t, `DROP TRIGGER refuse_intent ON purser.payment_provider_intents`)
			g.exec(t, `DROP FUNCTION purser.refuse_intent()`)
			if charges, _, _ := g.provider.counts(); err == nil || charges != 0 {
				t.Fatalf("charge = %v with %d charges at the provider, want an error before the call", err, charges)
			}
			g.loadInvoice(t)
			g.requireProcessing(t)
		})

		t.Run(name+"/during the automatic provider call", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.provider.onCharge = func() providerAnswer {
				g.loadInvoice(t)
				g.requireProcessing(t)
				return answerCreated
			}
			if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
				t.Fatal(err)
			}
			if g.invoice == "" {
				t.Fatal("the automatic charge made no provider call")
			}
			if payment, charge := g.pending(t), g.provider.only(t, g.provider.charges); payment.TxID != charge || payment.URL != "" {
				t.Errorf("the payment is %+v, want the returned ID %s", payment, charge)
			}
			g.requireProcessing(t)
		})

		t.Run(name+"/automatic charge has an unknown result", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.provider.onCharge = func() providerAnswer { return answerLost }
			if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err == nil {
				t.Fatal("the lost answer was no error")
			}
			g.loadInvoice(t)
			g.requireProcessing(t)
			g.exec(t, `UPDATE purser.billing_payments SET created_at = NOW() - INTERVAL '23 hours 59 minutes' WHERE invoice_id = $1`, g.invoice)
			g.requireProcessing(t)
		})

		for _, chargeStatus := range map[string][]string{"stripe": {"succeeded", "processing"}, "mollie": {"open", "pending"}}[name] {
			t.Run(name+"/automatic charge is "+chargeStatus+" before its webhook", func(t *testing.T) {
				g := newCheckoutGuard(t, db, name)
				g.provider.chargeStatus = chargeStatus
				if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
					t.Fatal(err)
				}
				g.loadInvoice(t)
				if payment := g.pending(t); !strings.HasPrefix(payment.TxID, "pi_") && !strings.HasPrefix(payment.TxID, "tr_") {
					t.Fatalf("the charge left %+v, want its provider ID", payment)
				}
				g.requireProcessing(t)
			})
		}

		// Each order has two clicks on one payment, with different return URLs, whose provider requests overlap. The
		// click that gets an error must neither release the checkout the other one opened nor hide its URL.
		for _, failure := range []struct {
			name   string
			answer providerAnswer
		}{{"a lost answer", answerLost}, {"a conflict", answerConflict}, {"a reused key", answerKeyReused}} {
			for failing, order := range map[int]string{2: "second click", 1: "first click"} {
				t.Run(name+"/"+order+" gets "+failure.name+" after the other opened the checkout", func(t *testing.T) {
					g := newCheckoutGuard(t, db, name)
					g.issueUnpaid(t)
					arrived := []chan struct{}{nil, make(chan struct{}), make(chan struct{})}
					release := []chan struct{}{nil, make(chan struct{}), make(chan struct{})}
					g.provider.onCheckout = func(request int) providerAnswer {
						if request > 2 {
							return answerCreated
						}
						close(arrived[request])
						<-release[request]
						if request == failing {
							return failure.answer
						}
						return answerCreated
					}
					type result struct {
						url string
						err error
					}
					click := func(returnPath string) <-chan result {
						done := make(chan result, 1)
						go func() {
							paymentURL, err := g.pay(returnPath)
							done <- result{paymentURL, err}
						}()
						return done
					}
					results := []<-chan result{nil, click("/account/billing"), nil}
					<-arrived[1]
					results[2] = click("/account/billing?from=email")
					<-arrived[2]
					working := 3 - failing
					close(release[working])
					opened := <-results[working]
					if opened.err != nil || opened.url == "" {
						t.Fatalf("the working click = %q, %v", opened.url, opened.err)
					}
					before := g.pending(t)
					close(release[failing])
					failed := <-results[failing]
					if failed.err != nil || failed.url != opened.url {
						t.Errorf("the failing click = %q, %v; want the saved %q", failed.url, failed.err, opened.url)
					}
					if after := g.payments(t); after[len(after)-1] != before {
						t.Errorf("payments = %+v, want %+v unchanged", after, before)
					}
					if again, err := g.pay("/account/billing"); err != nil || again != opened.url {
						t.Errorf("the next click = %q, %v; the customer can already pay at %q", again, err, opened.url)
					}
				})
			}

			t.Run(name+"/first click gets "+failure.name+" before either opened the checkout", func(t *testing.T) {
				g := newCheckoutGuard(t, db, name)
				g.issueUnpaid(t)
				arrived, release := make(chan struct{}), make(chan struct{})
				firstArrived, firstRelease := make(chan struct{}), make(chan struct{})
				g.provider.onCheckout = func(request int) providerAnswer {
					switch request {
					case 1:
						close(firstArrived)
						<-firstRelease
						return failure.answer
					case 2:
						close(arrived)
						<-release
					}
					return answerCreated
				}
				firstErr, secondErr := make(chan error, 1), make(chan error, 1)
				reachable := make(chan string, 2)
				go func() {
					paymentURL, err := g.pay("/account/billing")
					reachable <- paymentURL
					firstErr <- err
				}()
				<-firstArrived
				go func() {
					paymentURL, err := g.pay("/account/billing?from=email")
					reachable <- paymentURL
					secondErr <- err
				}()
				<-arrived
				shared, count := g.pending(t), len(g.payments(t))
				close(firstRelease)
				if err := <-firstErr; err == nil {
					t.Error("the first click reported no error")
				}
				if first := <-reachable; first != "" {
					t.Errorf("the first click returned %q", first)
				}
				close(release)
				err := <-secondErr
				requireRefusal(t, <-reachable, err, "PAYMENT_ENDED", paymentEndedText)
				payments := g.payments(t)
				want := storedPayment{ID: shared.ID, Status: "failed"}
				if len(payments) != count || payments[count-1] != want {
					t.Errorf("payments = %+v, want %d with %+v last", payments, count, want)
				}

				// A lost answer, a conflict or a reused key does not show that the provider has no checkout for the failed
				// payment. Purser does not look for one before a later click, so this only logs what that click does.
				next, nextErr := g.pay("/account/billing")
				t.Logf("the next click = %q, %v; payments %+v", next, nextErr, g.payments(t))
			})
		}

		// A second click opens the checkout while the first waits for the provider. The customer pays it, and its
		// webhook confirms the payment before the first click is answered.
		for late, answer := range map[string]providerAnswer{"release": answerLost, "attach": answerCreated} {
			t.Run(name+"/payment is received before a late "+late, func(t *testing.T) {
				g := newCheckoutGuard(t, db, name)
				g.issueUnpaid(t)
				paid := make(chan []storedPayment, 1)
				g.provider.onCheckout = func(request int) providerAnswer {
					if request != 1 {
						return answerCreated
					}
					if paymentURL, err := g.pay("/account/billing"); err != nil || paymentURL == "" {
						t.Errorf("the second click = %q, %v", paymentURL, err)
						paid <- nil
						return answer
					}
					g.provider.mu.Lock()
					var checkout string
					for _, id := range g.provider.checkouts {
						checkout = id
					}
					g.provider.mu.Unlock()
					g.provider.succeed(checkout)
					t.Logf("webhook %s", g.webhook(t, checkout))
					paid <- g.payments(t)
					return answer
				}
				paymentURL, err := g.pay("/account/billing")
				requireRefusal(t, paymentURL, err, "PAYMENT_RECEIVED", paymentReceivedText)
				confirmed := <-paid
				if len(confirmed) == 0 || confirmed[len(confirmed)-1].Status != "confirmed" || g.invoiceStatus(t) != "paid" {
					t.Fatalf("the webhook left %+v on a %s invoice, want the payment confirmed", confirmed, g.invoiceStatus(t))
				}
				if payments := g.payments(t); !slices.Equal(payments, confirmed) {
					t.Errorf("payments = %+v, want %+v unchanged", payments, confirmed)
				}
			})
		}

		// The customer clicks Pay after the automatic charge and pays whatever checkout opens. On Stripe the charge has
		// taken the money by then; on Mollie it takes the money later.
		for _, automaticFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/one payment is taken, automatic webhook first %t", name, automaticFirst), func(t *testing.T) {
				g := newCheckoutGuard(t, db, name)
				if name == "stripe" {
					g.provider.chargeStatus = "succeeded"
				}
				if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
					t.Fatal(err)
				}
				g.loadInvoice(t)
				charge := g.provider.only(t, g.provider.charges)
				delivered := []string{charge}
				if paymentURL, err := g.pay("/account/billing"); err == nil && paymentURL != "" {
					checkout := g.provider.only(t, g.provider.checkouts)
					g.provider.succeed(checkout)
					delivered = append(delivered, checkout)
				}
				g.provider.succeed(charge)
				if !automaticFirst {
					slices.Reverse(delivered)
				}
				for _, id := range delivered {
					t.Logf("webhook %s", g.webhook(t, id))
				}
				t.Logf("taken at the provider: %v; invoice %s; payments %+v", g.provider.taken(), g.invoiceStatus(t), g.payments(t))
				if taken := g.provider.taken(); len(taken) != 1 || taken[0] != charge {
					t.Errorf("%d payments took the money for one invoice: %v, want only %s", len(taken), taken, charge)
				}
				payments := g.payments(t)
				if g.invoiceStatus(t) != "paid" || len(payments) != 1 || payments[0].Status != "confirmed" || payments[0].TxID != charge {
					t.Errorf("the invoice is %s with %+v, want it paid by %s", g.invoiceStatus(t), payments, charge)
				}
			})
		}

		// The gateway's gRPC client sends CreatePayment again after a timeout. Its own retry code runs here, and each
		// attempt calls the server. The first attempt creates the checkout, and its answer never reaches the gateway.
		for _, first := range []string{"saves its checkout before the resend", "saves its checkout after the resend", "stops before it saves its checkout"} {
			for replay, answer := range map[string]providerAnswer{"replayed answer": answerCreated, "reused key": answerKeyReused} {
				t.Run(name+"/gateway timeout, first attempt "+first+", "+replay, func(t *testing.T) {
					g := newCheckoutGuard(t, db, name)
					g.issueUnpaid(t)
					arrived, release := make(chan struct{}), make(chan struct{})
					if first == "saves its checkout before the resend" {
						close(release)
					}
					g.provider.onCheckout = func(request int) providerAnswer {
						switch request {
						case 1:
							close(arrived)
							<-release
						case 2:
							// After a failed resend, the next click has another key.
							return answer
						}
						return answerCreated
					}
					type result struct {
						response *purserpb.PaymentResponse
						err      error
					}
					firstDone := make(chan result, 1)
					attempts := 0
					invoke := func(_ context.Context, _ string, request, reply any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
						attempts++
						if attempts > 1 {
							response, err := g.createPayment(t.Context(), request.(*purserpb.PaymentRequest))
							if err == nil {
								proto.Merge(reply.(*purserpb.PaymentResponse), response)
							}
							return err
						}
						serverCtx, stop := context.WithCancel(context.Background())
						go func() {
							response, err := g.createPayment(serverCtx, request.(*purserpb.PaymentRequest))
							firstDone <- result{response, err}
						}()
						<-arrived
						switch first {
						case "saves its checkout before the resend":
							firstDone <- <-firstDone
						case "stops before it saves its checkout":
							stop() // ends the server's provider request and its database writes
							firstDone <- <-firstDone
							close(release)
						}
						t.Cleanup(stop)
						return status.Error(codes.DeadlineExceeded, "context deadline exceeded")
					}
					reply := &purserpb.PaymentResponse{}
					resendErr := clients.FailsafeUnaryInterceptor("purser", logging.NewLogger())(t.Context(), "/purser.PaymentService/CreatePayment",
						g.request("/account/billing"), reply, nil, invoke)
					if attempts != 2 {
						t.Fatalf("the gateway made %d attempts (%v), want the first and one resend", attempts, resendErr)
					}
					g.provider.mu.Lock()
					params := slices.Clone(g.provider.checkoutParams)
					g.provider.mu.Unlock()
					if len(params) > 1 && params[0] != params[1] {
						t.Errorf("the resend changed the key or return address: %q", params)
					}

					next, nextErr := g.pay("/account/billing")
					saved := g.pending(t)
					if first == "saves its checkout after the resend" {
						close(release)
					}
					late := <-firstDone
					if nextErr != nil || next == "" || saved.URL != next {
						t.Errorf("the next click = %q, %v with %+v, want its saved checkout", next, nextErr, saved)
					}
					for from, got := range map[string]string{"resend": reply.GetPaymentUrl(), "first attempt": late.response.GetPaymentUrl()} {
						if got != "" && got != next {
							t.Errorf("the customer can pay at %q from the %s and at %q", got, from, next)
						}
					}
					if after := g.pending(t); after != saved {
						t.Errorf("the saved payment became %+v, want %+v", after, saved)
					}
					if again, err := g.pay("/account/billing"); err != nil || again != next {
						t.Errorf("a later click = %q, %v, want %q", again, err, next)
					}
					t.Logf("resend: %q, %v; first attempt: %q, %v", reply.GetPaymentUrl(), resendErr, late.response.GetPaymentUrl(), late.err)
				})
			}
		}

		t.Run(name+"/another provider ID is attached while the checkout is opened", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.issueUnpaid(t)
			other := "pi_" + uuid.NewString()
			g.provider.onCheckout = func(int) providerAnswer {
				if err := purserdb.New(db).AttachProviderPaymentIDToBillingPayment(t.Context(), purserdb.AttachProviderPaymentIDToBillingPaymentParams{
					ProviderPaymentID: sql.NullString{String: other, Valid: true}, PaymentID: g.pending(t).ID,
				}); err != nil {
					t.Error(err)
				}
				return answerCreated
			}
			paymentURL, err := g.pay("/account/billing")
			if paymentURL != "" || status.Code(err) != codes.FailedPrecondition || strings.Contains(err.Error(), other) {
				t.Errorf("pay = %q, %v; want a refusal", paymentURL, err)
			}
			if payment := g.pending(t); payment.TxID != other || payment.URL != "" {
				t.Errorf("the payment is %+v, want only %s", payment, other)
			}
		})

		t.Run(name+"/first checkout, then the same URL again", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.issueUnpaid(t) // on Stripe the charge is declined first
			first, err := g.pay("/account/billing")
			if err != nil || first == "" {
				t.Fatalf("first click = %q, %v", first, err)
			}
			again, err := g.pay("/account/billing?from=email")
			if _, checkouts, requests := g.provider.counts(); err != nil || again != first || checkouts != 1 || requests != 1 {
				t.Errorf("second click = %q, %v after %d requests for %d checkouts, want %q again", again, err, requests, checkouts, first)
			}
			g.exec(t, `UPDATE purser.billing_payments SET created_at = NOW() - INTERVAL '25 hours' WHERE id = $1`, g.pending(t).ID)
			if replaced, err := g.pay("/account/billing"); err != nil || replaced == "" || replaced == first {
				t.Errorf("a click a day later = %q, %v, want another checkout", replaced, err)
			}
		})

		t.Run(name+"/customer payment without an ID or a URL is resumed", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.issueUnpaid(t)
			first, err := g.pay("/account/billing")
			if err != nil {
				t.Fatal(err)
			}
			// Purser stopped before it saved the checkout.
			payment := g.pending(t)
			g.exec(t, `UPDATE purser.billing_payments SET tx_id = NULL, payment_url = NULL WHERE id = $1`, payment.ID)
			if resumed, err := g.pay("/account/billing"); err != nil || resumed != first || g.pending(t) != payment {
				t.Errorf("resumed = %q, %v with %+v, want %q with %+v", resumed, err, g.pending(t), first, payment)
			}
		})

		t.Run(name+"/checkout that definitely failed can be tried again", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.issueUnpaid(t)
			g.provider.onCheckout = func(request int) providerAnswer {
				if request == 1 {
					return answerDeclined
				}
				return answerCreated
			}
			if paymentURL, err := g.pay("/account/billing"); err == nil || paymentURL != "" {
				t.Fatalf("the refused checkout = %q, %v", paymentURL, err)
			}
			paymentURL, err := g.pay("/account/billing")
			if _, checkouts, _ := g.provider.counts(); err != nil || paymentURL == "" || checkouts != 1 {
				t.Errorf("the next click = %q, %v with %d checkouts, want the only one", paymentURL, err, checkouts)
			}
		})
	}

	t.Run("stripe/late checkout answer after the payment has its PaymentIntent", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "stripe")
		g.issueUnpaid(t)
		intent := "pi_" + uuid.NewString()
		var inner string
		g.provider.onCheckout = func(request int) providerAnswer {
			if request != 1 {
				return answerCreated
			}
			// A second click opens the checkout, and its webhook replaces the session ID, before the first is answered.
			var err error
			if inner, err = g.pay("/account/billing"); err != nil {
				t.Error(err)
				return answerCreated
			}
			rows, err := purserdb.New(db).AttachStripeIntentToInvoicePayment(t.Context(), purserdb.AttachStripeIntentToInvoicePaymentParams{
				PaymentIntentID: intent, InvoiceID: g.invoice, TenantID: g.tenant, SessionID: g.pending(t).TxID,
			})
			if err != nil || rows != 1 {
				t.Errorf("attach the PaymentIntent = %d, %v", rows, err)
			}
			return answerCreated
		}
		outer, err := g.pay("/account/billing")
		if err != nil || outer == "" || outer != inner {
			t.Errorf("the late click = %q, %v; want the saved %q", outer, err, inner)
		}
		if payment := g.pending(t); payment.TxID != intent || payment.URL != inner {
			t.Errorf("the payment is %+v, want %s and %s", payment, intent, inner)
		}
	})

	t.Run("mollie/customer pays after the automatic payment failed", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "mollie")
		if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
			t.Fatal(err)
		}
		g.loadInvoice(t)
		charge := g.provider.only(t, g.provider.charges)
		g.provider.mu.Lock()
		g.provider.statuses[charge] = "failed"
		g.provider.mu.Unlock()
		if answer := g.webhook(t, charge); g.payments(t)[0].Status != "failed" {
			t.Fatalf("after the webhook (%s) the payments are %+v, want it failed", answer, g.payments(t))
		}
		paymentURL, err := g.pay("/account/billing")
		if err != nil || paymentURL == "" || g.payments(t)[0].TxID != charge {
			t.Errorf("pay = %q, %v with %+v, want a checkout on another payment", paymentURL, err, g.payments(t))
		}
	})

	t.Run("mollie/pending subscription payment", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "mollie")
		g.issueUnpaid(t)
		g.exec(t, `DELETE FROM purser.billing_payments WHERE invoice_id = $1`, g.invoice)
		today := time.Now().UTC()
		if err := purserdb.New(db).InsertMollieSubscriptionPayment(t.Context(), purserdb.InsertMollieSubscriptionPaymentParams{
			InvoiceID: g.invoice, Amount: "125.00", Currency: "USD", TransactionID: sql.NullString{String: "tr_" + uuid.NewString(), Valid: true},
			OriginalAmountCents: 12500, EurAmountCents: 10000, FxUnitsPerEur: "1.25", FxSource: "ecb", FxReferenceDate: today,
		}); err != nil {
			t.Fatal(err)
		}
		g.requireProcessing(t)
	})
}
