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

// Pages cover every record of the window exactly once, also when records share
// a millisecond, when a record has a mirrored copy, and when more records of
// the window arrive between two pages.
func TestListAuthorizationDenials_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-authorization-denials").SQL
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("authorization-denials-test")}
	ctx := denialsCaller(t, "jwt", true)
	until := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	since := until.Add(-time.Hour)
	at := since.Add(time.Minute).UnixMilli()

	insert := func(eventID string, atMs int64, dropped int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.authorization_denials
				(timestamp, event_id, tenant_id, principal_type, action, result, target_class, dropped_count, ingest_id)
			VALUES (fromUnixTimestamp64Milli(?), ?, ?, 'user_session', 'setNodeMode', 'denied', 'other_tenant', ?, generateUUIDv4())`,
			atMs, eventID, denialsTenant, dropped); err != nil {
			t.Fatalf("insert %s: %v", eventID, err)
		}
	}
	want := map[string]bool{}
	for _, id := range []string{
		"0193a6b4-8f00-7000-8000-000000000001", "0193a6b4-8f00-7000-9000-000000000002", "0193a6b4-8f00-7000-a000-000000000003",
		"0193a6b4-8f00-7000-b000-000000000004", "0193a6b4-8f00-7000-8000-000000000005",
	} {
		insert(id, at, 0)
		want[id] = true
	}
	insert("0193a6b4-8f00-7000-8000-000000000001", at, 0)
	insert("0193a6b4-8f00-7000-8000-0000000000d1", at, 6)
	insert("0193a6b4-8f00-7000-8000-0000000000d1", at, 6)
	insert("0193a6b4-8f00-7000-8000-0000000000e1", since.UnixMilli()-1, 0)
	insert("0193a6b4-8f00-7000-8000-0000000000e2", until.UnixMilli(), 0)
	time.Sleep(20 * time.Millisecond)

	seen := map[string]int{}
	req := &periscopepb.ListAuthorizationDenialsRequest{Since: timestamppb.New(since), Until: timestamppb.New(until), Limit: 2}
	for page := int32(1); ; page++ {
		resp, err := server.ListAuthorizationDenials(ctx, req)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if resp.GetPage() != page || resp.GetPageCount() != 3 || resp.GetDropped() != 6 || resp.GetSettling() {
			t.Fatalf("page %d = %v", page, resp)
		}
		for _, d := range resp.GetDenials() {
			seen[d.GetEventId()]++
			if d.GetOccurredAt().AsTime().UnixMilli() != at || d.GetTenantId() != denialsTenant {
				t.Errorf("record = %v", d)
			}
		}
		if resp.GetNextCursor() == "" {
			break
		}
		if page == 1 {
			time.Sleep(20 * time.Millisecond)
			insert("0193a6b4-8f00-7000-8000-0000000000f1", at+1, 0)
		}
		req = &periscopepb.ListAuthorizationDenialsRequest{Cursor: resp.GetNextCursor()}
	}
	if len(seen) != len(want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
	for id := range want {
		if seen[id] != 1 {
			t.Errorf("%s listed %d times", id, seen[id])
		}
	}
}
