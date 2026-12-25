package grpc

import (
	"slices"
	"testing"

	"frameworks/api_ticketing/internal/chatwoot"

	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
)

// Chatwoot writes what agents do to a conversation as activity messages whose
// text names the agent, and sends nothing that says what kind of change it was.
func TestActivityLinesStayWithTheAgents(t *testing.T) {
	line := func(id int64, content string) fakeMessage {
		return fakeMessage{id: id, content: content, kind: chatwoot.MessageTypeActivity, at: 2000 + id}
	}
	s := notesServer(t,
		noted(7, public(1, "hello"), line(20, "Assigned to Robin by Sam"), line(21, "Conversation was marked resolved by Sam")),
		noted(8, public(5, "hello")))
	ctx := callerContext("jwt", tenantA)

	messages, err := s.ListMessages(ctx, &deckhandpb.ListMessagesRequest{ConversationId: "7"})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages.GetMessages()) != 1 || messages.GetTotalCount() != 1 || messages.GetMessages()[0].GetId() != "1" {
		t.Errorf("ListMessages returned %v (total %d), want only message 1", messages.GetMessages(), messages.GetTotalCount())
	}

	list, err := s.ListConversations(ctx, &deckhandpb.ListConversationsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := conversationIDs(list.GetConversations()); !slices.Equal(got, []string{"8", "7"}) {
		t.Fatalf("order %v, want 8 7 by the newest readable message", got)
	}
	if conv := list.GetConversations()[1]; conv.GetLastMessage().GetId() != "1" || conv.GetUpdatedAt().GetSeconds() != 2001 {
		t.Errorf("preview %v updated %v, want message 1 of second 2001", conv.GetLastMessage(), conv.GetUpdatedAt())
	}
}
