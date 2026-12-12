package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// errReversalOwnedBySettlement reports a reversal of a payment whose local
// rows a provider settlement still owns; the settlement was woken and applies
// it instead.
var errReversalOwnedBySettlement = errors.New("reversal belongs to a pending provider settlement")

// reversalTarget is the locked invoice payment or prepaid top-up a provider
// reversal moves money from.
type reversalTarget struct {
	paymentID, invoiceID, tenantID string
	pendingTopupID                 sql.NullString
	topup                          purserdb.GetPendingTopupForReversalRow
	paymentFX                      *fx.Record
	// reversedCents is how much of the payment is reversed now, in its
	// original currency, as the locked row stores it.
	reversedCents int64
}

// lockReversalTarget locks the invoice payment or top-up a provider payment
// id names. For Stripe the id is the PaymentIntent, for Mollie the payment.
func lockReversalTarget(ctx context.Context, queries *purserdb.Queries, in providerReversalInput) (reversalTarget, error) {
	var target reversalTarget
	var paymentCurrency string
	var paymentAmountCents int64
	payment, err := queries.GetInvoicePaymentForReversal(ctx, sql.NullString{String: in.providerPaymentID, Valid: true})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Maybe it was a prepaid top-up rather than an invoice payment.
		topup, topupErr := queries.GetPendingTopupForReversal(ctx, sql.NullString{String: in.providerPaymentID, Valid: true})
		if errors.Is(topupErr, sql.ErrNoRows) {
			owned, lookupErr := queries.HasRefundSettlementOwner(ctx, purserdb.HasRefundSettlementOwnerParams{Provider: in.provider, PaymentID: in.providerPaymentID})
			if lookupErr != nil {
				return target, lookupErr
			}
			if owned && (in.reversalType == "refund" || in.reversalType == "chargeback" || in.reversalType == "dispute") {
				if wakeErr := queries.WakeRefundSettlementOwner(ctx, purserdb.WakeRefundSettlementOwnerParams{Provider: in.provider, PaymentID: in.providerPaymentID}); wakeErr != nil {
					return target, wakeErr
				}
				return target, errReversalOwnedBySettlement
			}
			return target, fmt.Errorf("reversal %s references unknown provider payment %s: %w",
				in.providerReversalID, in.providerPaymentID, errWebhookMissingLocalReference)
		}
		if topupErr != nil {
			return target, fmt.Errorf("lookup topup for reversal: %w", topupErr)
		}
		target.topup = topup
		target.pendingTopupID = sql.NullString{String: topup.TopupID, Valid: true}
		target.tenantID, paymentCurrency, paymentAmountCents = topup.TenantID, topup.Currency, topup.AmountCents
		target.reversedCents = topup.RefundedAmountCents
		target.paymentFX, err = storedFXRecord(topup.OriginalAmountCents, topup.OriginalCurrency, topup.EurAmountCents, topup.FxUnitsPerEur, topup.FxSource, topup.FxReferenceDate)
	case err != nil:
		return target, fmt.Errorf("lookup payment for reversal: %w", err)
	default:
		target.paymentID, target.invoiceID, target.tenantID = payment.PaymentID, payment.InvoiceID, payment.TenantID
		paymentCurrency, paymentAmountCents = payment.Currency, payment.AmountCents
		target.reversedCents = payment.ReversedAmountCents
		target.paymentFX, err = storedFXRecord(payment.OriginalAmountCents, payment.OriginalCurrency, payment.EurAmountCents, payment.FxUnitsPerEur, payment.FxSource, payment.FxReferenceDate)
	}
	if err != nil {
		return target, fmt.Errorf("read payment FX fields for reversal: %w", err)
	}

	// Sanity: provider may report the reversal in a different currency
	// than the original payment. Refuse to reconcile rather than mixing.
	paymentCurrency = strings.TrimSpace(paymentCurrency)
	if paymentCurrency != "" && in.currency != "" && !strings.EqualFold(paymentCurrency, in.currency) {
		return target, fmt.Errorf("reversal currency %s != payment currency %s", in.currency, paymentCurrency)
	}
	if target.paymentFX == nil {
		if !strings.EqualFold(paymentCurrency, billing.LedgerCurrency) {
			return target, fmt.Errorf("reversal %s references a %s payment without FX fields; retry after the EUR ledger conversion", in.providerReversalID, paymentCurrency)
		}
		identity, identityErr := fx.RecordToEUR(paymentAmountCents, fx.Identity(time.Now()))
		if identityErr != nil {
			return target, identityErr
		}
		target.paymentFX = &identity
	}
	return target, nil
}

