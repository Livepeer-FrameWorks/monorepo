//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var networkRollupTestTables = []string{"network_observations", "network_observation_rollups", "network_work_rollups", "network_gateway_rollups"}

type networkRollupExec struct{ db *sql.DB }

func (e networkRollupExec) Exec(ctx context.Context, query string, args ...any) error {
	_, err := e.db.ExecContext(ctx, query, args...)
	return err
}

func networkTestExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// seedNetworkObservations inserts count observations of tenant spread evenly
// over [from, to), each first delivered two seconds after its timestamp
// unless insertedAt is set.
func seedNetworkObservations(t *testing.T, db *sql.DB, tenant string, from, to time.Time, count int, insertedAt time.Time) {
	t.Helper()
	inserted := "timestamp + toIntervalSecond(2)"
	var args []any
	if !insertedAt.IsZero() {
		inserted = "toDateTime64(?,3,'UTC')"
		args = append(args, insertedAt.UTC().Format("2006-01-02 15:04:05.000"))
	}
	args = append(args, tenant, from.UTC().Format("2006-01-02 15:04:05.000"))
	networkTestExec(t, db, `INSERT INTO periscope.network_observations
		(tenant_id,provider,network_id,environment,timestamp,event_id,producer_kind,gateway_id,kind,resource_id,resolved_ip,gateway_region,workload,profile_key,
		 success,qualifying,latency_ms,source_duration_ms,attempts,fallback_count,deadline_exceeded,public_data,inserted_at,
		 accounting_version,request_dispatched,returned_pixels_known,returned_pixels,accepted_pixels,accepted_renditions,
		 service_charge_known,service_charge_numerator,service_charge_denominator,ticket_credit_known,ticket_credit_numerator,ticket_credit_denominator,tickets_sent)
		SELECT tenant,'livepeer','42161','staging',timestamp,event_id,'gateway','gw',kind,concat('0xnet',toString(n%6)),if(kind='decision','',concat('192.0.2.',toString(n%6))),['eu','us'][n%2+1],'transcoding',['720p','1080p'][intDiv(n,7)%2+1],
		 n%9!=0,n%11!=0,toUInt32((n*37)%2000),toUInt32((n%5)*1000),toUInt32(n%3),toUInt32(n%2),n%13=0,toJSONString(map('event_id',toString(event_id))),`+inserted+`,
		 toUInt32(n%4!=3),n%3!=0,n%2,n*10,n*5,toUInt32(n%3),n%5!=0,toDecimal256(n%7,0),['1','3'][n%2+1],n%3!=1,toString(n%4),'2',n%5
		FROM (SELECT toUUID(?) AS tenant,number AS n,toDateTime64(?,3,'UTC')+toIntervalMillisecond(number*`+fmt.Sprint(to.Sub(from).Milliseconds()/int64(count))+`) AS timestamp,generateUUIDv4(number) AS event_id,
		 ['attempt','segment','discovery','decision'][number%4+1] AS kind FROM numbers(`+fmt.Sprint(count)+`))`, args...)
}

// redeliverNetworkObservations inserts a second delivery of count existing
// observations of tenant at insertedAt, as a Kafka redelivery does.
func redeliverNetworkObservations(t *testing.T, db *sql.DB, tenant string, count int, insertedAt time.Time) {
	t.Helper()
	networkTestExec(t, db, `INSERT INTO periscope.network_observations
		SELECT * REPLACE (toDateTime64(?,3,'UTC') AS inserted_at) FROM periscope.network_observations FINAL
		WHERE tenant_id=? ORDER BY event_id LIMIT ?`, insertedAt.UTC().Format("2006-01-02 15:04:05.000"), tenant, count)
}

func rebuildNetworkTestRollups(t *testing.T, db *sql.DB, tenant string, after, cutoff time.Time) {
	t.Helper()
	for _, interval := range obs.RollupIntervals {
		if err := obs.RebuildRollups(t.Context(), networkRollupExec{db}, tenant, "42161", "staging", after, cutoff, interval); err != nil {
			t.Fatal(err)
		}
	}
}

