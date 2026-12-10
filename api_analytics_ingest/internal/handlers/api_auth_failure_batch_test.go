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

	"google.golang.org/protobuf/encoding/protojson"
)

type authFailureCaptureClickhouse struct {
	queries []string
	rows    [][]interface{}
	sent    bool
}

func (f *authFailureCaptureClickhouse) PrepareBatch(_ context.Context, query string) (clickhouseBatch, error) {
	f.queries = append(f.queries, query)
	return &authFailureCaptureBatch{owner: f}, nil
}

func (f *authFailureCaptureClickhouse) Query(_ context.Context, _ string, _ ...interface{}) (clickhouseRows, error) {
	return &apiBatchFakeRows{}, nil
}

func (f *authFailureCaptureClickhouse) Exec(_ context.Context, _ string, _ ...interface{}) error {
	return nil
}

type authFailureCaptureBatch struct{ owner *authFailureCaptureClickhouse }

func (b *authFailureCaptureBatch) Append(values ...interface{}) error {
	b.owner.rows = append(b.owner.rows, values)
	return nil
}

func (b *authFailureCaptureBatch) Send() error {
	b.owner.sent = true
	return nil
}

func authFailureServiceEvent(t *testing.T, batch *ipcpb.APIAuthFailureBatch) kafka.ServiceEvent {
	t.Helper()
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	return kafka.ServiceEvent{
		EventID: "0193a6b4-8f00-7000-8000-000000000001", EventType: serviceevents.APIAuthFailureBatch,
		Timestamp: time.Unix(1700000060, 0), Source: "bridge", Data: data, SourceRegion: "eu",
	}
}

// The batch is platform telemetry: it lands in api_auth_failures, one row per
// aggregate, and never in a tenant's api_events audit log.
func TestAPIAuthFailureBatchWritesPlatformRowsOnly(t *testing.T) {
	ch := &authFailureCaptureClickhouse{}
	handler := &AnalyticsHandler{clickhouse: ch, logger: logging.NewLoggerWithService("test")}
	event := authFailureServiceEvent(t, &ipcpb.APIAuthFailureBatch{
		Timestamp: 1700000060, SourceNode: "bridge-1",
		Aggregates: []*ipcpb.APIAuthFailureAggregate{
			{IpPrefix: "203.0.113.0/24", Surface: "/auth/login", Reason: "invalid_credential", Count: 42, FirstSeen: 1700000000, LastSeen: 1700000059},
			{IpPrefix: "2001:db8:1::/48", Surface: "/graphql", Reason: "ip_throttled", Count: 7, FirstSeen: 1700000010, LastSeen: 1700000020},
			{Surface: "/graphql", Reason: "", Count: 3},
		},
	})

	if err := handler.HandleServiceEventContext(context.Background(), event); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(ch.queries) != 1 || !strings.Contains(ch.queries[0], "INSERT INTO api_auth_failures") {
		t.Fatalf("queries = %q, want one api_auth_failures insert and no audit row", ch.queries)
	}
	if !ch.sent || len(ch.rows) != 2 {
		t.Fatalf("sent=%v rows=%d, want the two valid aggregates", ch.sent, len(ch.rows))
	}
	first := ch.rows[0]
	if first[0].(time.Time).Unix() != 1700000000 || first[1].(time.Time).Unix() != 1700000059 ||
		first[2] != "203.0.113.0/24" || first[3] != "/auth/login" || first[4] != "invalid_credential" ||
		first[5] != uint32(42) || first[6] != "bridge-1" || first[8] != "eu" {
		t.Fatalf("first row = %v", first)
	}
}
