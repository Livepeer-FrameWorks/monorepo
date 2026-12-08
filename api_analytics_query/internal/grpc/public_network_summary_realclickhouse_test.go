//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	pnsPublicEU  = "pns-public-eu"
	pnsPublicUS  = "pns-public-us"
	pnsPrivate   = "pns-private"
	pnsTenantA   = "a0000000-0000-4000-8000-0000000000a1"
	pnsTenantB   = "b0000000-0000-4000-8000-0000000000b1"
	pnsStreamA   = "a0000000-0000-4000-8000-0000000000a2"
	pnsStreamB   = "b0000000-0000-4000-8000-0000000000b2"
	pnsOldRows   = 5000
	pnsReadLimit = pnsOldRows
)

func pnsExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// seedPublicNetworkFixture writes two tenants' activity on two public
// clusters, a private cluster that must stay out, an older refresh generation
// that must lose to the newer one, and activity outside the 24h window.
func seedPublicNetworkFixture(t *testing.T, db *sql.DB, hour, older time.Time) {
	t.Helper()
	viewer := `INSERT INTO periscope.viewer_hours_hourly_store
		(hour, tenant_id, cluster_id, stream_id, country_code, total_session_seconds, total_bytes, egress_bytes, unique_viewers_state, refresh_version_ms)
		SELECT ?, toUUID(?), ?, toUUID(?), ?, ?, 0, ?, arrayReduce('uniqCombinedState', [toString(?)]), now64(3) - toIntervalSecond(?)`
	for _, row := range []struct {
		at                time.Time
		tenant, cluster   string
		stream, country   string
		seconds, egress   uint64
		viewer            string
		refreshAgeSeconds int
	}{
		{hour, pnsTenantA, pnsPublicEU, pnsStreamA, "NL", 3600, 1000, "viewer-1", 0},
		{hour, pnsTenantA, pnsPublicEU, pnsStreamA, "NL", 999999, 999999, "viewer-stale", 3600},
		{hour, pnsTenantB, pnsPublicEU, pnsStreamB, "NL", 1800, 500, "viewer-2", 0},
		{hour, pnsTenantB, pnsPublicUS, pnsStreamB, "US", 7200, 2000, "viewer-1", 0},
		{hour, pnsTenantA, pnsPrivate, pnsStreamA, "DE", 5000, 7000, "viewer-private", 0},
		{older, pnsTenantA, pnsPublicEU, pnsStreamA, "BE", 1800, 300, "viewer-3", 0},
	} {
		pnsExec(t, db, viewer, row.at, row.tenant, row.cluster, row.stream, row.country, row.seconds, row.egress, row.viewer, row.refreshAgeSeconds)
	}

	delivery := `INSERT INTO periscope.tenant_usage_hourly_store
		(hour, tenant_id, cluster_id, seconds_observed, up_bytes, down_bytes, unique_sessions_state, unique_streams_state, refresh_version_ms)
		SELECT ?, toUUID(?), ?, 0, 0, ?, arrayReduce('uniqCombinedState', [toString('s')]), arrayReduce('uniqCombinedState', [toUUID(?)]), now64(3) - toIntervalSecond(?)`
	for _, row := range []struct {
		at              time.Time
		tenant, cluster string
		down            uint64
		age             int
	}{
		{hour, pnsTenantA, pnsPublicEU, 1000, 0},
		{hour, pnsTenantA, pnsPublicEU, 888888, 3600},
		{hour, pnsTenantB, pnsPublicUS, 3000, 0},
		{hour, pnsTenantA, pnsPrivate, 5000, 0},
		{older, pnsTenantA, pnsPublicEU, 400, 0},
	} {
		pnsExec(t, db, delivery, row.at, row.tenant, row.cluster, row.down, pnsStreamA, row.age)
	}

	runtime := `INSERT INTO periscope.stream_runtime_hourly_store
		(hour, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
		VALUES (?, ?, ?, ?, ?, 0, now64(3))`
	pnsExec(t, db, runtime, hour, pnsTenantA, pnsPublicEU, pnsStreamA, 3600)
	pnsExec(t, db, runtime, hour, pnsTenantB, pnsPublicUS, pnsStreamB, 1800)
	pnsExec(t, db, runtime, hour, pnsTenantA, pnsPrivate, pnsStreamA, 9000)

	processing := `INSERT INTO periscope.processing_hourly_store
		(hour, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, now64(3))`
	pnsExec(t, db, processing, hour, pnsTenantA, pnsPublicEU, "Livepeer", "h264", "video", 60.0)
	pnsExec(t, db, processing, hour, pnsTenantB, pnsPublicUS, "AV", "aac", "audio", 30.0)
	pnsExec(t, db, processing, hour, pnsTenantB, pnsPublicUS, "AV", "h265", "video", 20.0)
	pnsExec(t, db, processing, hour, pnsTenantA, pnsPrivate, "Livepeer", "av1", "video", 1000.0)

	sessions := `INSERT INTO periscope.tenant_usage_5m_store
		(window_start, tenant_id, cluster_id, seconds_observed, up_bytes, down_bytes, unique_sessions_state, unique_streams_state, refresh_version_ms)
		SELECT ?, toUUID(?), ?, 0, 0, 0, arrayReduce('uniqCombinedState', splitByChar(',', ?)), arrayReduce('uniqCombinedState', [toUUID(?)]), now64(3)`
	pnsExec(t, db, sessions, hour.Add(5*time.Minute), pnsTenantA, pnsPublicEU, "s1,s2", pnsStreamA)
	pnsExec(t, db, sessions, hour.Add(5*time.Minute), pnsTenantB, pnsPublicUS, "s3", pnsStreamB)
	pnsExec(t, db, sessions, hour.Add(10*time.Minute), pnsTenantA, pnsPublicEU, "s1", pnsStreamA)
	pnsExec(t, db, sessions, hour.Add(5*time.Minute), pnsTenantA, pnsPrivate, "p1,p2,p3,p4,p5,p6,p7,p8", pnsStreamA)

	storageSeries := `INSERT INTO periscope.storage_usage_hourly_store
		(hour, tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, gb_seconds, gb_hours, avg_gb, refresh_version_ms)
		VALUES (?, ?, ?, ?, '', ?, ?, ?, 0, 0, now64(3))`
	pnsExec(t, db, storageSeries, hour, pnsTenantA, pnsPublicEU, "hot", "", "edge_disk", 3600.0)
	pnsExec(t, db, storageSeries, hour, pnsTenantB, "", "cold", pnsPublicUS, "s3", 7200.0)
	pnsExec(t, db, storageSeries, hour, pnsTenantA, pnsPrivate, "hot", "", "edge_disk", 99999.0)

	snapshot := `INSERT INTO periscope.storage_snapshots
		(timestamp, tenant_id, node_id, cluster_id, storage_scope, storage_provider_cluster_id, total_bytes, file_count, dvr_bytes, clip_bytes, vod_bytes, ingested_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`
	now := time.Now().UTC().Truncate(time.Second)
	for _, row := range []struct {
		at                                time.Time
		tenant, node, cluster, scope, pcl string
		total, dvr, clip, vod             uint64
	}{
		{now.Add(-30 * time.Minute), pnsTenantA, "pns-edge-1", pnsPublicEU, "hot", "", 999, 999, 0, 0},
		{now.Add(-10 * time.Minute), pnsTenantA, "pns-edge-1", pnsPublicEU, "hot", "", 100, 10, 30, 60},
		{now.Add(-10 * time.Minute), pnsTenantB, "s3", "", "cold", pnsPublicUS, 50, 0, 0, 50},
		{now.Add(-10 * time.Minute), pnsTenantA, "pns-private-edge", pnsPrivate, "hot", "", 7777, 0, 0, 7777},
		{now.Add(-3 * time.Hour), pnsTenantA, "pns-edge-gone", pnsPublicEU, "hot", "", 123, 0, 0, 123},
	} {
		pnsExec(t, db, snapshot, row.at, row.tenant, row.node, row.cluster, row.scope, row.pcl, row.total, row.dvr, row.clip, row.vod, row.at.UnixMilli())
	}
}

