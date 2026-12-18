package grpc

import (
	"context"
	"fmt"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
)

// networkWindow is the validated scope and time range of one network projection.
type networkWindow struct {
	tenants                        []string
	provider, network, environment string
	resource, ip, region           string
	start, end                     time.Time
}

// networkSource is a subquery yielding one table's rows of a window: rollup
// snapshots and raw rows aggregated to the same columns.
type networkSource struct {
	sql  string
	args []any
}

// networkTier is a run of whole rollup buckets of one width.
type networkTier struct {
	interval int
	from, to time.Time
}

func ceilTo(t time.Time, seconds int) time.Time {
	step := time.Duration(seconds) * time.Second
	floor := t.Truncate(step)
	if floor.Before(t) {
		return floor.Add(step)
	}
	return floor
}

// networkTiers splits [start,end) into whole rollup buckets no wider than
// coarsest seconds and the raw edges that no whole 5-minute bucket covers.
// coarsest 0 leaves the whole window raw.
func networkTiers(start, end time.Time, coarsest int) ([]networkTier, [][2]time.Time) {
	first, last := ceilTo(start, 300), end.Truncate(300*time.Second)
	if coarsest == 0 || !first.Before(last) {
		return nil, [][2]time.Time{{start, end}}
	}
	var tiers []networkTier
	hourFirst, hourLast := ceilTo(start, 3600), end.Truncate(time.Hour)
	if coarsest == 3600 && hourFirst.Before(hourLast) {
		if first.Before(hourFirst) {
			tiers = append(tiers, networkTier{300, first, hourFirst})
		}
		tiers = append(tiers, networkTier{3600, hourFirst, hourLast})
		if hourLast.Before(last) {
			tiers = append(tiers, networkTier{300, hourLast, last})
		}
	} else {
		tiers = append(tiers, networkTier{300, first, last})
	}
	var edges [][2]time.Time
	if start.Before(first) {
		edges = append(edges, [2]time.Time{start, first})
	}
	if last.Before(end) {
		edges = append(edges, [2]time.Time{last, end})
	}
	return tiers, edges
}

// filter scopes a table to the window's namespace, a time range on column and
// the requested identity. Endpoint-wide decision rows carry no IP, so an IP
// filter keeps them unless the table holds only work.
func (w networkWindow) filter(column string, from, to time.Time, work bool) (string, []any) {
	where := "tenant_id IN (?) AND provider=? AND network_id=? AND environment=? AND " + column + ">=? AND " + column + "<?"
	args := []any{w.tenants, w.provider, w.network, w.environment, from, to}
	if w.resource != "" {
		where += " AND resource_id=?"
		args = append(args, w.resource)
	}
	if w.ip != "" {
		if work {
			where += " AND resolved_ip=?"
		} else {
			where += " AND (resolved_ip=? OR (kind='decision' AND resolved_ip=''))"
		}
		args = append(args, w.ip)
	}
	if w.region != "" {
		where += " AND gateway_region=?"
		args = append(args, w.region)
	}
	return where, args
}

// networkRollupTable describes one rollup table and the raw rows it summarizes.
type networkRollupTable struct {
	name       string
	dimensions string
	measures   obs.RollupMeasures
	rawFilter  string
	work       bool
}

var (
	observationRollupTable = networkRollupTable{name: "periscope.network_observation_rollups", dimensions: obs.ObservationRollupDimensions, measures: obs.ObservationRollupMeasures}
	workRollupTable        = networkRollupTable{name: "periscope.network_work_rollups", dimensions: obs.WorkRollupDimensions, measures: obs.WorkRollupMeasures, rawFilter: obs.WorkRollupFilter, work: true}
)

// measureColumns prefixes measure names so they never shadow raw columns of
// the same name inside the raw aggregates.
func (t networkRollupTable) measureColumns(raw bool) string {
	columns := make([]string, len(t.measures))
	for i, measure := range t.measures {
		value := measure.Column
		if raw {
			value = measure.Expression
		}
		columns[i] = value + " AS m_" + measure.Column
	}
	return strings.Join(columns, ",")
}

// networkSpan is a half-open time range of one tenant.
type networkSpan struct {
	tenant   string
	from, to time.Time
}

