package grpc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	platformSignalsDefaultLimit = 5000
	platformSignalsMaxLimit     = 20000
	platformSignalsMaxTenants   = 2000
	// platformSignalsMaxWindow is the retention of stream_event_log, the
	// shortest-lived table the read uses.
	platformSignalsMaxWindow = 90 * 24 * time.Hour
	// anonymousRejectionEventType is the aggregated service event Bridge
	// records under the anonymous usage tenant for requests it refuses without
	// an account. Its details carry ip_bucket, reason and count.
	anonymousRejectionEventType = "api_request_rejected_batch"
)

// GetPlatformSignals reads cross-tenant usage, failures and access patterns
// over one window for platform operators. Lists of values (tenants,
// countries, reasons) are joined with commas in SQL and split here.
func (s *PeriscopeServer) GetPlatformSignals(ctx context.Context, req *pb.GetPlatformSignalsRequest) (*pb.GetPlatformSignalsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	until := time.Now().UTC()
	if req.GetUntil() != nil {
		until = req.GetUntil().AsTime().UTC()
	}
	since := until.Add(-24 * time.Hour)
	if req.GetSince() != nil {
		since = req.GetSince().AsTime().UTC()
	}
	if !since.Before(until) || until.Sub(since) > platformSignalsMaxWindow {
		return nil, status.Errorf(codes.InvalidArgument, "since must be before until and the window at most %s", platformSignalsMaxWindow)
	}
	if len(req.GetSignupTenantIds()) > platformSignalsMaxTenants {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d signup tenants", platformSignalsMaxTenants)
	}
	signupIDs := make([]string, 0, len(req.GetSignupTenantIds()))
	for _, raw := range req.GetSignupTenantIds() {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || id == uuid.Nil {
			return nil, status.Error(codes.InvalidArgument, "signup_tenant_ids must be tenant UUIDs")
		}
		signupIDs = append(signupIDs, id.String())
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = platformSignalsDefaultLimit
	}
	limit = min(limit, platformSignalsMaxLimit)

	resp := &pb.GetPlatformSignalsResponse{Since: timestamppb.New(since), Until: timestamppb.New(until)}
	if err := s.platformTenantSignals(ctx, resp, since, until, limit); err != nil {
		return nil, err
	}
	if err := s.platformSharedPublishers(ctx, resp, since, until, limit); err != nil {
		return nil, err
	}
	if err := s.platformSignupActivity(ctx, resp, signupIDs, since, until); err != nil {
		return nil, err
	}
	if err := s.platformAuthFailures(ctx, resp, since, until, limit); err != nil {
		return nil, err
	}
	if err := s.platformAnonymousRejections(ctx, resp, since, until, limit); err != nil {
		return nil, err
	}
	return resp, nil
}

// scanPlatformRows runs one read and hands every row to scan.
func (s *PeriscopeServer) scanPlatformRows(ctx context.Context, what, query string, scan func(*periscopequerydb.Rows) error, args ...any) error {
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return status.Errorf(codes.Internal, "read %s: %v", what, err)
	}
	for rows.Next() {
		if err = scan(rows); err != nil {
			_ = rows.Close()
			return status.Errorf(codes.Internal, "read %s: %v", what, err)
		}
	}
	if err = closeRows(rows); err != nil {
		return status.Errorf(codes.Internal, "read %s: %v", what, err)
	}
	return nil
}

func splitSignalList(joined string) []string {
	if joined == "" {
		return nil
	}
	return strings.Split(joined, ",")
}