// PaymentReversalFlagReasons are the reasons a reversal is flagged for
// operators: a won dispute returned it, a refund failed, it exceeded what
// remained of the payment, or it reversed a payment a won dispute returned
// before.
var PaymentReversalFlagReasons = []string{"won_dispute", "refund_failed", "exceeds_payment", "after_won_dispute"}

// reversalReturn is how a provider gave back the money of a reversal: a won
// dispute reinstates it, a failed refund never paid it out.
type reversalReturn struct {
	// status is the reversal's terminal status once its money movement is undone.
	status string
	// flagReason labels purser_payment_reversals_flagged_total.
	flagReason string
	// balanceDescription and balanceReason describe the prepaid balance credit
	// that returns a top-up reversal's debit.
	balanceDescription, balanceReason string
}

var (
	disputeWon = reversalReturn{status: "reinstated", flagReason: "won_dispute",
		balanceDescription: "Dispute won: reversal returned", balanceReason: "dispute_won"}
	refundFailed = reversalReturn{status: "failed", flagReason: "refund_failed",
		balanceDescription: "Refund failed: reversal returned", balanceReason: "refund_failed"}
)

// countFlaggedReversal counts a reversal flagged for operator review; the
// PurserPaymentReversalFlagged alert fires on it.
func (s *Service) countFlaggedReversal(reason string) {
	if s.metrics != nil && s.metrics.PaymentReversalsFlagged != nil {
		s.metrics.PaymentReversalsFlagged.WithLabelValues(reason).Inc()
	}
}

// reinstateProviderReversal handles a won dispute returning the money of its
// withdrawal; see returnProviderReversal.
func (s *Service) reinstateProviderReversal(parentCtx context.Context, in providerReversalInput) error {
	return s.returnProviderReversal(parentCtx, in, disputeWon)
}

