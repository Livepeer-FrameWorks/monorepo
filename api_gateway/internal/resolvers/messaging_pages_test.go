package resolvers

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/deckhand"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
)

// pagedDeckhand holds conversations 60 to 1 and, in each, messages 1 to 700.
type pagedDeckhand struct{ deckhand.Interface }

func (pagedDeckhand) ListConversations(_ context.Context, _, after string, perPage int32) (*deckhandpb.ListConversationsResponse, error) {
	next := 60
	if after != "" {
		last, _ := strconv.Atoi(after)
		next = last - 1
	}
	resp := &deckhandpb.ListConversationsResponse{TotalCount: 60}
	for ; next > 0 && len(resp.Conversations) < int(perPage); next-- {
		resp.Conversations = append(resp.Conversations, &deckhandpb.DeckhandConversation{Id: strconv.Itoa(next)})
		resp.EndCursor = strconv.Itoa(next)
	}
	resp.HasMore = next > 0
	return resp, nil
}

func (pagedDeckhand) ListMessages(_ context.Context, conversationID, before string, perPage int32) (*deckhandpb.ListMessagesResponse, error) {
	last := 700
	if before != "" {
		id, _ := strconv.Atoi(before)
		last = id - 1
	}
	first := max(1, last-int(perPage)+1)
	resp := &deckhandpb.ListMessagesResponse{HasMore: first > 1}
	for id := first; id <= last; id++ {
		resp.Messages = append(resp.Messages, &deckhandpb.DeckhandMessage{Id: strconv.Itoa(id), ConversationId: conversationID})
	}
	return resp, nil
}

func supportContext() context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-1")
	return context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-1")
}

func TestConversationsConnectionReadsOnFromItsCursor(t *testing.T) {
	r := &Resolver{Clients: &clients.ServiceClients{Deckhand: pagedDeckhand{}}}
	first := 25
	var after *string
	var sizes []int
	seen := map[string]bool{}
	for range 4 {
		page, err := r.ConversationsConnection(supportContext(), &model.ConnectionInput{First: &first, After: after})
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(page.Edges))
		for _, edge := range page.Edges {
			seen[edge.Node.ID] = true
		}
		if page.PageInfo.HasPreviousPage != (after != nil) {
			t.Errorf("page %d: hasPreviousPage %v", len(sizes), page.PageInfo.HasPreviousPage)
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		if after = page.PageInfo.EndCursor; after == nil {
			t.Fatal("a page with a next one has no end cursor")
		}
	}
	if !slices.Equal(sizes, []int{25, 25, 10}) || len(seen) != 60 {
		t.Fatalf("pages of %v hold %d conversations, want 25, 25 and 10 with 60", sizes, len(seen))
	}
}

func TestMessagesConnectionReadsOlderMessagesBeforeACursor(t *testing.T) {
	r := &Resolver{Clients: &clients.ServiceClients{Deckhand: pagedDeckhand{}}}
	size := 500
	newest, err := r.MessagesConnection(supportContext(), "7", &model.ConnectionInput{First: &size})
	if err != nil {
		t.Fatal(err)
	}
	if len(newest.Edges) != 500 || newest.PageInfo.HasNextPage || !newest.PageInfo.HasPreviousPage || *newest.PageInfo.StartCursor != "201" {
		t.Fatalf("newest page: %d messages, %+v", len(newest.Edges), newest.PageInfo)
	}
	older, err := r.MessagesConnection(supportContext(), "7", &model.ConnectionInput{Last: &size, Before: newest.PageInfo.StartCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(older.Edges) != 200 || older.PageInfo.HasPreviousPage || !older.PageInfo.HasNextPage {
		t.Fatalf("older page: %d messages, %+v", len(older.Edges), older.PageInfo)
	}
	if msg, err := r.MessageByID(supportContext(), "7", "3"); err != nil || msg == nil {
		t.Fatalf("message 3 by ID: %v, %v", msg, err)
	}
	if msg, err := r.MessageByID(supportContext(), "7", "701"); err != nil || msg != nil {
		t.Fatalf("an unknown message by ID: %v, %v", msg, err)
	}
}
