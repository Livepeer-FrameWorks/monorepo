package control

import (
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Trigger and process type strings arrive from edges, including self-hosted
// ones a tenant controls. Each distinct label value is a new time series that
// Foghorn and the metrics store keep, so edge strings outside the known set
// must collapse to one label instead of growing the series without bound.
func TestEdgeSuppliedMetricLabelsAreBounded(t *testing.T) {
	previous := controlMetrics
	t.Cleanup(func() { controlMetrics = previous })
	controlMetrics = &ControlMetrics{
		MistTriggers:            prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_mist_triggers"}, []string{"trigger_type", "blocking", "status"}),
		StreamTranscodeDegraded: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_transcode_degraded"}, []string{"failed_process_type", "stream_kind", "replaced"}),
	}

	for i := range 50 {
		incMistTrigger(fmt.Sprintf("FORGED_%d", i), false, "received")
		incStreamTranscodeDegraded(fmt.Sprintf("Forged%d", i), "live", false)
	}
	incMistTrigger("USER_NEW", true, "received")
	incStreamTranscodeDegraded("Livepeer", "live", true)

	if got := testutil.CollectAndCount(controlMetrics.MistTriggers); got != 2 {
		t.Errorf("trigger series = %d, want 2 (one for USER_NEW, one for every unknown type)", got)
	}
	if got := testutil.CollectAndCount(controlMetrics.StreamTranscodeDegraded); got != 2 {
		t.Errorf("transcode degraded series = %d, want 2 (one for Livepeer, one for every unknown process)", got)
	}
}
