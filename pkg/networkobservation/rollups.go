package networkobservation

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RollupVisibilityLag is how far a rollup cutoff trails the ClickHouse clock.
// Rows whose inserted_at is at or before the cutoff are assumed visible on the
// replica the builder reads, so a pass never skips a row that is still in flight.
const RollupVisibilityLag = time.Minute

// RollupIntervals are the bucket widths kept in every network rollup table.
var RollupIntervals = []int{300, 3600}

// RollupExecutor runs one rollup statement.
type RollupExecutor interface {
	Exec(context.Context, string, ...any) error
}

// RebuildRollups replaces the snapshots of every bucket that received a row
// with inserted_at in (after, cutoff] and stamps them with cutoff as
// snapshot_version. A snapshot holds the observations of its bucket whose
// newest delivery was inserted at or before its snapshot_version; a later
// delivery lands in (cutoff, next cutoff] and makes the next pass rebuild the
// bucket. So a bucket without a row inserted after the newest snapshot_version
// of its window is complete in its snapshot, and a reader takes every other
// bucket from raw rows.
func RebuildRollups(ctx context.Context, db RollupExecutor, tenant, network, environment string, after, cutoff time.Time, interval int) error {
	if interval != 300 && interval != 3600 {
		return fmt.Errorf("unsupported network rollup interval")
	}
	if !cutoff.After(after) {
		return nil
	}
	args := []any{rollupTime(after), rollupTime(cutoff), tenant, network, environment}
	for _, statement := range []string{observationRollup(interval), gatewayRollup(interval), workRollup(interval)} {
		if err := db.Exec(ctx, statement, args...); err != nil {
			return err
		}
	}
	return nil
}

func rollupTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000")
}

const rollupScope = "tenant_id=scope_tenant AND provider='livepeer' AND network_id=scope_network AND environment=scope_environment"

// changedBuckets binds the pass window, its scope and the timestamp span of
// the rows it received. Rows are discovered by inserted_at, which the table's
// minmax index prunes, and the span lets the rebuild read only the days those
// rows fall on.
const changedBuckets = `WITH toDateTime64(?,3,'UTC') AS changed_after,toDateTime64(?,3,'UTC') AS changed_through,
 toUUID(?) AS scope_tenant,toString(?) AS scope_network,toString(?) AS scope_environment,
 (SELECT (min(timestamp),max(timestamp)) FROM periscope.network_observations
  WHERE ` + rollupScope + ` AND inserted_at>changed_after AND inserted_at<=changed_through) AS changed_span`

func rebuildStatement(insert, columns, filter, groupBy string, interval int) string {
	return fmt.Sprintf(`INSERT INTO %[1]s
%[2]s
 SELECT tenant_id,provider,network_id,environment,toStartOfInterval(timestamp,INTERVAL %[6]d SECOND),toUInt32(%[6]d),%[3]s,changed_through
 FROM periscope.network_observations FINAL
 WHERE %[7]s%[4]s AND inserted_at<=changed_through
 AND timestamp>=toStartOfInterval(changed_span.1,INTERVAL %[6]d SECOND) AND timestamp<toStartOfInterval(changed_span.2,INTERVAL %[6]d SECOND)+INTERVAL %[6]d SECOND
 AND toStartOfInterval(timestamp,INTERVAL %[6]d SECOND)>=now()-INTERVAL 30 DAY
 AND toStartOfInterval(timestamp,INTERVAL %[6]d SECOND) IN (
 SELECT DISTINCT toStartOfInterval(timestamp,INTERVAL %[6]d SECOND) FROM periscope.network_observations
 WHERE %[7]s AND inserted_at>changed_after AND inserted_at<=changed_through)
 GROUP BY tenant_id,provider,network_id,environment,toStartOfInterval(timestamp,INTERVAL %[6]d SECOND),%[5]s`, insert, changedBuckets, columns, filter, groupBy, interval, rollupScope)
}

func observationRollup(interval int) string {
	return rebuildStatement(`periscope.network_observation_rollups (
 tenant_id,provider,network_id,environment,bucket,interval_seconds,kind,resource_id,resolved_ip,gateway_region,workload,profile_key,
 `+ObservationRollupMeasures.Columns()+`,snapshot_version)`,
		ObservationRollupDimensions+","+ObservationRollupMeasures.Expressions(), "", ObservationRollupDimensions, interval)
}

// RollupMeasure is one rollup column and the expression that computes it from
// raw network_observations rows.
type RollupMeasure struct{ Column, Expression string }

// RollupMeasures are a rollup table's measures in column order.
type RollupMeasures []RollupMeasure

// Columns lists the measure columns.
func (m RollupMeasures) Columns() string {
	columns := make([]string, len(m))
	for i, measure := range m {
		columns[i] = measure.Column
	}
	return strings.Join(columns, ",")
}

// Expressions lists the raw-row expressions in column order.
func (m RollupMeasures) Expressions() string {
	expressions := make([]string, len(m))
	for i, measure := range m {
		expressions[i] = measure.Expression
	}
	return strings.Join(expressions, ",")
}

// ObservationRollupDimensions group network_observation_rollups.
const ObservationRollupDimensions = "kind,resource_id,resolved_ip,gateway_region,workload,profile_key"

