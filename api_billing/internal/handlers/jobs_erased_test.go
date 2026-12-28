package handlers

import (
	"encoding/json"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
)

// A usage report without a tenant header can be read long after its account was
// erased. The mock refuses every query, so storing anything fails the test.
func TestUsageReportOfAnErasedAccountIsNotStored(t *testing.T) {
	const erased = "11111111-1111-1111-1111-111111111111"
	jm, _ := newCodecJM(t)
	report, err := json.Marshal(models.UsageSummary{TenantID: erased, ReportID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	jm.erased = func(tenant string) bool { return tenant == erased }
	if err = jm.handleBillingMessage(t.Context(), kafka.Message{Topic: "billing.usage_reports", Value: report}); err != nil {
		t.Errorf("the report of an erased account: %v, want it dropped", err)
	}
}