func publicSummary(t *testing.T, ctx context.Context, server *PeriscopeServer, window string) *periscopepb.GetPublicNetworkSummaryResponse {
	t.Helper()
	resp, err := server.GetPublicNetworkSummary(ctx, &periscopepb.GetPublicNetworkSummaryRequest{ClusterIds: []string{pnsPublicEU, pnsPublicUS}, Window: window})
	if err != nil {
		t.Fatalf("GetPublicNetworkSummary(%s): %v", window, err)
	}
	return resp
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestPublicNetworkSummaryAggregatesPublicClustersAcrossTenants_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-real-ch"))
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	older := hour.Add(-48 * time.Hour)
	seedPublicNetworkFixture(t, db, hour, older)

	resp := publicSummary(t, serviceTestContext(), server, "24h")
	clusters := map[string]*periscopepb.PublicNetworkClusterTotals{}
	for _, c := range resp.GetClusters() {
		clusters[c.GetClusterId()] = c
	}
	if _, leaked := clusters[pnsPrivate]; leaked || len(clusters) != 2 {
		t.Fatalf("clusters = %v, want exactly the two public clusters", resp.GetClusters())
	}
	eu, us := clusters[pnsPublicEU], clusters[pnsPublicUS]
	if !near(eu.GetViewerHours(), 1.5) || eu.GetEgressBytes() != 1000 || !near(eu.GetStreamHours(), 1) || !near(eu.GetTranscodeSecondsLivepeer(), 60) || !near(eu.GetTranscodeSecondsLocal(), 0) {
		t.Fatalf("eu totals = %+v, want 1.5 viewer hours from both tenants, newest refresh only", eu)
	}
	if !near(us.GetViewerHours(), 2) || us.GetEgressBytes() != 3000 || !near(us.GetStreamHours(), 0.5) || !near(us.GetTranscodeSecondsLocal(), 50) {
		t.Fatalf("us totals = %+v", us)
	}
	if resp.GetUniqueViewers() != 2 {
		t.Fatalf("unique viewers = %d, want 2 (viewer-1 seen by two tenants counts once)", resp.GetUniqueViewers())
	}
	if resp.PeakViewers == nil || resp.GetPeakViewers() != 3 {
		t.Fatalf("peak viewers = %v, want 3 sessions in one five-minute window", resp.PeakViewers)
	}
	if !near(resp.GetTranscodeSecondsH264(), 60) || !near(resp.GetTranscodeSecondsHevc(), 20) || !near(resp.GetTranscodeSecondsAv1(), 0) {
		t.Fatalf("codec seconds h264=%v hevc=%v av1=%v", resp.GetTranscodeSecondsH264(), resp.GetTranscodeSecondsHevc(), resp.GetTranscodeSecondsAv1())
	}
	storage := resp.GetStorage()
	if storage == nil || storage.HotBytes == nil || storage.GetHotBytes() != 100 || storage.ColdBytes == nil || storage.GetColdBytes() != 50 {
		t.Fatalf("storage = %+v, want latest fresh snapshots of public holders only", storage)
	}
	countries := map[string]*periscopepb.PublicNetworkCountry{}
	for _, c := range resp.GetCountries() {
		countries[c.GetCountryCode()] = c
	}
	if len(countries) != 2 || !near(countries["NL"].GetViewerHours(), 1.5) || countries["US"].GetEgressBytes() != 2000 {
		t.Fatalf("countries = %v, want NL and US only", resp.GetCountries())
	}

	if resp.GetInterval() != "1h" || len(resp.GetSeries()) != 24 {
		t.Fatalf("interval=%s points=%d, want 1h x 24", resp.GetInterval(), len(resp.GetSeries()))
	}
	if want := resp.GetEnd().AsTime().Truncate(time.Hour).Add(-23 * time.Hour); !resp.GetStart().AsTime().Equal(want) || !resp.GetSeries()[0].GetTs().AsTime().Equal(want) {
		t.Fatalf("window start = %v, first point %v, want %v", resp.GetStart().AsTime(), resp.GetSeries()[0].GetTs().AsTime(), want)
	}
	var point *periscopepb.PublicNetworkSeriesPoint
	for _, p := range resp.GetSeries() {
		if p.GetTs().AsTime().Equal(hour) {
			point = p
		}
	}
	if point == nil || point.GetEgressBytes() != 4000 || !near(point.GetViewerHours(), 3.5) || point.GetPeakViewers() != 3 || point.GetStorageHotBytes() != 1<<30 || point.GetStorageColdBytes() != 2*(1<<30) || !near(point.GetTranscodeSecondsLocal(), 50) {
		t.Fatalf("series point at %v = %+v", hour, point)
	}

	encoded, err := protojson.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{pnsTenantA, pnsTenantB, pnsStreamA, pnsStreamB, "viewer-1", "pns-edge-1", pnsPrivate} {
		if strings.Contains(string(encoded), identity) {
			t.Fatalf("summary leaks %q: %s", identity, encoded)
		}
	}

	week := publicSummary(t, serviceTestContext(), server, "7d")
	weekEU := 0.0
	for _, c := range week.GetClusters() {
		if c.GetClusterId() == pnsPublicEU {
			weekEU = c.GetViewerHours()
		}
	}
	if !near(weekEU, 2) || len(week.GetSeries()) != 7*24 {
		t.Fatalf("7d eu viewer hours = %v points=%d, want 2 including the hour 48h ago", weekEU, len(week.GetSeries()))
	}
}

