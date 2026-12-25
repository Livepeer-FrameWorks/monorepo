package handlers

import (
	"encoding/json"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/protobuf/proto"
)

func TestActivityLinesPublishNoLiveEvent(t *testing.T) {
	for _, event := range []string{"message_created", "message_updated"} {
		for kind, want := range map[string]int{"activity": 0, "something_new": 0, "incoming": 0, "outgoing": 1, "template": 1} {
			recorded := initWithEvents(t, "")
			postWebhook(t, `{"event":"`+event+`","id":5,"message_type":"`+kind+`","content":"Assigned to Robin by Sam",
				"conversation":{"id":7,"custom_attributes":{"tenant_id":"tenant-a"}}}`)
			if recorded.count != want {
				t.Errorf("%s of type %s published %d live events, want %d", event, kind, recorded.count, want)
			}
		}
	}
}

func TestLiveMessageSenderFollowsTheType(t *testing.T) {
	for _, event := range []string{"message_created", "message_updated"} {
		for kind, want := range map[string]string{"outgoing": "AGENT", "template": "SYSTEM"} {
			recorded := initWithEvents(t, "")
			postWebhook(t, `{"event":"`+event+`","id":5,"message_type":"`+kind+`","conversation":{"id":7,"custom_attributes":{"tenant_id":"tenant-a"}}}`)
			var published ipcpb.ServiceEvent
			if err := proto.Unmarshal(recorded.last, &published); err != nil {
				t.Fatal(err)
			}
			if got := published.GetSupportEvent().GetSender(); got != want {
				t.Errorf("%s of type %s is from %q, want %q", event, kind, got, want)
			}
		}
	}
}

// Of what agents change on a conversation, only its status is the customer's.
func TestOnlyStatusChangesPublishAConversationUpdate(t *testing.T) {
	for changed, want := range map[string]int{
		`[{"status":{"previous_value":"open","current_value":"resolved"}}]`:                                                  1,
		`[{"assignee_id":{"previous_value":null,"current_value":3}},{"status":{"previous_value":"open","current_value":1}}]`: 1,
		`[{"assignee_id":{"previous_value":null,"current_value":3}}]`:                                                        0,
		`[{"priority":{"previous_value":null,"current_value":"urgent"}}]`:                                                    0,
		`[{"label_list":{"previous_value":[],"current_value":["vip"]}}]`:                                                     0,
		`null`: 0,
		`{}`:   0,
	} {
		recorded := initWithEvents(t, "")
		postWebhook(t, `{"event":"conversation_updated","id":7,"status":"snoozed","custom_attributes":{"tenant_id":"tenant-a"},"changed_attributes":`+changed+`}`)
		if recorded.count != want {
			t.Errorf("a change of %s published %d live events, want %d", changed, recorded.count, want)
			continue
		}
		if want == 0 {
			continue
		}
		var event ipcpb.ServiceEvent
		if err := proto.Unmarshal(recorded.last, &event); err != nil {
			t.Fatal(err)
		}
		if got := event.GetSupportEvent().GetStatus(); got != "pending" {
			t.Errorf("a snoozed conversation published status %q, want pending", got)
		}
	}
}

// Two changes of one conversation within the duplicate window are two events;
// the same delivery repeated is one.
func TestConversationUpdatesAreNotDuplicatesOfEachOther(t *testing.T) {
	key := func(body string) string {
		var payload ChatwootWebhookPayload
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		return webhookKey(payload)
	}
	first := key(`{"event":"conversation_updated","id":7,"updated_at":1700000000.25}`)
	if again := key(`{"event":"conversation_updated","id":7,"updated_at":1700000000.25}`); again != first {
		t.Errorf("a repeated delivery has key %q, want %q", again, first)
	}
	if later := key(`{"event":"conversation_updated","id":7,"updated_at":1700000060.5}`); later == first {
		t.Errorf("a later change has the key of the first one, %q", first)
	}
}
