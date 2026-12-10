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

// The batch is platform telemetry: it lands in ingest_refusals, one row per
// aggregate, and never in a tenant's api_events audit log. A row names a
// tenant only when the aggregate carries a tenant UUID.
func TestIngestRefusalBatchWritesPlatformRowsOnly(t *testing.T) {
	ch := &authFailureCaptureClickhouse{}
	handler := &AnalyticsHandler{clickhouse: ch, logger: logging.NewLoggerWithService("test")}
	const tenant = "5eed0005-7a11-4e5e-8001-5eed0000000a"
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&ipcpb.IngestRefusalBatch{
		Timestamp: 1700000060, SourceNode: "foghorn-1",
		Aggregates: []*ipcpb.IngestRefusalAggregate{
			{IpPrefix: "203.0.113.0/24", Protocol: "RTMP", Reason: "invalid_stream_key", Count: 40, FirstSeen: 1700000000, LastSeen: 1700000059},
			{IpPrefix: "2001:db8:1::/48", Protocol: "SRT", Reason: "duplicate_ingest", TenantId: tenant, Count: 2, FirstSeen: 1700000010, LastSeen: 1700000020},
			{Protocol: "RTMP", Reason: "", Count: 3},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	event := kafka.ServiceEvent{
		EventID: "0193a6b4-8f00-7000-8000-000000000004", EventType: serviceevents.IngestRefusalBatch,
		Timestamp: time.Unix(1700000060, 0), Source: "foghorn", Data: data, SourceRegion: "eu",
	}

	if err := handler.HandleServiceEventContext(context.Background(), event); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(ch.queries) != 1 || !strings.Contains(ch.queries[0], "INSERT INTO ingest_refusals") {
		t.Fatalf("queries = %q, want one ingest_refusals insert and no audit row", ch.queries)
	}
	if !ch.sent || len(ch.rows) != 2 {
		t.Fatalf("sent=%v rows=%d, want the two valid aggregates", ch.sent, len(ch.rows))
	}
	first, second := ch.rows[0], ch.rows[1]
	if first[0].(time.Time).Unix() != 1700000000 || first[1].(time.Time).Unix() != 1700000059 || first[2] != "203.0.113.0/24" ||
		first[3] != "RTMP" || first[4] != "invalid_stream_key" || first[5].(*uuid.UUID) != nil || first[6] != uint32(40) ||
		first[7] != "foghorn-1" || first[8] != "0193a6b4-8f00-7000-8000-000000000004:0" || first[9] != "eu" {
		t.Fatalf("first row = %v", first)
	}
	if id := second[5].(*uuid.UUID); id == nil || id.String() != tenant || second[4] != "duplicate_ingest" {
		t.Fatalf("second row = %v", second)
	}
}