func networkHistory(t *testing.T, server *PeriscopeServer, req *pb.NetworkObservationsRequest) obs.History {
	t.Helper()
	ctx := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
	response, err := server.GetNetworkObservations(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var history obs.History
	if err := json.Unmarshal(response.Json, &history); err != nil {
		t.Fatal(err)
	}
	return history
}

// rawNetworkMetrics are the measures computed directly from raw rows, the
// reference every rollup-backed read must reproduce.
const rawNetworkMetrics = `count(),countIf(success=1 AND qualifying=1),countIf(success=0 AND qualifying=1),countIf(qualifying=1),
 toFloat64(quantileTDigestIf(0.5)(latency_ms,qualifying=1)),toFloat64(quantileTDigestIf(0.95)(latency_ms,qualifying=1)),toFloat64(quantileTDigestIf(0.99)(latency_ms,qualifying=1)),
 countIf(source_duration_ms>0 AND qualifying=1),quantileTDigestIf(0.95)(latency_ms/toFloat64(greatest(source_duration_ms,1)),source_duration_ms>0 AND qualifying=1),
 sum(if(attempts>0,attempts-1,0)),sum(fallback_count),countIf(deadline_exceeded=1)`

type rawNetworkReference struct {
	cohorts, summaries, resources map[string]obs.Cohort
	samples                       []string
}

func cohortKey(c obs.Cohort, bucket bool) string {
	key := strings.Join([]string{c.Kind, c.ResourceID, c.IP, c.Region, c.Workload, c.ProfileKey, fmt.Sprint(c.AllProfiles)}, "|")
	if bucket {
		key = c.Bucket.UTC().Format(time.RFC3339) + "|" + key
	}
	return key
}

// referenceNetworkHistory computes a request's projections from raw rows
// alone, as the raw path did before rollups served recent windows.
func referenceNetworkHistory(t *testing.T, db *sql.DB, req *pb.NetworkObservationsRequest, interval int) rawNetworkReference {
	t.Helper()
	w := networkWindow{tenants: req.TenantIds, provider: req.Provider, network: req.NetworkId, environment: req.Environment,
		resource: req.ResourceId, ip: req.ResolvedIp, region: req.GatewayRegion, start: req.TimeRange.Start.AsTime(), end: req.TimeRange.End.AsTime()}
	where, args := w.filter("timestamp", w.start, w.end, false)
	scan := func(query string, bucket, split bool) map[string]obs.Cohort {
		rows, err := db.QueryContext(t.Context(), query, args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]obs.Cohort{}
		for rows.Next() {
			var c obs.Cohort
			var all uint8
			dest := []any{}
			if bucket {
				dest = append(dest, &c.Bucket)
			}
			if split {
				dest = append(dest, &c.Kind, &c.ResourceID, &c.ProfileKey, &all)
			} else {
				dest = append(dest, &c.Kind, &c.ResourceID, &c.IP, &c.Region, &c.Workload, &c.ProfileKey)
			}
			dest = append(dest, &c.Samples, &c.Successes, &c.Failures, &c.QualifiedSamples, &c.P50MS, &c.P95MS, &c.P99MS, &c.DurationSamples, &c.P95DurationRatio, &c.Retries, &c.Fallbacks, &c.DeadlineMisses)
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			c.AllProfiles = all == 1
			c.P50MS, c.P95MS, c.P99MS, c.P95DurationRatio = sanitizeFloat64(c.P50MS), sanitizeFloat64(c.P95MS), sanitizeFloat64(c.P99MS), sanitizeFloat64(c.P95DurationRatio)
			out[cohortKey(c, bucket)] = c
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	ref := rawNetworkReference{
		cohorts: scan(fmt.Sprintf(`SELECT toStartOfInterval(timestamp,INTERVAL %d SECOND) AS bucket,kind,resource_id,resolved_ip,gateway_region,workload,profile_key,%s
 FROM periscope.network_observations FINAL WHERE %s GROUP BY bucket,kind,resource_id,resolved_ip,gateway_region,workload,profile_key`, interval, rawNetworkMetrics, where), true, false),
		summaries: scan(fmt.Sprintf(`SELECT kind,resource_id,resolved_ip,gateway_region,workload,profile_key,%s
 FROM periscope.network_observations FINAL WHERE %s GROUP BY kind,resource_id,resolved_ip,gateway_region,workload,profile_key`, rawNetworkMetrics, where), false, false),
		resources: scan(fmt.Sprintf(`SELECT kind,resource_id,tupleElement(profile_split,1) AS split_profile,tupleElement(profile_split,2) AS split_all,%s
 FROM periscope.network_observations FINAL ARRAY JOIN [(profile_key,toUInt8(0)),('',toUInt8(1))] AS profile_split WHERE %s
 GROUP BY kind,resource_id,split_profile,split_all`, rawNetworkMetrics, where), false, true),
	}
	rows, err := db.QueryContext(t.Context(), fmt.Sprintf("SELECT toString(event_id) FROM periscope.network_observations FINAL WHERE %s ORDER BY timestamp DESC,event_id LIMIT %d", where, req.Limit+1), args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ref.samples = append(ref.samples, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ref
}

// quantileClose accepts the difference between a T-digest built in one pass
// and one merged from per-bucket digests. ClickHouse's raw path already varies
// by this much with its thread and block split, so it is not a stable value
// to compare exactly.
func quantileClose(got, want float64) bool {
	return math.Abs(got-want) <= 0.01*math.Max(math.Abs(want), 1)
}

func assertSameCohorts(t *testing.T, name string, got []obs.Cohort, want map[string]obs.Cohort, bucket bool) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d groups, raw rows give %d", name, len(got), len(want))
	}
	for _, c := range got {
		ref, ok := want[cohortKey(c, bucket)]
		if !ok {
			t.Errorf("%s: group %s absent from raw rows", name, cohortKey(c, bucket))
			continue
		}
		counts := [7]uint64{c.Samples, c.Successes, c.Failures, c.QualifiedSamples, c.DurationSamples, c.Retries + c.Fallbacks<<20, c.DeadlineMisses}
		refCounts := [7]uint64{ref.Samples, ref.Successes, ref.Failures, ref.QualifiedSamples, ref.DurationSamples, ref.Retries + ref.Fallbacks<<20, ref.DeadlineMisses}
		if counts != refCounts {
			t.Errorf("%s: group %s counts %+v, raw rows give %+v", name, cohortKey(c, bucket), c, ref)
			continue
		}
		if !quantileClose(c.P50MS, ref.P50MS) || !quantileClose(c.P95MS, ref.P95MS) || !quantileClose(c.P99MS, ref.P99MS) || !quantileClose(c.P95DurationRatio, ref.P95DurationRatio) {
			t.Errorf("%s: group %s quantiles %v/%v/%v/%v, raw rows give %v/%v/%v/%v", name, cohortKey(c, bucket),
				c.P50MS, c.P95MS, c.P99MS, c.P95DurationRatio, ref.P50MS, ref.P95MS, ref.P99MS, ref.P95DurationRatio)
		}
	}
}

// TestNetworkObservationsFromRollupsMatchRaw_RealClickHouse proves that a
// recent window served from rollup snapshots and raw rows equals the same
// window read from raw rows alone: before any snapshot, after a pass, with
// late, new and redelivered observations arriving after the pass (merged or
// not), and after the next pass covers them.
func TestNetworkObservationsFromRollupsMatchRaw_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t, networkRollupTestTables...)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("network-rollup-equivalence-real-ch"))
	tenant, twin := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	for _, owner := range []string{tenant, twin} {
		seedNetworkObservations(t, db, owner, now.Add(-72*time.Hour), now.Add(-10*time.Minute), 30000, time.Time{})
	}
	type check struct {
		name     string
		interval string
		seconds  int
		start    time.Time
		resource string
		ip       string
	}
	checks := []check{
		{"3d-hourly", "1h", 3600, now.Add(-72*time.Hour - 7*time.Minute - 13*time.Second), "", ""},
		{"50m-5m", "5m", 300, now.Add(-50*time.Minute - 17*time.Second), "", ""},
		{"2d-5m-resource", "5m", 300, now.Add(-48*time.Hour - 3*time.Minute), "0xnet2", ""},
		{"30h-hourly-endpoint", "1h", 3600, now.Add(-30*time.Hour - 41*time.Second), "", "192.0.2.3"},
		{"3h-1m", "1m", 60, now.Add(-3*time.Hour - 11*time.Second), "", ""},
	}
	compare := func(stage string) {
		t.Helper()
		for _, c := range checks {
			req := &pb.NetworkObservationsRequest{TenantIds: []string{tenant}, Provider: "livepeer", NetworkId: "42161", Environment: "staging",
				ResourceId: c.resource, ResolvedIp: c.ip, Interval: c.interval, Limit: 10000,
				TimeRange: &commonpb.TimeRange{Start: timestamppb.New(c.start), End: timestamppb.New(now)}}
			history := networkHistory(t, server, req)
			ref := referenceNetworkHistory(t, db, req, c.seconds)
			name := stage + "/" + c.name
			if history.RolledUp || history.Truncated && len(ref.samples) <= int(req.Limit) {
				t.Errorf("%s: rolled_up=%v truncated=%v", name, history.RolledUp, history.Truncated)
			}
			assertSameCohorts(t, name+"/cohorts", history.Cohorts, ref.cohorts, true)
			assertSameCohorts(t, name+"/summaries", history.Summaries, ref.summaries, false)
			assertSameCohorts(t, name+"/resources", history.ResourceSummaries, ref.resources, false)
			var samples []string
			for _, m := range history.Observations {
				samples = append(samples, m.EventID)
			}
			if len(ref.samples) > int(req.Limit) {
				ref.samples = ref.samples[:req.Limit]
			}
			if strings.Join(samples, ",") != strings.Join(ref.samples, ",") {
				t.Errorf("%s: %d samples differ from the %d newest raw rows", name, len(samples), len(ref.samples))
			}
			twinReq := proto.Clone(req).(*pb.NetworkObservationsRequest)
			twinReq.TenantIds = []string{twin}
			twinWork, err := json.Marshal(networkHistory(t, server, twinReq).Work)
			if err != nil {
				t.Fatal(err)
			}
			work, err := json.Marshal(history.Work)
			if err != nil {
				t.Fatal(err)
			}
			if string(work) != string(twinWork) {
				t.Errorf("%s: work from snapshots\n%s\ndiffers from raw rows\n%s", name, work, twinWork)
			}
		}
	}
	compare("raw-only")
	cutoff := now
	rebuildNetworkTestRollups(t, db, tenant, time.Unix(0, 0), cutoff)
	compare("after-pass")
	delivered := cutoff.Add(time.Second)
	for _, owner := range []string{tenant, twin} {
		seedNetworkObservations(t, db, owner, now.Add(-49*time.Hour), now.Add(-47*time.Hour), 400, delivered)
		seedNetworkObservations(t, db, owner, now.Add(-8*time.Minute), now.Add(-time.Minute), 120, delivered)
		redeliverNetworkObservations(t, db, owner, 300, delivered)
	}
	compare("late-new-and-redelivered")
	rebuildNetworkTestRollups(t, db, tenant, cutoff, delivered.Add(time.Second))
	compare("next-pass")
	redeliverNetworkObservations(t, db, tenant, 50, delivered.Add(2*time.Second))
	redeliverNetworkObservations(t, db, twin, 50, delivered.Add(2*time.Second))
	compare("redelivered-after-next-pass")
}

