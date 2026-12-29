package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sync"
	"time"
)

func (s *PeriscopeServer) GetNetworkObservations(ctx context.Context, req *pb.NetworkObservationsRequest) (*pb.NetworkObservationsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "network observation projection requires an internal service")
	}
	if req == nil || len(req.TenantIds) == 0 || len(req.TenantIds) > 32 {
		return nil, status.Error(codes.InvalidArgument, "explicit platform scopes required")
	}
	for _, id := range req.TenantIds {
		if !globalid.IsUUID(id) {
			return nil, status.Error(codes.InvalidArgument, "invalid tenant scope")
		}
	}
	if req.Provider != "livepeer" || req.NetworkId == "" || req.Environment == "" {
		return nil, status.Error(codes.InvalidArgument, "network namespace required")
	}
	start, end, err := validateTimeRangeProto(req.TimeRange)
	if err != nil || !end.After(start) || end.Sub(start) > 730*24*time.Hour {
		return nil, status.Error(codes.InvalidArgument, "time range must be within 730 days")
	}
	interval := 300
	switch req.Interval {
	case "1m":
		interval = 60
	case "5m", "":
	case "1h":
		interval = 3600
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid interval")
	}
	limit := int(req.Limit)
	if limit < 1 {
		limit = 1000
	}
	if limit > 10000 {
		limit = 10000
	}
	window := networkWindow{tenants: req.TenantIds, provider: req.Provider, network: req.NetworkId, environment: req.Environment,
		resource: req.ResourceId, ip: req.ResolvedIp, region: req.GatewayRegion, start: start, end: end}
	history := obs.History{GeneratedAt: time.Now().UTC(), Start: start, End: end, IntervalSeconds: interval, Cohorts: []obs.Cohort{}, Observations: []obs.Metric{}}
	queryCtx, cancel := withClickhouseTimeout(ctx)
	defer cancel()
	rolled := start.Before(time.Now().Add(-30*24*time.Hour - time.Minute))
	// A cohort bucket narrower than a rollup bucket is grouped from raw rows.
	coarsest, rawBucket := interval, 300
	if interval < 300 {
		coarsest, rawBucket = 0, interval
	}
	if rolled {
		history.RolledUp = true
		if interval < 3600 {
			interval = 3600
			history.IntervalSeconds = interval
		}
	}
	source := func(coarsest, rawBucket int) (networkSource, error) {
		if rolled {
			return observationRollupTable.retainedSource(window), nil
		}
		return s.source(queryCtx, observationRollupTable, window, coarsest, rawBucket)
	}
	// The projections are independent reads; running them together bounds a
	// poll by its slowest query instead of their sum.
	var (
		wg                                    sync.WaitGroup
		cohortErr, summaryErr, resourceErr    error
		sampleErr, workErr                    error
		cohorts, summaries, resourceSummaries []obs.Cohort
		samples                               networkSamples
		work                                  *obs.WorkHistory
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		var cohortSource networkSource
		if cohortSource, cohortErr = source(coarsest, rawBucket); cohortErr == nil {
			cohorts, cohortErr = s.networkCohorts(queryCtx, cohortSource, interval, limit)
		}
	}()
	go func() {
		defer wg.Done()
		var summarySource networkSource
		if summarySource, summaryErr = source(3600, 300); summaryErr != nil {
			return
		}
		var inner sync.WaitGroup
		inner.Add(1)
		go func() {
			defer inner.Done()
			resourceSummaries, resourceErr = s.networkResourceSummaries(queryCtx, summarySource, limit)
		}()
		summaries, summaryErr = s.networkSummaries(queryCtx, summarySource, limit)
		inner.Wait()
	}()
	go func() {
		defer wg.Done()
		samples, sampleErr = s.networkSamples(queryCtx, window, limit, req.IncludeDetails)
	}()
	go func() {
		defer wg.Done()
		work, workErr = s.networkWork(queryCtx, window, rolled)
	}()
	wg.Wait()
	for _, err := range []error{cohortErr, summaryErr, resourceErr, sampleErr, workErr} {
		if err != nil {
			return nil, err
		}
	}
	history.Cohorts, history.Summaries, history.ResourceSummaries, history.Work = cohorts, summaries, resourceSummaries, work
	if len(history.Cohorts) > limit {
		history.Truncated = true
		history.Cohorts = history.Cohorts[:limit]
	}
	if len(history.Summaries) > limit {
		history.Truncated = true
		history.Summaries = history.Summaries[:limit]
	}
	if len(history.ResourceSummaries) > limit {
		history.Truncated = true
		history.ResourceSummaries = history.ResourceSummaries[:limit]
	}
	history.Observations, history.Details = samples.observations, samples.details
	if len(history.Observations) > limit {
		history.Truncated = true
		history.Observations = history.Observations[:limit]
		if len(history.Details) > limit {
			history.Details = history.Details[:limit]
		}
	}
	if req.IncludeDetails {
		if deliveryErr := s.enrichNetworkDelivery(queryCtx, &history); deliveryErr != nil && s.logger != nil {
			s.logger.WithError(deliveryErr).Warn("Network diagnostics have no Mist output enrichment")
		}
	}
	raw, err := json.Marshal(history)
	if err != nil {
		return nil, status.Error(codes.Internal, "network projection failed")
	}
	return &pb.NetworkObservationsResponse{Json: raw}, nil
}

