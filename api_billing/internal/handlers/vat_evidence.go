package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/database/purserdb"
	billingtax "frameworks/api_billing/internal/tax"
)

// vatEvidence is what the VAT service answered about one claim before the
// transaction that issues a document. The transaction assesses tax from the
// stored evidence and this answer, so it never waits for the service while it
// holds the tenant's subscription and balance rows.
type vatEvidence struct {
	// vatHash identifies the claim asked about; empty when stored evidence or
	// the tax policy needed no answer.
	vatHash      string
	verification vatVerification
	err          error
}

// errVATEvidenceMissing means the claim a document needs is not the one asked
// about before its transaction: the billing details changed or the stored
// evidence expired in between. The caller asks again and retries.
var errVATEvidenceMissing = errors.New("the VAT evidence of the billing details changed while the document was prepared")

// answerFor is the answer about a claim, or errVATEvidenceMissing.
func (e *vatEvidence) answerFor(vatHash string) (vatVerification, error) {
	if e.vatHash != vatHash {
		return vatVerification{}, errVATEvidenceMissing
	}
	return e.verification, e.err
}

// vatClaimKey splits a claim into the VAT service's country code and number
// and the hash its stored evidence is kept under.
func vatClaimKey(country, vat string) (viesCountry, number, hash string, err error) {
	canonical, err := billingtax.CanonicalVATNumber(country, vat)
	if err != nil {
		return "", "", "", err
	}
	viesCountry = billingtax.VIESCountryCode(country)
	digest := sha256.Sum256([]byte(canonical))
	return viesCountry, strings.TrimPrefix(canonical, viesCountry), hex.EncodeToString(digest[:]), nil
}

// gatherInvoiceVATEvidence asks the VAT service about the tenant's claim when
// an invoice needs it and no fresh evidence is stored. An answer that is a
// refusal or an outage is part of the evidence, not an error: the assessment
// in the document's transaction applies the outage and review rules to it.
func gatherInvoiceVATEvidence(ctx context.Context, db *sql.DB, tenant string) (*vatEvidence, error) {
	customer, err := loadSavedBillingProfile(ctx, db, tenant)
	if err != nil {
		return nil, fmt.Errorf("read invoice billing profile: %w", err)
	}
	customer.CustomerType = invoiceCustomerType(customer)
	assessor := &taxAssessor{db: db, supplierCountry: appconfig.Runtime().SupplierCountry}
	evidence := &vatEvidence{}
	// The policy decides whether the claim needs an answer; no rate matters here.
	rate := func(_ context.Context, _ string, at time.Time) (billingtax.Rate, error) {
		return billingtax.Rate{BPS: 1, Source: "unused", CheckedOn: at.Format(time.DateOnly), EffectiveFrom: at.Format(time.DateOnly)}, nil
	}
	var gatherErr error
	gather := func(ctx context.Context, country, vat string) (bool, error) {
		viesCountry, number, hash, keyErr := vatClaimKey(country, vat)
		if keyErr != nil {
			return false, keyErr
		}
		cached, cacheErr := purserdb.New(db).GetCachedVATValidation(ctx, purserdb.GetCachedVATValidationParams{TenantID: tenant, VatNumberHash: hash, OutageGraceHours: viesOutageGraceHours})
		if cacheErr != nil && !errors.Is(cacheErr, sql.ErrNoRows) {
			gatherErr = cacheErr
			return false, cacheErr
		}
		if cacheErr == nil && cached.Fresh {
			return cached.Valid, nil
		}
		evidence.vatHash = hash
		evidence.verification, evidence.err = assessor.refreshVIESVAT(ctx, tenant, viesCountry, number, hash)
		gatherErr = ctx.Err()
		return false, evidence.err
	}
	// The transaction assesses the profile it reads, so only the answer is kept.
	_, _ = billingtax.Assess(ctx, assessor.request(tenant, customer, "", "", billingtax.Invoice, time.Now().UTC()), rate, gather) //nolint:errcheck // The transaction's assessment reports any error.
	if gatherErr != nil {
		return nil, fmt.Errorf("gather VAT evidence: %w", gatherErr)
	}
	return evidence, nil
}

// gatherPeriodVATEvidence is gatherInvoiceVATEvidence for a document that
// follows the tenant's tax handling: a tenant whose relationship keeps
// unassessed tax needs none.
func gatherPeriodVATEvidence(ctx context.Context, db *sql.DB, tenant string) (*vatEvidence, error) {
	untaxed, err := keepsUnassessedTax(ctx, db, tenant)
	if err != nil {
		return nil, err
	}
	if untaxed {
		return &vatEvidence{}, nil
	}
	return gatherInvoiceVATEvidence(ctx, db, tenant)
}