func TestPublicNetworkSummaryDailyWindowUsesDailyRollups_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-daily-real-ch"))
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -10)
	pnsExec(t, db, `INSERT INTO periscope.tenant_usage_daily_store
		(day, tenant_id, cluster_id, seconds_observed, up_bytes, down_bytes, unique_sessions_state, unique_streams_state, refresh_version_ms)
		SELECT toDate(?), toUUID(?), ?, 0, 0, 4096, arrayReduce('uniqCombinedState', [toString('s')]), arrayReduce('uniqCombinedState', [toUUID(?)]), now64(3)`, day, pnsTenantA, pnsPublicEU, pnsStreamA)
	pnsExec(t, db, `INSERT INTO periscope.stream_runtime_daily_store (day, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
		VALUES (toDate(?), ?, ?, ?, 7200, 0, now64(3))`, day, pnsTenantB, pnsPublicUS, pnsStreamB)
	pnsExec(t, db, `INSERT INTO periscope.processing_daily_store (day, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
		VALUES (toDate(?), ?, ?, 'Livepeer', 'vp9', 'video', 40, 1, now64(3))`, day, pnsTenantA, pnsPrivate)
	pnsExec(t, db, `INSERT INTO periscope.storage_usage_daily_store (day, tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, gb_seconds, gb_hours, refresh_version_ms)
		VALUES (toDate(?), ?, ?, 'hot', '', '', 'edge_disk', 86400, 24, now64(3))`, day, pnsTenantA, pnsPublicEU)

	resp := publicSummary(t, serviceTestContext(), server, "90d")
	if resp.GetInterval() != "1d" || len(resp.GetSeries()) != 90 || resp.PeakViewers != nil {
		t.Fatalf("interval=%s points=%d peak=%v, want 1d x 90 and no peak", resp.GetInterval(), len(resp.GetSeries()), resp.PeakViewers)
	}
	var egress uint64
	var streamHours, vp9 float64
	for _, c := range resp.GetClusters() {
		egress += c.GetEgressBytes()
		streamHours += c.GetStreamHours()
	}
	vp9 = resp.GetTranscodeSecondsVp9()
	if egress != 4096 || !near(streamHours, 2) || vp9 != 0 {
		t.Fatalf("egress=%d stream hours=%v vp9=%v, want public daily rows only", egress, streamHours, vp9)
	}
	for _, p := range resp.GetSeries() {
		if p.GetTs().AsTime().Equal(day) {
			if p.GetStorageHotBytes() != 1<<30 || p.StorageColdBytes != nil || p.GetPeakViewers() != 0 || p.PeakViewers != nil {
				t.Fatalf("day point = %+v, want 1 GiB hot average, no cold tier and no peak", p)
			}
			return
		}
	}
	t.Fatalf("no series point at %v", day)
}

