package grpc

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	publicNetworkMaxClusters  = 200
	publicNetworkMaxExcluded  = 50
	publicNetworkTopCountries = 30
	publicNetworkOtherCountry = "ZZ"
	bytesPerGiB               = 1 << 30
)

// publicNetworkWindow is a resolved summary window. Hourly windows end in the
// current partial hour; the daily window ends in the current partial UTC day.
type publicNetworkWindow struct {
	name     string
	start    time.Time
	end      time.Time
	interval time.Duration
	daily    bool
}

func resolvePublicNetworkWindow(name string, now time.Time) (publicNetworkWindow, error) {
	now = now.UTC()
	hourly := func(name string, hours int) publicNetworkWindow {
		bucket := now.Truncate(time.Hour)
		return publicNetworkWindow{name: name, start: bucket.Add(-time.Duration(hours-1) * time.Hour), end: now, interval: time.Hour}
	}
	switch name {
	case "", "24h":
		return hourly("24h", 24), nil
	case "7d":
		return hourly("7d", 7*24), nil
	case "30d":
		return hourly("30d", 30*24), nil
	case "90d":
		day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		return publicNetworkWindow{name: "90d", start: day.AddDate(0, 0, -89), end: now, interval: 24 * time.Hour, daily: true}, nil
	default:
		return publicNetworkWindow{}, fmt.Errorf("unsupported window %q", name)
	}
}

func (w publicNetworkWindow) intervalName() string {
	if w.daily {
		return "1d"
	}
	return "1h"
}

func (w publicNetworkWindow) intervalUnit() string {
	if w.daily {
		return "DAY"
	}
	return "HOUR"
}

// bucket floors ts to the window's interval in UTC.
func (w publicNetworkWindow) bucket(ts time.Time) time.Time {
	ts = ts.UTC()
	if w.daily {
		return time.Date(ts.Year(), ts.Month(), ts.Day(), 0, 0, 0, 0, time.UTC)
	}
	return ts.Truncate(time.Hour)
}

// rollup returns the read surface of a family with hourly and daily public
// names, the bucket expression and the window predicate on its time column.
// Daily rollups key on Date; hourly rollups on the hour start.
func (w publicNetworkWindow) rollup(family string) (table, ts, where string) {
	if w.daily {
		return "periscope." + family + "_daily", "toDateTime(day, 'UTC')", "day >= toDate(?) AND day <= toDate(?)"
	}
	return "periscope." + family + "_hourly", "hour", "hour >= ? AND hour <= ?"
}

type publicNetworkBucket struct {
	viewerSeconds   float64
	egressBytes     uint64
	runtimeSeconds  float64
	livepeerSeconds float64
	localSeconds    float64
	hotGiBSeconds   float64
	coldGiBSeconds  float64
	// A tier is present only when the bucket has usage rows for it; without
	// them the bucket's storage is unknown, not empty.
	hotPresent         bool
	coldPresent        bool
	peakViewers        uint64
	peakViewersPresent bool
	broadcasters       uint64
}

