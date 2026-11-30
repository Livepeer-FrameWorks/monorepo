package handlers

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/pricing"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestIsConfiguredExplicitUnauthenticatedRelay(t *testing.T) {
	for _, tc := range []struct {
		name, host, from, user, password string
		insecure, want                   bool
	}{
		{"explicit isolated relay", "mailpit", "billing@example.test", "", "", true, true},
		{"secure default requires credentials", "mailpit", "billing@example.test", "", "", false, false},
		{"partial username", "mailpit", "billing@example.test", "user", "", true, false},
		{"partial password", "mailpit", "billing@example.test", "", "password", true, false},
		{"authenticated isolated relay", "mailpit", "billing@example.test", "user", "password", true, true},
		{"missing host", "", "billing@example.test", "", "", true, false},
		{"missing sender", "mailpit", "", "", "", true, false},
		{"blank host", "  ", "billing@example.test", "", "", true, false},
		{"blank sender", "mailpit", "  ", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es := &EmailService{smtpHost: tc.host, fromEmail: tc.from, smtpUser: tc.user, smtpPassword: tc.password, allowInsecure: tc.insecure}
			if got := es.IsConfigured(); got != tc.want {
				t.Fatalf("configured=%t, want%t", got, tc.want)
			}
		})
	}
}

func TestOperatorGrantNoticeDeliversThroughExplicitUnauthenticatedRelay(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	delivered := make(chan string, 1)
	serverErrors := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErrors <- acceptErr
			return
		}
		defer func() { _ = conn.Close() }()
		if deadlineErr := conn.SetDeadline(time.Now().Add(3 * time.Second)); deadlineErr != nil {
			serverErrors <- deadlineErr
			return
		}
		reader := textproto.NewReader(bufio.NewReader(conn))
		respond := func(value string) bool {
			_, writeErr := fmt.Fprint(conn, value)
			if writeErr != nil {
				serverErrors <- writeErr
				return false
			}
			return true
		}
		if !respond("220 localhost ESMTP\r\n") {
			return
		}
		for {
			line, readErr := reader.ReadLine()
			if readErr != nil {
				serverErrors <- readErr
				return
			}
			switch {
			case strings.HasPrefix(line, "EHLO "):
				if !respond("250 localhost\r\n") {
					return
				}
			case strings.HasPrefix(line, "MAIL FROM:"), strings.HasPrefix(line, "RCPT TO:"):
				if !respond("250 accepted\r\n") {
					return
				}
			case line == "DATA":
				if !respond("354 send message\r\n") {
					return
				}
				body, dataErr := reader.ReadDotBytes()
				if dataErr != nil {
					serverErrors <- dataErr
					return
				}
				delivered <- string(body)
				if !respond("250 queued\r\n") {
					return
				}
			case line == "QUIT":
				respond("221 goodbye\r\n")
				return
			default:
				serverErrors <- fmt.Errorf("unexpected SMTP command %q", line)
				return
			}
		}
	}()
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logs)
	es := &EmailService{smtpHost: host, smtpPort: port, fromEmail: "billing@example.test", allowInsecure: true, logger: logger}
	service := &Service{emailService: es}
	if err = service.SendOperatorGrantNotice(OperatorGrantNotice{Recipient: "buyer@example.test", TenantName: "Relay Tenant", Kind: OperatorGrantNoticeEnded, EndsAt: time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC), PlanName: "Developer"}); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-delivered:
		if !strings.Contains(body, "Relay Tenant") || !strings.Contains(body, "Your FrameWorks arrangement has ended") {
			t.Fatalf("wrong grant message delivered: %s", body)
		}
	case err = <-serverErrors:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("configured isolated SMTP relay never received grant notice")
	}
	if !strings.Contains(logs.String(), "Email sent successfully") {
		t.Fatalf("the delivery was not logged: %s", logs.String())
	}
	if strings.Contains(logs.String(), "buyer@example.test") {
		t.Fatalf("a delivered email logged the customer's address: %s", logs.String())
	}
}