// observationMerges finishes the measures of an observation source in Cohort
// scan order.
const observationMerges = `sum(m_samples),sum(m_successes),sum(m_failures),sum(m_qualified_samples),
 toFloat64(quantilesTDigestIfMerge(0.5,0.95,0.99)(m_latency_state)[1]),toFloat64(quantilesTDigestIfMerge(0.5,0.95,0.99)(m_latency_state)[2]),toFloat64(quantilesTDigestIfMerge(0.5,0.95,0.99)(m_latency_state)[3]),
 sum(m_duration_samples),quantileTDigestIfMerge(0.95)(m_duration_ratio_state),sum(m_retries),sum(m_fallbacks),sum(m_deadline_misses)`

func scanCohortMeasures(rows *periscopequerydb.Rows, c *obs.Cohort, leading ...any) error {
	dest := append(leading, &c.Samples, &c.Successes, &c.Failures, &c.QualifiedSamples, &c.P50MS, &c.P95MS, &c.P99MS, &c.DurationSamples, &c.P95DurationRatio, &c.Retries, &c.Fallbacks, &c.DeadlineMisses)
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	c.P50MS = sanitizeFloat64(c.P50MS)
	c.P95MS = sanitizeFloat64(c.P95MS)
	c.P99MS = sanitizeFloat64(c.P99MS)
	c.P95DurationRatio = sanitizeFloat64(c.P95DurationRatio)
	return nil
}

func (s *PeriscopeServer) networkCohorts(ctx context.Context, source networkSource, interval, limit int) ([]obs.Cohort, error) {
	query := fmt.Sprintf(`SELECT toStartOfInterval(bucket,INTERVAL %d SECOND) AS cohort_bucket,kind,resource_id,resolved_ip,gateway_region,workload,profile_key,%s
 FROM (%s)
 GROUP BY cohort_bucket,kind,resource_id,resolved_ip,gateway_region,workload,profile_key ORDER BY cohort_bucket DESC,resource_id,resolved_ip LIMIT %d`, interval, observationMerges, source.sql, limit+1)
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, source.args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "network analytics unavailable")
	}
	defer func() { _ = rows.Close() }()
	cohorts := []obs.Cohort{}
	for rows.Next() {
		var c obs.Cohort
		if err = scanCohortMeasures(rows, &c, &c.Bucket, &c.Kind, &c.ResourceID, &c.IP, &c.Region, &c.Workload, &c.ProfileKey); err != nil {
			return nil, wrapClickhouseError(err, "network cohort scan failed")
		}
		cohorts = append(cohorts, c)
	}
	if err = rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "network cohort query failed")
	}
	return cohorts, nil
}

// networkSummaries are comparison totals of the full requested window,
// independent of the bounded time series.
func (s *PeriscopeServer) networkSummaries(ctx context.Context, source networkSource, limit int) ([]obs.Cohort, error) {
	query := fmt.Sprintf(`SELECT kind,resource_id,resolved_ip,gateway_region,workload,profile_key,%s
 FROM (%s)
 GROUP BY kind,resource_id,resolved_ip,gateway_region,workload,profile_key ORDER BY resource_id,resolved_ip LIMIT %d`, observationMerges, source.sql, limit+1)
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, source.args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "network comparison unavailable")
	}
	defer func() { _ = rows.Close() }()
	summaries := []obs.Cohort{}
	for rows.Next() {
		var c obs.Cohort
		if err = scanCohortMeasures(rows, &c, &c.Kind, &c.ResourceID, &c.IP, &c.Region, &c.Workload, &c.ProfileKey); err != nil {
			return nil, wrapClickhouseError(err, "network comparison scan failed")
		}
		summaries = append(summaries, c)
	}
	if err = rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "network comparison query failed")
	}
	return summaries, nil
}

