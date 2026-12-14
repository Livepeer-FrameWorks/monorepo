package purserdb

import (
	"strings"
	"testing"
)

// accountVerifiedFromRowOrEvidence is the trust level every billing read
// answers: the tenant's verification row when it has one, including an
// operator unverify, and otherwise the payment evidence the classification
// data migration verifies tenants by.
const accountVerifiedFromRowOrEvidence = `COALESCE( (SELECT tv.status = 'verified' FROM purser.tenant_verifications tv WHERE tv.tenant_id = ts.tenant_id), purser.tenant_verification_evidence(ts.tenant_id) <> '' )::boolean AS account_verified`

func collapseSQLWhitespace(query string) string {
	collapsed := strings.Join(strings.Fields(query), " ")
	collapsed = strings.ReplaceAll(collapsed, "( ", "(")
	collapsed = strings.ReplaceAll(collapsed, " )", ")")
	return collapsed
}

// A tenant without a verification row reads verified when it has payment
// evidence, so a paying tenant keeps its public playback between the new
// Purser starting and the classification writing its row.
func TestBillingReadsFallBackToPaymentEvidenceWithoutRow(t *testing.T) {
	want := collapseSQLWhitespace(accountVerifiedFromRowOrEvidence)
	for name, query := range map[string]string{
		"GetTenantAdmissionStatus": getTenantAdmissionStatus,
		"GetTenantBillingStatus":   getTenantBillingStatus,
	} {
		if !strings.Contains(collapseSQLWhitespace(query), want) {
			t.Errorf("%s does not answer account_verified from the row or, without one, from purser.tenant_verification_evidence", name)
		}
	}
}

// Writers that create a verification row for a tenant without one must not
// turn a paying tenant unverified by doing so: the row they create carries the
// tenant's payment evidence, and the reminder sweep skips paying tenants.
func TestVerificationRowWritersHonourPaymentEvidence(t *testing.T) {
	for name, query := range map[string]string{
		"LockTenantVerification":       lockTenantVerification,
		"ClaimVerificationReminder":    claimVerificationReminder,
		"ListVerificationReminderPage": listVerificationReminderPage,
	} {
		if !strings.Contains(query, "purser.tenant_verification_evidence(") {
			t.Errorf("%s ignores purser.tenant_verification_evidence", name)
		}
	}
}