func TestFailedPaymentEmailDoesNotLogCustomerAddress(t *testing.T) {
	for _, status := range []string{"confirmed", "failed"} {
		t.Run(status, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			host, portText, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if err = listener.Close(); err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(portText)
			if err != nil {
				t.Fatal(err)
			}
			mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			if err != nil {
				t.Fatal(err)
			}
			defer mockDB.Close()
			mock.ExpectQuery(`SELECT billing_email`).
				WillReturnRows(sqlmock.NewRows([]string{"billing_email"}).AddRow("buyer@example.test"))

			var logs bytes.Buffer
			logger := logging.NewLogger()
			logger.SetOutput(&logs)
			service := &Service{db: mockDB, logger: logger, emailService: &EmailService{
				smtpHost: host, smtpPort: port, fromEmail: "billing@example.test", allowInsecure: true, logger: logger,
			}}
			service.sendTenantPaymentStatusEmail("11111111-1111-1111-1111-111111111111", "in_test", "stripe", status, 10, "eur")

			for _, want := range []string{"Failed to send email", "Failed to send payment"} {
				if !strings.Contains(logs.String(), want) {
					t.Fatalf("logs lack %q: %s", want, logs.String())
				}
			}
			if strings.Contains(logs.String(), "buyer@example.test") {
				t.Fatalf("a failed payment email logged the customer's address: %s", logs.String())
			}
		})
	}
}

// Stripe's hosted invoice page shows the invoice and takes payment, so its
// link belongs in the customer's email and never in a log.
func TestStripeActionRequiredDoesNotLogHostedInvoiceLink(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	mock.ExpectQuery(`stripe_customer_id`).WillReturnError(sql.ErrNoRows)

	var logs bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logs)
	service := &Service{db: mockDB, logger: logger}
	payload := StripeWebhookPayload{ID: "evt_action_required", Type: "invoice.payment_action_required"}
	payload.Data.Object = json.RawMessage(`{"id":"in_test","customer":"cus_test","hosted_invoice_url":"https://invoice.stripe.test/i/private-link"}`)
	if err = service.handleStripeInvoicePaymentActionRequired(payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "in_test") {
		t.Fatalf("the required action was not logged with its invoice: %s", logs.String())
	}
	if strings.Contains(logs.String(), "private-link") {
		t.Fatalf("the hosted invoice link was logged: %s", logs.String())
	}
}

func TestIsConfigured_AllSet(t *testing.T) {
	es := &EmailService{
		smtpHost:     "smtp.example.com",
		smtpUser:     "user",
		smtpPassword: "pass",
		fromEmail:    "noreply@example.com",
	}
	if !es.IsConfigured() {
		t.Fatal("expected configured when all fields set")
	}
}

func TestInvoiceEmailDisplaysFrozenTaxTotals(t *testing.T) {
	body, err := (&EmailService{}).renderTemplate("invoice_created", EmailData{InvoiceID: "INV-TAX", Amount: 121, Currency: "EUR", FX: EmailFX{Tax: &EmailTaxTotals{Net: "100.00", VAT: "21.00", Gross: "121.00"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"Net amount", "100.00 EUR", "VAT", "21.00 EUR", "Total including VAT", "121.00 EUR"} {
		if !strings.Contains(body, value) {
			t.Fatalf("invoice email missing %q", value)
		}
	}
}

func TestIsConfigured_MissingFields(t *testing.T) {
	tests := []struct {
		name string
		es   *EmailService
	}{
		{"missing host", &EmailService{smtpUser: "u", smtpPassword: "p", fromEmail: "f@f.com"}},
		{"missing user", &EmailService{smtpHost: "h", smtpPassword: "p", fromEmail: "f@f.com"}},
		{"missing password", &EmailService{smtpHost: "h", smtpUser: "u", fromEmail: "f@f.com"}},
		{"missing from", &EmailService{smtpHost: "h", smtpUser: "u", smtpPassword: "p"}},
		{"all empty", &EmailService{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.es.IsConfigured() {
				t.Fatal("expected not configured")
			}
		})
	}
}

// A grant that waives usage is not the beta waiver: the callout names who
// waived the usage instead of always crediting the beta.
func TestInvoiceCreatedWaiverCalloutNamesItsSource(t *testing.T) {
	es := &EmailService{}
	for _, platformWaiver := range []bool{false, true} {
		body, err := es.renderTemplate("invoice_created", EmailData{
			InvoiceID: "INV-WAIVED", Amount: 249, Currency: "EUR", DueDate: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC),
			UsageWaived: true, UsageWaiverLabel: pricing.WaiverLabel(platformWaiver), GrossMeteredAmount: 12.5,
		})
		if err != nil {
			t.Fatal(err)
		}
		mentionsBeta := strings.Contains(body, "during beta")
		if mentionsBeta != platformWaiver || !strings.Contains(body, pricing.WaiverLabel(platformWaiver)) {
			t.Fatalf("platform waiver %v: callout mentions beta=%v, want the label %q", platformWaiver, mentionsBeta, pricing.WaiverLabel(platformWaiver))
		}
	}
}

func TestRenderTemplate_InvoiceCreated(t *testing.T) {
	es := &EmailService{}
	data := EmailData{
		TenantName: "Acme Corp",
		InvoiceID:  "INV-001",
		Amount:     49.99,
		Currency:   "USD",
		DueDate:    time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC),
		LoginURL:   "https://app.example.com/login",
	}

	body, err := es.renderTemplate("invoice_created", data)
	if err != nil {
		t.Fatal(err)
	}

	expects := []string{
		"Acme Corp",
		"INV-001",
		"49.99",
		"USD",
		"March 15, 2026",
		"https://app.example.com/login",
	}
	for _, want := range expects {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
}

func TestRenderTemplates_StateEURTotalRateAndDateForNonEURAmounts(t *testing.T) {
	es := &EmailService{}
	paidAt := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
	usd := EmailData{
		TenantName: "Acme", InvoiceID: "INV-USD", Amount: 292.18, Currency: "USD",
		DueDate: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), PaidAt: &paidAt, PaymentMethod: "card",
		FX: NewEmailFX("USD", 24946, "1.1712000000", "2026-09-01"),
	}
	want := "249.46 EUR at 1.1712 USD per EUR (ECB reference rate of 2026-09-01)"
	for _, name := range []string{"invoice_created", "payment_success", "payment_failed", "payment_action_required", "overdue_reminder"} {
		body, err := es.renderTemplate(name, usd)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(body, "292.18 USD") || !strings.Contains(body, want) {
			t.Errorf("%s does not state the charged amount with its EUR amount, rate and date:\n%s", name, body)
		}
	}

	eur := usd
	eur.Currency = "EUR"
	eur.FX = NewEmailFX("EUR", 29218, "1", "2026-09-01")
	if eur.FX != (EmailFX{}) {
		t.Fatalf("EUR amounts must carry no FX statement, got %+v", eur.FX)
	}
	body, err := es.renderTemplate("invoice_created", eur)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "per EUR") {
		t.Errorf("EUR invoice must not state a conversion:\n%s", body)
	}
}

