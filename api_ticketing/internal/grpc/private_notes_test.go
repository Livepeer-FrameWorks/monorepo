package grpc

import (
	"slices"
	"strings"
	"testing"

	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const noteText = "do-not-show-the-customer"

func noted(id int64, messages ...fakeMessage) fakeConversation {
	return fakeConversation{id: id, contact: 1, attrs: map[string]string{"tenant_id": tenantA}, messages: messages}
}

func public(id int64, content string) fakeMessage {
	return fakeMessage{id: id, content: content, at: 2000 + id}
}

func note(id int64) fakeMessage {
	return fakeMessage{id: id, content: noteText, private: true, at: 2000 + id}
}

func notesServer(t *testing.T, conversations ...fakeConversation) *Server {
	t.Helper()
	return newAccessServer(t, &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}}, conversations: conversations})
}

// Every method of the service is called on a conversation that ends in a
// private note. A method without a call here fails the test.
func TestNoMethodReturnsAPrivateNote(t *testing.T) {
	ctx := callerContext("jwt", tenantA)
	calls := map[string]func(*Server) (proto.Message, error){
		"ListConversations": func(s *Server) (proto.Message, error) {
			return s.ListConversations(ctx, &deckhandpb.ListConversationsRequest{})
		},
		"SearchConversations": func(s *Server) (proto.Message, error) {
			return s.SearchConversations(ctx, &deckhandpb.SearchConversationsRequest{Query: "hello"})
		},
		"GetConversation": func(s *Server) (proto.Message, error) {
			return s.GetConversation(ctx, &deckhandpb.GetConversationRequest{ConversationId: "7"})
		},
		"CreateConversation": func(s *Server) (proto.Message, error) {
			return s.CreateConversation(ctx, &deckhandpb.CreateConversationRequest{InitialMessage: "hello"})
		},
		"ListMessages": func(s *Server) (proto.Message, error) {
			return s.ListMessages(ctx, &deckhandpb.ListMessagesRequest{ConversationId: "7"})
		},
		"SendMessage": func(s *Server) (proto.Message, error) {
			return s.SendMessage(ctx, &deckhandpb.SendMessageRequest{ConversationId: "7", Content: "hello"})
		},
	}
	for _, method := range deckhandpb.DeckhandService_ServiceDesc.Methods {
		call, ok := calls[method.MethodName]
		if !ok {
			t.Errorf("%s has no call in this test", method.MethodName)
			continue
		}
		resp, err := call(notesServer(t, noted(7, public(1, "hello"), note(2))))
		if err != nil {
			t.Errorf("%s: %v", method.MethodName, err)
			continue
		}
		if body, _ := protojson.Marshal(resp); strings.Contains(string(body), noteText) {
			t.Errorf("%s returned a private note: %s", method.MethodName, body)
		}
	}
}

func TestListMessagesCountsOnlyWhatItReturns(t *testing.T) {
	// The newest page of Chatwoot holds only notes, so older pages are read.
	var messages []fakeMessage
	for id := int64(1); id <= 30; id++ {
		messages = append(messages, public(id, "hello"))
	}
	for id := int64(31); id <= 55; id++ {
		messages = append(messages, note(id))
	}
	resp, err := notesServer(t, noted(7, messages...)).ListMessages(callerContext("jwt", tenantA), &deckhandpb.ListMessagesRequest{ConversationId: "7"})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetMessages()
	if len(got) != fakeMessagePage || int(resp.GetTotalCount()) != len(got) {
		t.Fatalf("%d messages with total %d, want the newest %d public ones", len(got), resp.GetTotalCount(), fakeMessagePage)
	}
	if got[0].GetId() != "11" || got[len(got)-1].GetId() != "30" {
		t.Fatalf("messages %s to %s, want 11 to 30", got[0].GetId(), got[len(got)-1].GetId())
	}
}

// The preview, its time and the list order are those of the newest message the
// customer can read.
func TestConversationPreviewSkipsPrivateNotes(t *testing.T) {
	s := notesServer(t, noted(7, public(1, "older"), note(9)), noted(8, public(5, "newer")), noted(9, note(3)))
	resp, err := s.ListConversations(callerContext("jwt", tenantA), &deckhandpb.ListConversationsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := conversationIDs(resp.GetConversations()); !slices.Equal(got, []string{"8", "7", "9"}) {
		t.Fatalf("order %v, want 8 7 9 by the newest readable message", got)
	}
	noteLast, onlyNote := resp.GetConversations()[1], resp.GetConversations()[2]
	if noteLast.GetLastMessage().GetContent() != "older" || noteLast.GetUpdatedAt().GetSeconds() != 2001 {
		t.Errorf("preview %v updated %v, want the public message of second 2001", noteLast.GetLastMessage(), noteLast.GetUpdatedAt())
	}
	if onlyNote.GetLastMessage() != nil || onlyNote.GetUpdatedAt().GetSeconds() != 1000 {
		t.Errorf("preview %v updated %v, want none and the creation time", onlyNote.GetLastMessage(), onlyNote.GetUpdatedAt())
	}
}

func TestSearchDoesNotMatchPrivateNotes(t *testing.T) {
	s := notesServer(t, noted(7, public(1, "hello"), note(2)), noted(8, public(3, "why "+noteText), note(4)))
	resp, err := s.SearchConversations(callerContext("jwt", tenantA), &deckhandpb.SearchConversationsRequest{Query: noteText})
	if err != nil {
		t.Fatal(err)
	}
	if got := conversationIDs(resp.GetConversations()); !slices.Equal(got, []string{"8"}) {
		t.Fatalf("search returned %v, want only the conversation with a readable match", got)
	}
}