// Every summary query must prune by its time window: rows months outside it
// are never read, whatever the tenant count.
func TestPublicNetworkSummaryReadsOnlyItsWindow_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-bounds-real-ch"))
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	seedPublicNetworkFixture(t, db, hour, hour.Add(-48*time.Hour))
	old := time.Now().UTC().AddDate(0, 0, -200).Truncate(time.Hour)
	oldDay := old.Truncate(24 * time.Hour)
	snapshotOld := time.Now().UTC().AddDate(0, 0, -60)
	for _, query := range []string{
		`INSERT INTO periscope.viewer_hours_hourly_store (hour, tenant_id, cluster_id, stream_id, country_code, total_session_seconds, total_bytes, egress_bytes, unique_viewers_state, refresh_version_ms)
			SELECT toDateTime(?), generateUUIDv4(number), 'pns-public-eu', generateUUIDv4(number + 1), 'NL', 60, 0, 1, arrayReduce('uniqCombinedState', [toString(number)]), now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.tenant_usage_hourly_store (hour, tenant_id, cluster_id, seconds_observed, up_bytes, down_bytes, unique_sessions_state, unique_streams_state, refresh_version_ms)
			SELECT toDateTime(?), generateUUIDv4(number), 'pns-public-eu', 0, 0, 1, arrayReduce('uniqCombinedState', [toString(number)]), arrayReduce('uniqCombinedState', [generateUUIDv4(number)]), now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.stream_runtime_hourly_store (hour, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
			SELECT toDateTime(?), generateUUIDv4(number), 'pns-public-eu', generateUUIDv4(number + 1), 60, 0, now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.processing_hourly_store (hour, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
			SELECT toDateTime(?), generateUUIDv4(number), 'pns-public-eu', 'AV', 'h264', 'video', 1, 1, now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.storage_usage_hourly_store (hour, tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, gb_seconds, gb_hours, avg_gb, refresh_version_ms)
			SELECT toDateTime(?), generateUUIDv4(number), 'pns-public-eu', 'hot', '', '', 'edge_disk', 1, 0, 0, now64(3) FROM numbers(5000)`,
	} {
		pnsExec(t, db, query, old)
	}
	for _, query := range []string{
		`INSERT INTO periscope.tenant_usage_daily_store (day, tenant_id, cluster_id, seconds_observed, up_bytes, down_bytes, unique_sessions_state, unique_streams_state, refresh_version_ms)
			SELECT toDate(?), generateUUIDv4(number), 'pns-public-eu', 0, 0, 1, arrayReduce('uniqCombinedState', [toString(number)]), arrayReduce('uniqCombinedState', [generateUUIDv4(number)]), now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.stream_runtime_daily_store (day, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
			SELECT toDate(?), generateUUIDv4(number), 'pns-public-eu', generateUUIDv4(number + 1), 60, 0, now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.processing_daily_store (day, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
			SELECT toDate(?), generateUUIDv4(number), 'pns-public-eu', 'AV', 'h264', 'video', 1, 1, now64(3) FROM numbers(5000)`,
		`INSERT INTO periscope.storage_usage_daily_store (day, tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, gb_seconds, gb_hours, refresh_version_ms)
			SELECT toDate(?), generateUUIDv4(number), 'pns-public-eu', 'hot', '', '', 'edge_disk', 1, 0, now64(3) FROM numbers(5000)`,
	} {
		pnsExec(t, db, query, oldDay)
	}
	pnsExec(t, db, `INSERT INTO periscope.storage_snapshots (timestamp, tenant_id, node_id, cluster_id, storage_scope, total_bytes, file_count, dvr_bytes, clip_bytes, vod_bytes, ingested_at_ms)
		SELECT toDateTime(?), toUUID(concat('00000000-0000-4000-8000-0000000000', leftPad(toString(number % 50), 2, '0'))), concat('pns-old-', toString(number)), 'pns-public-eu', 'hot', 1, 1, 0, 0, 1, 0 FROM numbers(5000)`, snapshotOld)

	// The summary's SELECTs are the only ones naming the public fixture
	// clusters inside each call's time span.
	for _, window := range []string{"24h", "7d", "30d", "90d"} {
		started := time.Now().UTC().Add(-time.Second)
		publicSummary(t, serviceTestContext(), server, window)
		finished := time.Now().UTC().Add(time.Second)
		reads := pnsLoggedReads(t, db, started, finished)
		for _, logged := range reads {
			source := "?"
			for _, table := range []string{"viewer_hours_hourly", "tenant_usage_5m", "tenant_usage_hourly", "tenant_usage_daily", "stream_runtime_hourly", "stream_runtime_daily", "processing_hourly", "processing_daily", "storage_usage_hourly", "storage_usage_daily", "storage_snapshots"} {
				if strings.Contains(logged.query, "periscope."+table) {
					source = table
					break
				}
			}
			t.Logf("window=%s source=%s read_rows=%d", window, source, logged.read)
			if logged.read >= pnsReadLimit {
				t.Errorf("window %s query on %s read %d rows; rows outside the window were scanned:\n%s", window, source, logged.read, logged.query)
			}
		}
		queries := len(reads)
		if queries == 0 {
			t.Fatalf("window %s logged no summary queries", window)
		}
	}
}