// returnProviderReversal handles a provider giving back the money of an
// earlier reversal: a won dispute, or a refund that failed after it was
// booked. The reversal's money movement is undone once: the invoice payment
// counts as paid again and the invoice is settled again when covered, or the
// prepaid balance gets the debit back. The reversal ends in outcome.status and
// stays flagged for operators. A return that arrives before the reversal's
// money-moving event records a terminal row, so the late event moves no money.
// A taxed prepaid advance issued a credit note when it was reversed; the
// returned money is invoiced again as a new advance with that credit note's
// net and VAT. A reversal whose credit note carries no tax amounts stays
// needs_review for operators. A failed refund also opens a refund_failed
// operator anomaly, since the customer never got the money back.
func (s *Service) returnProviderReversal(parentCtx context.Context, in providerReversalInput, outcome reversalReturn) error {
	in.currency = strings.ToUpper(strings.TrimSpace(in.currency))
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancel()
	flagged := ""
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		flagged = ""
		queries := purserdb.New(tx)
		target, err := lockReversalTarget(ctx, queries, in)
		if errors.Is(err, errReversalOwnedBySettlement) {
			return nil
		}
		if err != nil {
			return err
		}
		row, err := queries.LockProviderPaymentReversal(ctx, purserdb.LockProviderPaymentReversalParams{Provider: in.provider, ProviderReversalID: in.providerReversalID})
		if errors.Is(err, sql.ErrNoRows) {
			part, partErr := target.paymentFX.Part(min(in.amountCents, target.paymentFX.OriginalMinor), 0, 0)
			if partErr != nil {
				return fmt.Errorf("apportion returned reversal %s: %w", in.providerReversalID, partErr)
			}
			if insertErr := queries.InsertReturnedPaymentReversal(ctx, purserdb.InsertReturnedPaymentReversalParams{
				TenantID: target.tenantID, PaymentID: optionalSQLString(target.paymentID), PendingTopupID: target.pendingTopupID,
				InvoiceID: optionalSQLString(target.invoiceID), Provider: in.provider, ReversalType: in.reversalType,
				ProviderReversalID: in.providerReversalID, ProviderChargeID: optionalSQLString(in.providerChargeID),
				AmountCents: part.OriginalMinor, Currency: in.currency, Status: outcome.status, Reason: optionalSQLString(in.reason),
				EurAmountCents: part.EURMinor, FxUnitsPerEur: part.UnitsText(), FxSource: part.Source, FxReferenceDate: part.ReferenceDate,
			}); insertErr != nil {
				return fmt.Errorf("record returned reversal before its money movement: %w", insertErr)
			}
			flagged = outcome.status
			return s.recordRefundFailure(ctx, queries, target.tenantID, in, outcome, false)
		}
		if err != nil {
			return fmt.Errorf("lock reversal %s: %w", in.providerReversalID, err)
		}
		switch row.Status {
		case "pending":
			flagged = outcome.status
			if setErr := queries.SetPaymentReversalReviewStatus(ctx, purserdb.SetPaymentReversalReviewStatusParams{Status: outcome.status, ReversalID: row.ID}); setErr != nil {
				return setErr
			}
			return s.recordRefundFailure(ctx, queries, target.tenantID, in, outcome, false)
		case "succeeded":
		default:
			// Already reinstated, failed, or left for operators: a replay.
			return nil
		}

		status := outcome.status
		if row.AmountCents > 0 {
			switch {
			case row.InvoiceID != "" && row.PaymentID != "":
				if undoErr := undoInvoicePaymentReversalTx(ctx, queries, row); undoErr != nil {
					return undoErr
				}
			case row.PendingTopupID != "":
				undone, undoErr := undoPrepaidTopupReversalTx(ctx, tx, target, row, in.providerPaymentID, outcome)
				if undoErr != nil {
					return undoErr
				}
				if !undone {
					status = "needs_review"
				}
			}
		}
		flagged = status
		if setErr := queries.SetPaymentReversalReviewStatus(ctx, purserdb.SetPaymentReversalReviewStatusParams{Status: status, ReversalID: row.ID}); setErr != nil {
			return setErr
		}
		return s.recordRefundFailure(ctx, queries, target.tenantID, in, outcome, row.AmountCents > 0)
	})
	if err != nil {
		return err
	}
	if flagged != "" {
		s.countFlaggedReversal(outcome.flagReason)
		s.logger.WithFields(logging.Fields{
			"provider":             in.provider,
			"provider_reversal_id": in.providerReversalID,
			"reason":               outcome.flagReason,
			"status":               flagged,
		}).Warn("Provider returned a reversed payment; reversal flagged for operator review")
	}
	return nil
}

// recordRefundFailure opens the refund_failed operator anomaly for a failed
// refund; other returns record none. returnedMoney says whether Purser had
// booked the refund under its own id and has now undone it. Without that, a
// Mollie refund total recorded under an earlier cumulative key may still
// count the refund, so the text does not claim nothing was booked. An
// operator's full cash refund of an invoice keeps the invoice and its refund
// record refunded, so the text names those records instead of a returned
// payment.
func (s *Service) recordRefundFailure(ctx context.Context, queries *purserdb.Queries, tenantID string, in providerReversalInput, outcome reversalReturn, returnedMoney bool) error {
	if outcome != refundFailed {
		return nil
	}
	detail := "Provider refund failed, so the customer did not get this refund. Purser had not booked it under its own refund ID and moved no money for it; a refund total recorded under an earlier Mollie key may still count it against the payment. Check the payment, then retry or settle the refund with the customer."
	if returnedMoney {
		detail = "Provider refund failed after Purser booked it; the invoice payment or prepaid credit it took was returned. Retry or settle the refund with the customer."
	}
	evidenceFields := map[string]any{
		"provider_payment_id": in.providerPaymentID,
		"provider_charge_id":  in.providerChargeID,
		"failure_reason":      in.reason,
		"returned_money":      returnedMoney,
	}
	operatorRefund, err := queries.GetSucceededOperatorInvoiceRefundByProviderRefund(ctx, purserdb.GetSucceededOperatorInvoiceRefundByProviderRefundParams{
		TenantID: tenantID, Provider: in.provider, ProviderPaymentID: in.providerPaymentID, ProviderRefundID: in.providerReversalID,
	})
	switch {
	case err == nil:
		detail = "Operator invoice refund failed: the customer did not receive the cash, but the invoice and its operator refund record still show refunded. Retry the refund with the customer, or reconcile the invoice and its refund record."
		evidenceFields["operator_invoice_refund_id"] = operatorRefund.ID
		evidenceFields["invoice_id"] = operatorRefund.InvoiceID
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("look up the operator invoice refund of %s: %w", in.providerReversalID, err)
	}
	evidence, err := json.Marshal(evidenceFields)
	if err != nil {
		return fmt.Errorf("encode refund failure evidence: %w", err)
	}
	if err = queries.RecordProviderRefundFailedAnomaly(ctx, purserdb.RecordProviderRefundFailedAnomalyParams{
		TenantID: tenantID, Provider: in.provider, ProviderReversalID: in.providerReversalID,
		AmountCents: in.amountCents, Currency: in.currency, Detail: detail, EvidenceJson: evidence,
	}); err != nil {
		return fmt.Errorf("open refund failure anomaly: %w", err)
	}
	return nil
}

