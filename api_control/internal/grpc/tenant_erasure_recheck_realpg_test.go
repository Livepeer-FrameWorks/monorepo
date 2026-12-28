//go:build schema_verify

package grpc

import (
	"errors"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
)

// completed is an account whose erasure completed, with an operator's
// confirmations, and the gauges that report it.
func (f *erasureFixture) completed() (open, stalled func() float64) {
	f.t.Helper()
	gauge := func(name string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, nil)
	}
	metrics := &ServerMetrics{TenantErasuresOpen: gauge("open"), TenantErasuresStalled: gauge("stalled"), TenantErasureReadFailures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "failures"}, nil)}
	f.server.metrics = metrics
	f.mustRequest()
	f.run()
	if state := f.state().GetState(); state != "completed" {
		f.t.Fatalf("state = %s", state)
	}
	f.calls = nil
	return func() float64 { return testutil.ToFloat64(metrics.TenantErasuresOpen.WithLabelValues()) },
		func() float64 { return testutil.ToFloat64(metrics.TenantErasuresStalled.WithLabelValues()) }
}

func (f *erasureFixture) recheckDue(service string) {
	f.exec(`UPDATE commodore.account_erasure_services SET recheck_at=NOW()-INTERVAL '1 minute' WHERE service=$1`, service)
}

// A consumer that had an old list stores an event of an erased account. A later
// recount erases it, without opening the request again.
func TestTenantErasureRecheckErasesLateEvents_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	logger, logged := logtest.NewNullLogger()
	f.server.logger = logger
	open, stalled := f.completed()
	f.server.continueTenantErasuresOnce(t.Context())
	if len(f.calls) != 0 || open() != 0 {
		t.Fatalf("called %v before the day passed, open = %v", f.calls, open())
	}
	before := f.state()

	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'late@erasure.test',false,true)`, f.tenant)
	f.services["periscope-query"].answers = []any{erasedAll(3), erasedAll(0)}
	f.recheckDue(erasureStepCommodore)
	f.recheckDue("periscope-query")
	if blockers, err := f.server.confirmErasure(t.Context(), before.GetId(), f.tenant); err != nil || len(blockers) != 0 {
		t.Fatalf("a service would refuse the recheck: %v, %v", blockers, err)
	}
	logged.Reset()
	f.server.continueTenantErasuresOnce(t.Context())
	if n := f.count(`SELECT count(*) FROM commodore.users WHERE tenant_id=$1`, f.tenant); n != 0 {
		t.Errorf("%d late rows stayed", n)
	}
	if !slices.Equal(f.calls, []string{"periscope-query"}) || open() != 1 {
		t.Errorf("calls %v, open = %v; want one call and the find reported", f.calls, open())
	}
	finds := 0
	for _, entry := range logged.AllEntries() {
		if entry.Level == logrus.WarnLevel && entry.Data["tenant_id"] == f.tenant && entry.Data["rows"] != nil {
			finds++
		}
	}
	if finds != 2 {
		t.Errorf("%d finds logged, want 2", finds)
	}

	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	after := f.state()
	if after.GetState() != "completed" || !after.GetCompletedAt().AsTime().Equal(before.GetCompletedAt().AsTime()) || len(after.GetSettlements()) != len(before.GetSettlements()) {
		t.Errorf("the recheck changed the completed request: %v", after)
	}
	if open() != 0 || stalled() != 0 {
		t.Errorf("open = %v, stalled = %v after a clean recount", open(), stalled())
	}
	if n := f.count(`SELECT count(*) FROM commodore.account_erasure_services WHERE recheck_at BETWEEN NOW()+INTERVAL '23 hours' AND NOW()+INTERVAL '25 hours'`); n != len(erasuresRechecked) {
		t.Errorf("%d services are due in a day, want %d", n, len(erasuresRechecked))
	}
	_, err := f.server.confirmErasure(t.Context(), before.GetId(), f.tenant)
	wantRefusal(t, "a completed request between two rechecks", err, codes.FailedPrecondition)
}

// Rechecks run one by one, after the work of open requests, and one that gets no
// answer for a week is reported.
func TestTenantErasureRechecksYieldAndReportSilence_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	open, stalled := f.completed()
	f.services["purser"].answers = []any{errors.New("offline")}
	f.exec(`UPDATE commodore.account_erasure_services SET recheck_at=NOW()-INTERVAL '8 days' WHERE service='purser'`)
	f.recheckDue("bosun")
	f.server.continueTenantErasuresOnce(t.Context())
	if !slices.Equal(f.calls, []string{"purser", "bosun"}) {
		t.Errorf("calls = %v", f.calls)
	}
	if open() != 0 || stalled() != 1 || f.state().GetState() != "completed" {
		t.Errorf("open = %v, stalled = %v, state = %s; want an unanswered recheck reported as stalled", open(), stalled(), f.state().GetState())
	}
	f.exec(`UPDATE commodore.account_erasure_services SET recheck_at=NOW()-INTERVAL '1 minute',retry_after=NULL WHERE service='bosun'`)
	claimed, err := f.server.claimTenantErasure(t.Context(), false)
	if err != nil || claimed != nil {
		t.Errorf("claimed %v, %v beyond the rechecks of one round", claimed, err)
	}
}