// unsettledBuckets finds, per tier and tenant, the rollup buckets of the
// window that hold a row inserted after the newest snapshot_version among the
// window's snapshots of that tier. Every other bucket's snapshot is complete
// (see obs.RebuildRollups). The newest version read here is at most the
// latest pass's cutoff and at least the version of every snapshot the window
// holds, which is all completeness needs. A tenant without snapshots reads
// the version as the epoch, so all its buckets with rows are unsettled.
// Contiguous buckets are returned as one span.
func (s *PeriscopeServer) unsettledBuckets(ctx context.Context, t networkRollupTable, w networkWindow, tiers []networkTier) ([][]networkSpan, error) {
	unsettled := make([][]networkSpan, len(tiers))
	if len(tiers) == 0 {
		return unsettled, nil
	}
	var parts []string
	var args []any
	for j, tier := range tiers {
		for _, tenant := range w.tenants {
			parts = append(parts, fmt.Sprintf(`SELECT toUInt32(%[1]d) AS tier,toString(tenant_id) AS tenant,toDateTime(toStartOfInterval(timestamp,INTERVAL %[2]d SECOND)) AS bucket
 FROM periscope.network_observations
 WHERE tenant_id=? AND provider=? AND network_id=? AND environment=? AND timestamp>=? AND timestamp<?%[3]s
 AND inserted_at>(SELECT max(snapshot_version) FROM %[4]s WHERE tenant_id=? AND provider=? AND network_id=? AND environment=? AND interval_seconds=%[2]d AND bucket>=? AND bucket<?)
 GROUP BY tier,tenant,bucket`, j, tier.interval, t.rawFilter, t.name))
			args = append(args, tenant, w.provider, w.network, w.environment, tier.from, tier.to, tenant, w.provider, w.network, w.environment, tier.from, tier.to)
		}
	}
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, strings.Join(parts, "\n UNION ALL\n ")+"\n ORDER BY tier,tenant,bucket", args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "network snapshot state unavailable")
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tier uint32
		var tenant string
		var bucket time.Time
		if err = rows.Scan(&tier, &tenant, &bucket); err != nil {
			return nil, wrapClickhouseError(err, "network snapshot state scan failed")
		}
		if int(tier) >= len(tiers) {
			continue
		}
		end := bucket.Add(time.Duration(tiers[tier].interval) * time.Second)
		spans := unsettled[tier]
		if n := len(spans); n > 0 && spans[n-1].tenant == tenant && spans[n-1].to.Equal(bucket) {
			spans[n-1].to = end
		} else {
			spans = append(spans, networkSpan{tenant: tenant, from: bucket, to: end})
		}
		unsettled[tier] = spans
	}
	if err = rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "network snapshot state query failed")
	}
	return unsettled, nil
}

// source reads [start,end) of a rollup table. Settled whole buckets come from
// rollup snapshots no wider than coarsest; the edges of the window and every
// unsettled bucket come from raw rows, so each observation is read from
// exactly one of them. rawBucket is the bucket width raw rows are grouped to.
func (s *PeriscopeServer) source(ctx context.Context, t networkRollupTable, w networkWindow, coarsest, rawBucket int) (networkSource, error) {
	tiers, edges := networkTiers(w.start, w.end, coarsest)
	unsettled, err := s.unsettledBuckets(ctx, t, w, tiers)
	if err != nil {
		return networkSource{}, err
	}
	var parts []string
	var args []any
	var rawSpans []string
	var rawArgs []any
	for _, edge := range edges {
		rawSpans = append(rawSpans, "(timestamp>=? AND timestamp<?)")
		rawArgs = append(rawArgs, edge[0], edge[1])
	}
	for j, tier := range tiers {
		where, whereArgs := w.filter("bucket", tier.from, tier.to, t.work)
		for _, span := range unsettled[j] {
			where += " AND NOT (tenant_id=? AND bucket>=? AND bucket<?)"
			whereArgs = append(whereArgs, span.tenant, span.from, span.to)
			rawSpans = append(rawSpans, "(tenant_id=? AND timestamp>=? AND timestamp<?)")
			rawArgs = append(rawArgs, span.tenant, span.from, span.to)
		}
		parts = append(parts, fmt.Sprintf("SELECT bucket,%s,%s FROM %s FINAL WHERE %s AND interval_seconds=%d",
			t.dimensions, t.measureColumns(false), t.name, where, tier.interval))
		args = append(args, whereArgs...)
	}
	if len(rawSpans) > 0 {
		where, whereArgs := w.filter("timestamp", w.start, w.end, t.work)
		parts = append(parts, fmt.Sprintf("SELECT toDateTime(toStartOfInterval(timestamp,INTERVAL %d SECOND)) AS bucket,%s,%s FROM periscope.network_observations FINAL WHERE %s AND (%s)%s GROUP BY bucket,%s",
			rawBucket, t.dimensions, t.measureColumns(true), where, strings.Join(rawSpans, " OR "), t.rawFilter, t.dimensions))
		args = append(append(args, whereArgs...), rawArgs...)
	}
	return networkSource{sql: strings.Join(parts, "\n UNION ALL\n "), args: args}, nil
}

// retainedSource reads only hourly snapshots whose bucket starts in [start,end),
// for windows older than raw retention.
func (t networkRollupTable) retainedSource(w networkWindow) networkSource {
	where, args := w.filter("bucket", w.start, w.end, t.work)
	return networkSource{sql: fmt.Sprintf("SELECT bucket,%s,%s FROM %s FINAL WHERE %s AND interval_seconds=3600",
		t.dimensions, t.measureColumns(false), t.name, where), args: args}
}