func (s *PeriscopeServer) platformTenantSignals(ctx context.Context, resp *pb.GetPlatformSignalsResponse, since, until time.Time, limit int) error {
	byTenant := map[string]*pb.PlatformTenantSignal{}
	get := func(id string) *pb.PlatformTenantSignal {
		if t := byTenant[id]; t != nil {
			return t
		}
		t := &pb.PlatformTenantSignal{TenantId: id}
		byTenant[id] = t
		return t
	}
	reads := []struct {
		what, query string
		scan        func(*periscopequerydb.Rows) error
		millis      bool // The window is bound as Unix milliseconds.
	}{
		{"ingest runtime", `
			SELECT toString(tenant_id), toUInt64(sum(runtime_seconds))
			FROM periscope.stream_runtime_hourly
			WHERE hour >= toStartOfHour(?) AND hour < ?
			GROUP BY tenant_id`, func(rows *periscopequerydb.Rows) error {
			var id string
			var seconds uint64
			if err := rows.Scan(&id, &seconds); err != nil {
				return err
			}
			get(id).IngestSeconds = seconds
			return nil
		}, false},
		{"egress", `
			SELECT toString(tenant_id), toUInt64(sum(down_bytes))
			FROM periscope.tenant_usage_hourly
			WHERE hour >= toStartOfHour(?) AND hour < ?
			GROUP BY tenant_id`, func(rows *periscopequerydb.Rows) error {
			var id string
			var bytes uint64
			if err := rows.Scan(&id, &bytes); err != nil {
				return err
			}
			get(id).EgressBytes = bytes
			return nil
		}, false},
		{"transcoding", `
			SELECT toString(tenant_id),
				toFloat64(sumIf(media_seconds, process_type = 'Livepeer')),
				toFloat64(sumIf(media_seconds, process_type != 'Livepeer'))
			FROM periscope.processing_hourly
			WHERE hour >= toStartOfHour(?) AND hour < ?
			GROUP BY tenant_id`, func(rows *periscopequerydb.Rows) error {
			var id string
			var livepeer, local float64
			if err := rows.Scan(&id, &livepeer, &local); err != nil {
				return err
			}
			t := get(id)
			t.LivepeerSeconds, t.LocalTranscodeSeconds = sanitizeFloat64(livepeer), sanitizeFloat64(local)
			return nil
		}, false},
		{"API usage", `
			SELECT toString(tenant_id), toUInt64(sum(requests)), toUInt64(sum(errors)),
				toUInt64(sum(duration_ms)), toUInt64(sum(complexity))
			FROM periscope.api_usage_hourly
			WHERE hour >= toStartOfHour(?) AND hour < ?
			GROUP BY tenant_id`, func(rows *periscopequerydb.Rows) error {
			var id string
			var requests, errs, duration, complexity uint64
			if err := rows.Scan(&id, &requests, &errs, &duration, &complexity); err != nil {
				return err
			}
			t := get(id)
			t.ApiRequests, t.ApiErrors, t.ApiDurationMs, t.ApiComplexity = requests, errs, duration, complexity
			return nil
		}, false},
		{"DVR failures", `
			SELECT toString(tenant_id), toUInt64(uniqExact(request_id))
			FROM periscope.artifact_events
			WHERE content_type = 'dvr' AND stage = 'failed' AND timestamp >= ? AND timestamp < ?
			GROUP BY tenant_id`, func(rows *periscopequerydb.Rows) error {
			var id string
			var failed uint64
			if err := rows.Scan(&id, &failed); err != nil {
				return err
			}
			get(id).DvrFailures = failed
			return nil
		}, false},
		{"anomalous ingest sessions", `
			SELECT toString(tenant_id), toUInt64(uniqExact(node_id, stream_id, closed_at_ms))
			FROM periscope.stream_sessions_anomalous
			WHERE closed_at_ms >= ? AND closed_at_ms < ?
			GROUP BY tenant_id`, func(rows *periscopequerydb.Rows) error {
			var id string
			var sessions uint64
			if err := rows.Scan(&id, &sessions); err != nil {
				return err
			}
			get(id).AnomalousIngestSessions = sessions
			return nil
		}, true},
	}
	for _, read := range reads {
		args := []any{since, until}
		if read.millis {
			args = []any{since.UnixMilli(), until.UnixMilli()}
		}
		if err := s.scanPlatformRows(ctx, read.what, read.query, read.scan, args...); err != nil {
			return err
		}
	}
	for _, t := range byTenant {
		resp.Tenants = append(resp.Tenants, t)
	}
	slices.SortFunc(resp.Tenants, func(a, b *pb.PlatformTenantSignal) int { return strings.Compare(a.GetTenantId(), b.GetTenantId()) })
	if len(resp.Tenants) > limit {
		resp.Tenants, resp.TenantsTruncated = resp.Tenants[:limit], true
	}
	return nil
}