type pnsLoggedRead struct {
	query string
	read  uint64
}

// pnsLoggedReads returns the finished SELECTs naming the fixture's public
// cluster between started and finished.
func pnsLoggedReads(t *testing.T, db *sql.DB, started, finished time.Time) []pnsLoggedRead {
	t.Helper()
	pnsExec(t, db, "SYSTEM FLUSH LOGS")
	rows, err := db.QueryContext(t.Context(), `SELECT query, read_rows FROM system.query_log
		WHERE type = 'QueryFinish' AND query_kind = 'Select'
		  AND event_time >= ? AND event_time <= ?
		  AND position(query, 'pns-public-eu') > 0 AND position(query, 'system.query_log') = 0
		ORDER BY event_time_microseconds`, started, finished)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var reads []pnsLoggedRead
	for rows.Next() {
		var r pnsLoggedRead
		if err := rows.Scan(&r.query, &r.read); err != nil {
			t.Fatal(err)
		}
		reads = append(reads, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return reads
}

// One 100-byte VOD held on an edge disk and synced to object storage must
// never surface as 200 bytes of anything.
func TestPublicNetworkSummaryCountsASyncedArtifactOncePerTier_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-tiers-real-ch"))
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	now := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	pnsExec(t, db, `INSERT INTO periscope.storage_snapshots
		(timestamp, tenant_id, node_id, cluster_id, storage_scope, storage_provider_cluster_id, total_bytes, file_count, dvr_bytes, clip_bytes, vod_bytes, ingested_at_ms)
		VALUES (?, ?, 'pns-edge-1', ?, 'hot', '', 100, 1, 0, 0, 100, ?), (?, ?, 's3', '', 'cold', ?, 100, 1, 0, 0, 100, ?)`,
		now, pnsTenantA, pnsPublicEU, now.UnixMilli(), now, pnsTenantA, pnsPublicEU, now.UnixMilli())
	pnsExec(t, db, `INSERT INTO periscope.storage_usage_hourly_store
		(hour, tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, gb_seconds, gb_hours, avg_gb, refresh_version_ms)
		VALUES (?, ?, ?, 'hot', '', '', 'edge_disk', 3600, 1, 1, now64(3)), (?, ?, '', 'cold', '', ?, 's3', 3600, 1, 1, now64(3))`,
		hour, pnsTenantA, pnsPublicEU, hour, pnsTenantA, pnsPublicEU)

	resp := publicSummary(t, serviceTestContext(), server, "24h")
	if s := resp.GetStorage(); s.GetHotBytes() != 100 || s.GetColdBytes() != 100 {
		t.Fatalf("storage = %+v, want the 100-byte VOD once in each tier", s)
	}
	for _, p := range resp.GetSeries() {
		if p.GetTs().AsTime().Equal(hour) && (p.GetStorageHotBytes() != 1<<30 || p.GetStorageColdBytes() != 1<<30) {
			t.Fatalf("series point = %+v, want 1 GiB in each tier, never their sum", p)
		}
	}
	encoded, err := protojson.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"200"`) || strings.Contains(string(encoded), `"2147483648"`) {
		t.Fatalf("summary reports the two tiers' sum somewhere: %s", encoded)
	}
}

// A public cluster whose object storage has not reported leaves the cold tier
// out instead of reporting zero bytes.
func TestPublicNetworkSummaryOmitsATierWithoutAFreshSnapshot_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-tier-omit-real-ch"))
	now := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	pnsExec(t, db, `INSERT INTO periscope.storage_snapshots
		(timestamp, tenant_id, node_id, cluster_id, storage_scope, storage_provider_cluster_id, total_bytes, file_count, dvr_bytes, clip_bytes, vod_bytes, ingested_at_ms)
		VALUES (?, ?, 'pns-edge-1', ?, 'hot', '', 100, 1, 0, 0, 100, ?)`, now, pnsTenantA, pnsPublicEU, now.UnixMilli())
	s := publicSummary(t, serviceTestContext(), server, "24h").GetStorage()
	if s == nil || s.HotBytes == nil || s.GetHotBytes() != 100 || s.ColdBytes != nil {
		t.Fatalf("storage = %+v, want hot 100 and no cold tier", s)
	}
}

// A bucket with no storage usage rows for a tier leaves that tier out of the
// series point instead of reporting zero bytes, so a collection gap reads as
// a gap and not as empty storage.
func TestPublicNetworkSummarySeriesOmitsStorageWithoutUsageRows_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-storage-gap-real-ch"))
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	pnsExec(t, db, `INSERT INTO periscope.storage_usage_hourly_store
		(hour, tenant_id, cluster_id, storage_scope, storage_provider_tenant_id, storage_provider_cluster_id, storage_backend, gb_seconds, gb_hours, avg_gb, refresh_version_ms)
		VALUES (?, ?, ?, 'hot', '', '', 'edge_disk', 3600, 1, 1, now64(3))`, hour, pnsTenantA, pnsPublicEU)

	resp := publicSummary(t, serviceTestContext(), server, "24h")
	if len(resp.GetSeries()) == 0 {
		t.Fatal("no series points")
	}
	for _, p := range resp.GetSeries() {
		if p.GetTs().AsTime().Equal(hour) {
			if p.StorageHotBytes == nil || p.GetStorageHotBytes() != 1<<30 || p.StorageColdBytes != nil {
				t.Fatalf("point at %v = hot %v cold %v, want 1 GiB hot and no cold tier", hour, p.StorageHotBytes, p.StorageColdBytes)
			}
			continue
		}
		if p.StorageHotBytes != nil || p.StorageColdBytes != nil {
			t.Fatalf("point at %v = hot %v cold %v, want no storage without usage rows", p.GetTs().AsTime(), p.StorageHotBytes, p.StorageColdBytes)
		}
	}
}

// Active accounts are distinct across tenants and clusters: a broadcaster
// streamed or had media processed on a public cluster, an active account also
// had its streams watched there or called the API. Activity only on a private
// cluster, outside the window or of an excluded platform account does not
// count.
func TestPublicNetworkSummaryCountsActiveAccounts_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-accounts-real-ch"))
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	earlier := hour.Add(-time.Hour)
	const (
		watched  = "c0000000-0000-4000-8000-0000000000c1"
		apiOnly  = "d0000000-0000-4000-8000-0000000000d1"
		platform = "e0000000-0000-4000-8000-0000000000e1"
		private  = "f0000000-0000-4000-8000-0000000000f1"
		stale    = "f0000000-0000-4000-8000-0000000000f2"
	)
	runtime := `INSERT INTO periscope.stream_runtime_hourly_store
		(hour, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
		VALUES (?, ?, ?, generateUUIDv4(), ?, 0, now64(3))`
	pnsExec(t, db, runtime, hour, pnsTenantA, pnsPublicEU, 600)
	pnsExec(t, db, runtime, hour, pnsTenantA, pnsPublicUS, 600)
	pnsExec(t, db, runtime, earlier, pnsTenantA, pnsPublicEU, 600)
	pnsExec(t, db, runtime, hour, platform, pnsPublicEU, 600)
	pnsExec(t, db, runtime, hour, private, pnsPrivate, 600)
	pnsExec(t, db, runtime, hour.Add(-48*time.Hour), stale, pnsPublicEU, 600)
	pnsExec(t, db, runtime, hour, watched, pnsPublicEU, 0)
	pnsExec(t, db, `INSERT INTO periscope.processing_hourly_store
		(hour, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
		VALUES (?, ?, ?, 'AV', 'h264', 'video', 30, 1, now64(3))`, hour, pnsTenantB, pnsPublicUS)
	pnsExec(t, db, `INSERT INTO periscope.viewer_hours_hourly_store
		(hour, tenant_id, cluster_id, stream_id, country_code, total_session_seconds, total_bytes, egress_bytes, unique_viewers_state, refresh_version_ms)
		SELECT ?, toUUID(?), ?, generateUUIDv4(), 'NL', 120, 0, 10, arrayReduce('uniqCombinedState', ['v']), now64(3)`, hour, watched, pnsPublicEU)
	pnsExec(t, db, `INSERT INTO periscope.viewer_hours_hourly_store
		(hour, tenant_id, cluster_id, stream_id, country_code, total_session_seconds, total_bytes, egress_bytes, unique_viewers_state, refresh_version_ms)
		SELECT ?, toUUID(?), ?, generateUUIDv4(), 'NL', 120, 0, 10, arrayReduce('uniqCombinedState', ['v']), now64(3)`, hour, private, pnsPrivate)
	api := `INSERT INTO periscope.api_usage_hourly_store
		(hour, tenant_id, auth_type, operation_type, operation_name, requests, errors, duration_ms, complexity, unique_users_state, unique_tokens_state, refresh_version_ms)
		SELECT ?, toUUID(?), 'api_token', 'query', 'streams', ?, 0, 0, 0, arrayReduce('uniqCombinedState', [toUInt64(1)]), arrayReduce('uniqCombinedState', [toUInt64(1)]), now64(3)`
	pnsExec(t, db, api, hour, apiOnly, 3)
	pnsExec(t, db, api, hour, platform, 3)
	pnsExec(t, db, api, hour, stale, 0)

	resp, err := server.GetPublicNetworkSummary(serviceTestContext(), &periscopepb.GetPublicNetworkSummaryRequest{
		ClusterIds: []string{pnsPublicEU, pnsPublicUS}, Window: "24h", ExcludeTenantIds: []string{platform},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetActiveBroadcasters() != 2 {
		t.Fatalf("active broadcasters = %d, want 2 (A streamed on two clusters in two hours, B had media processed)", resp.GetActiveBroadcasters())
	}
	if resp.GetActiveAccounts() != 4 {
		t.Fatalf("active accounts = %d, want 4 (A, B, the watched account and the API-only account)", resp.GetActiveAccounts())
	}
	perBucket := map[time.Time]uint64{}
	for _, p := range resp.GetSeries() {
		perBucket[p.GetTs().AsTime()] = p.GetActiveBroadcasters()
	}
	if perBucket[hour] != 2 || perBucket[earlier] != 1 {
		t.Fatalf("series broadcasters at %v = %d and %v = %d, want 2 and 1", hour, perBucket[hour], earlier, perBucket[earlier])
	}
	encoded, err := protojson.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{pnsTenantA, pnsTenantB, watched, apiOnly, platform} {
		if strings.Contains(string(encoded), identity) {
			t.Fatalf("summary leaks %q", identity)
		}
	}

	everyone, err := server.GetPublicNetworkSummary(serviceTestContext(), &periscopepb.GetPublicNetworkSummaryRequest{
		ClusterIds: []string{pnsPublicEU, pnsPublicUS}, Window: "24h",
	})
	if err != nil {
		t.Fatal(err)
	}
	if everyone.GetActiveBroadcasters() != 3 || everyone.GetActiveAccounts() != 5 {
		t.Fatalf("without exclusions broadcasters=%d accounts=%d, want 3 and 5", everyone.GetActiveBroadcasters(), everyone.GetActiveAccounts())
	}
	if _, err = server.GetPublicNetworkSummary(serviceTestContext(), &periscopepb.GetPublicNetworkSummaryRequest{
		ClusterIds: []string{pnsPublicEU}, ExcludeTenantIds: []string{"not-a-uuid"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid exclusion err = %v, want InvalidArgument", err)
	}
}

// The daily window counts accounts from the daily rollups.
func TestPublicNetworkSummaryCountsDailyActiveAccounts_RealClickHouse(t *testing.T) {
	db := startQueryPackClickHouse(t)
	server := NewPeriscopeServer(db, logging.NewLoggerWithService("public-network-summary-daily-accounts-real-ch"))
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -10)
	pnsExec(t, db, `INSERT INTO periscope.stream_runtime_daily_store (day, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
		VALUES (toDate(?), ?, ?, generateUUIDv4(), 7200, 0, now64(3))`, day, pnsTenantA, pnsPublicEU)
	pnsExec(t, db, `INSERT INTO periscope.processing_daily_store (day, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
		VALUES (toDate(?), ?, ?, 'Livepeer', 'h264', 'video', 40, 1, now64(3))`, day, pnsTenantB, pnsPrivate)
	pnsExec(t, db, `INSERT INTO periscope.api_usage_daily_store
		(day, tenant_id, auth_type, operation_type, operation_name, requests, errors, duration_ms, complexity, unique_users_state, unique_tokens_state, refresh_version_ms)
		SELECT toDate(?), toUUID(?), 'jwt', 'query', 'streams', 5, 0, 0, 0, arrayReduce('uniqCombinedState', [toUInt64(1)]), arrayReduce('uniqCombinedState', [toUInt64(1)]), now64(3)`, day, pnsTenantB)

	resp := publicSummary(t, serviceTestContext(), server, "90d")
	if resp.GetActiveBroadcasters() != 1 || resp.GetActiveAccounts() != 2 {
		t.Fatalf("90d broadcasters=%d accounts=%d, want 1 (A) and 2 (A and B's API calls)", resp.GetActiveBroadcasters(), resp.GetActiveAccounts())
	}
	for _, p := range resp.GetSeries() {
		if p.GetTs().AsTime().Equal(day) && p.GetActiveBroadcasters() != 1 {
			t.Fatalf("day point broadcasters = %d, want 1", p.GetActiveBroadcasters())
		}
	}
}
