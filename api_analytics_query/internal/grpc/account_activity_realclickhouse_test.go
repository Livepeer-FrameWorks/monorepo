//go:build schema_verify

package grpc

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Pages of one row cover each fact of the window once, also when a fact has a
// service event and a domain event, and no stored value beyond the neutral
// fields leaves the query.
func TestListAccountActivity_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-account-activity").SQL
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("account-activity-test")}
	ctx := denialsCaller(t, "jwt", true)
	until := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	since := until.Add(-time.Hour)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	event := func(id, eventType, details string, offset time.Duration) {
		t.Helper()
		exec(`INSERT INTO periscope.api_events (event_id, tenant_id, event_type, source, resource_type, resource_id, details, timestamp, ingest_id)
			VALUES (?, ?, ?, 'commodore', 'streams', 'stream-1', ?, fromUnixTimestamp64Milli(?), generateUUIDv4())`,
			id, denialsTenant, eventType, details, since.Add(offset).UnixMilli())
	}
	event("0193a6b4-8f00-7000-8000-000000000001", "auth_login_failed", `{"ip_bucket":"192.0.2.0/24","auth_type":"password","error":"hidden"}`, time.Minute)
	event("0193a6b4-8f00-7000-8000-000000000002", "stream_updated", `{"changed_fields":["push_targets"]}`, 2*time.Minute)
	event("0193a6b4-8f00-7000-8000-000000000002", "stream.updated", `{"changed_fields":["push_targets"]}`, 2*time.Minute+5*time.Millisecond)
	event("0193a6b4-8f00-7000-8000-000000000003", "api_request_batch", `{}`, 3*time.Minute)
	exec(`INSERT INTO periscope.authorization_denials (timestamp, event_id, tenant_id, principal_type, action, result, target_class, dropped_count, ingest_id)
		VALUES (fromUnixTimestamp64Milli(?), '0193a6b4-8f00-7000-8000-000000000004', ?, 'api_token', 'setNodeMode', 'denied', 'other_tenant', 0, generateUUIDv4())`,
		since.Add(4*time.Minute).UnixMilli(), denialsTenant)
	exec(`INSERT INTO periscope.api_auth_failures (timestamp, last_seen, ip_prefix, surface, reason, failure_count, source_node, source_event_id, ingest_id)
		VALUES (?, ?, '192.0.2.0/24', 'signup/email', 'signup_paused', 7, 'commodore', 'batch:0', generateUUIDv4())`, since.Add(5*time.Minute), since.Add(5*time.Minute))
	exec(`INSERT INTO periscope.ingest_refusals (timestamp, last_seen, ip_prefix, protocol, reason, refusal_count, source_node, source_event_id, ingest_id)
		VALUES (?, ?, '192.0.2.0/24', 'RTMP', 'blocked_network', 3, 'foghorn', 'batch:1', generateUUIDv4())`, since.Add(6*time.Minute), since.Add(6*time.Minute))

	read := func(req *periscopepb.ListAccountActivityRequest) []string {
		t.Helper()
		var got []string
		for range 20 {
			resp, err := server.ListAccountActivity(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range resp.GetEvents() {
				got = append(got, e.GetAction()+"|"+e.GetNetwork()+"|"+e.GetDetail())
			}
			if resp.GetNextCursor() == "" {
				return got
			}
			req = &periscopepb.ListAccountActivityRequest{Cursor: resp.GetNextCursor()}
		}
		t.Fatal("the feed does not end")
		return nil
	}
	compare := func(name string, got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s row %d = %q, want %q", name, i, got[i], want[i])
			}
		}
	}
	window := func(action, tenant string) *periscopepb.ListAccountActivityRequest {
		return &periscopepb.ListAccountActivityRequest{Since: timestamppb.New(since), Until: timestamppb.New(until), Limit: 1, Action: action, TenantId: tenant}
	}
	compare("feed", read(window("", "")), []string{
		"sign_in|192.0.2.0/24|password", "push_target.changed||push_targets", "operation.refused||setNodeMode denied other_tenant",
		"signup.refused|192.0.2.0/24|signup/email signup_paused", "publish.refused|192.0.2.0/24|RTMP blocked_network",
	})
	compare("targets", read(window("target", "")), []string{"push_target.changed||push_targets"})
	compare("one account", read(window("refusal", denialsTenant)), []string{"operation.refused||setNodeMode denied other_tenant"})
}