// GetPublicNetworkSummary aggregates activity of the given clusters across
// every tenant. Bridge supplies the public-topology cluster list; the response
// carries cluster ids and totals only, never a tenant, stream or session.
func (s *PeriscopeServer) GetPublicNetworkSummary(ctx context.Context, req *periscopepb.GetPublicNetworkSummaryRequest) (*periscopepb.GetPublicNetworkSummaryResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service credentials required")
	}
	window, err := resolvePublicNetworkWindow(req.GetWindow(), time.Now())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	clusterIDs := make([]string, 0, len(req.GetClusterIds()))
	seen := make(map[string]struct{}, len(req.GetClusterIds()))
	for _, id := range req.GetClusterIds() {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clusterIDs = append(clusterIDs, id)
	}
	if len(clusterIDs) > publicNetworkMaxClusters {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d clusters", publicNetworkMaxClusters)
	}
	sort.Strings(clusterIDs)
	exclusion, exclusionArgs, err := publicTenantExclusion(req.GetExcludeTenantIds())
	if err != nil {
		return nil, err
	}

	resp := &periscopepb.GetPublicNetworkSummaryResponse{
		Window:      window.name,
		Start:       timestamppb.New(window.start),
		End:         timestamppb.New(window.end),
		Interval:    window.intervalName(),
		GeneratedAt: timestamppb.New(window.end),
	}
	buckets := map[time.Time]*publicNetworkBucket{}
	for ts := window.start; !ts.After(window.end); ts = ts.Add(window.interval) {
		buckets[ts] = &publicNetworkBucket{}
	}
	if len(clusterIDs) == 0 {
		resp.Series = publicNetworkSeries(window, buckets)
		return resp, nil
	}

	ctx, cancel := withClickhouseTimeout(ctx)
	defer cancel()
	clusters := map[string]*periscopepb.PublicNetworkClusterTotals{}
	cluster := func(id string) *periscopepb.PublicNetworkClusterTotals {
		c, ok := clusters[id]
		if !ok {
			c = &periscopepb.PublicNetworkClusterTotals{ClusterId: id}
			clusters[id] = c
		}
		return c
	}
	bucketAt := func(ts time.Time) *publicNetworkBucket {
		b, ok := buckets[window.bucket(ts)]
		if !ok {
			return &publicNetworkBucket{}
		}
		return b
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(clusterIDs)), ",")
	rangeAndClusters := func() []any {
		args := []any{window.start, window.end}
		for _, id := range clusterIDs {
			args = append(args, id)
		}
		return args
	}
	queryFailed := func(err error, what string) error {
		s.logger.WithError(err).WithField("window", window.name).Warn("public network summary " + what + " query failed")
		return wrapClickhouseError(err, "public network summary unavailable")
	}

	// Playback audience. viewer_hours_hourly keeps a year, so the 90d window
	// reads it too, grouped by UTC day.
	viewerQuery := fmt.Sprintf(`
		SELECT cluster_id, toStartOfInterval(hour, INTERVAL 1 %s, 'UTC') AS ts,
		       toFloat64(sum(total_session_seconds))
		FROM periscope.viewer_hours_hourly
		WHERE hour >= ? AND hour <= ? AND cluster_id IN (%s)
		GROUP BY cluster_id, ts`, window.intervalUnit(), placeholders)
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, viewerQuery, rangeAndClusters()...)
	if err != nil {
		return nil, queryFailed(err, "viewer")
	}
	for rows.Next() {
		var id string
		var ts time.Time
		var seconds float64
		if err = rows.Scan(&id, &ts, &seconds); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "viewer")
		}
		cluster(id).ViewerHours += seconds / 3600
		bucketAt(ts).viewerSeconds += seconds
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "viewer")
	}

	uniqueQuery := fmt.Sprintf(`
		SELECT toUInt64(uniqCombinedMerge(unique_viewers_state))
		FROM periscope.viewer_hours_hourly
		WHERE hour >= ? AND hour <= ? AND cluster_id IN (%s)`, placeholders)
	if err = periscopequerydb.QueryRow(ctx, s.clickhouse, uniqueQuery, rangeAndClusters()...).Scan(&resp.UniqueViewers); err != nil {
		return nil, queryFailed(err, "unique viewer")
	}

	countryQuery := fmt.Sprintf(`
		SELECT toString(country_code), toFloat64(sum(total_session_seconds)), toUInt64(sum(egress_bytes))
		FROM periscope.viewer_hours_hourly
		WHERE hour >= ? AND hour <= ? AND cluster_id IN (%s)
		GROUP BY country_code`, placeholders)
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, countryQuery, rangeAndClusters()...)
	if err != nil {
		return nil, queryFailed(err, "country")
	}
	var countries []*periscopepb.PublicNetworkCountry
	for rows.Next() {
		var code string
		var seconds float64
		var egress uint64
		if err = rows.Scan(&code, &seconds, &egress); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "country")
		}
		countries = append(countries, &periscopepb.PublicNetworkCountry{CountryCode: publicCountryCode(code), ViewerHours: seconds / 3600, EgressBytes: egress})
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "country")
	}
	resp.Countries = topPublicCountries(countries)

	// Delivery covers playback and restream bytes.
	table, ts, where := window.rollup("tenant_usage")
	deliveryQuery := fmt.Sprintf(`
		SELECT cluster_id, %s AS ts, toUInt64(sum(down_bytes))
		FROM %s
		WHERE %s AND cluster_id IN (%s)
		GROUP BY cluster_id, ts`, ts, table, where, placeholders)
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, deliveryQuery, rangeAndClusters()...)
	if err != nil {
		return nil, queryFailed(err, "delivery")
	}
	for rows.Next() {
		var id string
		var at time.Time
		var egress uint64
		if err = rows.Scan(&id, &at, &egress); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "delivery")
		}
		cluster(id).EgressBytes += egress
		bucketAt(at).egressBytes += egress
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "delivery")
	}

	table, ts, where = window.rollup("stream_runtime")
	runtimeQuery := fmt.Sprintf(`
		SELECT cluster_id, %s AS ts, toFloat64(sum(runtime_seconds))
		FROM %s
		WHERE %s AND cluster_id IN (%s)
		GROUP BY cluster_id, ts`, ts, table, where, placeholders)
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, runtimeQuery, rangeAndClusters()...)
	if err != nil {
		return nil, queryFailed(err, "stream runtime")
	}
	for rows.Next() {
		var id string
		var at time.Time
		var seconds float64
		if err = rows.Scan(&id, &at, &seconds); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "stream runtime")
		}
		cluster(id).StreamHours += seconds / 3600
		bucketAt(at).runtimeSeconds += seconds
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "stream runtime")
	}

	// process_type 'Livepeer' is remote transcoding, 'AV' local transcoding.
	table, ts, where = window.rollup("processing")
	processingQuery := fmt.Sprintf(`
		SELECT cluster_id, %s AS ts,
		       sumIf(media_seconds, process_type = 'Livepeer'),
		       sumIf(media_seconds, process_type = 'AV'),
		       sumIf(media_seconds, output_codec = 'h264'),
		       sumIf(media_seconds, output_codec IN ('hevc', 'h265')),
		       sumIf(media_seconds, output_codec = 'av1'),
		       sumIf(media_seconds, output_codec = 'vp9')
		FROM %s
		WHERE %s AND cluster_id IN (%s)
		GROUP BY cluster_id, ts`, ts, table, where, placeholders)
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, processingQuery, rangeAndClusters()...)
	if err != nil {
		return nil, queryFailed(err, "processing")
	}
	for rows.Next() {
		var id string
		var at time.Time
		var livepeer, local, h264, hevc, av1, vp9 float64
		if err = rows.Scan(&id, &at, &livepeer, &local, &h264, &hevc, &av1, &vp9); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "processing")
		}
		c := cluster(id)
		c.TranscodeSecondsLivepeer += livepeer
		c.TranscodeSecondsLocal += local
		b := bucketAt(at)
		b.livepeerSeconds += livepeer
		b.localSeconds += local
		resp.TranscodeSecondsH264 += h264
		resp.TranscodeSecondsHevc += hevc
		resp.TranscodeSecondsAv1 += av1
		resp.TranscodeSecondsVp9 += vp9
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "processing")
	}

	// Active accounts are distinct across tenants and clusters. A broadcaster
	// had stream runtime or processed media on a cluster; an active account
	// also had its streams watched there or called the API, whose usage rows
	// carry no cluster. Tenant ids stay inside these queries.
	runtimeTable, runtimeTS, runtimeWhere := window.rollup("stream_runtime")
	processingTable, processingTS, processingWhere := window.rollup("processing")
	broadcasterRows := fmt.Sprintf(`
		SELECT %s AS ts, tenant_id FROM %s WHERE %s AND cluster_id IN (%s) AND runtime_seconds > 0%s
		UNION ALL
		SELECT %s AS ts, tenant_id FROM %s WHERE %s AND cluster_id IN (%s) AND media_seconds > 0%s`,
		runtimeTS, runtimeTable, runtimeWhere, placeholders, exclusion,
		processingTS, processingTable, processingWhere, placeholders, exclusion)
	broadcasterArgs := func() []any {
		var args []any
		for range 2 {
			args = append(args, rangeAndClusters()...)
			args = append(args, exclusionArgs...)
		}
		return args
	}
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, fmt.Sprintf(`
		SELECT ts, toUInt64(uniqExact(tenant_id)) FROM (%s) GROUP BY ts`, broadcasterRows), broadcasterArgs()...)
	if err != nil {
		return nil, queryFailed(err, "broadcaster series")
	}
	for rows.Next() {
		var at time.Time
		var accounts uint64
		if err = rows.Scan(&at, &accounts); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "broadcaster series")
		}
		bucketAt(at).broadcasters = accounts
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "broadcaster series")
	}
	if err = periscopequerydb.QueryRow(ctx, s.clickhouse, fmt.Sprintf(`
		SELECT toUInt64(uniqExact(tenant_id)) FROM (%s)`, broadcasterRows), broadcasterArgs()...).Scan(&resp.ActiveBroadcasters); err != nil {
		return nil, queryFailed(err, "broadcaster")
	}
	apiTable, _, apiWhere := window.rollup("api_usage")
	accountsQuery := fmt.Sprintf(`
		SELECT toUInt64(uniqExact(tenant_id)) FROM (
			SELECT tenant_id FROM (%s)
			UNION ALL
			SELECT tenant_id FROM periscope.viewer_hours_hourly
			WHERE hour >= ? AND hour <= ? AND cluster_id IN (%s) AND total_session_seconds > 0%s
			UNION ALL
			SELECT tenant_id FROM %s WHERE %s AND requests > 0%s
		)`, broadcasterRows, placeholders, exclusion, apiTable, apiWhere, exclusion)
	accountsArgs := broadcasterArgs()
	accountsArgs = append(accountsArgs, rangeAndClusters()...)
	accountsArgs = append(accountsArgs, exclusionArgs...)
	accountsArgs = append(accountsArgs, window.start, window.end)
	accountsArgs = append(accountsArgs, exclusionArgs...)
	if err = periscopequerydb.QueryRow(ctx, s.clickhouse, accountsQuery, accountsArgs...).Scan(&resp.ActiveAccounts); err != nil {
		return nil, queryFailed(err, "active account")
	}

	// Concurrent audience comes from the five-minute rollup, retained for 30
	// days, so the 90d window has no peak.
	if !window.daily {
		peakQuery := fmt.Sprintf(`
			SELECT toStartOfHour(window_start, 'UTC') AS ts, toUInt64(max(sessions))
			FROM (
				SELECT window_start, uniqCombinedMerge(unique_sessions_state) AS sessions
				FROM periscope.tenant_usage_5m
				WHERE window_start >= ? AND window_start <= ? AND cluster_id IN (%s)
				GROUP BY window_start
			)
			GROUP BY ts`, placeholders)
		rows, err = periscopequerydb.Query(ctx, s.clickhouse, peakQuery, rangeAndClusters()...)
		if err != nil {
			return nil, queryFailed(err, "peak viewer")
		}
		var peak uint64
		for _, b := range buckets {
			b.peakViewersPresent = true
		}
		for rows.Next() {
			var at time.Time
			var sessions uint64
			if err = rows.Scan(&at, &sessions); err != nil {
				_ = rows.Close()
				return nil, queryFailed(err, "peak viewer")
			}
			b := bucketAt(at)
			b.peakViewers = max(b.peakViewers, sessions)
			peak = max(peak, sessions)
		}
		if err = closeRows(rows); err != nil {
			return nil, queryFailed(err, "peak viewer")
		}
		resp.PeakViewers = &peak
	}

	// Storage is attributed to the cluster that holds the bytes: the provider
	// cluster when stamped, else the reporting cluster. A synced artifact sits
	// in both tiers, so hot and cold stay separate sums.
	table, ts, where = window.rollup("storage_usage")
	storageSeriesQuery := fmt.Sprintf(`
		SELECT %s AS ts, sumIf(gb_seconds, storage_scope = 'hot'), sumIf(gb_seconds, storage_scope = 'cold'),
			countIf(storage_scope = 'hot'), countIf(storage_scope = 'cold')
		FROM %s
		WHERE %s AND coalesce(nullIf(storage_provider_cluster_id, ''), cluster_id) IN (%s)
		GROUP BY ts`, ts, table, where, placeholders)
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, storageSeriesQuery, rangeAndClusters()...)
	if err != nil {
		return nil, queryFailed(err, "storage series")
	}
	for rows.Next() {
		var at time.Time
		var hotGiBSeconds, coldGiBSeconds float64
		var hotRows, coldRows uint64
		if err = rows.Scan(&at, &hotGiBSeconds, &coldGiBSeconds, &hotRows, &coldRows); err != nil {
			_ = rows.Close()
			return nil, queryFailed(err, "storage series")
		}
		bucket := bucketAt(at)
		bucket.hotGiBSeconds += hotGiBSeconds
		bucket.coldGiBSeconds += coldGiBSeconds
		bucket.hotPresent = bucket.hotPresent || hotRows > 0
		bucket.coldPresent = bucket.coldPresent || coldRows > 0
	}
	if err = closeRows(rows); err != nil {
		return nil, queryFailed(err, "storage series")
	}

	storageArgs := make([]any, 0, len(clusterIDs))
	for _, id := range clusterIDs {
		storageArgs = append(storageArgs, id)
	}
	storageCurrentQuery := fmt.Sprintf(`
		SELECT toUInt64(countIf(storage_scope = 'hot')), toUInt64(sumIf(total_bytes, storage_scope = 'hot')),
		       toUInt64(countIf(storage_scope = 'cold')), toUInt64(sumIf(total_bytes, storage_scope = 'cold'))
		FROM (
			SELECT coalesce(nullIf(storage_provider_cluster_id, ''), cluster_id) AS holder_cluster_id,
			       node_id, tenant_id, storage_scope,
			       argMax(total_bytes, (timestamp, ingested_at_ms)) AS total_bytes
			FROM periscope.storage_snapshots
			WHERE timestamp >= now() - INTERVAL 2 HOUR
			  AND coalesce(nullIf(storage_provider_cluster_id, ''), cluster_id) IN (%s)
			GROUP BY holder_cluster_id, node_id, tenant_id, storage_scope
		)`, placeholders)
	var hotSnapshots, hotBytes, coldSnapshots, coldBytes uint64
	if err = periscopequerydb.QueryRow(ctx, s.clickhouse, storageCurrentQuery, storageArgs...).Scan(&hotSnapshots, &hotBytes, &coldSnapshots, &coldBytes); err != nil {
		return nil, queryFailed(err, "current storage")
	}
	if hotSnapshots > 0 || coldSnapshots > 0 {
		resp.Storage = &periscopepb.PublicNetworkStorage{}
		if hotSnapshots > 0 {
			resp.Storage.HotBytes = &hotBytes
		}
		if coldSnapshots > 0 {
			resp.Storage.ColdBytes = &coldBytes
		}
	}

	for _, id := range clusterIDs {
		if c, ok := clusters[id]; ok {
			c.ViewerHours = sanitizeFloat64(c.ViewerHours)
			c.StreamHours = sanitizeFloat64(c.StreamHours)
			resp.Clusters = append(resp.Clusters, c)
		}
	}
	resp.Series = publicNetworkSeries(window, buckets)
	return resp, nil
}

