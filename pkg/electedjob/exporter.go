package electedjob

import (
	"context"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/prometheus/client_golang/prometheus"
)

// Metric names. They carry no service prefix, so one alert rule covers every
// service's elected jobs; the scrape target's frameworks_service label tells
// the services apart.
const (
	metricHolder      = "frameworks_elected_job_holder_info"
	metricHeartbeat   = "frameworks_elected_job_heartbeat_timestamp_seconds"
	metricProgress    = "frameworks_elected_job_progress_timestamp_seconds"
	metricDeadline    = "frameworks_elected_job_progress_deadline_seconds"
	metricReplica     = "frameworks_elected_job_replica_info"
	metricObservation = "frameworks_elected_job_observation_timestamp_seconds"
)

// Exporter reads a Source periodically and exports what it records, from
// every replica, so the leader of a job need not be scrapeable for the job to
// be observed.
type Exporter struct {
	source    Source
	holder    string
	deadlines map[string]time.Duration
	logger    logging.Logger

	holderInfo  *prometheus.GaugeVec
	heartbeat   *prometheus.GaugeVec
	progress    *prometheus.GaugeVec
	deadline    *prometheus.GaugeVec
	replica     *prometheus.GaugeVec
	observation prometheus.Gauge
}

// observeInterval paces store reads; observeTimeout bounds one read.
const (
	observeInterval = 15 * time.Second
	observeTimeout  = 5 * time.Second
)

// NewExporter returns an exporter of source's jobs. holder is this replica's
// identity, the one its Reporter records. deadlines gives each job the
// longest it may go without progress while healthy; a job has no progress
// alert until it has a deadline.
func NewExporter(source Source, holder string, deadlines map[string]time.Duration, logger logging.Logger) *Exporter {
	return &Exporter{
		source:    source,
		holder:    holder,
		deadlines: deadlines,
		logger:    logger,
		holderInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "frameworks_elected_job_holder_info",
			Help: "Replica the shared store records as the latest holder of each elected job's lease; exported by every replica",
		}, []string{"elected_job", "holder"}),
		heartbeat: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "frameworks_elected_job_heartbeat_timestamp_seconds",
			Help: "Unix time the holder of each elected job last recorded that it holds the lease, from the shared store",
		}, []string{"elected_job"}),
		progress: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "frameworks_elected_job_progress_timestamp_seconds",
			Help: "Unix time the holder of each elected job last recorded finished work, from the shared store",
		}, []string{"elected_job"}),
		deadline: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "frameworks_elected_job_progress_deadline_seconds",
			Help: "Longest each elected job may go without recorded progress while healthy",
		}, []string{"elected_job"}),
		replica: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "frameworks_elected_job_replica_info",
			Help: "Identity this replica records when it holds an elected job's lease",
		}, []string{"holder"}),
		observation: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "frameworks_elected_job_observation_timestamp_seconds",
			Help: "Unix time this replica last read the elected-job store",
		}),
	}
}

// Collectors are the exporter's metrics by name, for registration.
func (e *Exporter) Collectors() map[string]prometheus.Collector {
	return map[string]prometheus.Collector{
		metricHolder:      e.holderInfo,
		metricHeartbeat:   e.heartbeat,
		metricProgress:    e.progress,
		metricDeadline:    e.deadline,
		metricReplica:     e.replica,
		metricObservation: e.observation,
	}
}

// Register registers the exporter's metrics with reg.
func (e *Exporter) Register(reg prometheus.Registerer) error {
	for _, c := range e.Collectors() {
		if err := reg.Register(c); err != nil {
			return err
		}
	}
	return nil
}

// Run observes the store until ctx ends.
func (e *Exporter) Run(ctx context.Context) {
	e.replica.WithLabelValues(e.holder).Set(1)
	for job, d := range e.deadlines {
		e.deadline.WithLabelValues(job).Set(d.Seconds())
	}
	ticker := time.NewTicker(observeInterval)
	defer ticker.Stop()
	failing := false
	for {
		err := e.Observe(ctx)
		if e.logger != nil {
			switch {
			case err != nil && !failing:
				e.logger.WithError(err).Warn("Elected job store observation failed")
			case err == nil && failing:
				e.logger.Info("Elected job store observation recovered")
			}
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Observe reads the store once and replaces the exported records with what
// it holds. A failed read leaves the last records and observation time in
// place, so their age shows how stale they are.
func (e *Exporter) Observe(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	states, err := e.source.Snapshot(readCtx)
	if err != nil {
		return err
	}
	e.holderInfo.Reset()
	e.heartbeat.Reset()
	e.progress.Reset()
	for _, st := range states {
		e.holderInfo.WithLabelValues(st.Job, st.Holder).Set(1)
		e.heartbeat.WithLabelValues(st.Job).Set(unixSeconds(st.Heartbeat))
		if !st.Progress.IsZero() {
			e.progress.WithLabelValues(st.Job).Set(unixSeconds(st.Progress))
		}
	}
	e.observation.Set(unixSeconds(time.Now()))
	return nil
}

func unixSeconds(t time.Time) float64 {
	return float64(t.UnixMilli()) / 1000
}
