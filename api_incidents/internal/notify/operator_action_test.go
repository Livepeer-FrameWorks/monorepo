package notify

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"frameworks/api_incidents/internal/incidents"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"
)

func TestActivityConsumerAnnouncesOperatorActionsToOps(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		source, headline string
		data             map[string]any
		want             []string
	}{
		{"commodore", "Blocklist entry added", map[string]any{"action": "blocklist_entry_added", "subject": "publisher_cidr", "expires_at": "2026-01-02T00:00:00Z"}, []string{"publisher_cidr", "2026-01-02T00:00:00Z"}},
		{"commodore", "Account suspended", map[string]any{"action": "tenant_suspended", "tenant_id": tenant}, []string{tenant}},
		{"commodore", "Account identifiers blocked", map[string]any{"action": "tenant_identifiers_blocked", "tenant_id": tenant, "count": float64(3)}, []string{tenant, `"3"`}},
		{"quartermaster", "New clusters and machines paused", map[string]any{"action": "enrollment_paused"}, nil},
	} {
		sink := &activitySinkStub{}
		consumer := &ActivityConsumer{Sink: sink, Channels: activityChannelsStub{enabled: map[string]bool{incidents.ChannelSlack: true}}}
		tc.data["reason"], tc.data["value"] = "hidden reason", "192.0.2.10"
		if err := consumer.Handle(context.Background(), activityMessage(t, kafka.ServiceEvent{
			EventID: "evt-1", EventType: serviceevents.OperatorAction, Source: tc.source, UserID: "op-1", Data: tc.data,
		})); err != nil {
			t.Fatal(err)
		}
		if len(sink.activities) != 1 {
			t.Errorf("%s: %d activities, want 1", tc.headline, len(sink.activities))
			continue
		}
		payload := sink.activities[0].Payload
		raw, _ := json.Marshal(payload)
		if payload.Headline != tc.headline || payload.Purpose != PurposeOps {
			t.Errorf("payload = %s, want %q for ops", raw, tc.headline)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s misses %q", raw, want)
			}
		}
		if strings.Contains(string(raw), "hidden reason") || strings.Contains(string(raw), "192.0.2.10") {
			t.Errorf("payload shows a reason or an address: %s", raw)
		}
	}
}

func TestActivityConsumerSkipsUnusableOperatorActions(t *testing.T) {
	sink := &activitySinkStub{}
	consumer := &ActivityConsumer{Sink: sink, Channels: activityChannelsStub{enabled: map[string]bool{incidents.ChannelSlack: true}}}
	for name, event := range map[string]kafka.ServiceEvent{
		"another source": {EventID: "e", EventType: serviceevents.OperatorAction, Source: "bridge", Data: map[string]any{"action": "tenant_suspended"}},
		"unknown action": {EventID: "e", EventType: serviceevents.OperatorAction, Source: "commodore", Data: map[string]any{"action": "other"}},
		"tenant scoped":  {EventID: "e", EventType: serviceevents.OperatorAction, Source: "commodore", TenantID: "11111111-1111-4111-8111-111111111111", Data: map[string]any{"action": "tenant_suspended"}},
	} {
		if err := consumer.Handle(context.Background(), activityMessage(t, event)); err != nil || len(sink.activities) != 0 {
			t.Errorf("%s: %v, %+v", name, err, sink.activities)
		}
	}
}