// networkResourceSummaries counts each row twice: once under its own profile
// and once under the all-profiles flag, so one scan yields both identity
// summary sets.
func (s *PeriscopeServer) networkResourceSummaries(ctx context.Context, source networkSource, limit int) ([]obs.Cohort, error) {
	query := fmt.Sprintf(`SELECT kind,resource_id,tupleElement(profile_split,1) AS split_profile,tupleElement(profile_split,2) AS split_all,%s
 FROM (%s) ARRAY JOIN [(profile_key,toUInt8(0)),('',toUInt8(1))] AS profile_split
 GROUP BY kind,resource_id,split_profile,split_all ORDER BY resource_id,kind,split_all DESC,split_profile LIMIT %d`, observationMerges, source.sql, limit+1)
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, source.args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "network identity comparison unavailable")
	}
	defer func() { _ = rows.Close() }()
	summaries := []obs.Cohort{}
	for rows.Next() {
		var c obs.Cohort
		var all uint8
		if err = scanCohortMeasures(rows, &c, &c.Kind, &c.ResourceID, &c.ProfileKey, &all); err != nil {
			return nil, wrapClickhouseError(err, "network identity comparison scan failed")
		}
		c.AllProfiles = all == 1
		summaries = append(summaries, c)
	}
	if err = rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "network identity comparison query failed")
	}
	return summaries, nil
}

type networkSamples struct {
	observations []obs.Metric
	details      []json.RawMessage
}

// networkSampleSpans are the trailing windows tried, newest first, before the
// whole range: the newest samples of a busy network lie in its last hour.
var networkSampleSpans = []time.Duration{time.Hour, 24 * time.Hour}

// networkSamples returns the newest limit+1 raw observations. Their keys are
// chosen from narrow columns first, so the wide JSON columns are read only
// for the rows returned.
func (s *PeriscopeServer) networkSamples(ctx context.Context, w networkWindow, limit int, includeDetails bool) (networkSamples, error) {
	columns := "public_data"
	if includeDetails {
		columns += ",private_data"
	}
	for _, span := range append(networkSampleSpans, 0) {
		from := w.start
		if span > 0 {
			if from = w.end.Add(-span); !from.After(w.start) {
				continue
			}
		}
		where, args := w.filter("timestamp", from, w.end, false)
		newest := fmt.Sprintf("SELECT event_id,inserted_at FROM periscope.network_observations FINAL WHERE %s ORDER BY timestamp DESC,event_id LIMIT %d", where, limit+1)
		// Every chosen row was inserted at or after the oldest insert among
		// them, which lets the inserted_at index skip older granules.
		query := fmt.Sprintf(`WITH (SELECT min(inserted_at) FROM (%[2]s)) AS newest_inserted
 SELECT %[1]s FROM periscope.network_observations FINAL WHERE %[3]s AND inserted_at>=newest_inserted
 AND event_id IN (SELECT event_id FROM (%[2]s))
 ORDER BY timestamp DESC,event_id`, columns, newest, where)
		samples, err := s.scanNetworkSamples(ctx, query, append(append(append([]any(nil), args...), args...), args...), includeDetails)
		if err != nil || len(samples.observations) > limit || span == 0 {
			return samples, err
		}
	}
	return networkSamples{observations: []obs.Metric{}}, nil
}

func (s *PeriscopeServer) scanNetworkSamples(ctx context.Context, query string, args []any, includeDetails bool) (networkSamples, error) {
	out := networkSamples{observations: []obs.Metric{}}
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return out, wrapClickhouseError(err, "network samples unavailable")
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw, private string
		if includeDetails {
			err = rows.Scan(&raw, &private)
		} else {
			err = rows.Scan(&raw)
		}
		if err != nil {
			return out, wrapClickhouseError(err, "network sample scan failed")
		}
		var m obs.Metric
		if err = json.Unmarshal([]byte(raw), &m); err != nil {
			return out, status.Error(codes.Internal, "invalid network sample")
		}
		out.observations = append(out.observations, m)
		if includeDetails {
			out.details = append(out.details, json.RawMessage(private))
		}
	}
	if err = rows.Err(); err != nil {
		return out, wrapClickhouseError(err, "network sample query failed")
	}
	return out, nil
}