// undoInvoicePaymentReversalTx takes a reinstated reversal back out of the
// payment's and invoice's reversed amounts and settles the invoice again when
// its confirmed payments cover it. Each operator credit clawback the reversal
// booked is cancelled by an adjustment, and an accrual it fully clawed back gets
// its earlier status again, or held when the clawback did not record it. The
// reversal is flagged for operators.
func undoInvoicePaymentReversalTx(ctx context.Context, queries *purserdb.Queries, row purserdb.LockProviderPaymentReversalRow) error {
	if err := queries.AddBillingPaymentReversedAmount(ctx, purserdb.AddBillingPaymentReversedAmountParams{
		AmountCents: -row.AmountCents, PaymentID: row.PaymentID,
	}); err != nil {
		return fmt.Errorf("return reversed_amount_cents: %w", err)
	}
	if err := queries.AddBillingInvoiceReversedAmount(ctx, purserdb.AddBillingInvoiceReversedAmountParams{
		AmountCents: -row.AmountCents, InvoiceID: row.InvoiceID,
	}); err != nil {
		return fmt.Errorf("return invoice reversed_paid_cents: %w", err)
	}
	if _, err := queries.MarkFullySettledBillingInvoicePaid(ctx, purserdb.MarkFullySettledBillingInvoicePaidParams{
		InvoiceID: row.InvoiceID, PaidAt: sql.NullTime{Time: time.Now(), Valid: true},
	}); err != nil {
		return fmt.Errorf("settle invoice after reinstatement: %w", err)
	}
	if _, err := queries.ReturnOperatorCreditClawbacks(ctx, row.ID); err != nil {
		return fmt.Errorf("return operator credit clawbacks: %w", err)
	}
	if _, err := queries.RestoreReturnedOperatorAccruals(ctx, row.ID); err != nil {
		return fmt.Errorf("restore clawed-back operator accruals: %w", err)
	}
	return nil
}

// undoPrepaidTopupReversalTx returns a reinstated top-up reversal: the refunded
// amount drops and a balance debit the reversal wrote is credited back. A
// taxed advance's reversal issued a credit note that cancelled that part of
// the supply; issued documents are immutable, so the returned money is
// invoiced again as a new advance with the credit note's net and VAT. It
// reports false, changing nothing, when that credit note has no tax amounts to
// issue again.
func undoPrepaidTopupReversalTx(ctx context.Context, tx *sql.Tx, target reversalTarget, row purserdb.LockProviderPaymentReversalRow, paymentReference string, outcome reversalReturn) (bool, error) {
	queries := purserdb.New(tx)
	debit, err := queries.GetPaymentReversalDebit(ctx, purserdb.GetPaymentReversalDebitParams{TenantID: target.tenantID, ReversalID: row.ID})
	debited := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read reversal debit: %w", err)
	}
	var advance *returnedAdvance
	if debited && target.topup.NetEurCents.Valid {
		advance, err = returnedAdvanceForReversal(ctx, queries, target, row)
		if err != nil || advance == nil {
			return false, err
		}
		if -debit.AmountCents != advance.assessment.Net {
			return false, nil
		}
	}
	if _, refundErr := queries.AddPendingTopupRefundedAmount(ctx, purserdb.AddPendingTopupRefundedAmountParams{
		AmountCents: -row.AmountCents, TopupID: row.PendingTopupID,
	}); refundErr != nil {
		return false, fmt.Errorf("return pending_topups refunded_amount_cents: %w", refundErr)
	}
	if !debited {
		return true, nil
	}
	credit := -debit.AmountCents
	creditID, err := queries.InsertPaymentReversalReinstatementCredit(ctx, purserdb.InsertPaymentReversalReinstatementCreditParams{
		TenantID: target.tenantID, AmountCents: credit, Currency: billing.LedgerCurrency, ReversalID: row.ID, DebitID: debit.ID,
		Description: outcome.balanceDescription, Reason: outcome.balanceReason,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("record reinstated balance credit: %w", err)
	}
	balance, err := queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
		AmountCents: credit, TenantID: target.tenantID, Currency: billing.LedgerCurrency,
	})
	if err != nil {
		return false, fmt.Errorf("credit prepaid balance: %w", err)
	}
	if advance != nil {
		if _, _, err = issueFundedAdvanceInvoiceTx(ctx, tx, target.tenantID, "payment_reversal_returned", row.ID, paymentReference,
			advance.assessment, advance.cash, advance.assessment.TaxPoint, balance-credit, creditID); err != nil {
			return false, fmt.Errorf("issue the returned advance again: %w", err)
		}
	}
	return true, nil
}

