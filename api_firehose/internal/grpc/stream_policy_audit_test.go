package grpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Commodore's audit summary of a stream policy change applied to existing
// media crosses its outbox as protojson and reaches Kafka with all three row
// counts in data, a zero count included.
func TestSendServiceEventKeepsStreamPolicyApplyCounts(t *testing.T) {
	producer := &fakeProducer{}
	server := newTestServer(producer)

	tenantID := "eaa0a2d3-7b64-4df2-9c36-5c5812f6d908"
	outboxPayload, err := protojson.Marshal(&ipcpb.ServiceEvent{
		EventId:      "event-apply",
		EventType:    "stream_playback_policy_applied_to_existing",
		Source:       "commodore",
		TenantId:     tenantID,
		ResourceType: "stream",
		ResourceId:   "stream-1",
		Payload: &ipcpb.ServiceEvent_StreamChangeEvent{StreamChangeEvent: &ipcpb.StreamChangeEvent{
			StreamId:          "stream-1",
			ChangedFields:     []string{"playback_policy"},
			RecordingsUpdated: proto.Uint32(2),
			ChaptersUpdated:   proto.Uint32(5),
			ClipsUpdated:      proto.Uint32(0),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var relayed ipcpb.ServiceEvent
	if err := protojson.Unmarshal(outboxPayload, &relayed); err != nil {
		t.Fatal(err)
	}
	if _, err := server.SendServiceEvent(context.Background(), &relayed); err != nil {
		t.Fatalf("SendServiceEvent: %v", err)
	}
	if len(producer.produceCalls) != 1 {
		t.Fatalf("kafka messages = %d, want 1", len(producer.produceCalls))
	}
	var published kafka.ServiceEvent
	if err := json.Unmarshal(producer.produceCalls[0].value, &published); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{"recordings_updated": 2, "chapters_updated": 5, "clips_updated": 0} {
		if got, ok := published.Data[key]; !ok || got != want {
			t.Fatalf("data[%s] = %v (present %v), want %v; data = %v", key, got, ok, want, published.Data)
		}
	}
	if published.Data["stream_id"] != "stream-1" {
		t.Fatalf("data[stream_id] = %v", published.Data["stream_id"])
	}
}
