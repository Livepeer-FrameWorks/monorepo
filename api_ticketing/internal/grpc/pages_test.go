package grpc

import (
	"slices"
	"strconv"
	"testing"

	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestConversationPagesCoverTheListOnce(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}}}
	for id := int64(100); id < 160; id++ {
		conv := noted(id, public(1, "hello"), note(id))
		if id%2 == 0 {
			// A note moves the conversation up in Chatwoot but not for the customer.
			conv.messages = []fakeMessage{public(id, "hello")}
		}
		fake.conversations = append(fake.conversations, conv)
	}
	s := newAccessServer(t, fake)
	ctx := callerContext("jwt", tenantA)
	seen := map[string]int{}
	after := ""
	var sizes []int
	for {
		resp, err := s.ListConversations(ctx, &deckhandpb.ListConversationsRequest{PerPage: 25, After: after})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range conversationIDs(resp.GetConversations()) {
			seen[id]++
		}
		sizes = append(sizes, len(resp.GetConversations()))
		if resp.GetTotalCount() != 60 {
			t.Fatalf("total %d, want 60 on every page", resp.GetTotalCount())
		}
		if !resp.GetHasMore() {
			break
		}
		after = resp.GetEndCursor()
	}
	if !slices.Equal(sizes, []int{25, 25, 10}) || len(seen) != 60 {
		t.Fatalf("pages of %v hold %d conversations, want 25, 25 and 10 with 60", sizes, len(seen))
	}
	if _, err := s.ListConversations(ctx, &deckhandpb.ListConversationsRequest{After: "424242"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("an unknown cursor answered %v, want InvalidArgument", err)
	}
}

func TestMessagePagesReachTheFirstMessage(t *testing.T) {
	var messages []fakeMessage
	for id := int64(1); id <= 130; id++ {
		messages = append(messages, public(id, "hello"))
	}
	s := notesServer(t, noted(7, messages...))
	ctx := callerContext("jwt", tenantA)
	for _, page := range []struct {
		before      string
		first, last int
		more        bool
	}{{"", 31, 130, true}, {"31", 1, 30, false}, {"1", 0, 0, false}} {
		resp, err := s.ListMessages(ctx, &deckhandpb.ListMessagesRequest{ConversationId: "7", PerPage: 100, Before: page.before})
		if err != nil {
			t.Fatal(err)
		}
		got := resp.GetMessages()
		if resp.GetHasMore() != page.more {
			t.Errorf("before %q: has more %v, want %v", page.before, resp.GetHasMore(), page.more)
		}
		if page.last == 0 {
			if len(got) != 0 {
				t.Errorf("before %q: %d messages, want none", page.before, len(got))
			}
			continue
		}
		if len(got) != page.last-page.first+1 || got[0].GetId() != strconv.Itoa(page.first) || got[len(got)-1].GetId() != strconv.Itoa(page.last) {
			t.Errorf("before %q: %d messages, want %d to %d", page.before, len(got), page.first, page.last)
		}
	}
	if _, err := s.ListMessages(ctx, &deckhandpb.ListMessagesRequest{ConversationId: "7", Before: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a malformed cursor answered %v, want InvalidArgument", err)
	}
}
