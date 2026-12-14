package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"frameworks/api_analytics_ingest/internal/database/periscopeingestdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/google/uuid"
)

// 5-minute canonical ledger rebuilders. Each rebuilder reads its source
// table with argMax-dedup, buckets into 5-minute windows by source-time
// overlap, and appends one projection row per (natural-key, window).
// Re-running a window produces an identical row (deterministic from source
// data); the projection table's argMax-on-read view collapses re-emissions.
// See docs/architecture/meter-contracts.md for the projection model.
//
// A ledger row's projection_version_ms is the newest source version it was
// computed from, raised to the chunk's version floor (ledgerVersionFloorMS),
// never the write time. The ledger lease cannot fence ClickHouse writes: a
// replica that lost its lease during a stall can still write an old chunk
// after another replica wrote a newer one, and argMax must then keep the
// projection of the newer source state whichever lands last.
// storage_gb_seconds_5m is the exception; see rebuildStorageGBSeconds5m.

const (
	// LedgerRebuildInterval is how often each ledger worker wakes up to
	// consume the next projection/ingestion window. Five minutes matches the ledger
	// granularity so steady-state work is bounded.
	LedgerRebuildInterval = 5 * time.Minute

	// LedgerSettlementLag keeps the newest projection/ingestion interval open
	// while writers settle. Delayed facts cursor on projection/ingestion time,
	// not their older source timestamp, so they are still discovered. Two
	// minutes mirrors the billing-cursor settlement lag for symmetry.
	LedgerSettlementLag = 2 * time.Minute

	// LedgerInitialLookback is the bounded bootstrap range used when a
	// cursor row does not exist yet. Rebuilders are forward-only;
	// explicit historical backfills use admin tooling rather than
	// first-boot scans.
	LedgerInitialLookback = 2 * LedgerRebuildInterval

	// DeliveryLedgerInitialLookback populates the newly introduced shared
	// playback/restream delivery ledger. Established ledgers resume from the
	// v1-to-v2 cursor seed and never replay their retained history on each
	// replica merely because the cursor engine changed.
	DeliveryLedgerInitialLookback = 90 * 24 * time.Hour

	// LedgerRebuildChunkSpan caps each source scan. Emission batches separately
	// cap client memory and ClickHouse insert volume. Catch-up checkpoints every
	// successful chunk independently.
	LedgerRebuildChunkSpan     = time.Hour
	DeliveryLedgerChunkSpan    = time.Hour
	LedgerCatchupChunksPerPass = 24
	LedgerCatchupPassesOnBoot  = 96
	LedgerEmissionBatchSize    = 1000
	LedgerChunkTimeout         = 10 * time.Minute

	// LedgerMaxSpan bounds rows emitted by one corrupted or malicious source
	// fact. Longer sessions must be split upstream or quarantined.
	LedgerMaxSpan = 90 * 24 * time.Hour

	// LedgerVersionFloorLag bounds how far a ledger row's version may trail
	// the chunk's lease attempt. Rollups discover ledger changes by
	// projection_version_ms within a horizon whose shortest is the two-hour
	// tenant_usage_5m window; one hour plus the chunk timeout stays inside it.
	LedgerVersionFloorLag = time.Hour
)

type ledgerLeaseAttemptKey struct{}

// withLedgerLeaseAttempt records when the scheduler began the lease attempt
// that the rebuild running under ctx holds.
func withLedgerLeaseAttempt(ctx context.Context, attemptedAt time.Time) context.Context {
	return context.WithValue(ctx, ledgerLeaseAttemptKey{}, attemptedAt)
}

// ledgerVersionFloorMS is the lowest version a rebuild under ctx writes. A
// rebuild run outside the scheduler takes the current time as its attempt.
//
// Versions are max(source version, floor). A replica only acquires the lease
// after the previous holder lost it, so its attempt, and therefore its floor,
// follows the stale holder's; floors also rise chunk by chunk. A stale chunk
// thus never outranks a newer one, and a chunk caught up long after its source
// facts still carries a version every rollup discovers.
func ledgerVersionFloorMS(ctx context.Context) int64 {
	attemptedAt, ok := ctx.Value(ledgerLeaseAttemptKey{}).(time.Time)
	if !ok {
		attemptedAt = time.Now()
	}
	return attemptedAt.Add(-LedgerVersionFloorLag).UnixMilli()
}

// LedgerScheduler runs the six ledger rebuilders on independent goroutines.
// Each runs at LedgerRebuildInterval with its own ticker.
type LedgerScheduler struct {
	h            *AnalyticsHandler
	logger       logging.Logger
	lease        LedgerLease
	chunkTimeout time.Duration
	interval     time.Duration
	jobs         *electedjob.Reporter
}

// LedgerElectedJobDeadlines names the elected job of each ledger rebuilder
// and the longest it may go without a checkpointed chunk while healthy: three
// rebuild intervals, the 15 minutes the delivery ledger's rollout gate allows.
func LedgerElectedJobDeadlines() map[string]time.Duration {
	deadlines := map[string]time.Duration{}
	for _, name := range []string{"viewer_usage_5m", "delivery_usage_5m", "stream_runtime_5m", "storage_gb_seconds_5m", "processing_5m", "api_usage_5m"} {
		deadlines["ledger:"+name] = 3 * LedgerRebuildInterval
	}
	return deadlines
}

// ReportElectedJobs records each ledger lease this replica wins, and each
// chunk it checkpoints under one, through reporter.
func (s *LedgerScheduler) ReportElectedJobs(reporter *electedjob.Reporter) {
	s.jobs = reporter
}

func NewLedgerScheduler(h *AnalyticsHandler, optionalLease ...LedgerLease) *LedgerScheduler {
	lease := LedgerLease(localLedgerLease{})
	if len(optionalLease) > 0 && optionalLease[0] != nil {
		lease = optionalLease[0]
	}
	return &LedgerScheduler{h: h, logger: h.logger, lease: lease, chunkTimeout: LedgerChunkTimeout, interval: LedgerRebuildInterval}
}

// Start launches the six rebuild goroutines. They run until ctx is
// cancelled. Errors per pass are logged but do not terminate the
// goroutine; the next tick retries.
func (s *LedgerScheduler) Start(ctx context.Context) {
	rebuilders := []struct {
		name string
		run  func(context.Context, time.Time, time.Time) error
	}{
		{"viewer_usage_5m", s.h.rebuildViewerUsage5m},
		{"delivery_usage_5m", s.h.rebuildDeliveryUsage5m},
		{"stream_runtime_5m", s.h.rebuildStreamRuntime5m},
		{"storage_gb_seconds_5m", s.h.rebuildStorageGBSeconds5m},
		{"processing_5m", s.h.rebuildProcessing5m},
		{"api_usage_5m", s.h.rebuildApiUsage5m},
	}

	for _, r := range rebuilders {
		go s.runLoop(ctx, r.name, r.run)
	}

	// Stale-close workers run alongside the rebuilders. See stale_close.go.
	s.startStaleCloseLoops(ctx)
}