// publicTenantExclusion validates the platform accounts a public count leaves
// out and returns the predicate that drops them, with its arguments.
func publicTenantExclusion(ids []string) (string, []any, error) {
	if len(ids) > publicNetworkMaxExcluded {
		return "", nil, status.Errorf(codes.InvalidArgument, "at most %d excluded tenants", publicNetworkMaxExcluded)
	}
	seen := map[string]struct{}{}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		parsed, err := uuid.Parse(id)
		if err != nil {
			return "", nil, status.Errorf(codes.InvalidArgument, "excluded tenant %q is not a UUID", id)
		}
		if _, dup := seen[parsed.String()]; dup {
			continue
		}
		seen[parsed.String()] = struct{}{}
		args = append(args, parsed.String())
	}
	if len(args) == 0 {
		return "", nil, nil
	}
	return " AND toString(tenant_id) NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")", args, nil
}

// GetPublicLiveBroadcasters counts the distinct accounts with a live stream on
// the given clusters now, by the freshness and serving cluster
// GetNetworkLiveStats counts streams with. Only the count leaves Periscope.
func (s *PeriscopeServer) GetPublicLiveBroadcasters(ctx context.Context, req *periscopepb.GetPublicLiveBroadcastersRequest) (*periscopepb.GetPublicLiveBroadcastersResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service credentials required")
	}
	clusterIDs := make([]any, 0, len(req.GetClusterIds()))
	for _, id := range req.GetClusterIds() {
		if id != "" {
			clusterIDs = append(clusterIDs, id)
		}
	}
	if len(clusterIDs) > publicNetworkMaxClusters {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d clusters", publicNetworkMaxClusters)
	}
	exclusion, exclusionArgs, err := publicTenantExclusion(req.GetExcludeTenantIds())
	if err != nil {
		return nil, err
	}
	resp := &periscopepb.GetPublicLiveBroadcastersResponse{}
	if len(clusterIDs) == 0 {
		return resp, nil
	}
	ctx, cancel := withClickhouseTimeout(ctx)
	defer cancel()
	query := fmt.Sprintf(`
		SELECT toUInt64(uniqExact(tenant_id))
		FROM periscope.stream_state_current FINAL
		WHERE status = 'live' AND updated_at >= now() - INTERVAL 60 SECOND
			AND cluster_id IN (%s)%s`, strings.TrimSuffix(strings.Repeat("?,", len(clusterIDs)), ","), exclusion)
	if err = periscopequerydb.QueryRow(ctx, s.clickhouse, query, append(clusterIDs, exclusionArgs...)...).Scan(&resp.ActiveBroadcasters); err != nil {
		s.logger.WithError(err).Warn("public live broadcaster query failed")
		return nil, wrapClickhouseError(err, "public live broadcasters unavailable")
	}
	return resp, nil
}

