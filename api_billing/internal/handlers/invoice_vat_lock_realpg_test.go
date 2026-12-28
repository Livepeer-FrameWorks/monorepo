//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"
	"frameworks/api_billing/internal/pricing"
	"frameworks/api_billing/internal/rating"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// vatService is a VAT service whose first answer waits for release.
type vatService struct {
	mu               sync.Mutex
	status           int
	asked            []string
	once             sync.Once
	entered, release chan struct{}
}

var vatNumberField = regexp.MustCompile(`vatNumber[^>]*>([^<]+)<`)

func newVATService(t *testing.T) *vatService {
	t.Helper()
	s := &vatService{status: http.StatusOK, entered: make(chan struct{}), release: make(chan struct{})}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	appconfigtest.Set(t, "VIES_ENDPOINT", server.URL)
	return s
}

func (s *vatService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	number := "unread"
	if match := vatNumberField.FindSubmatch(body); match != nil {
		number = string(match[1])
	}
	s.mu.Lock()
	s.asked = append(s.asked, number)
	status := s.status
	s.mu.Unlock()
	s.once.Do(func() { close(s.entered); <-s.release })
	w.WriteHeader(status)
	if status != http.StatusOK {
		return
	}
	_, _ = io.WriteString(w, `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><checkVatResponse xmlns="urn:ec.europa.eu:taxud:vies:services:checkVat:types"><countryCode>DE</countryCode><vatNumber>`+number+`</vatNumber><requestDate>2026-12-01+01:00</requestDate><valid>true</valid><name>Buyer</name><address>Berlin</address></checkVatResponse></soapenv:Body></soapenv:Envelope>`)
}

func (s *vatService) awaitQuestion(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(20 * time.Second):
		t.Fatal("nothing asked the VAT service")
	}
}