// returnedAdvance is the advance a returned reversal of a taxed top-up is
// invoiced again for.
type returnedAdvance struct {
	assessment invoiceTaxAssessment
	cash       fx.Record
}

// returnedAdvanceForReversal values the advance to issue again from the credit
// note the reversal issued: the same net, VAT and document amounts, at the top-up's
// own tax decision and rate, with today as the tax point. It returns nil when
// the credit note carries no frozen tax amounts.
func returnedAdvanceForReversal(ctx context.Context, queries *purserdb.Queries, target reversalTarget, row purserdb.LockProviderPaymentReversalRow) (*returnedAdvance, error) {
	note, err := queries.GetPaymentReversalCreditNote(ctx, purserdb.GetPaymentReversalCreditNoteParams{TenantID: target.tenantID, ReversalID: row.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the reversal's credit note: %w", err)
	}
	if !note.NetEurCents.Valid || !note.VatEurCents.Valid || !note.GrossEurCents.Valid ||
		!note.DocumentNetMinor.Valid || !note.DocumentVatMinor.Valid || !note.DocumentGrossMinor.Valid || note.NetEurCents.Int64 <= 0 {
		return nil, nil
	}
	var assessment invoiceTaxAssessment
	if err = json.Unmarshal(target.topup.TaxAssessment, &assessment); err != nil {
		return nil, fmt.Errorf("decode retained top-up tax: %w", err)
	}
	if assessment.Advance == nil {
		return nil, nil
	}
	assessment.Advances = nil
	assessment.Net, assessment.VAT, assessment.Gross = note.NetEurCents.Int64, note.VatEurCents.Int64, note.GrossEurCents.Int64
	assessment.Advance = &AdvanceMoney{
		NetOriginal: note.DocumentNetMinor.Int64, VATOriginal: note.DocumentVatMinor.Int64, GrossOriginal: note.DocumentGrossMinor.Int64,
		NetEUR: assessment.Net, VATEUR: assessment.VAT, GrossEUR: assessment.Gross,
		Currency: strings.ToUpper(strings.TrimSpace(note.Currency)), RateBPS: assessment.Advance.RateBPS,
	}
	assessment.TaxPoint = time.Now().UTC()
	cash := fx.Record{
		OriginalMinor: note.DocumentGrossMinor.Int64, OriginalCurrency: assessment.Advance.Currency, EURMinor: assessment.Gross,
		UnitsPerEUR: target.paymentFX.UnitsPerEUR, Source: target.paymentFX.Source, ReferenceDate: target.paymentFX.ReferenceDate,
	}
	return &returnedAdvance{assessment: assessment, cash: cash}, nil
}

// ListPaymentReversalsNeedingReview lists the reversals flagged for operators,
// across tenants or for one tenant, newest first.
func (s *Service) ListPaymentReversalsNeedingReview(ctx context.Context, tenantID string, limit int32) ([]purserdb.ListPaymentReversalsNeedingReviewRow, error) {
	return purserdb.New(s.db).ListPaymentReversalsNeedingReview(ctx, purserdb.ListPaymentReversalsNeedingReviewParams{TenantID: tenantID, RowLimit: limit})
}