// ObservationRollupMeasures are shared by the rollup builder and readers that
// aggregate the raw rows no settled snapshot covers, so both compute identical
// states.
var ObservationRollupMeasures = RollupMeasures{
	{"samples", "count()"},
	{"successes", "countIf(success=1 AND qualifying=1)"},
	{"failures", "countIf(success=0 AND qualifying=1)"},
	{"qualified_samples", "countIf(qualifying=1)"},
	{"latency_state", "quantilesTDigestIfState(0.5,0.95,0.99)(latency_ms,qualifying=1)"},
	{"duration_samples", "countIf(source_duration_ms>0 AND qualifying=1)"},
	{"duration_ratio_state", "quantileTDigestIfState(0.95)(latency_ms/toFloat64(greatest(source_duration_ms,1)),source_duration_ms>0 AND qualifying=1)"},
	{"retries", "sum(toUInt64(if(attempts>0,attempts-1,0)))"},
	{"fallbacks", "sum(toUInt64(fallback_count))"},
	{"deadline_misses", "countIf(deadline_exceeded=1)"},
}

// gatewayRollup keeps the gateway-keyed discovery and attempt snapshots of the
// same changed buckets, counted as the performance series counts raw rows:
// every row is a sample, successes and failures are qualifying, latency and
// returned pixels sum over qualifying successes.
func gatewayRollup(interval int) string {
	return rebuildStatement(`periscope.network_gateway_rollups (
 tenant_id,provider,network_id,environment,bucket,interval_seconds,kind,resource_id,resolved_ip,gateway_id,gateway_region,
 samples,successes,failures,latency_sum,latency_count,max_latency,returned_pixels,snapshot_version)`,
		`kind,resource_id,resolved_ip,gateway_id,gateway_region,
 count(),countIf(success=1 AND qualifying=1),countIf(success=0 AND qualifying=1),
 sumIf(toUInt64(latency_ms),success=1 AND qualifying=1),countIf(success=1 AND qualifying=1),
 maxIf(latency_ms,success=1 AND qualifying=1),sumIf(returned_pixels,success=1 AND returned_pixels_known=1)`,
		" AND producer_kind='gateway' AND kind IN ('discovery','attempt')", "kind,resource_id,resolved_ip,gateway_id,gateway_region", interval)
}

func workRollup(interval int) string {
	return rebuildStatement(`periscope.network_work_rollups (
 tenant_id,provider,network_id,environment,bucket,interval_seconds,`+WorkRollupDimensions+`,`+WorkRollupMeasures.Columns()+`,snapshot_version)`,
		WorkRollupDimensions+","+WorkRollupMeasures.Expressions(), WorkRollupFilter, WorkRollupDimensions, interval)
}

// WorkRollupFilter selects the raw rows that network_work_rollups summarize.
const WorkRollupFilter = " AND kind IN ('attempt','segment')"

// WorkRollupDimensions group network_work_rollups. Ticket credit values stay
// separate so exact rational totals can be formed outside ClickHouse.
const WorkRollupDimensions = "resource_id,resolved_ip,gateway_region,profile_key,service_charge_denominator,ticket_credit_denominator,ticket_credit_numerator"

// WorkRollupMeasures are shared by the work rollup builder and its readers.
var WorkRollupMeasures = RollupMeasures{
	{"accounted_attempts", "countIf(kind='attempt' AND accounting_version=1)"},
	{"unaccounted_samples", "countIf(accounting_version!=1)"},
	{"dispatched_attempts", "countIf(kind='attempt' AND accounting_version=1 AND request_dispatched=1)"},
	{"dispatched_source_ms", "sumIf(toUInt64(source_duration_ms),kind='attempt' AND accounting_version=1 AND request_dispatched=1)"},
	{"returned_attempts", "countIf(kind='attempt' AND accounting_version=1 AND returned_pixels_known=1)"},
	{"returned_pixels", "sumIf(returned_pixels,kind='attempt' AND accounting_version=1 AND returned_pixels_known=1)"},
	{"accepted_segments", "countIf(kind='segment' AND accounting_version=1 AND success=1)"},
	{"accepted_source_ms", "sumIf(toUInt64(source_duration_ms),kind='segment' AND accounting_version=1 AND success=1)"},
	{"accepted_pixels", "sumIf(accepted_pixels,kind='segment' AND accounting_version=1 AND success=1)"},
	{"accepted_rendition_ms", "sumIf(toUInt64(source_duration_ms)*toUInt64(accepted_renditions),kind='segment' AND accounting_version=1 AND success=1)"},
	{"service_charge_samples", "countIf(service_charge_known=1)"},
	{"service_charge_numerator", "sumIf(service_charge_numerator,service_charge_known=1)"},
	{"ticket_credit_samples", "countIf(ticket_credit_known=1)"},
	{"tickets_sent", "sum(tickets_sent)"},
	{"dispatched_duration_samples", "countIf(kind='attempt' AND accounting_version=1 AND request_dispatched=1 AND source_duration_ms>0)"},
	{"accepted_duration_samples", "countIf(kind='segment' AND accounting_version=1 AND success=1 AND source_duration_ms>0)"},
	{"accepted_output_samples", "countIf(kind='segment' AND accounting_version=1 AND success=1 AND accepted_renditions>0)"},
}