func (s *vatService) answer(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

func (s *vatService) questions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// newEUBusinessTenant is a German business on a postpaid plan whose period
// ended an hour ago, with one metered report in it.
func newEUBusinessTenant(t *testing.T, db *sql.DB) *phaseTenant {
	t.Helper()
	periodEnd := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	periodStart := periodEnd.AddDate(0, -1, 0)
	seedCompleteMetering(t, db, periodStart, periodEnd)
	tenant := newPhaseTenant(t, db, "postpaid", periodStart, periodEnd, 5000)
	tenant.receive(t, egressReport(tenant.id, strings.Repeat("e", 64), tenant.periodStart.Add(2*time.Hour), 200))
	if _, err := db.Exec(`UPDATE purser.tenant_subscriptions SET billing_customer_type='business', tax_id='DE123456789',
		billing_address='{"street":"Main1","city":"Berlin","postal_code":"10115","country":"DE"}' WHERE tenant_id=$1::uuid`, tenant.id); err != nil {
		t.Fatal(err)
	}
	return tenant
}

type closedInvoice struct {
	number, status, taxStatus string
	net, vat, gross           int64
	reverseCharge             bool
	mode                      string
}

func (p *phaseTenant) closedInvoice(t *testing.T) (closedInvoice, bool) {
	t.Helper()
	var got closedInvoice
	err := p.db.QueryRow(`SELECT COALESCE(invoice_number,''), status, tax_status, COALESCE(net_eur_cents,0), COALESCE(vat_eur_cents,0), COALESCE(gross_eur_cents,0),
			COALESCE(tax_decision->'decision'->>'treatment', '') = 'eu_b2b_reverse_charge', COALESCE(tax_decision->>'vat_validation_mode','')
		FROM purser.billing_invoices WHERE tenant_id=$1::uuid AND period_start=$2 AND status NOT IN ('draft')`, p.id, p.periodStart).
		Scan(&got.number, &got.status, &got.taxStatus, &got.net, &got.vat, &got.gross, &got.reverseCharge, &got.mode)
	if err == sql.ErrNoRows {
		return got, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return got, true
}

// closeMonth runs the month close for this tenant alone.
func (p *phaseTenant) closeMonth(ctx context.Context) {
	now := time.Now()
	due, err := purserdb.New(p.db).ListSubscriptionsDueForInvoice(ctx, now)
	if err != nil {
		panic(err)
	}
	due = slices.DeleteFunc(due, func(row purserdb.ListSubscriptionsDueForInvoiceRow) bool { return row.TenantID != p.id })
	p.jobs.finalizeSubscriptionPeriods(ctx, due, now, time.Time{})
}

// The VAT service may take seconds to answer. A tenant's top-up and plan
// change run meanwhile, and the invoice is the one the answer decides.
func TestMonthCloseAsksTheVATServiceWithoutHoldingTheTenant_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	tenant := newEUBusinessTenant(t, db)
	service := newVATService(t)

	done := make(chan struct{})
	go func() { defer close(done); tenant.closeMonth(context.Background()) }()
	service.awaitQuestion(t)
	tenant.assertLivePathsRun(t, "the VAT check of a month close")
	close(service.release)
	<-done

	got, found := tenant.closedInvoice(t)
	if !found || got.taxStatus != "ready" || got.vat != 0 || got.gross != got.net || got.net <= 0 || !got.reverseCharge || got.mode != "live_vies" {
		t.Fatalf("closed invoice = %+v (found %v), want reverse-charged VAT on the verified claim", got, found)
	}
	if asked := service.questions(); len(asked) != 1 || asked[0] != "123456789" {
		t.Fatalf("asked the VAT service about %v, want the claim once", asked)
	}
}

// Quoting a card top-up asks the VAT service too, for a person who waits.
func TestTopUpQuoteAsksTheVATServiceWithoutHoldingTheTenant_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	tenant := newEUBusinessTenant(t, db)
	service := newVATService(t)
	net, err := fx.RecordToEUR(1000, fx.Identity(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	quoted := make(chan error, 1)
	go func() {
		money, _, _, quoteErr := QuoteFiatPrepaidAdvance(context.Background(), db, tenant.id, net)
		if quoteErr == nil && (money.VATEUR != 0 || money.GrossEUR != 1000) {
			t.Errorf("quote = %+v, want 10.00 without VAT", money)
		}
		quoted <- quoteErr
	}()
	service.awaitQuestion(t)
	tenant.assertLivePathsRun(t, "the VAT check of a top-up quote")
	close(service.release)
	if err = <-quoted; err != nil {
		t.Fatal(err)
	}
}

// Billing details changed while the service answered: the invoice is written
// for the details in force, never with the answer about the old claim.
func TestMonthCloseUsesOnlyEvidenceOfTheClaimInForce_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	tenant := newEUBusinessTenant(t, db)
	service := newVATService(t)
	done := make(chan struct{})
	go func() { defer close(done); tenant.closeMonth(context.Background()) }()
	service.awaitQuestion(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `UPDATE purser.tenant_subscriptions SET tax_id='DE987654321' WHERE tenant_id=$1::uuid`, tenant.id); err != nil {
		t.Errorf("a change of billing details waited for the VAT check: %v", err)
	}
	close(service.release)
	<-done
	if got, found := tenant.closedInvoice(t); found {
		t.Fatalf("closed %+v on the answer about the replaced claim", got)
	}
	tenant.closeMonth(context.Background())
	got, found := tenant.closedInvoice(t)
	if !found || got.taxStatus != "ready" || !got.reverseCharge {
		t.Fatalf("closed invoice = %+v (found %v)", got, found)
	}
	if asked := service.questions(); !slices.Equal(asked, []string{"123456789", "987654321"}) {
		t.Fatalf("asked the VAT service about %v", asked)
	}
}

// An outage without earlier evidence issues nothing and takes no number; with
// evidence inside the grace the invoice stands and is marked for review.
func TestMonthCloseVATOutageKeepsNumbersAndGrace_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	first, second, third := newEUBusinessTenant(t, db), newEUBusinessTenant(t, db), newEUBusinessTenant(t, db)
	service := newVATService(t)
	close(service.release)
	ctx := context.Background()
	lastNumber := func() (n int64) {
		if err := db.QueryRow(`SELECT last_value FROM purser.billing_invoice_number_seq`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := lastNumber()
	first.closeMonth(ctx)
	service.answer(http.StatusServiceUnavailable)
	second.closeMonth(ctx)
	if got, found := second.closedInvoice(t); found {
		t.Fatalf("an outage without evidence issued %+v", got)
	}
	if _, err := db.Exec(`INSERT INTO purser.vat_validation_evidence(tenant_id,country_code,vat_number_hash,vat_number_masked,valid,request_date,checked_at,expires_at,raw_response)
		SELECT $1::uuid,country_code,vat_number_hash,vat_number_masked,true,request_date,NOW()-INTERVAL '26 hours',NOW()-INTERVAL '2 hours','{}'
		FROM purser.vat_validation_evidence WHERE tenant_id=$2::uuid`, third.id, first.id); err != nil {
		t.Fatal(err)
	}
	third.closeMonth(ctx)
	graced, found := third.closedInvoice(t)
	if !found || !graced.reverseCharge || graced.mode != "outage_grace" {
		t.Fatalf("invoice during the outage = %+v (found %v), want the retained evidence", graced, found)
	}
	var revalidations, occurrences int
	if err := db.QueryRow(`SELECT count(*), COALESCE(max(occurrences),0) FROM purser.crypto_accounting_anomalies WHERE tenant_id=$1::uuid AND kind='vies_revalidation'`, third.id).Scan(&revalidations, &occurrences); err != nil {
		t.Fatal(err)
	}
	if revalidations != 1 || occurrences != 1 {
		t.Fatalf("revalidations = %d seen %d times, want one seen once", revalidations, occurrences)
	}
	service.answer(http.StatusOK)
	second.closeMonth(ctx)
	for _, tenant := range []*phaseTenant{first, second, third} {
		if got, ok := tenant.closedInvoice(t); !ok || got.number == "" {
			t.Fatalf("closed invoice = %+v (found %v) after the outage", got, ok)
		}
	}
	if used := lastNumber() - before; used != 0 {
		t.Fatalf("closing three drafts, one of them after an outage, took %d new invoice numbers, want none", used)
	}
}

// Lines are written in one statement: a repeated key keeps its last line, an
// absent value is NULL, and a line the next rating lacks is gone.
func TestInvoiceLinesAreReplacedAsASet_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	tenant := seedPrepaidLedgerTenant(t, db)
	var invoice string
	if err := db.QueryRow(`INSERT INTO purser.billing_invoices(tenant_id,due_date) VALUES($1,NOW()) RETURNING id::text`, tenant).Scan(&invoice); err != nil {
		t.Fatal(err)
	}
	owner, cluster, kind := uuid.New(), "cluster-1", "third_party_marketplace"
	line := func(key, amount string) pricedLine {
		value := decimal.RequireFromString(amount)
		return pricedLine{LineItem: rating.LineItem{LineKey: key, Description: key + " \"quoted\", {braces}", Currency: "EUR", Quantity: decimal.RequireFromString("0.123456"), BillableQuantity: decimal.NewFromInt(1), UnitPrice: value, Amount: value}}
	}
	metered := line("meter:egress_gb:cluster-1:202612", "4.005")
	metered.Meter, metered.Unit, metered.Dimensions = "egress_gb", "gibibyte", map[string]string{"codec": "h264"}
	metered.ClusterID, metered.ClusterKind, metered.ClusterOwnerTenantID = &cluster, &kind, &owner
	metered.OperatorCreditCents, metered.PlatformFeeCents, metered.PricingSource = 320, 81, pricing.SourceClusterMonthly
	write := func(lines ...pricedLine) string {
		t.Helper()
		if err := persistInvoiceLineItems(ctx, db, invoice, tenant, &clusterRatingResult{BaseLine: line("base_subscription", "79"), UsageLines: lines}); err != nil {
			t.Fatal(err)
		}
		var rows string
		if err := db.QueryRow(`SELECT string_agg(concat_ws('|', line_key, COALESCE(meter,'NULL'), unit, dimensions, description, quantity, amount, COALESCE(cluster_id,'NULL'),
				COALESCE(cluster_kind,'NULL'), COALESCE(cluster_owner_tenant_id::text,'NULL'), pricing_source, operator_credit_cents, platform_fee_cents, COALESCE(price_version_id::text,'NULL')), E'\n' ORDER BY line_key)
			FROM purser.invoice_line_items WHERE invoice_id=$1`, invoice).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	base := `base_subscription|NULL||{}|base_subscription "quoted", {braces}|0.123456|79.00|NULL|NULL|NULL|tier|0|0|NULL`
	want := base + "\n" + `meter:egress_gb:cluster-1:202612|egress_gb|gibibyte|{"codec": "h264"}|meter:egress_gb:cluster-1:202612 "quoted", {braces}|0.123456|4.01|cluster-1|third_party_marketplace|` + owner.String() + `|cluster_monthly|320|81|NULL`
	if got := write(line("meter:egress_gb:cluster-1:202612", "1"), metered); got != want {
		t.Fatalf("lines =\n%s\nwant\n%s", got, want)
	}
	if got := write(); got != base {
		t.Fatalf("lines after the meter left =\n%s\nwant\n%s", got, base)
	}
}
