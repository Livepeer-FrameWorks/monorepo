package handlers

import (
	"fmt"
	"html/template"

	"frameworks/api_billing/internal/appconfig"

	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
)

type billingEmailMeta struct {
	Preheader string
	Eyebrow   string
	Title     string
}

var billingEmailMetaByName = map[string]billingEmailMeta{
	"prepaid_payment_grace":  {Preheader: "Top up to keep paid broadcasting and recording available.", Eyebrow: "Prepaid balance", Title: "Payment grace is active"},
	"prepaid_low_balance":    {Preheader: "Your prepaid balance is running low.", Eyebrow: "Prepaid balance", Title: "Top up before your balance runs out"},
	"prepaid_media_recovery": {Preheader: "Your account has returned to Free limits.", Eyebrow: "Media recovery", Title: "Review your stored recordings"},

	"invoice_created": {
		Preheader: "A new FrameWorks invoice is ready to review.",
		Eyebrow:   "Billing",
		Title:     "Your new invoice is ready",
	},
	"prepaid_statement": {
		Preheader: "Your FrameWorks prepaid statement. Nothing to pay: your prepaid balance already covered this usage.",
		Eyebrow:   "Prepaid statement",
		Title:     "Your prepaid statement. Nothing to pay",
	},
	"payment_success": {
		Preheader: "Your FrameWorks payment was confirmed.",
		Eyebrow:   "Payment received",
		Title:     "Payment Confirmed",
	},
	"payment_failed": {
		Preheader: "We could not process your FrameWorks payment.",
		Eyebrow:   "Payment issue",
		Title:     "Payment failed",
	},
	"payment_action_required": {
		Preheader: "Your bank needs extra confirmation to complete this payment.",
		Eyebrow:   "Action required",
		Title:     "Confirm your payment",
	},
	"overdue_reminder": {
		Preheader: "A FrameWorks invoice is overdue.",
		Eyebrow:   "Payment reminder",
		Title:     "Your invoice is overdue",
	},
	"verification_reminder": {
		Preheader: "Your streams are working, but only you can watch them.",
		Eyebrow:   "Account setup",
		Title:     "Verify your account to go public",
	},
	"account_suspended": {
		Preheader: "Your FrameWorks account needs a balance top-up.",
		Eyebrow:   "Account notice",
		Title:     "Account suspended",
	},
	"payment_grace_started": {
		Preheader: "Your plan keeps running while you update your payment details.",
		Eyebrow:   "Billing notice",
		Title:     "We could not collect your payment",
	},
	"moved_to_free": {
		Preheader: "Your streams keep running on the Free plan.",
		Eyebrow:   "Billing notice",
		Title:     "Your account moved to Free",
	},
	"cancellation_moved_to_free": {
		Preheader: "Your cancellation is complete.",
		Eyebrow:   "Billing notice",
		Title:     "Your subscription has ended",
	},
	"operator_grant_ending": {
		Preheader: "Your arrangement with FrameWorks ends in a few days.",
		Eyebrow:   "Billing notice",
		Title:     "Your arrangement ends soon",
	},
	"operator_grant_ended": {
		Preheader: "Your account is now on its regular plan.",
		Eyebrow:   "Billing notice",
		Title:     "Your arrangement has ended",
	},
}