func closeRows(rows *periscopequerydb.Rows) error {
	err := rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	return err
}

// publicNetworkSeries returns one point per bucket in time order. Storage is
// the average over the bucket's elapsed part, so the current bucket is not
// diluted by time that has not happened yet.
func publicNetworkSeries(window publicNetworkWindow, buckets map[time.Time]*publicNetworkBucket) []*periscopepb.PublicNetworkSeriesPoint {
	keys := make([]time.Time, 0, len(buckets))
	for ts := range buckets {
		keys = append(keys, ts)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Before(keys[j]) })
	series := make([]*periscopepb.PublicNetworkSeriesPoint, 0, len(keys))
	for _, ts := range keys {
		b := buckets[ts]
		elapsed := window.interval
		if remaining := window.end.Sub(ts); remaining < elapsed {
			elapsed = remaining
		}
		point := &periscopepb.PublicNetworkSeriesPoint{
			Ts:                       timestamppb.New(ts),
			ViewerHours:              sanitizeFloat64(b.viewerSeconds / 3600),
			EgressBytes:              b.egressBytes,
			StreamHours:              sanitizeFloat64(b.runtimeSeconds / 3600),
			TranscodeSecondsLivepeer: sanitizeFloat64(b.livepeerSeconds),
			TranscodeSecondsLocal:    sanitizeFloat64(b.localSeconds),
			ActiveBroadcasters:       b.broadcasters,
		}
		if elapsed > 0 && b.hotPresent {
			hot := uint64(sanitizeFloat64(b.hotGiBSeconds / elapsed.Seconds() * bytesPerGiB))
			point.StorageHotBytes = &hot
		}
		if elapsed > 0 && b.coldPresent {
			cold := uint64(sanitizeFloat64(b.coldGiBSeconds / elapsed.Seconds() * bytesPerGiB))
			point.StorageColdBytes = &cold
		}
		if b.peakViewersPresent {
			peak := b.peakViewers
			point.PeakViewers = &peak
		}
		series = append(series, point)
	}
	return series
}

