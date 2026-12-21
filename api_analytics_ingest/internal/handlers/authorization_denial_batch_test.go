package handlers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
)

// The batch is platform telemetry: records and dropped counts land in
// authorization_denials and never in a tenant's api_events. A copy of the
// batch derives the same row IDs.
func TestAuthorizationDenialBatchWritesPlatformRowsOnly(t *testing.T) {
	const tenant, denialID = "5eed0005-7a11-4e5e-8001-5eed0000000a", "0193a6b4-8f00-7000-8000-000000000011"
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&ipcpb.AuthorizationDenialBatch{
		Timestamp: 1700000060, SourceNode: "bridge-1",
		Denials: []*ipcpb.AuthorizationDenial{
			{EventId: denialID, OccurredAtMs: 1700000001234, TenantId: tenant, PrincipalType: "api_token", PrincipalRef: "p1", Action: "setNodeMode", Result: "denied", TargetClass: "other_tenant", TargetRef: "t1"},
			{EventId: denialID, TenantId: "not-a-tenant", Action: "setNodeMode", Result: "denied"},
			{EventId: "not-an-id", TenantId: tenant, Action: "setNodeMode", Result: "denied"},
		},
		Dropped: []*ipcpb.AuthorizationDenialsDropped{{TenantId: tenant, Count: 7, FirstAtMs: 1700000002000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var droppedIDs []uuid.UUID
	for range 2 {
		var data map[string]interface{}
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		ch := &authFailureCaptureClickhouse{}
		handler := &AnalyticsHandler{clickhouse: ch, logger: logging.NewLoggerWithService("test")}
		event := kafka.ServiceEvent{
			EventID: "0193a6b4-8f00-7000-8000-000000000010", EventType: serviceevents.AuthorizationDenialBatch,
			Timestamp: time.Unix(1700000060, 0), Source: "bridge", Data: data, SourceRegion: "eu",
		}
		if err := handler.HandleServiceEventContext(context.Background(), event); err != nil {
			t.Fatalf("handle: %v", err)
		}
		if len(ch.queries) != 1 || !strings.Contains(ch.queries[0], "INSERT INTO authorization_denials") {
			t.Fatalf("queries = %q, want one authorization_denials insert and no audit row", ch.queries)
		}
		if !ch.sent || len(ch.rows) != 2 {
			t.Fatalf("sent=%v rows=%v, want the valid record and the dropped count", ch.sent, ch.rows)
		}
		record, dropped := ch.rows[0], ch.rows[1]
		if record[0].(time.Time).UnixMilli() != 1700000001234 || record[1].(uuid.UUID).String() != denialID || record[2].(uuid.UUID).String() != tenant ||
			record[3] != "api_token" || record[4] != "p1" || record[5] != "setNodeMode" || record[6] != "denied" || record[7] != "other_tenant" ||
			record[8] != "t1" || record[9] != uint32(0) || record[10] != "bridge-1" || record[12] != "eu" {
			t.Fatalf("record = %v", record)
		}
		if dropped[0].(time.Time).UnixMilli() != 1700000002000 || dropped[2].(uuid.UUID).String() != tenant || dropped[6] != "" || dropped[9] != uint32(7) {
			t.Fatalf("dropped = %v", dropped)
		}
		droppedIDs = append(droppedIDs, dropped[1].(uuid.UUID))
	}
	if droppedIDs[0] == uuid.Nil || droppedIDs[0] != droppedIDs[1] {
		t.Fatalf("dropped row IDs = %v, want one stable ID", droppedIDs)
	}
}