// stream_event_log keeps the publisher host of a stream_start in the PUSH_REWRITE
// payload; the country is the edge's GeoIP of that host.
const platformIngestStartsSQL = `
	SELECT tenant_id, timestamp, JSONExtractString(event_data, 'hostname') AS host,
		replaceAll(ifNull(toString(country_code), ''), '\0', '') AS cc
	FROM periscope.stream_event_log
	WHERE event_type = 'stream_start' AND timestamp >= ? AND timestamp < ?`

func (s *PeriscopeServer) platformSharedPublishers(ctx context.Context, resp *pb.GetPlatformSignalsResponse, since, until time.Time, limit int) error {
	query := `
		SELECT host, toUInt64(uniqExact(tenant_id)) AS tenants,
			arrayStringConcat(arraySort(groupUniqArray(20)(toString(tenant_id))), ','),
			toUInt64(count()),
			arrayStringConcat(arraySort(groupUniqArrayIf(10)(cc, cc != '')), ',')
		FROM (` + platformIngestStartsSQL + `)
		WHERE host != ''
		GROUP BY host
		HAVING tenants >= 2
		ORDER BY tenants DESC, host
		LIMIT ?`
	err := s.scanPlatformRows(ctx, "shared publishers", query, func(rows *periscopequerydb.Rows) error {
		p := &pb.PlatformSharedPublisher{}
		var ids, countries string
		if err := rows.Scan(&p.SourceAddress, &p.TenantCount, &ids, &p.Starts, &countries); err != nil {
			return err
		}
		p.TenantIds, p.CountryCodes = splitSignalList(ids), splitSignalList(countries)
		resp.SharedPublishers = append(resp.SharedPublishers, p)
		return nil
	}, since, until, limit+1)
	if err != nil {
		return err
	}
	if len(resp.SharedPublishers) > limit {
		resp.SharedPublishers, resp.SharedPublishersTruncated = resp.SharedPublishers[:limit], true
	}
	return nil
}

func (s *PeriscopeServer) platformSignupActivity(ctx context.Context, resp *pb.GetPlatformSignalsResponse, ids []string, since, until time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	byTenant := make(map[string]*pb.PlatformSignupActivity, len(ids))
	for _, id := range ids {
		if byTenant[id] == nil {
			byTenant[id] = &pb.PlatformSignupActivity{TenantId: id}
			resp.Signups = append(resp.Signups, byTenant[id])
		}
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+2)
	for _, id := range ids {
		args = append(args, id)
	}

	// The earliest sign-in-like event of the account carries the address
	// prefix it signed up from; Commodore records only the prefix.
	err := s.scanPlatformRows(ctx, "signup addresses", fmt.Sprintf(`
		SELECT toString(tenant_id), argMin(ip, timestamp), toDateTime(min(timestamp))
		FROM (
			SELECT tenant_id, timestamp, JSONExtractString(details, 'ip_bucket') AS ip
			FROM periscope.api_events
			WHERE tenant_id IN (%s)
				AND event_type IN ('auth_registered', 'wallet_linked', 'auth_login_succeeded')
		)
		WHERE ip != ''
		GROUP BY tenant_id`, in), func(rows *periscopequerydb.Rows) error {
		var id, bucket string
		var at time.Time
		if err := rows.Scan(&id, &bucket, &at); err != nil {
			return err
		}
		if a := byTenant[id]; a != nil {
			a.IpBucket, a.IpBucketAt = bucket, timestamppb.New(at)
		}
		return nil
	}, args...)
	if err != nil {
		return err
	}

	err = s.scanPlatformRows(ctx, "signup ingest", fmt.Sprintf(`
		SELECT toString(tenant_id), min(timestamp), toUInt64(count()),
			arrayStringConcat(arraySort(groupUniqArrayIf(10)(host, host != '')), ','),
			arrayStringConcat(arraySort(groupUniqArrayIf(10)(cc, cc != '')), ',')
		FROM (`+platformIngestStartsSQL+` AND tenant_id IN (%s))
		GROUP BY tenant_id`, in), func(rows *periscopequerydb.Rows) error {
		var id, hosts, countries string
		var first time.Time
		var starts uint64
		if err := rows.Scan(&id, &first, &starts, &hosts, &countries); err != nil {
			return err
		}
		if a := byTenant[id]; a != nil {
			a.FirstIngestAt, a.IngestStarts = timestamppb.New(first), starts
			a.SourceAddresses, a.CountryCodes = splitSignalList(hosts), splitSignalList(countries)
		}
		return nil
	}, append([]any{since, until}, args...)...)
	return err
}

