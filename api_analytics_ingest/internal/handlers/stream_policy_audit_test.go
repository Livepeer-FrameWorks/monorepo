package handlers

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// The audit summary of a stream policy change applied to existing media is
// stored in api_events.details with its three row counts, a zero included.
func TestServiceEventAuditKeepsStreamPolicyApplyCounts(t *testing.T) {
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(`{"stream_id":"stream-1","changed_fields":["playback_policy"],`+
		`"recordings_updated":2,"chapters_updated":5,"clips_updated":0}`), &data); err != nil {
		t.Fatal(err)
	}
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	if err := handler.HandleServiceEvent(kafka.ServiceEvent{
		EventID: uuid.NewString(), EventType: "stream_playback_policy_applied_to_existing", Timestamp: time.Now(),
		Source: "commodore", TenantID: uuid.NewString(), UserID: uuid.NewString(), ResourceType: "stream",
		ResourceID: "stream-1", Data: data,
	}); err != nil {
		t.Fatalf("HandleServiceEvent: %v", err)
	}
	rows := conn.batches["api_events"].rows
	if len(rows) != 1 {
		t.Fatalf("api_events rows = %d, want 1", len(rows))
	}
	if rows[0][2] != "stream_playback_policy_applied_to_existing" {
		t.Fatalf("event_type = %v", rows[0][2])
	}
	details, ok := rows[0][7].(string)
	if !ok {
		t.Fatalf("details = %#v, want JSON text", rows[0][7])
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(details), &stored); err != nil {
		t.Fatalf("decode details %q: %v", details, err)
	}
	for key, want := range map[string]float64{"recordings_updated": 2, "chapters_updated": 5, "clips_updated": 0} {
		if got, present := stored[key]; !present || got != want {
			t.Fatalf("details[%s] = %v (present %v), want %v; details = %s", key, got, present, want, details)
		}
	}
}