func TestRenderTemplate_UnknownTemplate(t *testing.T) {
	es := &EmailService{}
	_, err := es.renderTemplate("nonexistent", EmailData{})
	if err == nil {
		t.Fatal("expected error for unknown template")
	}
	if !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("error should mention template name: %v", err)
	}
}

func TestInvoiceCreatedRendersClusterGroupings(t *testing.T) {
	// Verify the email template contains all three cluster kinds with the
	// right badges, plus a $0.00 self-hosted line that's rendered as
	// "Included" rather than dropped. This is the customer-facing
	// presentation invariant.
	es := &EmailService{}
	lines := []EmailInvoiceLineItem{
		{
			Description: "Base subscription", Quantity: "1", UnitPrice: "49", Total: "49", Currency: "EUR",
			PricingSource: "tier", PricingLabel: "Subscription tier",
		},
		{
			Description: "Delivered minutes", ClusterID: "central-primary", ClusterName: "Platform EU",
			ClusterKind: "platform_official",
			Quantity:    "60000", Unit: "minute", DimensionLabel: "output codec: h264", UnitPrice: "0.00055", Total: "33.00", Currency: "EUR",
			PricingSource: "tier", PricingLabel: "Subscription tier",
		},
		{
			Description: "Delivered minutes", ClusterID: "self-edge-1", ClusterName: "My self-hosted",
			ClusterKind: "tenant_private",
			Quantity:    "12000", UnitPrice: "0", Total: "0", Currency: "EUR",
			PricingSource: "self_hosted", PricingLabel: "Self-hosted (no charge)", IsZeroPrice: true,
		},
		{
			Description: "Delivered minutes", ClusterID: "operator-eu-1", ClusterName: "Operator NL Edge",
			ClusterKind: "third_party_marketplace",
			Quantity:    "30000", UnitPrice: "0.0005", Total: "15.00", Currency: "EUR",
			PricingSource: "cluster_metered", PricingLabel: "Marketplace metered",
		},
	}

	data := EmailData{
		TenantName:     "Acme",
		InvoiceID:      "INV-3KIND",
		Amount:         97.90,
		Currency:       "EUR",
		DueDate:        time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		LoginURL:       "https://app.example.com/login",
		LineItems:      lines,
		LineItemGroups: groupEmailLineItems(lines),
	}

	body, err := es.renderTemplate("invoice_created", data)
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	wants := []string{
		"Platform EU",             // platform-official cluster name
		"My self-hosted",          // tenant_private cluster name
		"Operator NL Edge",        // marketplace cluster name
		"Self-hosted",             // self-hosted badge
		"Marketplace",             // marketplace badge
		"Subscription",            // tenant-scoped group label
		"Self-hosted (no charge)", // pricing label visible
		"Marketplace metered",     // marketplace pricing label
		"60000 minute",            // canonical quantity unit is explicit
		"output codec: h264",      // priced dimensions are explicit
		"Included",                // zero-price line shows "Included" not the $0.00 column
	}
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
}

