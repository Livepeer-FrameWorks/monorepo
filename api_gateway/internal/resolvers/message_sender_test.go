package resolvers

import (
	"testing"

	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestLiveMessageKeepsItsSender(t *testing.T) {
	for sender, want := range map[string]deckhandpb.MessageSender{
		"USER":   deckhandpb.MessageSender_MESSAGE_SENDER_USER,
		"AGENT":  deckhandpb.MessageSender_MESSAGE_SENDER_AGENT,
		"SYSTEM": deckhandpb.MessageSender_MESSAGE_SENDER_SYSTEM,
	} {
		if got := mapMessageLifecycleToMessage(&ipcpb.MessageLifecycleData{ConversationId: "7", Sender: &sender}).Sender; got != want {
			t.Errorf("a live message from %s is shown from %v, want %v", sender, got, want)
		}
	}
}
