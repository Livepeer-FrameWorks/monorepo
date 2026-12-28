package main

import (
	"context"
	"sync"
	"time"

	"frameworks/api_balancing/internal/state"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type edgeReporter interface {
	ReportAliveNodes(ctx context.Context, reporterCellID string, nodes []*quartermasterpb.NodeAliveness) error
}

// edgeReportRetryMax bounds the wait between attempts to deliver a rejected
// report. It is far below the 60 s snapshot interval, so a failed snapshot is
// repeated long before the next one is due.
const edgeReportRetryMax = 10 * time.Second

// edgeReportBackoff spaces attempts while Quartermaster rejects reports.
type edgeReportBackoff struct {
	mu        sync.Mutex
	wait      time.Duration
	notBefore time.Time
}

var edgeReportRetry edgeReportBackoff

func (b *edgeReportBackoff) due(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !now.Before(b.notBefore)
}

func (b *edgeReportBackoff) record(err error, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.wait, b.notBefore = 0, time.Time{}
		return
	}
	b.wait = min(max(2*b.wait, time.Second), edgeReportRetryMax)
	b.notBefore = now.Add(b.wait)
}

// reportEdges sends snapshots to Quartermaster. Snapshots it does not accept
// go back to the delta queue, so the delta loop delivers those nodes' state as
// soon as Quartermaster answers again.
func reportEdges(qm edgeReporter, snaps []state.NodeDNSSnapshot, timeout time.Duration) error {
	if len(snaps) == 0 {
		return nil
	}
	nodes := make([]*quartermasterpb.NodeAliveness, 0, len(snaps))
	for _, s := range snaps {
		nodes = append(nodes, snapshotToProto(s))
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := qm.ReportAliveNodes(ctx, edgeReporterCellID, nodes)
	if err != nil {
		state.DefaultManager().RequeueDNSRelevantDeltas(snaps)
	}
	edgeReportRetry.record(err, time.Now())
	return err
}