var billingEmailTemplates = map[string]string{
	"prepaid_low_balance":    `<p>Your prepaid balance is EUR {{printf "%.2f" .Balance}}. Top up before it runs out to avoid restrictions. The balance page shows your current usage and estimated runway.</p>{{template "action" (action .LoginURL "Top up balance")}}`,
	"prepaid_payment_grace":  `<p>Your prepaid balance has run out. Paid broadcasts and recording remain available until {{.DueDate.UTC.Format "January 2, 2006 15:04 UTC"}} or the episode's EUR {{printf "%.2f" .Amount}} credit ceiling is used, whichever comes first.</p><p>Usage continues at PAYG rates and remains payable. The balance page shows the current remaining allowance. Top up to continue funded service. If grace ends, eligible accounts return to Free limits; existing paid usage is retained. If that change is temporarily unavailable, existing broadcasts continue while new paid work is blocked. The existing below-minus-EUR-10 settled-balance suspension threshold still applies.</p>{{template "action" (action .LoginURL "Review balance and top up")}}`,
	"prepaid_media_recovery": `<p>Your account has returned to Free limits. Existing paid media has a recovery window until {{.DueDate.UTC.Format "January 2, 2006 15:04 UTC"}}. Existing recording expiry dates still apply.</p><p>Top up to restore paid storage, or export and remove excess media. Excess storage blocks new recordings and uploads. Previous unpaid usage is retained.</p>{{template "action" (action .LoginURL "Review recovery and top up")}}`,

	"payment_grace_started": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">Your payment provider stopped collecting for your FrameWorks subscription. Your plan and your streams keep running until {{.DueDate.UTC.Format "January 2, 2006"}}.</p>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">Set up payment again before that date to stay on your plan. Otherwise your account moves to the Free plan and you receive a final invoice for your usage up to the move.</p>
{{template "action" (action .LoginURL "Update payment")}}`,

	"moved_to_free": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">We could not restore payment for your subscription, so your account has moved to the Free plan. Your streams keep running within the Free plan's limits.</p>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">A final invoice covers your usage up to the move. Any unpaid invoices need settling before you can choose a paid plan again.</p>
{{template "action" (action .LoginURL "Go to billing")}}`,

	"cancellation_moved_to_free": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">Your cancellation is complete and your account is now on the Free plan. Your streams keep running within the Free plan's limits.</p>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">A final invoice covers any usage in your last period. You can return to a paid plan at any time.</p>
{{template "action" (action .LoginURL "Go to billing")}}`,

	"operator_grant_ending": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">The arrangement FrameWorks set up for your account, such as a trial, ends on {{.DueDate.UTC.Format "January 2, 2006"}}.</p>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">From then on your account is on the {{.PlanName}} plan at its regular price and limits. Check your plan and billing details before that date so your streams are not interrupted.</p>
{{template "action" (action .LoginURL "Review billing")}}`,

	"operator_grant_ended": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">The arrangement FrameWorks set up for your account ended on {{.DueDate.UTC.Format "January 2, 2006"}}.</p>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">Your account is now on the {{.PlanName}} plan at its regular price and limits.</p>
{{template "action" (action .LoginURL "Go to billing")}}`,

	"invoice_created": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">A new invoice has been generated for your FrameWorks account.</p>
<table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="width:100%; margin:20px 0; border-collapse:collapse; background:#eef5f8; border-left:3px solid #0f4b6e;">
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #ccdde5;">Invoice</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; font-weight:bold; border-bottom:1px solid #ccdde5;">{{.InvoiceID}}</td></tr>
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #ccdde5;">Amount</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; font-weight:bold; border-bottom:1px solid #ccdde5;">{{money .Amount}} {{.Currency}}</td></tr>
  {{if .FX.UnitsPerEUR}}<tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #ccdde5;">EUR total</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; font-weight:bold; border-bottom:1px solid #ccdde5;">{{.FX.EURAmount}} EUR at {{.FX.UnitsPerEUR}} {{.Currency}} per EUR (ECB reference rate of {{.FX.ReferenceDate}})</td></tr>{{end}}
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px;">Due date</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; font-weight:bold;">{{.DueDate.Format "January 2, 2006"}}</td></tr>
</table>
{{if .FX.Tax}}<table role="presentation" style="width:100%; margin:16px 0; border-collapse:collapse; font-size:14px;">
<tr><td>Net amount</td><td align="right">{{.FX.Tax.Net}} EUR</td></tr>
<tr><td>VAT</td><td align="right">{{.FX.Tax.VAT}} EUR</td></tr>
<tr><td>Total including VAT</td><td align="right">{{.FX.Tax.Gross}} EUR</td></tr>
</table>{{if .FX.Tax.Wording}}<p>{{.FX.Tax.Wording}}</p>{{end}}{{end}}
{{if .UsageWaived}}<div style="margin:20px 0; padding:13px 15px; border-left:3px solid #2f7d69; background:#edf8f4; color:#295f52; font-size:14px; line-height:21px;"><strong>{{.UsageWaiverLabel}}.</strong><br>Metered usage would have cost {{money .GrossMeteredAmount}} EUR. Your metered total is 0.00 EUR.</div>{{end}}
{{if .LineItemGroups}}
<h2 style="margin:28px 0 12px; color:#24283b; font-size:18px; line-height:24px;">Charges</h2>
{{range .LineItemGroups}}
<h3 style="margin:20px 0 8px; color:#24283b; font-size:15px; line-height:21px;">{{if .ClusterName}}{{.ClusterName}}{{else}}Cluster {{.ClusterID}}{{end}}{{if eq .ClusterKind "tenant_private"}} <span style="color:#2f7d69; font-size:12px;">· Self-hosted</span>{{end}}{{if eq .ClusterKind "third_party_marketplace"}} <span style="color:#0f4b6e; font-size:12px;">· Marketplace</span>{{end}}{{if eq .ClusterKind "platform_official"}} <span style="color:#0f4b6e; font-size:12px;">· Platform</span>{{end}}</h3>
<table width="100%" cellspacing="0" cellpadding="0" border="0" style="width:100%; border-collapse:collapse; margin-bottom:14px; font-size:13px;">
  <tr style="background:#eef5f8;"><th align="left" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Item</th><th align="right" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Quantity</th><th align="right" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Unit price</th><th align="right" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Total</th></tr>
  {{range .Lines}}<tr>
    <td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Description}}{{if .DimensionLabel}}<div style="color:#667085; font-size:11px; line-height:16px;">{{.DimensionLabel}}</div>{{end}}{{if .PricingLabel}}<div style="color:#667085; font-size:11px; line-height:16px;">{{.PricingLabel}}</div>{{end}}</td>
    <td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Quantity}}{{if .Unit}} {{.Unit}}{{end}}</td>
    <td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.UnitPrice}} {{.Currency}}</td>
    <td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{if and .IsZeroPrice (ne .PricingSource "beta_free") (ne .PricingSource "grant_waived")}}<span style="color:#2f7d69; font-weight:bold;">Included</span>{{else}}{{.Total}} {{.Currency}}{{end}}</td>
  </tr>{{end}}
</table>
{{end}}{{end}}
<p style="margin:20px 0 0; color:#24283b; font-size:15px; line-height:23px;">{{if .PaymentRequired}}Open the invoice to choose a payment method and pay the outstanding balance.{{else}}No payment is required. You can still review the invoice details.{{end}}</p>
{{template "action" (action .LoginURL (ifText .PaymentRequired "View and pay invoice" "View invoice"))}}`,

	"prepaid_statement": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">{{if .Statement.ClosesPrepaidPhase}}Your account moved to postpaid billing. This is the closing statement of your prepaid balance{{else}}This is the statement of your prepaid balance{{end}} for {{.Statement.PeriodStart.Format "January 2, 2006"}} to {{.Statement.PeriodEnd.Format "January 2, 2006"}}. It is not a bill: your usage was paid from your prepaid balance as it happened, and there is nothing to pay.</p>
<table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="width:100%; margin:20px 0; border-collapse:collapse; background:#edf8f4; border-left:3px solid #2f7d69;">
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #cfe6de;">Statement</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; font-weight:bold; border-bottom:1px solid #cfe6de;">{{.Statement.Number}}</td></tr>
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #cfe6de;">Usage at rated prices</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; border-bottom:1px solid #cfe6de;">{{.Statement.RatedUsage}} EUR</td></tr>
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #cfe6de;">Paid from your prepaid balance for this usage</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; border-bottom:1px solid #cfe6de;">{{.Statement.PaidFromBalance}} EUR</td></tr>
  {{if .Statement.HasPeriodFees}}<tr><td style="padding:12px 15px; color:#667085; font-size:13px; border-bottom:1px solid #cfe6de;">Monthly fees charged to your prepaid balance</td><td align="right" style="padding:12px 15px; color:#24283b; font-size:14px; border-bottom:1px solid #cfe6de;">{{.Statement.PeriodFees}} EUR</td></tr>{{end}}
  <tr><td style="padding:12px 15px; color:#667085; font-size:13px;">Amount due</td><td align="right" style="padding:12px 15px; color:#2f7d69; font-size:14px; font-weight:bold;">0.00 EUR, nothing to pay</td></tr>
</table>
<h2 style="margin:28px 0 12px; color:#24283b; font-size:18px; line-height:24px;">Prepaid balance</h2>
<table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="width:100%; border-collapse:collapse; margin-bottom:14px; font-size:13px;">
  <tr><td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">Balance at the start of the period</td><td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Statement.OpeningBalance}} EUR</td></tr>
  <tr><td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">Top-ups ({{.Statement.TopupCount}})</td><td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">+{{.Statement.Topups}} EUR</td></tr>
  <tr><td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">Usage deducted during the period</td><td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">-{{.Statement.UsagePosted}} EUR</td></tr>
  {{if .Statement.HasOtherMovements}}<tr><td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">Other balance changes</td><td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Statement.OtherMovements}} EUR</td></tr>{{end}}
  <tr><td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">Balance at the end of the period</td><td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Statement.PeriodEndBalance}} EUR</td></tr>
  {{if .Statement.HasPeriodFees}}<tr><td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">Balance after this statement's monthly fees</td><td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Statement.ClosingBalance}} EUR</td></tr>{{end}}
</table>
{{if .LineItemGroups}}
<h2 style="margin:28px 0 12px; color:#24283b; font-size:18px; line-height:24px;">Usage in this period</h2>
{{range .LineItemGroups}}
<h3 style="margin:20px 0 8px; color:#24283b; font-size:15px; line-height:21px;">{{if .ClusterName}}{{.ClusterName}}{{else}}Cluster {{.ClusterID}}{{end}}</h3>
<table width="100%" cellspacing="0" cellpadding="0" border="0" style="width:100%; border-collapse:collapse; margin-bottom:14px; font-size:13px;">
  <tr style="background:#eef5f8;"><th align="left" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Item</th><th align="right" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Quantity</th><th align="right" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Unit price</th><th align="right" style="padding:9px 8px; color:#3d4a68; border-bottom:1px solid #ccdde5;">Rated</th></tr>
  {{range .Lines}}<tr>
    <td style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Description}}{{if .DimensionLabel}}<div style="color:#667085; font-size:11px; line-height:16px;">{{.DimensionLabel}}</div>{{end}}{{if .PricingLabel}}<div style="color:#667085; font-size:11px; line-height:16px;">{{.PricingLabel}}</div>{{end}}</td>
    <td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Quantity}}{{if .Unit}} {{.Unit}}{{end}}</td>
    <td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.UnitPrice}} {{.Currency}}</td>
    <td align="right" style="padding:9px 8px; color:#24283b; border-bottom:1px solid #e7edf0;">{{.Total}} {{.Currency}}</td>
  </tr>{{end}}