// rebuildDeliveryUsage5m is the sole writer for the shared playback/restream
// delivery ledger. Its cursor discovers both source projections so playback
// cannot be emitted independently by the viewer worker.
func (h *AnalyticsHandler) rebuildDeliveryUsage5m(ctx context.Context, windowStart, windowEnd time.Time) error {
	emissions := make([]deliveryUsageEmission, 0, LedgerEmissionBatchSize)
	flush := func() error {
		if len(emissions) == 0 {
			return nil
		}
		if err := h.writeDeliveryUsage5m(ctx, emissions); err != nil {
			return err
		}
		emissions = emissions[:0]
		return nil
	}
	emit := func(emission deliveryUsageEmission) error {
		emissions = append(emissions, emission)
		if len(emissions) >= LedgerEmissionBatchSize {
			return flush()
		}
		return nil
	}
	desiredByIdentity := make(map[deliveryUsageIdentity]map[deliveryUsageWindowKey]struct{})
	sourceVersionByIdentity := make(map[deliveryUsageIdentity]int64)
	versionFloorMS := ledgerVersionFloorMS(ctx)
	if err := h.reconcilePlaybackDeliveryUsage5m(ctx, windowStart, windowEnd, versionFloorMS, desiredByIdentity, sourceVersionByIdentity, emit); err != nil {
		return err
	}
	rows, err := h.clickhouse.Query(ctx, `
		WITH delivery_sessions AS (
			SELECT tenant_id, node_id, source_event_id AS delivery_id, 'restream' AS delivery_kind,
				source_event_id, max(projection_version_ms) AS source_version_ms,
				argMax(cluster_id, projection_version_ms) AS cluster_id,
				argMax(stream_id, projection_version_ms) AS stream_id,
				argMax(platform, projection_version_ms) AS platform,
				argMax(state, projection_version_ms) AS state,
				argMax(source_started_at_ms, projection_version_ms) AS started_at_ms,
				argMax(source_ended_at_ms, projection_version_ms) AS ended_at_ms,
				toUInt64(0) AS up_bytes,
				argMax(bytes_sent, projection_version_ms) AS down_bytes
			FROM periscope.restream_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
			GROUP BY tenant_id, node_id, source_event_id
		)
		SELECT toString(tenant_id), node_id, delivery_id, delivery_kind, source_event_id, source_version_ms,
		       cluster_id, toString(stream_id), platform, state, started_at_ms, ended_at_ms, up_bytes, down_bytes
		FROM delivery_sessions`,
		windowStart.UnixMilli(), windowEnd.UnixMilli())
	if err != nil {
		return fmt.Errorf("delivery_usage_5m source query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type source struct {
		tenantID, nodeID, deliveryID, kind, sourceEventID string
		sourceVersionMS                                   int64
		clusterID, streamID, platform                     string
		state                                             string
		startMS, endMS                                    int64
		upBytes, downBytes                                uint64
	}
	for rows.Next() {
		var s source
		if scanErr := rows.Scan(&s.tenantID, &s.nodeID, &s.deliveryID, &s.kind, &s.sourceEventID, &s.sourceVersionMS, &s.clusterID, &s.streamID, &s.platform, &s.state, &s.startMS, &s.endMS, &s.upBytes, &s.downBytes); scanErr != nil {
			return fmt.Errorf("delivery_usage_5m scan: %w", scanErr)
		}
		s.sourceVersionMS = max(s.sourceVersionMS, versionFloorMS)
		identity := deliveryUsageIdentity{tenantID: s.tenantID, nodeID: s.nodeID, kind: s.kind, deliveryID: s.deliveryID, sourceEventID: s.sourceEventID}
		sourceVersionByIdentity[identity] = s.sourceVersionMS
		if (s.state != "idle" && s.state != "failed") || s.startMS <= 0 || s.endMS <= s.startMS {
			desiredByIdentity[identity] = map[deliveryUsageWindowKey]struct{}{}
			continue
		}
		totalMS := s.endMS - s.startMS
		if totalMS > LedgerMaxSpan.Milliseconds() {
			h.logger.WithFields(logging.Fields{
				"ledger": "delivery_usage_5m", "delivery_kind": s.kind,
			}).Warn("Skipping over-span delivery fact without retracting prior ledger rows")
			if h.metrics != nil && h.metrics.HandlerWrites != nil {
				h.metrics.HandlerWrites.WithLabelValues("delivery_usage_5m", "quarantined_span").Inc()
			}
			continue
		}
		desiredKeys := map[deliveryUsageWindowKey]struct{}{}
		desiredByIdentity[identity] = desiredKeys
		var cumulativeOverlapMS int64
		for _, window := range orderedWindowsForSpan(s.startMS, s.endMS) {
			windowMS, overlapMS := window.windowStartMS, window.overlapMS
			if overlapMS <= 0 {
				continue
			}
			desiredKeys[deliveryUsageWindowKey{
				windowStartMS: windowMS, clusterID: s.clusterID, streamID: s.streamID, platform: s.platform,
			}] = struct{}{}
			previousOverlapMS := cumulativeOverlapMS
			cumulativeOverlapMS += overlapMS
			upObserved := mulDivUint64(s.upBytes, uint64(cumulativeOverlapMS), uint64(totalMS)) -
				mulDivUint64(s.upBytes, uint64(previousOverlapMS), uint64(totalMS))
			downObserved := mulDivUint64(s.downBytes, uint64(cumulativeOverlapMS), uint64(totalMS)) -
				mulDivUint64(s.downBytes, uint64(previousOverlapMS), uint64(totalMS))
			if emitErr := emit(deliveryUsageEmission{
				windowStartMS: windowMS, tenantID: s.tenantID, clusterID: s.clusterID, streamID: s.streamID,
				nodeID: s.nodeID, kind: s.kind, deliveryID: s.deliveryID, platform: s.platform,
				secondsObserved: uint32(overlapMS / 1000), upObserved: upObserved,
				downObserved: downObserved, sourceEventID: s.sourceEventID, projectionVersionMS: s.sourceVersionMS,
			}); emitErr != nil {
				return emitErr
			}
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("delivery_usage_5m iterate: %w", rowsErr)
	}
	tombstones, err := h.deliveryUsageTombstonesForProjectionWindow(ctx, windowStart, windowEnd, desiredByIdentity)
	if err != nil {
		return err
	}
	for identity, identityTombstones := range tombstones {
		for _, tombstone := range identityTombstones {
			// A tombstone carries the version of the source state that no longer
			// covers its window, so it cancels only projections of older state.
			if err := emit(deliveryUsageEmission{
				windowStartMS: tombstone.windowStartMS, tenantID: identity.tenantID, clusterID: tombstone.clusterID,
				streamID: tombstone.streamID, nodeID: identity.nodeID, kind: identity.kind, deliveryID: identity.deliveryID,
				platform: tombstone.platform, sourceEventID: identity.sourceEventID,
				projectionVersionMS: sourceVersionByIdentity[identity],
			}); err != nil {
				return err
			}
		}
	}
	return flush()
}

func (h *AnalyticsHandler) reconcilePlaybackDeliveryUsage5m(ctx context.Context, windowStart, windowEnd time.Time, versionFloorMS int64, desiredByIdentity map[deliveryUsageIdentity]map[deliveryUsageWindowKey]struct{}, sourceVersionByIdentity map[deliveryUsageIdentity]int64, emit func(deliveryUsageEmission) error) error {
	rows, err := h.clickhouse.Query(ctx, `
		WITH sessions AS (
			SELECT tenant_id, node_id, session_id, source_event_id,
				max(projection_version_ms) AS source_version_ms,
				argMax(cluster_id, projection_version_ms) AS cluster_id,
				argMax(stream_id, projection_version_ms) AS stream_id,
				argMax(source_started_at_ms, projection_version_ms) AS source_started_at_ms,
				argMax(source_ended_at_ms, projection_version_ms) AS source_ended_at_ms,
				argMax(uploaded_bytes, projection_version_ms) AS uploaded_bytes,
				argMax(downloaded_bytes, projection_version_ms) AS downloaded_bytes,
				argMax(closed_reason, projection_version_ms) AS closed_reason
			FROM periscope.viewer_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
			GROUP BY tenant_id, node_id, session_id, source_event_id
		)
		SELECT
			toString(tenant_id), node_id, session_id, source_event_id, source_version_ms,
			cluster_id, toString(stream_id), source_started_at_ms,
			source_ended_at_ms, uploaded_bytes, downloaded_bytes, closed_reason
		FROM sessions`,
		windowStart.UnixMilli(), windowEnd.UnixMilli())
	if err != nil {
		return fmt.Errorf("delivery_usage_5m playback reconciliation query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var tenantID, nodeID, sessionID, sourceEventID, clusterID, streamID string
		var closedReason string
		var sourceVersionMS, startMS, endMS int64
		var upBytes, downBytes uint64
		if scanErr := rows.Scan(&tenantID, &nodeID, &sessionID, &sourceEventID, &sourceVersionMS, &clusterID, &streamID, &startMS, &endMS, &upBytes, &downBytes, &closedReason); scanErr != nil {
			return fmt.Errorf("delivery_usage_5m playback reconciliation scan: %w", scanErr)
		}
		sourceVersionMS = max(sourceVersionMS, versionFloorMS)
		identity := deliveryUsageIdentity{tenantID: tenantID, nodeID: nodeID, kind: "playback", deliveryID: sessionID, sourceEventID: sourceEventID}
		sourceVersionByIdentity[identity] = sourceVersionMS
		if closedReason != "final" || startMS <= 0 || endMS <= startMS {
			desiredByIdentity[identity] = map[deliveryUsageWindowKey]struct{}{}
			continue
		}
		totalMS := endMS - startMS
		if totalMS > LedgerMaxSpan.Milliseconds() {
			h.logger.WithFields(logging.Fields{"ledger": "delivery_usage_5m", "delivery_kind": "playback"}).Warn("Skipping over-span delivery fact without retracting prior ledger rows")
			if h.metrics != nil && h.metrics.HandlerWrites != nil {
				h.metrics.HandlerWrites.WithLabelValues("delivery_usage_5m", "quarantined_span").Inc()
			}
			continue
		}
		desiredKeys := make(map[deliveryUsageWindowKey]struct{})
		desiredByIdentity[identity] = desiredKeys
		var cumulativeOverlapMS int64
		for _, window := range orderedWindowsForSpan(startMS, endMS) {
			if window.overlapMS <= 0 {
				continue
			}
			desiredKeys[deliveryUsageWindowKey{windowStartMS: window.windowStartMS, clusterID: clusterID, streamID: streamID}] = struct{}{}
			previousOverlapMS := cumulativeOverlapMS
			cumulativeOverlapMS += window.overlapMS
			if emitErr := emit(deliveryUsageEmission{
				windowStartMS: window.windowStartMS, tenantID: tenantID, clusterID: clusterID, streamID: streamID,
				nodeID: nodeID, kind: "playback", deliveryID: sessionID, sourceEventID: sourceEventID,
				projectionVersionMS: sourceVersionMS, secondsObserved: uint32(window.overlapMS / 1000),
				upObserved: mulDivUint64(upBytes, uint64(cumulativeOverlapMS), uint64(totalMS)) -
					mulDivUint64(upBytes, uint64(previousOverlapMS), uint64(totalMS)),
				downObserved: mulDivUint64(downBytes, uint64(cumulativeOverlapMS), uint64(totalMS)) -
					mulDivUint64(downBytes, uint64(previousOverlapMS), uint64(totalMS)),
			}); emitErr != nil {
				return emitErr
			}
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("delivery_usage_5m playback reconciliation iterate: %w", rowsErr)
	}
	return nil
}

type deliveryUsageEmission struct {
	windowStartMS                                                     int64
	tenantID, clusterID, streamID, nodeID, kind, deliveryID, platform string
	secondsObserved                                                   uint32
	upObserved, downObserved                                          uint64
	sourceEventID                                                     string
	projectionVersionMS                                               int64
}

func (h *AnalyticsHandler) writeDeliveryUsage5m(ctx context.Context, emissions []deliveryUsageEmission) error {
	if len(emissions) == 0 {
		return nil
	}
	batch, err := periscopeingestdb.PrepareDeliveryUsage5m(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("delivery_usage_5m prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	for _, emission := range emissions {
		tenantID, parseErr := uuid.Parse(emission.tenantID)
		if parseErr != nil {
			return fmt.Errorf("delivery_usage_5m tenant_id %q: %w", emission.tenantID, parseErr)
		}
		streamID, parseErr := uuid.Parse(emission.streamID)
		if parseErr != nil {
			return fmt.Errorf("delivery_usage_5m stream_id %q: %w", emission.streamID, parseErr)
		}
		if appendErr := batch.Append(periscopeingestdb.DeliveryUsage5mRow{
			WindowStart: time.UnixMilli(emission.windowStartMS).UTC(), TenantID: tenantID, ClusterID: emission.clusterID,
			StreamID: streamID, NodeID: emission.nodeID, DeliveryKind: emission.kind, DeliveryID: emission.deliveryID,
			Platform: emission.platform, SecondsObserved: emission.secondsObserved,
			UpBytesObserved: emission.upObserved, DownBytesObserved: emission.downObserved,
			SourceEventID: emission.sourceEventID, ProjectionVersionMS: emission.projectionVersionMS,
		}); appendErr != nil {
			return fmt.Errorf("delivery_usage_5m append: %w", appendErr)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("delivery_usage_5m send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("delivery_usage_5m", "inserted").Add(float64(len(emissions)))
	}
	return nil
}

type deliveryUsageWindowKey struct {
	windowStartMS int64
	clusterID     string
	streamID      string
	platform      string
}

// deliveryUsageIdentity is one delivery fact: a restream final, or one
// lifecycle of a playback session (a Mist session id can end several
// lifecycles on a node, each with its own USER_END source_event_id).
type deliveryUsageIdentity struct {
	tenantID, nodeID, kind, deliveryID, sourceEventID string
}

type deliveryUsageTombstone struct {
	deliveryUsageWindowKey
}

func (h *AnalyticsHandler) deliveryUsageTombstonesForProjectionWindow(ctx context.Context, windowStart, windowEnd time.Time, desiredByIdentity map[deliveryUsageIdentity]map[deliveryUsageWindowKey]struct{}) (map[deliveryUsageIdentity][]deliveryUsageTombstone, error) {
	out := make(map[deliveryUsageIdentity][]deliveryUsageTombstone)
	if len(desiredByIdentity) == 0 {
		return out, nil
	}
	// Every retained window of a changed delivery is a candidate, wherever its
	// earlier projections placed it: the newer state's span says nothing about
	// how far an older, longer state reached. The scan is pruned by tenant and
	// by the delivery_id bloom filter.
	rows, err := h.clickhouse.Query(ctx, `
		WITH changed AS (
			SELECT DISTINCT tenant_id, node_id, 'restream' AS delivery_kind, source_event_id AS delivery_id, source_event_id
			FROM periscope.restream_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
			UNION DISTINCT
			SELECT DISTINCT tenant_id, node_id, 'playback' AS delivery_kind, session_id AS delivery_id, source_event_id
			FROM periscope.viewer_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
		)
		SELECT toString(ledger.tenant_id), ledger.node_id, ledger.delivery_kind, ledger.delivery_id, ledger.source_event_id,
			toInt64(toUnixTimestamp(ledger.window_start)) * 1000 AS window_start_ms,
			ledger.cluster_id, toString(ledger.stream_id), ledger.platform,
			argMax(ledger.seconds_observed, ledger.projection_version_ms) AS seconds_observed,
			argMax(ledger.up_bytes_observed, ledger.projection_version_ms) AS up_bytes_observed,
			argMax(ledger.down_bytes_observed, ledger.projection_version_ms) AS down_bytes_observed
		FROM periscope.delivery_usage_5m AS ledger
		WHERE ledger.projection_version_ms >= toUnixTimestamp64Milli(now64(3) - INTERVAL 90 DAY)
		  AND ledger.tenant_id IN (SELECT tenant_id FROM changed)
		  AND ledger.delivery_id IN (SELECT delivery_id FROM changed)
		  AND (ledger.tenant_id, ledger.node_id, ledger.delivery_kind, ledger.delivery_id, ledger.source_event_id) IN
		      (SELECT tenant_id, node_id, delivery_kind, delivery_id, source_event_id FROM changed)
		GROUP BY ledger.tenant_id, ledger.node_id, ledger.delivery_kind, ledger.delivery_id, ledger.source_event_id,
			ledger.window_start, ledger.cluster_id, ledger.stream_id, ledger.platform`,
		windowStart.UnixMilli(), windowEnd.UnixMilli(), windowStart.UnixMilli(), windowEnd.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("delivery_usage_5m batched tombstone lookup: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			identity                 deliveryUsageIdentity
			key                      deliveryUsageWindowKey
			secondsObserved          uint32
			upObserved, downObserved uint64
		)
		if err := rows.Scan(&identity.tenantID, &identity.nodeID, &identity.kind, &identity.deliveryID, &identity.sourceEventID, &key.windowStartMS, &key.clusterID, &key.streamID, &key.platform, &secondsObserved, &upObserved, &downObserved); err != nil {
			return nil, fmt.Errorf("delivery_usage_5m batched tombstone scan: %w", err)
		}
		desired, eligible := desiredByIdentity[identity]
		if !eligible || (secondsObserved == 0 && upObserved == 0 && downObserved == 0) {
			continue
		}
		if _, current := desired[key]; current {
			continue
		}
		out[identity] = append(out[identity], deliveryUsageTombstone{deliveryUsageWindowKey: key})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("delivery_usage_5m batched tombstone iterate: %w", err)
	}
	return out, nil
}

func (s *LedgerScheduler) runLoop(ctx context.Context, name string, run func(context.Context, time.Time, time.Time) error) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	// doPass reports whether a chunk this replica led failed.
	doPass := func(maxPasses int) bool {
		now := time.Now().UTC()
		windowEnd := now.Add(-LedgerSettlementLag).Truncate(5 * time.Minute)
		maxChunks := maxPasses * LedgerCatchupChunksPerPass
		for chunk := 0; chunk < maxChunks; chunk++ {
			// Taken before the attempt: a stall after acquiring must not move
			// this holder's version floor past the next holder's.
			attemptedAt := time.Now()
			release, leader, leaderErr := s.lease.TryAcquire(ctx, "ledger:"+name)
			if leaderErr != nil {
				s.setLedgerLeader(name, false)
				s.logger.WithError(leaderErr).WithField("ledger", name).Warn("Ledger rebuild lease acquisition failed")
				return false
			}
			if !leader {
				s.setLedgerLeader(name, false)
				// Keep every replica's cursor-lag series current even when another
				// process owns the writer lease.
				if _, err := s.h.getLedgerRebuildCursor(ctx, name, windowEnd.Add(-initialLedgerLookback(name))); err != nil {
					s.logger.WithError(err).WithField("ledger", name).Warn("Ledger cursor observation failed on non-leader")
				}
				s.logger.WithField("ledger", name).Debug("Ledger rebuild chunk assigned to another Periscope replica")
				return false
			}
			s.setLedgerLeader(name, true)
			// Only a chunk with work to do updates the elected-job record. The
			// replica whose pass follows the one that advanced the ledger in
			// the same interval finds it caught up; recording that pass would
			// name the idle replica as the holder seconds after the working
			// one checkpointed, at the same point of every interval.
			job := "ledger:" + name
			began := false
			begin := func() {
				began = true
				s.jobs.Held(ctx, job)
			}
			chunkCtx, chunkCancel := context.WithTimeout(withLedgerLeaseAttempt(ctx, attemptedAt), s.chunkTimeout)
			caughtUp, passErr := s.runLedgerChunk(chunkCtx, name, windowEnd, run, begin)
			chunkCancel()
			switch {
			case passErr != nil && !began:
				// A holder that cannot read the cursor stays named, so the
				// stalled ledger's record points at it.
				s.jobs.Held(ctx, job)
			case passErr == nil && began:
				s.jobs.Progressed(ctx, job)
			}
			releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			releaseErr := release(releaseCtx)
			cancel()
			if releaseErr != nil {
				s.logger.WithError(releaseErr).WithField("ledger", name).Warn("Ledger rebuild lease release failed")
				return true
			}
			s.setLedgerLeader(name, false)
			if passErr != nil {
				s.logger.WithError(passErr).WithFields(logging.Fields{
					"ledger":     name,
					"window_end": windowEnd,
				}).Warn("Ledger rebuild chunk failed")
				return true
			}
			if caughtUp {
				return false
			}
			select {
			case <-ctx.Done():
				return false
			default:
			}
		}
		return false
	}
	// A failed pass may have outlasted the interval and left a tick pending,
	// which would re-run this replica and re-take the lease before any peer's
	// next attempt. Restarting the ticker gives the peers a full interval to
	// take the lease, so a replica that keeps failing cannot hold it.
	runPass := func(maxPasses int) {
		if doPass(maxPasses) {
			ticker.Reset(s.interval)
		}
	}

	runPass(LedgerCatchupPassesOnBoot)
	for {
		select {
		case <-ctx.Done():
			s.logger.WithField("ledger", name).Info("Ledger rebuilder stopping")
			return
		case <-ticker.C:
			runPass(1)
		}
	}
}

func (s *LedgerScheduler) setLedgerLeader(name string, leader bool) {
	if s.h.metrics == nil || s.h.metrics.LedgerLeader == nil {
		return
	}
	value := 0.0
	if leader {
		value = 1
	}
	s.h.metrics.LedgerLeader.WithLabelValues(name).Set(value)
}

func (s *LedgerScheduler) runLedgerPass(ctx context.Context, name string, windowEnd time.Time, run func(context.Context, time.Time, time.Time) error) error {
	windowStart, err := s.h.getLedgerRebuildCursor(ctx, name, windowEnd.Add(-initialLedgerLookback(name)))
	if err != nil {
		return fmt.Errorf("read cursor: %w", err)
	}
	for chunks := 0; chunks < LedgerCatchupChunksPerPass && windowStart.Before(windowEnd); chunks++ {
		chunkEnd := windowStart.Add(ledgerRebuildChunkSpan(name))
		if chunkEnd.After(windowEnd) {
			chunkEnd = windowEnd
		}
		if err := run(ctx, windowStart, chunkEnd); err != nil {
			return fmt.Errorf("rebuild [%s, %s): %w", windowStart, chunkEnd, err)
		}
		if err := s.h.recordLedgerRebuildCursor(ctx, name, chunkEnd); err != nil {
			return fmt.Errorf("checkpoint %s: %w", chunkEnd, err)
		}
		windowStart = chunkEnd
	}
	return nil
}

// runLedgerChunk rebuilds the next chunk of the ledger up to windowEnd and
// reports whether the ledger is then caught up. begin runs once the cursor
// shows a chunk to rebuild, before the rebuild starts; a ledger already caught
// up returns without calling it.
func (s *LedgerScheduler) runLedgerChunk(ctx context.Context, name string, windowEnd time.Time, run func(context.Context, time.Time, time.Time) error, begin func()) (bool, error) {
	windowStart, err := s.h.getLedgerRebuildCursor(ctx, name, windowEnd.Add(-initialLedgerLookback(name)))
	if err != nil {
		return false, fmt.Errorf("read cursor: %w", err)
	}
	if !windowStart.Before(windowEnd) {
		return true, nil
	}
	chunkEnd := windowStart.Add(ledgerRebuildChunkSpan(name))
	if chunkEnd.After(windowEnd) {
		chunkEnd = windowEnd
	}
	begin()
	if err := run(ctx, windowStart, chunkEnd); err != nil {
		return false, fmt.Errorf("rebuild [%s, %s): %w", windowStart, chunkEnd, err)
	}
	if err := s.h.recordLedgerRebuildCursor(ctx, name, chunkEnd); err != nil {
		return false, fmt.Errorf("checkpoint %s: %w", chunkEnd, err)
	}
	return !chunkEnd.Before(windowEnd), nil
}

func initialLedgerLookback(name string) time.Duration {
	if name == "delivery_usage_5m" {
		return DeliveryLedgerInitialLookback
	}
	return LedgerInitialLookback
}

func ledgerRebuildChunkSpan(name string) time.Duration {
	if name == "delivery_usage_5m" {
		return DeliveryLedgerChunkSpan
	}
	return LedgerRebuildChunkSpan
}

func (h *AnalyticsHandler) getLedgerRebuildCursor(ctx context.Context, ledgerName string, defaultStart time.Time) (time.Time, error) {
	rows, err := h.clickhouse.Query(ctx, `
		SELECT max(last_processed_projection_ms)
		FROM periscope.ledger_rebuild_cursors_v2
		WHERE ledger_name = ?
		GROUP BY ledger_name`,
		ledgerName)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		cursor := defaultStart.UTC()
		h.observeLedgerCursorLag(ledgerName, cursor)
		return cursor, nil
	}
	var lastProcessedMS int64
	if err := rows.Scan(&lastProcessedMS); err != nil {
		return time.Time{}, err
	}
	if lastProcessedMS <= 0 {
		cursor := defaultStart.UTC()
		h.observeLedgerCursorLag(ledgerName, cursor)
		return cursor, nil
	}
	cursor := time.UnixMilli(lastProcessedMS).UTC()
	h.observeLedgerCursorLag(ledgerName, cursor)
	return cursor, nil
}

func (h *AnalyticsHandler) observeLedgerCursorLag(ledgerName string, cursor time.Time) {
	if h.metrics == nil || h.metrics.LedgerCursorLag == nil {
		return
	}
	h.metrics.LedgerCursorLag.Observe(ledgerName, cursor)
}

func (h *AnalyticsHandler) recordLedgerRebuildCursor(ctx context.Context, ledgerName string, processedThrough time.Time) error {
	batch, err := periscopeingestdb.PrepareLedgerRebuildCursor(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("ledger_rebuild_cursors prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.LedgerRebuildCursorRow{
		LedgerName: ledgerName, LastProcessedProjectionMS: processedThrough.UnixMilli(), UpdatedAtMS: time.Now().UnixMilli(),
	}); err != nil {
		return fmt.Errorf("ledger_rebuild_cursors append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("ledger_rebuild_cursors send: %w", err)
	}
	return nil
}

// --- viewer_usage_5m ---

// rebuildViewerUsage5m projects finalized viewer sessions across the
// 5-minute windows they overlap. Reads sessions whose projection_version_ms
// landed in the replay window — that bounds the rebuilder's work to
// "sessions we just learned about." A session finalized 5 minutes ago
// that spanned 2 hours produces 24 ledger rows in a single pass.
func (h *AnalyticsHandler) rebuildViewerUsage5m(ctx context.Context, windowStart, windowEnd time.Time) error {
	rows, err := h.clickhouse.Query(ctx, `
		WITH sessions AS (
			SELECT
				tenant_id, node_id, session_id, source_event_id,
				max(projection_version_ms)                          AS source_version_ms,
				argMax(cluster_id,           projection_version_ms) AS cluster_id,
				argMax(stream_id,            projection_version_ms) AS stream_id,
				argMax(source_started_at_ms, projection_version_ms) AS source_started_at_ms,
				argMax(source_ended_at_ms,   projection_version_ms) AS source_ended_at_ms,
				argMax(duration_seconds,    projection_version_ms) AS duration_seconds,
				argMax(uploaded_bytes,      projection_version_ms) AS uploaded_bytes,
				argMax(downloaded_bytes,    projection_version_ms) AS downloaded_bytes,
				argMax(closed_reason,       projection_version_ms) AS closed_reason
			FROM periscope.viewer_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
			GROUP BY tenant_id, node_id, session_id, source_event_id
		)
		SELECT
			tenant_id, node_id, session_id, source_version_ms,
			source_event_id, cluster_id, stream_id,
			source_started_at_ms, source_ended_at_ms,
			duration_seconds, uploaded_bytes, downloaded_bytes
		FROM sessions
		WHERE closed_reason = 'final'
		  AND source_started_at_ms > 0
		  AND source_ended_at_ms > source_started_at_ms`,
		windowStart.UnixMilli(), windowEnd.UnixMilli())
	if err != nil {
		return fmt.Errorf("viewer_usage_5m source query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type viewerSessionProjection struct {
		tenantID, nodeID, sessionID        string
		sourceVersionMS                    int64
		sourceEventID, clusterID, streamID string
		startMS, endMS                     int64
		durationSeconds                    uint32
		upBytes, downBytes                 uint64
	}

	emissions := make([]viewerUsageEmission, 0, LedgerEmissionBatchSize)
	flush := func() error {
		if len(emissions) == 0 {
			return nil
		}
		if writeErr := h.writeViewerUsage5m(ctx, emissions); writeErr != nil {
			return writeErr
		}
		emissions = emissions[:0]
		return nil
	}
	emit := func(emission viewerUsageEmission) error {
		emissions = append(emissions, emission)
		if len(emissions) >= LedgerEmissionBatchSize {
			return flush()
		}
		return nil
	}
	desiredByIdentity := make(map[viewerUsageIdentity]map[viewerUsageWindowKey]struct{})
	sourceVersionByIdentity := make(map[viewerUsageIdentity]int64)
	versionFloorMS := ledgerVersionFloorMS(ctx)
	hadSessions := false
	for rows.Next() {
		var s viewerSessionProjection
		if scanErr := rows.Scan(&s.tenantID, &s.nodeID, &s.sessionID, &s.sourceVersionMS, &s.sourceEventID, &s.clusterID, &s.streamID, &s.startMS, &s.endMS, &s.durationSeconds, &s.upBytes, &s.downBytes); scanErr != nil {
			return fmt.Errorf("viewer_usage_5m scan: %w", scanErr)
		}
		hadSessions = true
		s.sourceVersionMS = max(s.sourceVersionMS, versionFloorMS)
		totalSpanMS := s.endMS - s.startMS
		if totalSpanMS <= 0 {
			continue
		}
		if totalSpanMS > LedgerMaxSpan.Milliseconds() {
			h.logger.WithField("ledger", "viewer_usage_5m").Warn("Skipping over-span viewer fact without retracting prior ledger rows")
			if h.metrics != nil && h.metrics.HandlerWrites != nil {
				h.metrics.HandlerWrites.WithLabelValues("viewer_usage_5m", "quarantined_span").Inc()
			}
			continue
		}
		desiredKeys := map[viewerUsageWindowKey]struct{}{}
		identity := viewerUsageIdentity{tenantID: s.tenantID, nodeID: s.nodeID, sessionID: s.sessionID, sourceEventID: s.sourceEventID}
		desiredByIdentity[identity] = desiredKeys
		sourceVersionByIdentity[identity] = s.sourceVersionMS
		var cumulativeOverlapMS int64
		for _, window := range orderedWindowsForSpan(s.startMS, s.endMS) {
			windowMS, overlapMS := window.windowStartMS, window.overlapMS
			if overlapMS <= 0 {
				continue
			}
			desiredKeys[viewerUsageWindowKey{
				windowStartMS: windowMS,
				clusterID:     s.clusterID,
				streamID:      s.streamID,
			}] = struct{}{}
			previousOverlapMS := cumulativeOverlapMS
			cumulativeOverlapMS += overlapMS
			upObserved := mulDivUint64(s.upBytes, uint64(cumulativeOverlapMS), uint64(totalSpanMS)) -
				mulDivUint64(s.upBytes, uint64(previousOverlapMS), uint64(totalSpanMS))
			downObserved := mulDivUint64(s.downBytes, uint64(cumulativeOverlapMS), uint64(totalSpanMS)) -
				mulDivUint64(s.downBytes, uint64(previousOverlapMS), uint64(totalSpanMS))
			if emitErr := emit(viewerUsageEmission{
				windowStartMS:       windowMS,
				tenantID:            s.tenantID,
				clusterID:           s.clusterID,
				streamID:            s.streamID,
				nodeID:              s.nodeID,
				sessionID:           s.sessionID,
				sourceEventID:       s.sourceEventID,
				secondsObserved:     uint32(overlapMS / 1000),
				upObserved:          upObserved,
				downObserved:        downObserved,
				projectionVersionMS: s.sourceVersionMS,
			}); emitErr != nil {
				return emitErr
			}
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return fmt.Errorf("viewer_usage_5m iterate: %w", iterErr)
	}
	if !hadSessions {
		return nil
	}
	tombstones, err := h.viewerUsageTombstonesForProjectionWindow(ctx, windowStart, windowEnd, desiredByIdentity)
	if err != nil {
		return err
	}
	for identity, identityTombstones := range tombstones {
		for _, t := range identityTombstones {
			// A tombstone carries the version of the source state that no longer
			// covers its window, so it cancels only projections of older state.
			if err := emit(viewerUsageEmission{
				windowStartMS:       t.windowStartMS,
				tenantID:            identity.tenantID,
				clusterID:           t.clusterID,
				streamID:            t.streamID,
				nodeID:              identity.nodeID,
				sessionID:           identity.sessionID,
				sourceEventID:       identity.sourceEventID,
				projectionVersionMS: sourceVersionByIdentity[identity],
			}); err != nil {
				return err
			}
		}
	}
	return flush()
}

type viewerUsageEmission struct {
	windowStartMS                    int64
	tenantID, clusterID, streamID    string
	nodeID, sessionID, sourceEventID string
	secondsObserved                  uint32
	upObserved, downObserved         uint64
	projectionVersionMS              int64
}

func (h *AnalyticsHandler) writeViewerUsage5m(ctx context.Context, emissions []viewerUsageEmission) error {
	batch, err := periscopeingestdb.PrepareViewerUsage5m(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("viewer_usage_5m prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()

	for _, e := range emissions {
		tenantUUID, tenantErr := uuid.Parse(e.tenantID)
		if tenantErr != nil {
			return fmt.Errorf("viewer_usage_5m tenant_id %q: %w", e.tenantID, tenantErr)
		}
		streamUUID, streamErr := uuid.Parse(e.streamID)
		if streamErr != nil {
			return fmt.Errorf("viewer_usage_5m stream_id %q: %w", e.streamID, streamErr)
		}
		if err := batch.Append(periscopeingestdb.ViewerUsage5mRow{
			WindowStart: time.UnixMilli(e.windowStartMS).UTC(),
			TenantID:    tenantUUID, ClusterID: e.clusterID, StreamID: streamUUID, NodeID: e.nodeID, SessionID: e.sessionID,
			SecondsObserved: e.secondsObserved, UpBytesObserved: e.upObserved, DownBytesObserved: e.downObserved,
			SourceEventID: e.sourceEventID, ProjectionVersionMS: e.projectionVersionMS,
		}); err != nil {
			return fmt.Errorf("viewer_usage_5m append: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("viewer_usage_5m send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("viewer_usage_5m", "inserted").Add(float64(len(emissions)))
	}
	return nil
}

type viewerUsageWindowKey struct {
	windowStartMS int64
	clusterID     string
	streamID      string
}

// viewerUsageIdentity is one lifecycle of a viewer session: a Mist session id
// can end several lifecycles on a node, each with its own USER_END
// source_event_id and its own usage.
type viewerUsageIdentity struct {
	tenantID, nodeID, sessionID, sourceEventID string
}

type viewerUsageTombstone struct {
	viewerUsageWindowKey
}

func (h *AnalyticsHandler) viewerUsageTombstonesForProjectionWindow(ctx context.Context, windowStart, windowEnd time.Time, desiredByIdentity map[viewerUsageIdentity]map[viewerUsageWindowKey]struct{}) (map[viewerUsageIdentity][]viewerUsageTombstone, error) {
	out := make(map[viewerUsageIdentity][]viewerUsageTombstone)
	if len(desiredByIdentity) == 0 {
		return out, nil
	}
	// Every retained window of a changed session is a candidate, wherever its
	// earlier projections placed it: the newer state's span says nothing about
	// how far an older, longer state reached. The scan is pruned by tenant and
	// by the session_id bloom filter.
	rows, err := h.clickhouse.Query(ctx, `
		WITH changed AS (
			SELECT DISTINCT tenant_id, node_id, session_id, source_event_id
			FROM periscope.viewer_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
		)
		SELECT toString(ledger.tenant_id), ledger.node_id, ledger.session_id, ledger.source_event_id,
			toInt64(toUnixTimestamp(ledger.window_start)) * 1000 AS window_start_ms,
			ledger.cluster_id, toString(ledger.stream_id),
			argMax(ledger.seconds_observed, ledger.projection_version_ms) AS seconds_observed,
			argMax(ledger.up_bytes_observed, ledger.projection_version_ms) AS up_bytes_observed,
			argMax(ledger.down_bytes_observed, ledger.projection_version_ms) AS down_bytes_observed
		FROM periscope.viewer_usage_5m AS ledger
		WHERE ledger.projection_version_ms >= toUnixTimestamp64Milli(now64(3) - INTERVAL 90 DAY)
		  AND ledger.tenant_id IN (SELECT tenant_id FROM changed)
		  AND ledger.session_id IN (SELECT session_id FROM changed)
		  AND (ledger.tenant_id, ledger.node_id, ledger.session_id, ledger.source_event_id) IN
		      (SELECT tenant_id, node_id, session_id, source_event_id FROM changed)
		GROUP BY ledger.tenant_id, ledger.node_id, ledger.session_id, ledger.source_event_id, ledger.window_start, ledger.cluster_id, ledger.stream_id`,
		windowStart.UnixMilli(), windowEnd.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("viewer_usage_5m batched tombstone lookup: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			identity                 viewerUsageIdentity
			key                      viewerUsageWindowKey
			secondsObserved          uint32
			upObserved, downObserved uint64
		)
		if err := rows.Scan(&identity.tenantID, &identity.nodeID, &identity.sessionID, &identity.sourceEventID, &key.windowStartMS, &key.clusterID, &key.streamID, &secondsObserved, &upObserved, &downObserved); err != nil {
			return nil, fmt.Errorf("viewer_usage_5m batched tombstone scan: %w", err)
		}
		desired, eligible := desiredByIdentity[identity]
		if !eligible || (secondsObserved == 0 && upObserved == 0 && downObserved == 0) {
			continue
		}
		if _, current := desired[key]; current {
			continue
		}
		out[identity] = append(out[identity], viewerUsageTombstone{viewerUsageWindowKey: key})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("viewer_usage_5m batched tombstone iterate: %w", err)
	}
	return out, nil
}

// --- stream_runtime_5m ---

// rebuildStreamRuntime5m versions a final session's rows by its newest
// stream_sessions_final projection, which lies in [windowStart, windowEnd),
// raised to the version floor. Live rows have no source projection: they are
// versioned one millisecond below the larger of windowStart and the floor,
// so a later chunk's live rows replace them and every final row read by this
// or a later chunk outranks them.
func (h *AnalyticsHandler) rebuildStreamRuntime5m(ctx context.Context, windowStart, windowEnd time.Time) error {
	versionFloorMS := ledgerVersionFloorMS(ctx)
	batch, err := periscopeingestdb.PrepareStreamRuntime5m(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("stream_runtime_5m prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()

	rowsEmitted := 0
	var changedSessions []streamRuntimeSession
	// A chunk names the sessions whose finals it holds. Their rows come from
	// each session's current final. A later chunk may hold it, an earlier one
	// cannot, so the read starts at this chunk.
	rows, err := h.clickhouse.Query(ctx, `
		WITH changed AS (
			SELECT DISTINCT tenant_id, node_id, stream_id, source_event_id
			FROM periscope.stream_sessions_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
		), s AS (
			SELECT
				tenant_id, node_id, stream_id, source_event_id,
				max(final.projection_version_ms)                          AS source_version_ms,
				argMax(final.cluster_id,           final.projection_version_ms) AS cluster_id,
				argMax(final.stream_name,          final.projection_version_ms) AS stream_name,
				argMax(final.source_started_at_ms, final.projection_version_ms) AS source_started_at_ms,
				argMax(final.source_ended_at_ms,   final.projection_version_ms) AS source_ended_at_ms,
				argMax(final.total_viewers,        final.projection_version_ms) AS peak_viewers,
				argMax(final.closed_reason,        final.projection_version_ms) AS closed_reason,
				argMax(final.ingest_session_id,    final.projection_version_ms) AS ingest_session_id
			FROM periscope.stream_sessions_final AS final
			WHERE final.projection_version_ms >= ?
			  AND tenant_id IN (SELECT tenant_id FROM changed)
			  AND (tenant_id, node_id, stream_id, source_event_id) IN
			      (SELECT tenant_id, node_id, stream_id, source_event_id FROM changed)
			GROUP BY tenant_id, node_id, stream_id, source_event_id
		)
		SELECT
			tenant_id, node_id, cluster_id, stream_id, stream_name, source_event_id, source_version_ms,
			source_started_at_ms, source_ended_at_ms, peak_viewers, ingest_session_id
		FROM s
		WHERE closed_reason = 'final'
		  AND source_ended_at_ms > 0`,
		windowStart.UnixMilli(), windowEnd.UnixMilli(), windowStart.UnixMilli())
	if err != nil {
		return fmt.Errorf("stream_runtime_5m source query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			tenantID, nodeID, clusterID, streamID, streamName, sourceEventID, sessionID string
			projectionVersionMS, startMS, endMS                                         int64
			peakViewers                                                                 int64
		)
		if scanErr := rows.Scan(&tenantID, &nodeID, &clusterID, &streamID, &streamName, &sourceEventID, &projectionVersionMS, &startMS, &endMS, &peakViewers, &sessionID); scanErr != nil {
			return fmt.Errorf("stream_runtime_5m scan: %w", scanErr)
		}
		projectionVersionMS = max(projectionVersionMS, versionFloorMS)
		sessionID = ingestSessionID(sessionID)
		if startMS <= 0 || endMS <= startMS {
			resolved, lookupErr := h.lookupStreamRuntimeStart(ctx, tenantID, streamID, nodeID, clusterID, streamName, endMS)
			if lookupErr != nil {
				return lookupErr
			}
			if resolved.startedAtMS > 0 && resolved.startedAtMS < endMS {
				startMS = resolved.startedAtMS
				if sessionID == "" {
					sessionID = resolved.ingestSessionID
				}
			}
		}
		if startMS <= 0 || endMS <= startMS {
			if !isArtifactRuntimeStream(streamName) {
				h.logger.WithFields(logging.Fields{
					"tenant_id":       tenantID,
					"stream_id":       streamID,
					"node_id":         nodeID,
					"cluster_id":      clusterID,
					"stream_name":     streamName,
					"source_event_id": sourceEventID,
					"ended_at_ms":     endMS,
				}).Warn("Skipping stream runtime projection: missing resolved stream start")
			}
			continue
		}
		session := streamRuntimeSession{
			tenantID: tenantID, nodeID: nodeID, clusterID: clusterID, streamID: streamID, endEventID: sourceEventID,
			ingestSessionID: sessionID, startMS: startMS, endMS: endMS, peakViewers: peakViewers, versionMS: projectionVersionMS,
		}
		emitted, appendErr := appendStreamRuntimeSpan(batch, tenantID, clusterID, streamID, session.key(), startMS, endMS, peakViewers, projectionVersionMS)
		if appendErr != nil {
			return appendErr
		}
		rowsEmitted += emitted
		changedSessions = append(changedSessions, session)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("stream_runtime_5m iterate: %w", rowsErr)
	}
	retracted, err := h.retractStreamRuntime(ctx, batch, changedSessions)
	if err != nil {
		return err
	}
	rowsEmitted += retracted

	liveRows, err := h.clickhouse.Query(ctx, `
		SELECT
			toString(s.tenant_id) AS tenant_id,
			s.node_id AS node_id,
			ifNull(nullIf(e.cluster_id, ''), '') AS cluster_id,
			toString(s.stream_id) AS stream_id,
			s.internal_name AS stream_name,
			ifNull(s.started_at, s.updated_at) AS started_at,
			toInt64(s.current_viewers) AS peak_viewers,
			s.ingest_session_id AS ingest_session_id
		FROM periscope.stream_state_current AS s FINAL
		LEFT JOIN (
			SELECT
				tenant_id,
				stream_id,
				node_id,
				internal_name,
				argMaxIf(cluster_id, timestamp, cluster_id != '') AS cluster_id
			FROM periscope.stream_event_log
			WHERE status = 'live'
			  AND event_type IN ('stream_start', 'stream_lifecycle', 'stream_buffer', 'track_list_update')
			GROUP BY tenant_id, stream_id, node_id, internal_name
		) AS e
			ON e.tenant_id = s.tenant_id
		   AND e.stream_id = s.stream_id
		   AND e.node_id = s.node_id
		   AND e.internal_name = s.internal_name
		WHERE s.status = 'live'
		  AND ifNull(s.started_at, s.updated_at) < ?
		  AND now() >= ?`,
		windowEnd, windowStart)
	if err != nil {
		return fmt.Errorf("stream_runtime_5m live source query: %w", err)
	}
	defer func() { _ = liveRows.Close() }()

	liveEndMS := time.Now().UTC().UnixMilli()
	if windowEndMS := windowEnd.UnixMilli(); liveEndMS > windowEndMS {
		liveEndMS = windowEndMS
	}
	liveProjectionVersionMS := max(windowStart.UnixMilli(), versionFloorMS) - 1
	type liveState struct {
		session               liveStreamSession
		clusterID, streamName string
		peakViewers           int64
	}
	var states []liveState
	var sessions []liveStreamSession
	for liveRows.Next() {
		var state liveState
		var startedAt time.Time
		if scanErr := liveRows.Scan(&state.session.tenantID, &state.session.nodeID, &state.clusterID, &state.session.streamID,
			&state.streamName, &startedAt, &state.peakViewers, &state.session.ingestSessionID); scanErr != nil {
			return fmt.Errorf("stream_runtime_5m live scan: %w", scanErr)
		}
		if state.clusterID == "" || isArtifactRuntimeStream(state.streamName) {
			continue
		}
		state.session.ingestSessionID = ingestSessionID(state.session.ingestSessionID)
		state.session.startedAtMS = startedAt.UTC().UnixMilli()
		states = append(states, state)
		sessions = append(sessions, state.session)
	}
	if rowsErr := liveRows.Err(); rowsErr != nil {
		return fmt.Errorf("stream_runtime_5m live iterate: %w", rowsErr)
	}
	endedSessions, err := h.endedLiveSessions(ctx, sessions)
	if err != nil {
		return err
	}
	for _, state := range states {
		if _, ended := endedSessions[state.session]; ended {
			continue
		}
		tenantID, streamID, nodeID := state.session.tenantID, state.session.streamID, state.session.nodeID
		clusterID, peakViewers := state.clusterID, state.peakViewers
		// The session key must equal the one the session's final row gets, so
		// the final rows replace these live rows instead of adding to them. The
		// final row's start and ingest session come from this resolver, which
		// prefers the event log; stream_state_current.started_at is the
		// Mist-reported start and can differ from it by a second.
		session, lookupErr := h.lookupStreamRuntimeStart(ctx, tenantID, streamID, nodeID, clusterID, state.streamName, liveEndMS)
		if lookupErr != nil {
			return lookupErr
		}
		if session.startedAtMS <= 0 {
			session = streamStart{startedAtMS: state.session.startedAtMS, ingestSessionID: state.session.ingestSessionID}
		}
		sessionStartMS := session.startedAtMS
		startMS := sessionStartMS
		if windowStartMS := windowStart.UnixMilli(); startMS < windowStartMS {
			startMS = windowStartMS
		}
		if startMS <= 0 || liveEndMS <= startMS {
			continue
		}
		sourceEventID := streamRuntimeKey(tenantID, nodeID, streamID, session.ingestSessionID, sessionStartMS)
		emitted, err := appendStreamRuntimeSpan(batch, tenantID, clusterID, streamID, sourceEventID, startMS, liveEndMS, peakViewers, liveProjectionVersionMS)
		if err != nil {
			return err
		}
		rowsEmitted += emitted
	}

	if rowsEmitted == 0 {
		return nil
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("stream_runtime_5m send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("stream_runtime_5m", "inserted").Add(float64(rowsEmitted))
	}
	return nil
}

// streamRuntimeKey is the stream_runtime_5m key of one session. A push session
// is keyed by its Foghorn ingest session id, which its live and final rows
// both resolve whichever of its start events reached the event log first. A
// session without one (a pulled stream, or a row written before the id was
// recorded) is keyed by its resolved start.
func streamRuntimeKey(tenantID, nodeID, streamID, ingestSessionID string, sourceStartedAtMS int64) string {
	if ingestSessionID != "" {
		return fmt.Sprintf("stream-runtime:%s:%s:ingest:%s", tenantID, streamID, ingestSessionID)
	}
	return streamRuntimeSessionKey(tenantID, nodeID, streamID, sourceStartedAtMS)
}

func streamRuntimeSessionKey(tenantID, nodeID, streamID string, sourceStartedAtMS int64) string {
	return fmt.Sprintf("stream-runtime:%s:%s:%s:%d", tenantID, nodeID, streamID, sourceStartedAtMS)
}

// streamRuntimeSession is a stream session as one of its finals projects it.
type streamRuntimeSession struct {
	tenantID, nodeID, clusterID, streamID string
	endEventID, ingestSessionID           string
	startMS, endMS, peakViewers           int64
	versionMS                             int64
}

func (s streamRuntimeSession) key() string {
	return streamRuntimeKey(s.tenantID, s.nodeID, s.streamID, s.ingestSessionID, s.startMS)
}

func (s streamRuntimeSession) startKey() string {
	return streamRuntimeSessionKey(s.tenantID, s.nodeID, s.streamID, s.startMS)
}

type streamRuntimeIdentity struct{ nodeID, endEventID string }

func (s streamRuntimeSession) identity() streamRuntimeIdentity {
	return streamRuntimeIdentity{s.nodeID, s.endEventID}
}

type tenantStream struct{ tenantID, streamID string }

func (s streamRuntimeSession) stream() tenantStream { return tenantStream{s.tenantID, s.streamID} }

// streamRuntimeCell is the identity of one stream_runtime_5m value.
type streamRuntimeCell struct {
	windowStartMS       int64
	tenantID, clusterID string
	streamID, key       string
}

type streamRuntimeValue struct {
	activeSeconds, peakViewers uint32
	versionMS                  int64
}

// eachCell calls visit with every ledger cell the session covers.
func (s streamRuntimeSession) eachCell(visit func(streamRuntimeCell, streamRuntimeValue)) {
	if s.clusterID == "" {
		return
	}
	key := s.key()
	for _, window := range orderedWindowsForSpan(s.startMS, s.endMS) {
		visit(streamRuntimeCell{window.windowStartMS, s.tenantID, s.clusterID, s.streamID, key},
			streamRuntimeValue{uint32(window.overlapMS / 1000), uint32(max(s.peakViewers, 0)), s.versionMS})
	}
}

// streamReadMargin separates a session's start from the oldest projection
// version that can belong to it: an edge clock can run streamClockSkew ahead
// of the versions, and a live row's version can trail its window by one chunk.
const streamReadMargin = streamClockSkew + LedgerRebuildChunkSpan

// streamReadMaxStreams bounds the streams one query names, which keeps its
// text under ClickHouse's max_query_size.
const streamReadMaxStreams = 500

// streamReadAgeTiers separate the streams of one query by the age of their
// sessions, so that a long session does not widen the read of short ones.
var streamReadAgeTiers = []time.Duration{2 * 24 * time.Hour, 8 * 24 * time.Hour, 32 * 24 * time.Hour}

// streamReadBatch is the streams of one query and the oldest time it needs.
type streamReadBatch struct {
	streams []tenantStream
	fromMS  int64
}

func (b streamReadBatch) args() (tenantIDs, streamIDs []string) {
	for _, stream := range b.streams {
		tenantIDs, streamIDs = append(tenantIDs, stream.tenantID), append(streamIDs, stream.streamID)
	}
	return tenantIDs, streamIDs
}

// streamReadBatches groups streams by the start of their oldest session.
func streamReadBatches(oldestStartMS map[tenantStream]int64, now time.Time) []streamReadBatch {
	streams := make([]tenantStream, 0, len(oldestStartMS))
	for stream := range oldestStartMS {
		streams = append(streams, stream)
	}
	slices.SortFunc(streams, func(a, b tenantStream) int {
		return cmp.Or(cmp.Compare(oldestStartMS[b], oldestStartMS[a]),
			strings.Compare(a.tenantID, b.tenantID), strings.Compare(a.streamID, b.streamID))
	})
	tier := func(startMS int64) int {
		age := now.Sub(time.UnixMilli(startMS))
		for i, limit := range streamReadAgeTiers {
			if age <= limit {
				return i
			}
		}
		return len(streamReadAgeTiers)
	}
	var batches []streamReadBatch
	batchTier := -1
	for _, stream := range streams {
		startMS := oldestStartMS[stream]
		if next := tier(startMS); next != batchTier || len(batches[len(batches)-1].streams) == streamReadMaxStreams {
			batches, batchTier = append(batches, streamReadBatch{}), next
		}
		batch := &batches[len(batches)-1]
		batch.streams = append(batch.streams, stream)
		batch.fromMS = max(0, startMS-streamReadMargin.Milliseconds())
	}
	return batches
}

// streamReadFilter restricts a query to a batch's streams. Its arguments are
// the batch's tenant ids, then its tenant ids and stream ids.
const streamReadFilter = `tenant_id IN (SELECT toUUID(arrayJoin(?)))
		  AND (tenant_id, stream_id) IN (SELECT toUUID(pair.1), toUUID(pair.2) FROM (SELECT arrayJoin(arrayZip(?, ?)) AS pair))`

// retractStreamRuntime makes the ledger match the current finals of the
// changed sessions where earlier projections differ from them:
//
//   - A cell of an earlier final is zeroed, even when the ledger does not hold
//     it, because a replica that stalled on that final's chunk can still write
//     it at a lower version. When another session's current final covers the
//     cell, the earlier final overwrote that session's value, so the cell gets
//     that value back.
//   - The session's other ledger rows, under another key, cluster or window,
//     are zeroed, such as live rows past an end that arrived late. A cell that
//     a current final covers is kept.
//
// The written rows carry the version of the current final.
//
// Every row to correct has a version within streamReadMargin of the session's
// start or later. projectStreamSessionFinal keeps a session's start no later
// than its first final's version, and ledger rows of a final carry at least
// its version. A live row belongs to a window the session was live in, and
// its version is at most one chunk before that window.
func (h *AnalyticsHandler) retractStreamRuntime(ctx context.Context, batch *periscopeingestdb.Writer[periscopeingestdb.StreamRuntime5mRow], changed []streamRuntimeSession) (int, error) {
	changedByStream := make(map[tenantStream][]streamRuntimeSession)
	oldestStartMS := make(map[tenantStream]int64)
	for _, session := range changed {
		stream := session.stream()
		if oldest, seen := oldestStartMS[stream]; !seen || session.startMS < oldest {
			oldestStartMS[stream] = session.startMS
		}
		changedByStream[stream] = append(changedByStream[stream], session)
	}
	written := 0
	for _, read := range streamReadBatches(oldestStartMS, time.Now()) {
		corrections, err := h.streamRuntimeCorrections(ctx, read, changedByStream)
		if err != nil {
			return written, err
		}
		for cell, value := range corrections {
			tenantUUID, parseErr := uuid.Parse(cell.tenantID)
			if parseErr != nil {
				return written, fmt.Errorf("stream_runtime_5m tenant_id %q: %w", cell.tenantID, parseErr)
			}
			streamUUID, parseErr := uuid.Parse(cell.streamID)
			if parseErr != nil {
				return written, fmt.Errorf("stream_runtime_5m stream_id %q: %w", cell.streamID, parseErr)
			}
			if err := batch.Append(periscopeingestdb.StreamRuntime5mRow{
				WindowStart: time.UnixMilli(cell.windowStartMS).UTC(), TenantID: tenantUUID, ClusterID: cell.clusterID,
				StreamID: streamUUID, SourceEventID: cell.key, ActiveSeconds: value.activeSeconds,
				PeakViewers: value.peakViewers, ProjectionVersionMS: value.versionMS,
			}); err != nil {
				return written, fmt.Errorf("stream_runtime_5m append: %w", err)
			}
			written++
		}
	}
	return written, nil
}

// streamRuntimeCorrections returns the rows that correct a batch's streams.
//
// A final that covers a cell ends after the cell's window starts, so its
// version is no older than streamReadMargin before that window. When a
// correction reaches an older window than the read covered, the finals are
// read from there before the correction is decided.
func (h *AnalyticsHandler) streamRuntimeCorrections(ctx context.Context, read streamReadBatch, changed map[tenantStream][]streamRuntimeSession) (map[streamRuntimeCell]streamRuntimeValue, error) {
	finals, err := h.streamRuntimeFinals(ctx, read, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	ledger, err := h.streamRuntimeLedgerCells(ctx, read)
	if err != nil {
		return nil, err
	}
	for {
		corrections := make(map[streamRuntimeCell]streamRuntimeValue)
		for _, stream := range read.streams {
			if err := h.correctStreamRuntime(ctx, changed[stream], finals[stream], ledger[stream], corrections); err != nil {
				return nil, err
			}
		}
		fromMS := read.fromMS
		for cell := range corrections {
			fromMS = min(fromMS, max(0, cell.windowStartMS-streamReadMargin.Milliseconds()))
		}
		if fromMS == read.fromMS {
			return corrections, nil
		}
		older, err := h.streamRuntimeFinals(ctx, streamReadBatch{streams: read.streams, fromMS: fromMS}, read.fromMS)
		if err != nil {
			return nil, err
		}
		for stream, history := range older {
			finals[stream] = append(finals[stream], history...)
		}
		read.fromMS = fromMS
	}
}

// correctStreamRuntime adds the rows that correct one stream.
func (h *AnalyticsHandler) correctStreamRuntime(ctx context.Context, changed, finals []streamRuntimeSession, ledger []streamRuntimeCell, corrections map[streamRuntimeCell]streamRuntimeValue) error {
	current := make(map[streamRuntimeIdentity]streamRuntimeSession)
	for _, final := range finals {
		if newest, ok := current[final.identity()]; !ok || final.versionMS > newest.versionMS {
			current[final.identity()] = final
		}
	}
	for _, session := range changed {
		current[session.identity()] = session
	}
	covered := make(map[streamRuntimeCell]streamRuntimeValue)
	coveredBy := make(map[streamRuntimeCell]map[streamRuntimeIdentity]struct{})
	for identity, final := range current {
		final.eachCell(func(cell streamRuntimeCell, value streamRuntimeValue) {
			if kept, ok := covered[cell]; !ok || value.versionMS > kept.versionMS {
				covered[cell] = value
			}
			if coveredBy[cell] == nil {
				coveredBy[cell] = make(map[streamRuntimeIdentity]struct{})
			}
			coveredBy[cell][identity] = struct{}{}
		})
	}
	correct := func(cell streamRuntimeCell, value streamRuntimeValue, versionMS int64) {
		value.versionMS = max(versionMS, value.versionMS, corrections[cell].versionMS)
		corrections[cell] = value
	}

	owners := make(map[string]int64)
	for _, session := range changed {
		for _, final := range append([]streamRuntimeSession{session}, finals...) {
			if final.identity() != session.identity() {
				continue
			}
			for _, key := range []string{final.key(), final.startKey()} {
				owners[key] = max(owners[key], session.versionMS)
			}
			final.eachCell(func(cell streamRuntimeCell, _ streamRuntimeValue) {
				if _, own := coveredBy[cell][session.identity()]; !own {
					// The zero value when no current final covers the cell.
					correct(cell, covered[cell], session.versionMS)
				}
			})
		}
	}

	for _, cell := range ledger {
		if _, kept := covered[cell]; kept {
			continue
		}
		versionMS, known := owners[cell.key]
		if !known {
			var err error
			if versionMS, err = h.streamRuntimeKeyOwnerVersion(ctx, cell.key, changed, finals); err != nil {
				return err
			}
			owners[cell.key] = versionMS
		}
		if versionMS > 0 {
			correct(cell, streamRuntimeValue{}, versionMS)
		}
	}
	return nil
}

// streamRuntimeFinals returns the finals of a batch's streams projected from
// the batch's oldest time until beforeMS, with every version they have there.
func (h *AnalyticsHandler) streamRuntimeFinals(ctx context.Context, read streamReadBatch, beforeMS int64) (map[tenantStream][]streamRuntimeSession, error) {
	tenantIDs, streamIDs := read.args()
	rows, err := h.clickhouse.Query(ctx, `
		SELECT toString(tenant_id), node_id, cluster_id, toString(stream_id), source_event_id, ingest_session_id,
			source_started_at_ms, source_ended_at_ms, total_viewers, projection_version_ms
		FROM periscope.stream_sessions_final AS final_history
		WHERE projection_version_ms >= ? AND projection_version_ms < ?
		  AND `+streamReadFilter+`
		  AND closed_reason = 'final'`, read.fromMS, beforeMS, tenantIDs, tenantIDs, streamIDs)
	if err != nil {
		return nil, fmt.Errorf("stream_runtime_5m final history query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[tenantStream][]streamRuntimeSession)
	for rows.Next() {
		var final streamRuntimeSession
		if scanErr := rows.Scan(&final.tenantID, &final.nodeID, &final.clusterID, &final.streamID, &final.endEventID,
			&final.ingestSessionID, &final.startMS, &final.endMS, &final.peakViewers, &final.versionMS); scanErr != nil {
			return nil, fmt.Errorf("stream_runtime_5m final history scan: %w", scanErr)
		}
		final.ingestSessionID = ingestSessionID(final.ingestSessionID)
		out[final.stream()] = append(out[final.stream()], final)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("stream_runtime_5m final history iterate: %w", rowsErr)
	}
	return out, nil
}

// streamRuntimeLedgerCells returns the nonzero cells of a batch's streams
// written from the batch's oldest time on. It reads the table, whose sort key
// holds the version, because stream_runtime_5m_v can only filter on it after
// aggregating. The newest version of a cell is in the read whenever any is.
func (h *AnalyticsHandler) streamRuntimeLedgerCells(ctx context.Context, read streamReadBatch) (map[tenantStream][]streamRuntimeCell, error) {
	tenantIDs, streamIDs := read.args()
	rows, err := h.clickhouse.Query(ctx, `
		SELECT toInt64(toUnixTimestamp(window_start)) * 1000, toString(tenant_id), cluster_id, toString(stream_id), source_event_id
		FROM periscope.stream_runtime_5m
		WHERE projection_version_ms >= ?
		  AND `+streamReadFilter+`
		GROUP BY window_start, tenant_id, cluster_id, stream_id, source_event_id
		HAVING argMax(active_seconds, projection_version_ms) > 0`, read.fromMS, tenantIDs, tenantIDs, streamIDs)
	if err != nil {
		return nil, fmt.Errorf("stream_runtime_5m ledger query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	cells := make(map[tenantStream][]streamRuntimeCell)
	for rows.Next() {
		var cell streamRuntimeCell
		if scanErr := rows.Scan(&cell.windowStartMS, &cell.tenantID, &cell.clusterID, &cell.streamID, &cell.key); scanErr != nil {
			return nil, fmt.Errorf("stream_runtime_5m ledger scan: %w", scanErr)
		}
		stream := tenantStream{cell.tenantID, cell.streamID}
		cells[stream] = append(cells[stream], cell)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("stream_runtime_5m ledger iterate: %w", rowsErr)
	}
	return cells, nil
}

// streamRuntimeKeyOwnerVersion returns the version of the changed session
// that owns a ledger key none of its finals carries, or 0 when none does. A
// start key belongs to the session on its node that spans the start. An
// ingest key belongs to the session its ingest session reconnected into.
func (h *AnalyticsHandler) streamRuntimeKeyOwnerVersion(ctx context.Context, key string, changed, finals []streamRuntimeSession) (int64, error) {
	for _, session := range changed {
		startPrefix := strings.TrimSuffix(streamRuntimeSessionKey(session.tenantID, session.nodeID, session.streamID, 0), "0")
		if suffix, ok := strings.CutPrefix(key, startPrefix); ok {
			if startMS, err := strconv.ParseInt(suffix, 10, 64); err == nil && startMS >= session.startMS && startMS < session.endMS {
				return session.versionMS, nil
			}
			continue
		}
		ingestPrefix := fmt.Sprintf("stream-runtime:%s:%s:ingest:", session.tenantID, session.streamID)
		keyed, ok := strings.CutPrefix(key, ingestPrefix)
		if !ok {
			continue
		}
		if ingestsession.EndEventID(keyed) == session.endEventID {
			return session.versionMS, nil
		}
		// Another session's end names this ingest session as its last.
		if slices.ContainsFunc(finals, func(final streamRuntimeSession) bool {
			return final.endEventID == ingestsession.EndEventID(keyed)
		}) {
			continue
		}
		reconnected, err := h.reconnectedIngestSessions(ctx, session)
		if err != nil {
			return 0, err
		}
		if slices.Contains(reconnected, keyed) {
			return session.versionMS, nil
		}
	}
	return 0, nil
}

// reconnectedIngestSessions returns the ingest sessions that opened on the
// session's node between its start and its last ingest session, the one its
// end event id names.
func (h *AnalyticsHandler) reconnectedIngestSessions(ctx context.Context, session streamRuntimeSession) ([]string, error) {
	tenantUUID, err := uuid.Parse(session.tenantID)
	if err != nil {
		return nil, fmt.Errorf("stream_runtime_5m tenant_id %q: %w", session.tenantID, err)
	}
	streamUUID, err := uuid.Parse(session.streamID)
	if err != nil {
		return nil, fmt.Errorf("stream_runtime_5m stream_id %q: %w", session.streamID, err)
	}
	rows, err := h.clickhouse.Query(ctx, `
		SELECT toString(event_id), min(timestamp) AS opened_at
		FROM periscope.stream_event_log
		WHERE tenant_id = ? AND stream_id = ? AND node_id = ? AND event_type = 'stream_start'
		  AND timestamp >= ? AND timestamp <= ?
		GROUP BY event_id
		ORDER BY opened_at`,
		tenantUUID, streamUUID, session.nodeID,
		time.UnixMilli(session.startMS).UTC(), time.UnixMilli(session.endMS).UTC())
	if err != nil {
		return nil, fmt.Errorf("stream_runtime_5m reconnect query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var opened []string
	for rows.Next() {
		var sessionID string
		var openedAt time.Time
		if scanErr := rows.Scan(&sessionID, &openedAt); scanErr != nil {
			return nil, fmt.Errorf("stream_runtime_5m reconnect scan: %w", scanErr)
		}
		opened = append(opened, sessionID)
		if ingestsession.EndEventID(sessionID) == session.endEventID {
			return opened, rows.Err()
		}
	}
	return nil, rows.Err()
}

// liveStreamSession is the session a live report of a stream belongs to.
// startedAtMS is the start Foghorn recorded while the session was active.
type liveStreamSession struct {
	tenantID, streamID, nodeID string
	ingestSessionID            string
	startedAtMS                int64
}

func (s liveStreamSession) stream() tenantStream { return tenantStream{s.tenantID, s.streamID} }

// endedLiveSessions returns the sessions that already ended: their reports
// reached Periscope after their ends. A push session ended when its own end
// arrived, as an event or as a final. A source without an ingest session ended
// when its start lies in the first half of a final on its node. A final's end
// is stamped when the edge received it, so a source that restarted at once can
// start before it.
//
// A session is active when Foghorn records its start, so its end event and its
// final are no older than streamReadMargin before that start.
func (h *AnalyticsHandler) endedLiveSessions(ctx context.Context, sessions []liveStreamSession) (map[liveStreamSession]struct{}, error) {
	byStream := make(map[tenantStream][]liveStreamSession)
	oldestStartMS := make(map[tenantStream]int64)
	for _, session := range sessions {
		stream := session.stream()
		if oldest, seen := oldestStartMS[stream]; !seen || session.startedAtMS < oldest {
			oldestStartMS[stream] = session.startedAtMS
		}
		byStream[stream] = append(byStream[stream], session)
	}
	ended := make(map[liveStreamSession]struct{})
	for _, read := range streamReadBatches(oldestStartMS, time.Now()) {
		push := false
		for _, stream := range read.streams {
			push = push || slices.ContainsFunc(byStream[stream], func(s liveStreamSession) bool { return s.ingestSessionID != "" })
		}
		markEnd := func(stream tenantStream, endEventID string) {
			for _, session := range byStream[stream] {
				if session.ingestSessionID != "" && ingestsession.EndEventID(session.ingestSessionID) == endEventID {
					ended[session] = struct{}{}
				}
			}
		}
		finals, err := h.streamRuntimeFinals(ctx, read, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		for stream, history := range finals {
			for _, final := range history {
				markEnd(stream, final.endEventID)
				for _, session := range byStream[stream] {
					if session.ingestSessionID == "" && session.nodeID == final.nodeID &&
						final.endMS > session.startedAtMS && final.startMS+final.endMS > 2*session.startedAtMS {
						ended[session] = struct{}{}
					}
				}
			}
		}
		if !push {
			continue
		}
		if err := h.eachStreamEndEvent(ctx, read, markEnd); err != nil {
			return nil, err
		}
	}
	return ended, nil
}

// eachStreamEndEvent calls visit with the end events of a batch's streams
// logged from the batch's oldest time on.
func (h *AnalyticsHandler) eachStreamEndEvent(ctx context.Context, read streamReadBatch, visit func(tenantStream, string)) error {
	tenantIDs, streamIDs := read.args()
	rows, err := h.clickhouse.Query(ctx, `
		SELECT DISTINCT toString(tenant_id), toString(stream_id), toString(event_id)
		FROM periscope.stream_event_log AS end_events
		WHERE timestamp >= ?
		  AND `+streamReadFilter+`
		  AND event_type = 'stream_end'`, time.UnixMilli(read.fromMS).UTC(), tenantIDs, tenantIDs, streamIDs)
	if err != nil {
		return fmt.Errorf("stream_runtime_5m end event query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var stream tenantStream
		var endEventID string
		if scanErr := rows.Scan(&stream.tenantID, &stream.streamID, &endEventID); scanErr != nil {
			return fmt.Errorf("stream_runtime_5m end event scan: %w", scanErr)
		}
		visit(stream, endEventID)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("stream_runtime_5m end event iterate: %w", rowsErr)
	}
	return nil
}

func appendStreamRuntimeSpan(batch *periscopeingestdb.Writer[periscopeingestdb.StreamRuntime5mRow], tenantID, clusterID, streamID, sourceEventID string, startMS, endMS, peakViewers, projectionVersionMS int64) (int, error) {
	if startMS <= 0 || endMS <= startMS || clusterID == "" || streamID == "" {
		return 0, nil
	}
	tenantUUID, err := uuid.Parse(tenantID)
	if err != nil {
		return 0, fmt.Errorf("stream_runtime_5m tenant_id %q: %w", tenantID, err)
	}
	streamUUID, err := uuid.Parse(streamID)
	if err != nil {
		return 0, fmt.Errorf("stream_runtime_5m stream_id %q: %w", streamID, err)
	}
	pv := uint32(peakViewers)
	if peakViewers < 0 {
		pv = 0
	}
	rowsEmitted := 0
	for windowMS, overlapMS := range windowsForSpan(startMS, endMS) {
		if overlapMS <= 0 {
			continue
		}
		activeSeconds := uint32(overlapMS / 1000)
		if err := batch.Append(periscopeingestdb.StreamRuntime5mRow{
			WindowStart: time.UnixMilli(windowMS).UTC(),
			TenantID:    tenantUUID, ClusterID: clusterID, StreamID: streamUUID,
			ActiveSeconds: activeSeconds, PeakViewers: pv,
			SourceEventID: sourceEventID, ProjectionVersionMS: projectionVersionMS,
		}); err != nil {
			return rowsEmitted, fmt.Errorf("stream_runtime_5m append: %w", err)
		}
		rowsEmitted++
	}
	return rowsEmitted, nil
}

func isArtifactRuntimeStream(streamName string) bool {
	for _, candidate := range []string{strings.TrimSpace(streamName), strings.TrimSpace(mist.ExtractInternalName(streamName))} {
		if candidate == "" {
			continue
		}
		if streamident.Parse(candidate).IsArtifact() {
			return true
		}
	}
	return false
}

func (h *AnalyticsHandler) lookupStreamRuntimeStart(ctx context.Context, tenantID, streamID, nodeID, clusterID, streamName string, fallbackEndedAtMS int64) (streamStart, error) {
	parsedTenantID, err := uuid.Parse(tenantID)
	if err != nil {
		return streamStart{}, fmt.Errorf("parse stream runtime tenant_id %q: %w", tenantID, err)
	}
	parsedStreamID, err := uuid.Parse(streamID)
	if err != nil {
		return streamStart{}, fmt.Errorf("parse stream runtime stream_id %q: %w", streamID, err)
	}
	return h.lookupStreamStart(ctx, streamStartLookup{
		tenantID:     parsedTenantID,
		streamID:     parsedStreamID,
		nodeID:       nodeID,
		clusterID:    clusterID,
		internalName: mist.ExtractInternalName(streamName),
	}, fallbackEndedAtMS), nil
}

// --- storage_gb_seconds_5m ---

// rebuildStorageGBSeconds5m integrates total_bytes over time per
// (tenant, cluster, scope, provider attribution), bucketing GB-seconds
// into 5-minute windows under a hold-constant-between-snapshots assumption.
//
// Cursor is on `ingested_at_ms` (NOT the source `timestamp`): a snapshot
// recorded at 10:00 but ingested at 10:15 lands in the cursor pass
// covering ingest time ~10:15, not the cursor pass that walked
// timestamp 10:00. Without this, a delayed snapshot would be silently
// skipped after the cursor advanced past its source window.
//
// Affected-bucket recompute: for each snapshot ingested in this cursor
// window, we recompute both the source bucket and the immediately
// preceding bucket. The preceding bucket can only be fully closed once a
// later snapshot arrives. Each affected bucket gets its own seed
// snapshot at-or-before bucket_start so the leading edge integrates
// cleanly. Billing walks this ledger by first projection time, so a
// bucket's first projection is normal usage; only subsequent projection
// changes produce correction rows.
func (h *AnalyticsHandler) rebuildStorageGBSeconds5m(ctx context.Context, windowStart, windowEnd time.Time) error {
	cursorStartMS := windowStart.UnixMilli()
	cursorEndMS := windowEnd.UnixMilli()
	rows, err := h.clickhouse.Query(ctx, `
		WITH newly_ingested AS (
			SELECT
				tenant_id, cluster_id, storage_scope,
				storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
				toStartOfFiveMinute(timestamp) AS source_bucket
			FROM periscope.storage_snapshots
			WHERE ingested_at_ms >= ? AND ingested_at_ms < ?
		),
		affected_buckets AS (
			SELECT DISTINCT
				tenant_id, cluster_id, storage_scope,
				storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
				bucket_start
			FROM (
				SELECT
					tenant_id, cluster_id, storage_scope,
					storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
					source_bucket AS bucket_start
				FROM newly_ingested

				UNION ALL

				SELECT
					tenant_id, cluster_id, storage_scope,
					storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
					source_bucket - INTERVAL 5 MINUTE AS bucket_start
				FROM newly_ingested
			)
		)
		SELECT tenant_id, cluster_id, storage_scope,
		       storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
		       ts_ms, ingested_at_ms, total_bytes, file_count
		FROM (
			-- All snapshots whose timestamp falls in (or just after) any
			-- bucket touched by recently-ingested rows. The +5 minute
			-- extension covers the closing edge of each bucket.
			SELECT
				s.tenant_id,
				s.cluster_id,
				s.storage_scope,
				s.storage_provider_tenant_id,
				s.storage_provider_cluster_id,
				s.storage_backend,
				toInt64(toUnixTimestamp(s.timestamp)) * 1000 AS ts_ms,
				s.ingested_at_ms,
				s.total_bytes,
				s.file_count
			FROM periscope.storage_snapshots s
			WHERE (s.tenant_id, s.cluster_id, s.storage_scope,
			       s.storage_provider_tenant_id, s.storage_provider_cluster_id, s.storage_backend,
			       toStartOfFiveMinute(s.timestamp)) IN (SELECT * FROM affected_buckets)
			   OR (s.tenant_id, s.cluster_id, s.storage_scope,
			       s.storage_provider_tenant_id, s.storage_provider_cluster_id, s.storage_backend,
			       toStartOfFiveMinute(s.timestamp - INTERVAL 5 MINUTE)) IN (SELECT * FROM affected_buckets)
			UNION ALL
			-- Seed: latest snapshot at-or-before each affected bucket's
			-- start, per (key, bucket), so every affected bucket's leading
			-- edge has its own anchor for hold-constant integration. A
			-- key-only LIMIT 1 BY would pick only the seed nearest the
			-- latest affected bucket and starve earlier buckets.
			SELECT tenant_id, cluster_id, storage_scope,
			       storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
			       ts_ms, ingested_at_ms, total_bytes, file_count
			FROM (
				SELECT
					s.tenant_id,
					s.cluster_id,
					s.storage_scope,
					s.storage_provider_tenant_id,
					s.storage_provider_cluster_id,
					s.storage_backend,
					a.bucket_start                         AS bucket_start,
					toInt64(toUnixTimestamp(s.timestamp)) * 1000 AS ts_ms,
					s.ingested_at_ms,
					s.total_bytes,
					s.file_count
				FROM periscope.storage_snapshots s
				INNER JOIN affected_buckets a USING (
					tenant_id, cluster_id, storage_scope,
					storage_provider_tenant_id, storage_provider_cluster_id, storage_backend
				)
				WHERE s.timestamp < a.bucket_start
				ORDER BY tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, bucket_start, timestamp DESC
				LIMIT 1 BY tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, bucket_start
			)
		)
		ORDER BY tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, ts_ms, ingested_at_ms`,
		cursorStartMS, cursorEndMS)
	if err != nil {
		return fmt.Errorf("storage_snapshots query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type key struct {
		tenant, cluster, scope                   string
		providerTenant, providerCluster, backend string
	}
	type accum struct {
		// per-window accumulated GB-seconds
		gbSecondsByWindow map[int64]float64
		fileCountByWindow map[int64]uint64
		closedByWindow    map[int64]bool
		prevTsMS          int64
		prevBytes         uint64
		prevFileCount     uint64
	}
	state := map[key]*accum{}
	const fiveMinuteMS = int64(5 * 60 * 1000)

	for rows.Next() {
		var (
			tenantID, clusterID, scope                          string
			providerTenantID, providerClusterID, storageBackend string
			tsMS                                                int64
			ingestedAtMS                                        int64
			totalBytes                                          uint64
			fileCount                                           uint32
		)
		scanErr := rows.Scan(&tenantID, &clusterID, &scope, &providerTenantID, &providerClusterID, &storageBackend, &tsMS, &ingestedAtMS, &totalBytes, &fileCount)
		if scanErr != nil {
			return fmt.Errorf("storage_gb_seconds_5m scan: %w", scanErr)
		}
		k := key{tenantID, clusterID, scope, providerTenantID, providerClusterID, storageBackend}
		a, ok := state[k]
		if !ok {
			a = &accum{gbSecondsByWindow: map[int64]float64{}, fileCountByWindow: map[int64]uint64{}, closedByWindow: map[int64]bool{}}
			state[k] = a
		}
		if a.prevTsMS > 0 && tsMS > a.prevTsMS {
			// Integrate prevBytes over [prevTsMS, tsMS) into the 5-min
			// windows that interval spans. No clipping to the cursor
			// window: the affected-bucket query above already bounds the
			// snapshot set to buckets we want recomputed, and clipping
			// to the cursor's INGEST window would chop integration at
			// the wrong edges (a late snapshot recorded an hour ago is
			// integrating over source-time minutes, not ingest-time
			// minutes).
			gibibytes := float64(a.prevBytes) / (1024 * 1024 * 1024)
			for w, ms := range windowsForSpan(a.prevTsMS, tsMS) {
				if ms <= 0 {
					continue
				}
				a.gbSecondsByWindow[w] += gibibytes * float64(ms) / 1000.0
				if cur := a.fileCountByWindow[w]; cur < a.prevFileCount {
					a.fileCountByWindow[w] = a.prevFileCount
				}
				if tsMS >= w+fiveMinuteMS {
					a.closedByWindow[w] = true
				}
			}
		}
		a.prevTsMS = tsMS
		a.prevBytes = totalBytes
		a.prevFileCount = uint64(fileCount)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return fmt.Errorf("storage_gb_seconds_5m iterate: %w", iterErr)
	}

	// No trailing integration: without a source-time snapshot at-or-after
	// the bucket end, we cannot prove the last value held for the rest of
	// that 5-minute bucket. Such buckets are withheld below and emitted by
	// the later pass that observes the closing anchor, so Purser never
	// bills a partial storage bucket that a later projection has to fix.

	if len(state) == 0 {
		return nil
	}

	// Storage rows are versioned by write time, not by their snapshots'
	// ingested_at_ms: billing discovers a storage bucket by its first
	// projection version behind a two-minute settlement lag, and a version
	// taken from snapshots ingested minutes earlier would land behind that
	// cursor and never be billed.
	projectionVersionMS := time.Now().UnixMilli()
	batch, err := periscopeingestdb.PrepareStorageGBSeconds5m(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("storage_gb_seconds_5m prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()

	rowsEmitted := 0
	for k, a := range state {
		tenantUUID, tenantErr := uuid.Parse(k.tenant)
		if tenantErr != nil {
			return fmt.Errorf("storage_gb_seconds_5m tenant_id %q: %w", k.tenant, tenantErr)
		}
		for w, gbs := range a.gbSecondsByWindow {
			if !a.closedByWindow[w] {
				continue
			}
			if err := h.storageProjectionDiverged(ctx, projectionVersionMS, time.UnixMilli(w).UTC(),
				k.tenant, k.cluster, k.scope, k.providerTenant, k.providerCluster, k.backend,
				gbs, a.fileCountByWindow[w]); err != nil {
				return err
			}
			if err := batch.Append(periscopeingestdb.StorageGBSeconds5mRow{
				WindowStart: time.UnixMilli(w).UTC(),
				TenantID:    tenantUUID, ClusterID: k.cluster, StorageScope: k.scope,
				StorageProviderTenantID: k.providerTenant, StorageProviderClusterID: k.providerCluster, StorageBackend: k.backend,
				GBSeconds: gbs, FileCount: a.fileCountByWindow[w], ProjectionVersionMS: projectionVersionMS,
			}); err != nil {
				return fmt.Errorf("storage_gb_seconds_5m append: %w", err)
			}
			rowsEmitted++
		}
	}
	if rowsEmitted == 0 {
		return nil
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("storage_gb_seconds_5m send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("storage_gb_seconds_5m", "inserted").Add(float64(rowsEmitted))
	}
	return nil
}

func (h *AnalyticsHandler) storageProjectionDiverged(
	ctx context.Context,
	observedAtMS int64,
	windowStart time.Time,
	tenantID, clusterID, scope, providerTenantID, providerClusterID, backend string,
	gbSeconds float64,
	fileCount uint64,
) error {
	naturalKey, err := json.Marshal(map[string]any{
		"tenant_id":                   tenantID,
		"cluster_id":                  clusterID,
		"storage_scope":               scope,
		"storage_provider_tenant_id":  providerTenantID,
		"storage_provider_cluster_id": providerClusterID,
		"storage_backend":             backend,
		"window_start":                windowStart.Format(time.RFC3339),
	})
	if err != nil {
		return fmt.Errorf("storage_gb_seconds_5m divergence key: %w", err)
	}

	record := func(priorGBSeconds float64, priorFileCount uint64, priorProjectionVersionMS int64) error {
		priorValue, marshalErr := json.Marshal(map[string]any{"gb_seconds": priorGBSeconds, "file_count": priorFileCount})
		if marshalErr != nil {
			return fmt.Errorf("storage_gb_seconds_5m divergence prior: %w", marshalErr)
		}
		newValue, marshalErr := json.Marshal(map[string]any{"gb_seconds": gbSeconds, "file_count": fileCount})
		if marshalErr != nil {
			return fmt.Errorf("storage_gb_seconds_5m divergence new: %w", marshalErr)
		}
		sourceEventID := fmt.Sprintf("storage_gb_seconds_5m:%s", string(naturalKey))
		if recordErr := h.recordProjectionDivergence(ctx, observedAtMS, priorProjectionVersionMS, "storage_gb_seconds_5m", "storage_gb_seconds_"+scope, "projection", string(naturalKey), string(priorValue), string(newValue), sourceEventID); recordErr != nil {
			return fmt.Errorf("record storage_gb_seconds_5m divergence: %w", recordErr)
		}
		return nil
	}

	rows, err := h.clickhouse.Query(ctx, `
		SELECT
			argMax(gb_seconds, projection_version_ms) AS gb_seconds,
			argMax(file_count, projection_version_ms) AS file_count,
			max(projection_version_ms) AS latest_projection_version_ms
		FROM periscope.storage_gb_seconds_5m
		WHERE tenant_id = ?
		  AND cluster_id = ?
		  AND storage_scope = ?
		  AND storage_provider_tenant_id = ?
		  AND storage_provider_cluster_id = ?
		  AND storage_backend = ?
		  AND window_start = ?
		GROUP BY tenant_id, cluster_id, storage_scope,
		         storage_provider_tenant_id, storage_provider_cluster_id, storage_backend,
		         window_start`,
		tenantID, clusterID, scope, providerTenantID, providerClusterID, backend, windowStart)
	if err != nil {
		return fmt.Errorf("storage_gb_seconds_5m divergence lookup: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage_gb_seconds_5m divergence lookup iterate: %w", err)
		}
		return nil
	}

	var priorGBSeconds float64
	var priorFileCount uint64
	var priorProjectionVersionMS int64
	if err := rows.Scan(&priorGBSeconds, &priorFileCount, &priorProjectionVersionMS); err != nil {
		return fmt.Errorf("storage_gb_seconds_5m divergence scan: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("storage_gb_seconds_5m divergence iterate: %w", err)
	}
	if math.Abs(priorGBSeconds-gbSeconds) <= 1e-9 && priorFileCount == fileCount {
		return nil
	}
	return record(priorGBSeconds, priorFileCount, priorProjectionVersionMS)
}

// --- processing_5m ---

func (h *AnalyticsHandler) rebuildProcessing5m(ctx context.Context, windowStart, windowEnd time.Time) error {
	versionFloorMS := ledgerVersionFloorMS(ctx)
	// Aggregate processing_segments_final by source_event_id for segments
	// whose projection_version_ms landed in the replay window. Process,
	// codec, track, cluster, and media_seconds are materialized with
	// argMax so a replay that fixes attribution replaces the prior shape
	// instead of adding a second logical segment. Each row is versioned by
	// its segment's newest projection.
	rows, err := h.clickhouse.Query(ctx, `
		WITH seg AS (
			SELECT
				tenant_id, node_id, stream_id, source_event_id,
				max(projection_version_ms)                          AS source_version_ms,
				argMax(process_type,        projection_version_ms) AS process_type,
				argMax(output_codec,        projection_version_ms) AS output_codec,
				argMax(track_type,          projection_version_ms) AS track_type,
				argMax(cluster_id,           projection_version_ms) AS cluster_id,
				argMax(media_seconds,        projection_version_ms) AS media_seconds,
				argMax(source_started_at_ms, projection_version_ms) AS source_started_at_ms
			FROM periscope.processing_segments_final
			WHERE projection_version_ms >= ? AND projection_version_ms < ?
			GROUP BY tenant_id, node_id, stream_id, source_event_id
		)
		SELECT
			toStartOfFiveMinute(toDateTime(intDiv(source_started_at_ms, 1000))) AS window_start,
			tenant_id, cluster_id, stream_id, process_type, output_codec, track_type, source_event_id,
			sum(media_seconds) AS media_seconds,
			max(source_version_ms) AS source_version_ms
		FROM seg
		WHERE source_started_at_ms > 0
		GROUP BY window_start, tenant_id, cluster_id, stream_id, process_type, output_codec, track_type, source_event_id`,
		windowStart.UnixMilli(), windowEnd.UnixMilli())
	if err != nil {
		return fmt.Errorf("processing_5m source query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	batch, err := periscopeingestdb.PrepareProcessing5m(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("processing_5m prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()

	rowsEmitted := 0
	for rows.Next() {
		var (
			windowStartT                                                       time.Time
			tenantID, clusterID, streamID, processType, outputCodec, trackType string
			sourceEventID                                                      string
			rawDurationSeconds                                                 float64
			projectionVersionMS                                                int64
		)
		if err := rows.Scan(&windowStartT, &tenantID, &clusterID, &streamID, &processType, &outputCodec, &trackType, &sourceEventID, &rawDurationSeconds, &projectionVersionMS); err != nil {
			return fmt.Errorf("processing_5m scan: %w", err)
		}
		projectionVersionMS = max(projectionVersionMS, versionFloorMS)
		tenantUUID, tenantErr := uuid.Parse(tenantID)
		if tenantErr != nil {
			return fmt.Errorf("processing_5m tenant_id %q: %w", tenantID, tenantErr)
		}
		streamUUID, streamErr := uuid.Parse(streamID)
		if streamErr != nil {
			return fmt.Errorf("processing_5m stream_id %q: %w", streamID, streamErr)
		}
		if err := batch.Append(periscopeingestdb.Processing5mRow{
			WindowStart: windowStartT,
			TenantID:    tenantUUID, ClusterID: clusterID, StreamID: streamUUID, ProcessType: processType,
			OutputCodec: outputCodec, TrackType: trackType, SourceEventID: sourceEventID,
			MediaSeconds: rawDurationSeconds, ProjectionVersionMS: projectionVersionMS,
		}); err != nil {
			return fmt.Errorf("processing_5m append: %w", err)
		}
		rowsEmitted++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("processing_5m iterate: %w", err)
	}
	if rowsEmitted == 0 {
		return nil
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("processing_5m send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("processing_5m", "inserted").Add(float64(rowsEmitted))
	}
	return nil
}

// --- api_usage_5m ---

func (h *AnalyticsHandler) rebuildApiUsage5m(ctx context.Context, windowStart, windowEnd time.Time) error {
	// AggregateFunction states must be written by ClickHouse itself —
	// passing them through Go would require carrying opaque bytes. Use
	// INSERT...SELECT so uniqCombinedState() lands directly in the
	// destination column. The downstream hourly/daily MVs merge the
	// states via uniqCombinedMergeState; query-time finalization uses
	// uniqCombinedMerge.
	//
	// Each row is versioned by the newest ingested_at_ms among the source
	// events it aggregates, raised to the version floor: a pass that saw more
	// events for a row's window carries a newer version than one that saw fewer.
	if err := h.clickhouse.Exec(ctx, `
		INSERT INTO periscope.api_usage_5m
			(window_start, tenant_id, auth_type, operation_type, operation_name, service,
			 llm_model, llm_provider, requests, errors, duration_ms, complexity,
			 llm_input_tokens, llm_output_tokens, unique_users_state, unique_tokens_state,
			 projection_version_ms, root_fields)
		WITH affected_windows AS (
			SELECT DISTINCT tenant_id, toStartOfFiveMinute(timestamp) AS window_start
			FROM periscope.api_requests
			WHERE ingested_at_ms >= ? AND ingested_at_ms < ?
		), dedup AS (
			SELECT tenant_id, source_event_id,
				max(ingested_at_ms) AS source_version_ms,
				argMax(timestamp, ingested_at_ms) AS source_timestamp,
				argMax(auth_type, ingested_at_ms) AS auth_type,
				argMax(operation_type, ingested_at_ms) AS operation_type,
				argMax(operation_name, ingested_at_ms) AS operation_name,
				argMax(source_node, ingested_at_ms) AS source_node,
				argMax(llm_model, ingested_at_ms) AS llm_model,
				argMax(llm_provider, ingested_at_ms) AS llm_provider,
				argMax(request_count, ingested_at_ms) AS request_count,
				argMax(error_count, ingested_at_ms) AS error_count,
				argMax(total_duration_ms, ingested_at_ms) AS total_duration_ms,
				argMax(total_complexity, ingested_at_ms) AS total_complexity,
				argMax(llm_input_tokens, ingested_at_ms) AS llm_input_tokens,
				argMax(llm_output_tokens, ingested_at_ms) AS llm_output_tokens,
				argMax(user_hashes, ingested_at_ms) AS user_hashes,
				argMax(token_hashes, ingested_at_ms) AS token_hashes,
				-- The first stored copy fixes a source event's signature, so a later copy
				-- carrying root fields (a replay across the upgrade) cannot move counts out
				-- of a signature an earlier projection holds; api_usage_5m_v keys on it.
				argMin(root_fields, ingested_at_ms) AS root_fields
			FROM periscope.api_requests
			WHERE (tenant_id, toStartOfFiveMinute(timestamp)) IN affected_windows
			GROUP BY tenant_id, source_event_id
		)
		SELECT
			toStartOfFiveMinute(source_timestamp)       AS window_start,
			tenant_id,
			auth_type,
			operation_type,
			ifNull(operation_name, '')                  AS operation_name,
			ifNull(nullIf(source_node, ''), 'bridge')     AS service,
			llm_model,
			llm_provider,
			sum(request_count)                           AS requests,
			sum(error_count)                             AS errors,
			sum(total_duration_ms)                       AS duration_ms,
			sum(total_complexity)                        AS complexity,
			sum(llm_input_tokens)                        AS llm_input_tokens,
			sum(llm_output_tokens)                       AS llm_output_tokens,
			uniqCombinedArrayState(user_hashes)          AS unique_users_state,
			uniqCombinedArrayState(token_hashes)         AS unique_tokens_state,
			greatest(max(source_version_ms), ?)          AS projection_version_ms,
			root_fields
		FROM dedup
		GROUP BY window_start, tenant_id, auth_type, operation_type, operation_name,
		         service, llm_model, llm_provider, root_fields`,
		windowStart.UnixMilli(), windowEnd.UnixMilli(), ledgerVersionFloorMS(ctx)); err != nil {
		return fmt.Errorf("api_usage_5m insert: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("api_usage_5m", "inserted").Inc()
	}
	return nil
}

// --- shared helpers ---

// windowsForSpan walks the 5-minute windows the interval [startMS, endMS)
// overlaps and returns a map from window-start (Unix ms) to overlap (ms)
// within that window. Half-open: a span ending exactly at a 5-min
// boundary contributes nothing to that boundary's window.
func windowsForSpan(startMS, endMS int64) map[int64]int64 {
	out := map[int64]int64{}
	if endMS <= startMS || endMS-startMS > LedgerMaxSpan.Milliseconds() {
		return out
	}
	const fiveMinMS = int64(5 * 60 * 1000)
	cur := (startMS / fiveMinMS) * fiveMinMS
	for cur < endMS {
		next := cur + fiveMinMS
		overlapStart := maxTwoInt64(cur, startMS)
		overlapEnd := minTwoInt64(next, endMS)
		overlap := overlapEnd - overlapStart
		if overlap > 0 {
			out[cur] = overlap
		}
		cur = next
	}
	return out
}

type windowOverlap struct {
	windowStartMS int64
	overlapMS     int64
}

func orderedWindowsForSpan(startMS, endMS int64) []windowOverlap {
	windows := windowsForSpan(startMS, endMS)
	starts := make([]int64, 0, len(windows))
	for windowStartMS := range windows {
		starts = append(starts, windowStartMS)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })
	out := make([]windowOverlap, 0, len(starts))
	for _, windowStartMS := range starts {
		out = append(out, windowOverlap{windowStartMS: windowStartMS, overlapMS: windows[windowStartMS]})
	}
	return out
}

func mulDivUint64(value, numerator, denominator uint64) uint64 {
	if value == 0 || numerator == 0 || denominator == 0 {
		return 0
	}
	hi, lo := bits.Mul64(value, numerator)
	quotient, _ := bits.Div64(hi, lo, denominator)
	return quotient
}

func maxTwoInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minTwoInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