// publicCountryCode maps the rollup's unresolved country (two NUL bytes or
// blank) to "ZZ".
func publicCountryCode(code string) string {
	code = strings.ToUpper(strings.Trim(code, "\x00 "))
	if len(code) != 2 {
		return publicNetworkOtherCountry
	}
	return code
}

// topPublicCountries keeps the 30 countries with the most viewer hours and
// sums the rest, plus unresolved sessions, into "ZZ".
func topPublicCountries(countries []*periscopepb.PublicNetworkCountry) []*periscopepb.PublicNetworkCountry {
	merged := map[string]*periscopepb.PublicNetworkCountry{}
	for _, c := range countries {
		if existing, ok := merged[c.CountryCode]; ok {
			existing.ViewerHours += c.ViewerHours
			existing.EgressBytes += c.EgressBytes
			continue
		}
		merged[c.CountryCode] = c
	}
	other := merged[publicNetworkOtherCountry]
	delete(merged, publicNetworkOtherCountry)
	ranked := make([]*periscopepb.PublicNetworkCountry, 0, len(merged))
	for _, c := range merged {
		ranked = append(ranked, c)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].ViewerHours != ranked[j].ViewerHours {
			return ranked[i].ViewerHours > ranked[j].ViewerHours
		}
		return ranked[i].CountryCode < ranked[j].CountryCode
	})
	if len(ranked) > publicNetworkTopCountries {
		for _, c := range ranked[publicNetworkTopCountries:] {
			if other == nil {
				other = &periscopepb.PublicNetworkCountry{CountryCode: publicNetworkOtherCountry}
			}
			other.ViewerHours += c.ViewerHours
			other.EgressBytes += c.EgressBytes
		}
		ranked = ranked[:publicNetworkTopCountries]
	}
	if other != nil {
		ranked = append(ranked, other)
	}
	for _, c := range ranked {
		c.ViewerHours = sanitizeFloat64(c.ViewerHours)
	}
	return ranked
}