</table>
{{end}}{{end}}
<p style="margin:20px 0 0; color:#24283b; font-size:15px; line-height:23px;">No payment is required. The statement is kept with your billing documents.</p>
{{template "action" (action .LoginURL "View billing documents")}}`,

	"payment_success": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">We've received your payment. Thank you.</p>
<div style="margin:20px 0; padding:13px 15px; border-left:3px solid #2f7d69; background:#edf8f4; color:#295f52; font-size:14px; line-height:22px;"><strong>Invoice {{.InvoiceID}}</strong><br>Amount paid: {{money .Amount}} {{.Currency}}{{if .FX.UnitsPerEUR}}<br>EUR applied: {{.FX.EURAmount}} EUR at {{.FX.UnitsPerEUR}} {{.Currency}} per EUR (ECB reference rate of {{.FX.ReferenceDate}}){{end}}<br>Payment method: {{.PaymentMethod}}{{if .PaidAt}}<br>Payment date: {{.PaidAt.Format "January 2, 2006 at 3:04 PM"}}{{end}}</div>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">Your account is up to date and services remain active.</p>
{{template "action" (action .LoginURL "View billing")}}`,

	"payment_failed": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">We were unable to process your payment.</p>
<div style="margin:20px 0; padding:13px 15px; border-left:3px solid #b74242; background:#fff1f1; color:#7c3030; font-size:14px; line-height:22px;"><strong>Invoice {{.InvoiceID}}</strong><br>Amount: {{money .Amount}} {{.Currency}}{{if .FX.UnitsPerEUR}}<br>EUR amount: {{.FX.EURAmount}} EUR at {{.FX.UnitsPerEUR}} {{.Currency}} per EUR (ECB reference rate of {{.FX.ReferenceDate}}){{end}}<br>Payment method: {{.PaymentMethod}}</div>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">Check your payment method and try again. Contact your bank if the issue continues.</p>
{{template "action" (action .LoginURL "Retry payment")}}`,

	"payment_action_required": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">Your bank requires extra confirmation before we can complete this payment.</p>
<div style="margin:20px 0; padding:13px 15px; border-left:3px solid #a66b16; background:#fff8e8; color:#6f4a16; font-size:14px; line-height:22px;"><strong>Invoice {{.InvoiceID}}</strong><br>Amount: {{money .Amount}} {{.Currency}}{{if .FX.UnitsPerEUR}}<br>EUR amount: {{.FX.EURAmount}} EUR at {{.FX.UnitsPerEUR}} {{.Currency}} per EUR (ECB reference rate of {{.FX.ReferenceDate}}){{end}}</div>
{{template "action" (action .ActionURL "Confirm payment")}}
<p style="margin:0; color:#667085; font-size:13px; line-height:20px;">If you did not initiate this payment, contact the FrameWorks support team.</p>`,

	"overdue_reminder": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">This is a reminder that the following invoice is overdue.</p>