func (s *PeriscopeServer) platformAuthFailures(ctx context.Context, resp *pb.GetPlatformSignalsResponse, since, until time.Time, limit int) error {
	// A mirrored copy of an event shares its event_id, so failures count IDs.
	err := s.scanPlatformRows(ctx, "sign-in failures", `
		SELECT ip, toUInt64(uniqExact(event_id)) AS failures, toUInt64(uniqExactIf(uid, uid != '')),
			toUInt64(uniqExact(tenant_id)),
			arrayStringConcat(arraySort(groupUniqArrayIf(5)(reason, reason != '')), ','),
			toDateTime(max(timestamp))
		FROM (
			SELECT event_id, tenant_id, timestamp,
				JSONExtractString(details, 'ip_bucket') AS ip,
				JSONExtractString(details, 'user_id') AS uid,
				JSONExtractString(details, 'error') AS reason
			FROM periscope.api_events
			WHERE event_type = 'auth_login_failed' AND timestamp >= ? AND timestamp < ?
		)
		GROUP BY ip
		ORDER BY failures DESC, ip
		LIMIT ?`, func(rows *periscopequerydb.Rows) error {
		b := &pb.PlatformAuthFailureBucket{}
		var reasons string
		var last time.Time
		if err := rows.Scan(&b.IpBucket, &b.Failures, &b.Accounts, &b.Tenants, &reasons, &last); err != nil {
			return err
		}
		b.Reasons, b.LastAt = splitSignalList(reasons), timestamppb.New(last)
		resp.AuthFailures = append(resp.AuthFailures, b)
		return nil
	}, since, until, limit+1)
	if err != nil {
		return err
	}
	if len(resp.AuthFailures) > limit {
		resp.AuthFailures, resp.AuthFailuresTruncated = resp.AuthFailures[:limit], true
	}
	return nil
}

func (s *PeriscopeServer) platformAnonymousRejections(ctx context.Context, resp *pb.GetPlatformSignalsResponse, since, until time.Time, limit int) error {
	anonymous := tenants.AnonymousTenantID.String()
	var recorded uint64
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT count() FROM (
			SELECT 1 FROM periscope.api_events WHERE tenant_id = ? AND event_type = ? LIMIT 1
		)`, anonymous, anonymousRejectionEventType).Scan(&recorded); err != nil {
		return status.Errorf(codes.Internal, "read anonymous rejections: %v", err)
	}
	resp.AnonymousRejectionsRecorded = recorded > 0
	if !resp.AnonymousRejectionsRecorded {
		return nil
	}
	// An aggregate without a count stands for one request; a mirrored copy
	// shares its event_id and is counted once.
	err := s.scanPlatformRows(ctx, "anonymous rejections", `
		SELECT ip, reason, toUInt64(sum(n)) AS rejections, toDateTime(max(at))
		FROM (
			SELECT event_id,
				any(JSONExtractString(details, 'ip_bucket')) AS ip,
				any(JSONExtractString(details, 'reason')) AS reason,
				any(if(JSONHas(details, 'count'),
					if(JSONType(details, 'count') = 'String', toUInt64OrZero(JSONExtractString(details, 'count')), JSONExtractUInt(details, 'count')),
					1)) AS n,
				max(timestamp) AS at
			FROM periscope.api_events
			WHERE tenant_id = ? AND event_type = ? AND timestamp >= ? AND timestamp < ?
			GROUP BY event_id
		)
		GROUP BY ip, reason
		ORDER BY rejections DESC, ip, reason
		LIMIT ?`, func(rows *periscopequerydb.Rows) error {
		b := &pb.PlatformAnonymousRejectionBucket{}
		var last time.Time
		if err := rows.Scan(&b.IpBucket, &b.Reason, &b.Rejections, &last); err != nil {
			return err
		}
		b.LastAt = timestamppb.New(last)
		resp.AnonymousRejections = append(resp.AnonymousRejections, b)
		return nil
	}, anonymous, anonymousRejectionEventType, since, until, limit+1)
	if err != nil {
		return err
	}
	if len(resp.AnonymousRejections) > limit {
		resp.AnonymousRejections, resp.AnonymousRejectionsTruncated = resp.AnonymousRejections[:limit], true
	}
	return nil
}
