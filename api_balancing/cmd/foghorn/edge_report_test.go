package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type scriptedEdgeReporter struct {
	errs    []error
	reports [][]*quartermasterpb.NodeAliveness
}

func (r *scriptedEdgeReporter) ReportAliveNodes(_ context.Context, _ string, nodes []*quartermasterpb.NodeAliveness) error {
	r.reports = append(r.reports, nodes)
	if len(r.errs) == 0 {
		return nil
	}
	err := r.errs[0]
	r.errs = r.errs[1:]
	return err
}

// A report Quartermaster did not accept, delta or full snapshot, is delivered
// by the delta loop instead of waiting for the next 60 s snapshot.
func TestRejectedEdgeReportsAreDeliveredByTheDeltaLoop(t *testing.T) {
	for name, publish := range map[string]func(edgeReporter, logging.Logger){
		"delta":    publishEdgeDNSDeltas,
		"snapshot": publishEdgeHealthSnapshot,
	} {
		t.Run(name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			edgeReportRetry = edgeReportBackoff{}
			t.Cleanup(func() { edgeReportRetry = edgeReportBackoff{} })
			log := logging.NewLogger()
			sm.SetNodeInfo("edge-1", "https://203.0.113.10:8080", true, nil, nil, "", "", nil)
			if name == "snapshot" {
				publishEdgeDNSDeltas(&scriptedEdgeReporter{}, log)
			}

			qm := &scriptedEdgeReporter{errs: []error{context.DeadlineExceeded}}
			publish(qm, log)
			publishEdgeDNSDeltas(qm, log)
			if len(qm.reports) != 1 {
				t.Fatalf("%d reports right after a rejection, want the retry to wait", len(qm.reports))
			}
			edgeReportRetry.notBefore = time.Now()
			publishEdgeDNSDeltas(qm, log)
			if len(qm.reports) != 2 || len(qm.reports[1]) != 1 || qm.reports[1][0].GetNodeId() != "edge-1" || !qm.reports[1][0].GetIsHealthy() {
				t.Fatalf("rejected report was not delivered again: %v", qm.reports)
			}
			publishEdgeDNSDeltas(qm, log)
			if len(qm.reports) != 2 {
				t.Fatalf("accepted report was sent again: %v", qm.reports)
			}
		})
	}
}

func TestEdgeReportBackoffIsBounded(t *testing.T) {
	var b edgeReportBackoff
	now := time.Unix(1000, 0)
	for range 10 {
		b.record(errors.New("unavailable"), now)
	}
	if b.due(now.Add(edgeReportRetryMax-time.Millisecond)) || !b.due(now.Add(edgeReportRetryMax)) {
		t.Fatalf("wait after repeated failures = %s, want %s", b.wait, edgeReportRetryMax)
	}
	b.record(nil, now)
	if !b.due(now) {
		t.Fatal("an accepted report did not clear the wait")
	}
}