<div style="margin:20px 0; padding:13px 15px; border-left:3px solid #a66b16; background:#fff8e8; color:#6f4a16; font-size:14px; line-height:22px;"><strong>Invoice {{.InvoiceID}}</strong><br>Amount due: {{money .Amount}} {{.Currency}}{{if .FX.UnitsPerEUR}}<br>Invoice EUR total: {{.FX.EURAmount}} EUR at {{.FX.UnitsPerEUR}} {{.Currency}} per EUR (ECB reference rate of {{.FX.ReferenceDate}}){{end}}<br>Overdue by {{.DaysPastDue}} days</div>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">Please make payment to avoid service interruption.</p>
{{template "action" (action .LoginURL "Pay now")}}`,

	"verification_reminder": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">Your streams work, but only you can watch them until you verify: in your dashboard they play as a preview, and viewers of your public links see that the stream isn't public yet.</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">Add a card (no charge) or top up any amount to turn on public playback, restreaming, video imports from a URL and the full free tier. We only charge if you upgrade or choose pay-as-you-go. One free account per card. This keeps free streaming available by stopping abuse.</p>
{{template "action" (action .LoginURL "Verify now")}}`,

	"account_suspended": `
<p style="margin:0 0 16px; color:#24283b; font-size:15px; line-height:23px;">{{if .TenantName}}Hello {{.TenantName}},{{else}}Hello,{{end}}</p>
<p style="margin:0 0 18px; color:#24283b; font-size:15px; line-height:23px;">Your account has been suspended because its prepaid balance is negative.</p>
<div style="margin:20px 0; padding:13px 15px; border-left:3px solid #b74242; background:#fff1f1; color:#7c3030; font-size:14px; line-height:22px;"><strong>Current balance</strong><br>{{money .Balance}} {{.Currency}}</div>
<p style="margin:0; color:#24283b; font-size:15px; line-height:23px;">Top up the balance to restore access and continue creating resources.</p>
{{template "action" (action .LoginURL "Go to billing")}}
<p style="margin:0; color:#667085; font-size:13px; line-height:20px;">If you believe this is a mistake, contact the FrameWorks support team.</p>`,
}

func (es *EmailService) renderBillingTemplate(templateName string, data EmailData) (string, error) {
	contentTemplate, exists := billingEmailTemplates[templateName]
	if !exists {
		return "", fmt.Errorf("template %s not found", templateName)
	}
	meta := billingEmailMetaByName[templateName]
	funcs := template.FuncMap{
		"action": func(actionURL, label string) emailpkg.Action {
			return emailpkg.Action{URL: actionURL, Label: label}
		},
		"ifText": func(condition bool, whenTrue, whenFalse string) string {
			if condition {
				return whenTrue
			}
			return whenFalse
		},
		"money": func(amount float64) string {
			return fmt.Sprintf("%.2f", amount)
		},
	}
	rt := appconfig.Runtime()
	return emailpkg.RenderLayout(emailpkg.LayoutData{
		LogoURL:      rt.Logo(),
		Preheader:    meta.Preheader,
		Eyebrow:      meta.Eyebrow,
		Title:        meta.Title,
		SupportEmail: rt.Support(),
		Content:      data,
	}, contentTemplate, funcs)
}
