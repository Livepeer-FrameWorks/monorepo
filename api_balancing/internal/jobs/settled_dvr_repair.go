package jobs

import (
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// settledDVRRepairBatch bounds the recordings one pass repairs. A repair that
// still has pending uploads waits for them, so a small batch keeps one pass
// short.
const settledDVRRepairBatch = 10

// settledDVRRepairFirstPass is when the first pass runs after Foghorn starts.
const settledDVRRepairFirstPass = 2 * time.Minute

// SettledDVRRepairer periodically repairs settled recordings whose media is in
// storage although their status says otherwise (control.RepairSettledDVRs).
// The upload report that stores a segment repairs its recording at once; this
// job settles a recording whose segments were stored without that repair.
type SettledDVRRepairer struct {
	logger   logging.Logger
	interval time.Duration
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

// NewSettledDVRRepairer returns a repairer that runs every interval (5 minutes
// when zero).
func NewSettledDVRRepairer(logger logging.Logger, interval time.Duration) *SettledDVRRepairer {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	return &SettledDVRRepairer{logger: logger, interval: interval, stopCh: make(chan struct{})}
}

func (r *SettledDVRRepairer) Start() {
	r.wg.Add(1)
	go r.run()
	r.logger.WithField("interval_seconds", int(r.interval.Seconds())).Info("Settled DVR repairer started")
}

func (r *SettledDVRRepairer) Stop() {
	close(r.stopCh)
	r.wg.Wait()
	r.logger.Info("Settled DVR repairer stopped")
}

func (r *SettledDVRRepairer) run() {
	defer r.wg.Done()
	ticker := NewJobTicker("settled-dvr-repair", r.interval, settledDVRRepairFirstPass)
	defer ticker.Stop()
	firstPass := time.NewTimer(settledDVRRepairFirstPass)
	defer firstPass.Stop()
	for {
		select {
		case <-firstPass.C:
			r.pass()
		case <-ticker.C:
			r.pass()
		case <-r.stopCh:
			return
		}
	}
}

func (r *SettledDVRRepairer) pass() {
	ctx, cancel := stoppable(r.stopCh, r.interval)
	defer cancel()
	repaired, err := control.RepairSettledDVRs(ctx, settledDVRRepairBatch, r.logger)
	if err != nil {
		r.logger.WithError(err).Warn("Settled DVR repair pass failed")
		return
	}
	if repaired > 0 {
		r.logger.WithField("repaired", repaired).Info("Settled DVR repair pass repaired recordings")
	}
}
