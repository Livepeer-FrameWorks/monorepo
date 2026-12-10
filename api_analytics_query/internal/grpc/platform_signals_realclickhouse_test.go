//go:build schema_verify

package grpc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Every section reads the current schema: usage comes from the hourly
// rollups inside the window, a publisher address counts once it served two
// tenants, sign-in failures and anonymous rejections count each event ID
// once, and the anonymous section reads as unrecorded until Bridge recorded a
// rejection event.
func TestGetPlatformSignals_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-platform-signals").SQL
	ctx := context.Background()
	const tenantA = "5eed0005-7a11-4e5e-8001-5eed0000000a"
	const tenantB = "5eed0005-7a11-4e5e-8001-5eed0000000b"
	const streamA = "5eed0005-7a11-4e5e-8001-5eed000000a1"
	const anonymous = "00000000-0000-0000-0000-000000000002"
	now := time.Now().UTC().Truncate(time.Hour)
	since, until := now.Add(-24*time.Hour), now.Add(time.Hour)
	inWindow, before := now.Add(-2*time.Hour), now.Add(-48*time.Hour)

	exec := func(what, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}
	for _, at := range []time.Time{inWindow, before} {
		exec("runtime", `INSERT INTO periscope.stream_runtime_hourly_store (hour, tenant_id, cluster_id, stream_id, runtime_seconds, peak_viewers, refresh_version_ms)
			VALUES (?, ?, 'media-a', ?, 3600, 1, now64(3))`, at, tenantA, streamA)
		exec("delivery", `INSERT INTO periscope.tenant_usage_hourly_store (hour, tenant_id, cluster_id, seconds_observed, up_bytes, down_bytes, refresh_version_ms)
			VALUES (?, ?, 'media-a', 60, 10, 2048, now64(3))`, at, tenantA)
		exec("processing", `INSERT INTO periscope.processing_hourly_store (hour, tenant_id, cluster_id, process_type, output_codec, track_type, media_seconds, segment_count, refresh_version_ms)
			VALUES (?, ?, 'media-a', 'Livepeer', 'h264', 'video', 30, 3, now64(3)), (?, ?, 'media-a', 'AV', 'opus', 'audio', 10, 1, now64(3))`, at, tenantA, at, tenantA)
		exec("api usage", `INSERT INTO periscope.api_usage_hourly_store (hour, tenant_id, auth_type, operation_type, operation_name, requests, errors, duration_ms, complexity, refresh_version_ms)
			VALUES (?, ?, 'api_token', 'query', 'Streams', 100, 40, 9000, 500, now64(3))`, at, tenantB)
	}
	for _, at := range []time.Time{inWindow, inWindow.Add(time.Minute), before} {
		exec("dvr failure", `INSERT INTO periscope.artifact_events (timestamp, tenant_id, stream_id, internal_name, request_id, stage, content_type, event_id)
			VALUES (?, ?, ?, 'live-a', 'dvr-hash-1', 'failed', 'dvr', generateUUIDv4())`, at, tenantA, streamA)
	}
	exec("anomalous session", `INSERT INTO periscope.stream_sessions_anomalous (tenant_id, node_id, stream_id, closed_at_ms, projection_version_ms, ingest_id)
		VALUES (?, 'edge-a', ?, ?, ?, generateUUIDv4()), (?, 'edge-a', ?, ?, ?, generateUUIDv4())`,
		tenantA, streamA, inWindow.UnixMilli(), inWindow.UnixMilli(), tenantA, streamA, before.UnixMilli(), before.UnixMilli())

	start := func(tenant, eventID string, at time.Time, host, country string) {
		t.Helper()
		exec("stream_start", `INSERT INTO periscope.stream_event_log (event_id, timestamp, tenant_id, stream_id, internal_name, node_id, event_type, country_code, event_data)
			VALUES (?, ?, ?, ?, 'live-a', 'edge-a', 'stream_start', ?, ?)`, eventID, at, tenant, streamA, country, `{"hostname":"`+host+`"}`)
	}
	start(tenantA, "5eed0005-7a11-4e5e-8001-5eed00000e01", inWindow, "203.0.113.7", "NL")
	start(tenantB, "5eed0005-7a11-4e5e-8001-5eed00000e02", inWindow.Add(time.Minute), "203.0.113.7", "DE")
	start(tenantA, "5eed0005-7a11-4e5e-8001-5eed00000e03", inWindow.Add(2*time.Minute), "198.51.100.4", "NL")
	start(tenantB, "5eed0005-7a11-4e5e-8001-5eed00000e04", before, "198.51.100.4", "")

	event := func(id, tenant, eventType, details string, at time.Time) {
		t.Helper()
		exec(eventType, `INSERT INTO periscope.api_events (event_id, tenant_id, event_type, source, resource_type, details, timestamp)
			VALUES (?, ?, ?, 'test', 'user', ?, ?)`, id, tenant, eventType, details, at)
	}
	event("5eed0005-7a11-4e5e-8001-5eed00000a01", tenantA, "auth_login_succeeded", `{"user_id":"u1","ip_bucket":"192.0.2.0/24"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000a02", tenantA, "auth_registered", `{"user_id":"u1","ip_bucket":"203.0.113.0/24"}`, inWindow.Add(-time.Minute))
	event("5eed0005-7a11-4e5e-8001-5eed00000a03", tenantA, "auth_login_failed", `{"user_id":"u1","ip_bucket":"198.51.100.0/24","error":"invalid_credentials"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000a03", tenantA, "auth_login_failed", `{"user_id":"u1","ip_bucket":"198.51.100.0/24","error":"invalid_credentials"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000a04", tenantB, "auth_login_failed", `{"user_id":"u2","ip_bucket":"198.51.100.0/24","error":"account_inactive"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000a05", tenantB, "auth_login_failed", `{"user_id":"u2","ip_bucket":"198.51.100.0/24","error":"invalid_credentials"}`, before)

	server := NewPeriscopeServer(db, logging.NewLogger())
	serviceCtx := context.WithValue(ctx, ctxkeys.KeyAuthType, "service")
	read := func() *periscopepb.GetPlatformSignalsResponse {
		t.Helper()
		resp, err := server.GetPlatformSignals(serviceCtx, &periscopepb.GetPlatformSignalsRequest{
			Since: timestamppb.New(since), Until: timestamppb.New(until), SignupTenantIds: []string{tenantA, tenantB},
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := read()

	byTenant := map[string]*periscopepb.PlatformTenantSignal{}
	for _, s := range resp.GetTenants() {
		byTenant[s.GetTenantId()] = s
	}
	a, b := byTenant[tenantA], byTenant[tenantB]
	if a == nil || a.GetIngestSeconds() != 3600 || a.GetEgressBytes() != 2048 || a.GetLivepeerSeconds() != 30 || a.GetLocalTranscodeSeconds() != 10 ||
		a.GetDvrFailures() != 1 || a.GetAnomalousIngestSessions() != 1 {
		t.Fatalf("tenant A = %v", a)
	}
	if b == nil || b.GetApiRequests() != 100 || b.GetApiErrors() != 40 || b.GetApiDurationMs() != 9000 || b.GetApiComplexity() != 500 || b.GetIngestSeconds() != 0 {
		t.Fatalf("tenant B = %v", b)
	}
	if len(resp.GetSharedPublishers()) != 1 {
		t.Fatalf("shared publishers = %v", resp.GetSharedPublishers())
	}
	if p := resp.GetSharedPublishers()[0]; p.GetSourceAddress() != "203.0.113.7" || p.GetTenantCount() != 2 || p.GetStarts() != 2 ||
		len(p.GetTenantIds()) != 2 || len(p.GetCountryCodes()) != 2 || p.GetCountryCodes()[0] != "DE" {
		t.Fatalf("shared publisher = %v", p)
	}
	if len(resp.GetSignups()) != 2 {
		t.Fatalf("signups = %v", resp.GetSignups())
	}
	if s := resp.GetSignups()[0]; s.GetIpBucket() != "203.0.113.0/24" || s.GetIngestStarts() != 2 || !s.GetFirstIngestAt().AsTime().Equal(inWindow) ||
		len(s.GetSourceAddresses()) != 2 || len(s.GetCountryCodes()) != 1 {
		t.Fatalf("signup A = %v", s)
	}
	if s := resp.GetSignups()[1]; s.GetIpBucket() != "" || s.GetIngestStarts() != 1 {
		t.Fatalf("signup B = %v", s)
	}
	if len(resp.GetAuthFailures()) != 1 {
		t.Fatalf("auth failures = %v", resp.GetAuthFailures())
	}
	if f := resp.GetAuthFailures()[0]; f.GetIpBucket() != "198.51.100.0/24" || f.GetFailures() != 2 || f.GetAccounts() != 2 || f.GetTenants() != 2 || len(f.GetReasons()) != 2 {
		t.Fatalf("auth failure bucket = %v", f)
	}
	if resp.GetAnonymousRejectionsRecorded() || len(resp.GetAnonymousRejections()) != 0 {
		t.Fatalf("anonymous rejections before any event: %v", resp.GetAnonymousRejections())
	}

	event("5eed0005-7a11-4e5e-8001-5eed00000b01", anonymous, anonymousRejectionEventType, `{"ip_bucket":"192.0.2.0/24","reason":"rate_limited","count":"5"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000b01", anonymous, anonymousRejectionEventType, `{"ip_bucket":"192.0.2.0/24","reason":"rate_limited","count":"5"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000b02", anonymous, anonymousRejectionEventType, `{"ip_bucket":"192.0.2.0/24","reason":"rate_limited","count":3}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000b03", anonymous, anonymousRejectionEventType, `{"ip_bucket":"192.0.2.0/24","reason":"auth_failed"}`, inWindow)
	event("5eed0005-7a11-4e5e-8001-5eed00000b04", anonymous, anonymousRejectionEventType, `{"ip_bucket":"192.0.2.0/24","reason":"rate_limited","count":50}`, before)
	resp = read()
	if !resp.GetAnonymousRejectionsRecorded() || len(resp.GetAnonymousRejections()) != 2 {
		t.Fatalf("anonymous rejections = %v", resp.GetAnonymousRejections())
	}
	if r := resp.GetAnonymousRejections()[0]; r.GetReason() != "rate_limited" || r.GetRejections() != 8 || r.GetIpBucket() != "192.0.2.0/24" {
		t.Fatalf("rate-limit bucket = %v", r)
	}
	if r := resp.GetAnonymousRejections()[1]; r.GetReason() != "auth_failed" || r.GetRejections() != 1 {
		t.Fatalf("auth bucket = %v", r)
	}
}