func TestGroupEmailLineItems_OrdersByKindThenPlatformLast(t *testing.T) {
	lines := []EmailInvoiceLineItem{
		{Description: "marketplace usage", ClusterID: "m1", ClusterKind: "third_party_marketplace"},
		{Description: "self-hosted usage", ClusterID: "s1", ClusterKind: "tenant_private"},
		{Description: "platform usage", ClusterID: "p1", ClusterKind: "platform_official"},
		{Description: "base subscription"},
	}
	groups := groupEmailLineItems(lines)
	if len(groups) != 4 {
		t.Fatalf("expected 4 groups, got %d", len(groups))
	}
	if groups[0].ClusterKind != "platform_official" {
		t.Errorf("group 0 = %s, want platform_official", groups[0].ClusterKind)
	}
	if groups[1].ClusterKind != "tenant_private" {
		t.Errorf("group 1 = %s, want tenant_private", groups[1].ClusterKind)
	}
	if groups[2].ClusterKind != "third_party_marketplace" {
		t.Errorf("group 2 = %s, want third_party_marketplace", groups[2].ClusterKind)
	}
	if !groups[3].PlatformScoped {
		t.Errorf("last group must be PlatformScoped (base_subscription)")
	}
}

func TestRenderTemplate_PaymentSuccess(t *testing.T) {
	es := &EmailService{}
	now := time.Date(2026, 3, 10, 14, 30, 0, 0, time.UTC)
	data := EmailData{
		TenantName:    "Test Tenant",
		InvoiceID:     "INV-002",
		Amount:        100.00,
		Currency:      "EUR",
		PaidAt:        &now,
		PaymentMethod: "Credit Card",
		LoginURL:      "https://app.example.com/login",
	}

	body, err := es.renderTemplate("payment_success", data)
	if err != nil {
		t.Fatal(err)
	}

	expects := []string{
		"Test Tenant",
		"INV-002",
		"Credit Card",
		"Payment Confirmed",
	}
	for _, want := range expects {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
}

func TestRenderBillingTemplateUsesEmailBranding(t *testing.T) {
	es := &EmailService{}
	data := EmailData{TenantName: "Acme", Balance: -1, Currency: "EUR", LoginURL: "https://app.example.test/account/billing"}

	appconfigtest.Set(t, "WEBAPP_PUBLIC_URL", "https://app.example.test")
	body, err := es.renderBillingTemplate("account_suspended", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://app.example.test/", "frameworks-light-logomark.png", "support@frameworks.network"} {
		if !strings.Contains(body, want) {
			t.Errorf("default branding missing %q", want)
		}
	}

	appconfigtest.Set(t, "EMAIL_LOGO_URL", "https://cdn.example.test/logo.png")
	appconfigtest.Set(t, "SUPPORT_EMAIL", " help@example.test ")
	body, err = es.renderBillingTemplate("account_suspended", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://cdn.example.test/logo.png", "help@example.test"} {
		if !strings.Contains(body, want) {
			t.Errorf("configured branding missing %q", want)
		}
	}
	for _, unwanted := range []string{"frameworks-light-logomark.png", "support@frameworks.network"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("configured branding still renders default %q", unwanted)
		}
	}
}

// A grant-waived line shows its €0 total with the waiver label, not
// "Included": the usage was priced, then waived by the arrangement.
func TestInvoiceCreatedShowsGrantWaivedLineAsWaived(t *testing.T) {
	es := &EmailService{}
	lines := []EmailInvoiceLineItem{{
		Description: "Delivered minutes", ClusterID: "central-primary", ClusterName: "Platform EU",
		ClusterKind: "platform_official", Quantity: "120", Unit: "minute", UnitPrice: "0.05", Total: "0.00", Currency: "EUR",
		PricingSource: "grant_waived", PricingLabel: emailPricingLabel("grant_waived", "platform_official"), IsZeroPrice: true,
	}}
	body, err := es.renderTemplate("invoice_created", EmailData{
		TenantName: "Acme", InvoiceID: "INV-GRANT", Currency: "EUR", DueDate: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		LoginURL: "https://app.example.com/login", LineItems: lines, LineItemGroups: groupEmailLineItems(lines),
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(body, ">Included<") {
		t.Fatal("grant-waived line rendered as Included")
	}
	for _, want := range []string{"0.00 EUR", "Usage waived under your FrameWorks arrangement"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
}
