package heartbeat

import (
	"context"
	"errors"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
)

// Neither the periodic sweep nor a Lookout incident starts an investigation
// for a suspended tenant, or for one whose state was never read.
func TestInvestigationsSkipASuspendedTenant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tenants *tenantstatetest.Reader
		want    int
	}{
		{"active", &tenantstatetest.Reader{}, 1},
		{"suspended", (&tenantstatetest.Reader{}).Suspend(lookoutTestTenant), 0},
		{"unreadable", (&tenantstatetest.Reader{}).Fail(errors.New("unreachable")), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			swept := investigatedOrchestrator()
			agent := newLookoutTestAgent(swept, &recordingStore{})
			agent.tenants = tc.tenants.Guard()
			agent.runCycle(context.Background())
			if swept.calls != tc.want {
				t.Fatalf("sweep investigations = %d, want %d", swept.calls, tc.want)
			}

			triggered := investigatedOrchestrator()
			agent = newLookoutTestAgent(triggered, &recordingStore{})
			agent.tenants = tc.tenants.Guard()
			trigger := &LookoutTrigger{Agent: agent, Logger: testLogger()}
			if err := trigger.handleIncident(context.Background(), lookoutMessage(t, map[string]string{
				"incident_id": "incident-1", "tenant_id": lookoutTestTenant, "severity": "critical", "summary": "degraded",
			})); err != nil {
				t.Fatal(err)
			}
			if triggered.calls != tc.want {
				t.Fatalf("Lookout investigations = %d, want %d", triggered.calls, tc.want)
			}
		})
	}
}