type networkLoggedRead struct {
	query string
	rows  uint64
}

func networkLoggedReads(t *testing.T, db *sql.DB, marker string, started time.Time, kind string) []networkLoggedRead {
	t.Helper()
	networkTestExec(t, db, "SYSTEM FLUSH LOGS")
	rows, err := db.QueryContext(t.Context(), `SELECT query, read_rows FROM system.query_log
		WHERE type='QueryFinish' AND query_kind=? AND event_time>=? AND position(query,?)>0 AND position(query,'system.query_log')=0
		ORDER BY event_time_microseconds`, kind, started.Add(-time.Second), marker)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var reads []networkLoggedRead
	for rows.Next() {
		var r networkLoggedRead
		if err := rows.Scan(&r.query, &r.rows); err != nil {
			t.Fatal(err)
		}
		reads = append(reads, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return reads
}

// TestNetworkObservationsReadSettledBucketsFromRollups_RealClickHouse bounds
// the raw rows one dashboard poll of a seven-day window reads once rollups
// cover it: only the days of the window's partial edge buckets and of the
// buckets that received rows after the pass, never the whole week.
func TestNetworkObservationsReadSettledBucketsFromRollups_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t, networkRollupTestTables...)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("network-rollup-reads-real-ch"))
	tenant := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	const perDay = 40000
	seedNetworkObservations(t, db, tenant, now.Add(-8*24*time.Hour), now.Add(-2*time.Minute), 8*perDay, time.Time{})
	rebuildNetworkTestRollups(t, db, tenant, time.Unix(0, 0), now)
	seedNetworkObservations(t, db, tenant, now.Add(-3*time.Minute), now.Add(-time.Minute), 50, now.Add(time.Second))
	started := time.Now().UTC()
	history := networkHistory(t, server, &pb.NetworkObservationsRequest{TenantIds: []string{tenant}, Provider: "livepeer", NetworkId: "42161", Environment: "staging",
		Interval: "1h", Limit: 1000, TimeRange: &commonpb.TimeRange{Start: timestamppb.New(now.Add(-7*24*time.Hour + 15*time.Second)), End: timestamppb.New(now)}})
	if len(history.Summaries) == 0 || len(history.Observations) != 1000 || history.Work == nil {
		t.Fatalf("poll returned no projection: %d summaries, %d samples", len(history.Summaries), len(history.Observations))
	}
	reads := networkLoggedReads(t, db, tenant, started, "Select")
	if len(reads) == 0 {
		t.Fatal("poll logged no queries")
	}
	// The start edge reads its whole day: the sorting key orders a day's rows
	// by event, not time. The end days are read for the end edge and for the
	// buckets that received rows after the pass, and by the sample query up to
	// four times: twice to choose the newest rows, once for their payload. That
	// query looks at the last hour, which starts on the day before when now is
	// within an hour after midnight. Snapshot rows and granule rounding stay
	// under the slack.
	var startDay, endDays uint64
	if err := db.QueryRowContext(t.Context(), `SELECT countIf(toDate(timestamp)=toDate(?)),countIf(toDate(timestamp)>=toDate(?)) FROM periscope.network_observations WHERE tenant_id=?`,
		now.Add(-7*24*time.Hour+15*time.Second), now.Add(-time.Hour), tenant).Scan(&startDay, &endDays); err != nil {
		t.Fatal(err)
	}
	budget := startDay + 4*endDays + 40000
	var rollupReads int
	var total uint64
	for _, read := range reads {
		total += read.rows
		if strings.Contains(read.query, "_rollups FINAL") {
			rollupReads++
		}
		t.Logf("read_rows=%d %.160s", read.rows, strings.Join(strings.Fields(read.query), " "))
		if read.rows > budget {
			t.Errorf("query read %d rows, over the %d of the window's edge days:\n%.400s", read.rows, budget, read.query)
		}
	}
	t.Logf("poll: %d queries, %d rows read; raw window holds %d rows", len(reads), total, 7*perDay)
	if rollupReads == 0 {
		t.Error("no query read the rollup snapshots")
	}
}
