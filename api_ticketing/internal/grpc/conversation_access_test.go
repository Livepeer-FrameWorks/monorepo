package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	tenantA = "10000000-0000-4000-8000-00000000000a"
	tenantB = "10000000-0000-4000-8000-00000000000b"

	fakeConversationPage = 25
	fakeMessagePage      = 20
	fakeContactListLimit = 20
)

type fakeContact struct {
	id         int64
	identifier string
	email      string
}

type fakeMessage struct {
	id      int64
	content string
	private bool
	kind    int
	at      int64
}

type fakeConversation struct {
	id       int64
	contact  int64
	attrs    map[string]string
	messages []fakeMessage
}

// fakeChatwoot answers the Chatwoot endpoints Deckhand calls with their page
// sizes, and records every request path.
type fakeChatwoot struct {
	contacts      []fakeContact
	conversations []fakeConversation
	contactsDown  bool
	attributeGone bool
	requests      []string
	unscoped      int
}

func (f *fakeChatwoot) contactJSON(id int64) map[string]any {
	for _, contact := range f.contacts {
		if contact.id == id {
			return map[string]any{
				"id": contact.id, "identifier": contact.identifier, "email": contact.email, "name": "customer",
				"contact_inboxes": []map[string]any{{"source_id": fmt.Sprintf("source-%d", contact.id)}},
			}
		}
	}
	return map[string]any{"id": id}
}

func (f *fakeChatwoot) conversationJSON(conv fakeConversation) map[string]any {
	messages, lastActivity := []map[string]any{}, int64(0)
	if n := len(conv.messages); n > 0 {
		messages, lastActivity = append(messages, messageJSON(conv.id, conv.messages[n-1])), conv.messages[n-1].at
	}
	return map[string]any{
		"id": conv.id, "status": "open", "custom_attributes": conv.attrs,
		"meta": map[string]any{"sender": f.contactJSON(conv.contact)}, "messages": messages,
		"created_at": int64(1000), "last_activity_at": lastActivity,
	}
}

func messageJSON(convID int64, msg fakeMessage) map[string]any {
	return map[string]any{"id": msg.id, "conversation_id": convID, "content": msg.content, "message_type": msg.kind, "private": msg.private, "created_at": msg.at}
}

func (f *fakeChatwoot) page(r *http.Request, convs []fakeConversation) []map[string]any {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	out := []map[string]any{}
	for _, conv := range convs[min((page-1)*fakeConversationPage, len(convs)):min(page*fakeConversationPage, len(convs))] {
		out = append(out, f.conversationJSON(conv))
	}
	return out
}

func (f *fakeChatwoot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/accounts/1/")
	f.requests = append(f.requests, r.Method+" "+path)
	reply := func(code int, body any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	parts := strings.Split(path, "/")
	switch {
	case path == "contacts/search":
		if f.contactsDown {
			reply(http.StatusBadGateway, map[string]any{})
			return
		}
		found := []map[string]any{}
		for _, contact := range f.contacts {
			if q := r.URL.Query().Get("q"); strings.Contains(contact.identifier, q) || strings.Contains(contact.email, q) {
				found = append(found, f.contactJSON(contact.id))
			}
		}
		reply(http.StatusOK, map[string]any{"payload": found})
	case path == "contacts" && r.Method == http.MethodPost:
		var body struct{ Identifier, Email string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, contact := range f.contacts {
			if contact.identifier == body.Identifier || body.Email != "" && contact.email == body.Email {
				reply(http.StatusUnprocessableEntity, map[string]any{"message": "has already been taken"})
				return
			}
		}
		contact := fakeContact{id: int64(1000 + len(f.contacts)), identifier: body.Identifier, email: body.Email}
		f.contacts = append(f.contacts, contact)
		reply(http.StatusOK, map[string]any{"payload": map[string]any{"contact": f.contactJSON(contact.id)}})
	case parts[0] == "contacts" && len(parts) == 2 && r.Method == http.MethodPut:
		var body struct{ Identifier string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		for i := range f.contacts {
			if strconv.FormatInt(f.contacts[i].id, 10) == parts[1] {
				f.contacts[i].identifier = body.Identifier
				reply(http.StatusOK, map[string]any{"payload": f.contactJSON(f.contacts[i].id)})
			}
		}
	case parts[0] == "contacts" && len(parts) == 3:
		found := []map[string]any{}
		for _, conv := range f.conversations {
			if strconv.FormatInt(conv.contact, 10) == parts[1] && len(found) < fakeContactListLimit {
				found = append(found, f.conversationJSON(conv))
			}
		}
		reply(http.StatusOK, map[string]any{"payload": found})
	case path == "conversations" && r.Method == http.MethodPost:
		var body struct {
			ContactID  int64             `json:"contact_id"`
			Attributes map[string]string `json:"custom_attributes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		conv := fakeConversation{id: int64(5000 + len(f.conversations)), contact: body.ContactID, attrs: body.Attributes}
		f.conversations = append(f.conversations, conv)
		reply(http.StatusOK, f.conversationJSON(conv))
	case path == "conversations":
		query := r.URL.Query()
		if query.Get("source_id") == "" {
			f.unscoped++
		}
		var found []fakeConversation
		for _, conv := range f.conversations {
			if source := query.Get("source_id"); source != "" && source != fmt.Sprintf("source-%d", conv.contact) {
				continue
			}
			if query.Get("q") == "" || slices.ContainsFunc(conv.messages, func(m fakeMessage) bool {
				return strings.Contains(strings.ToLower(m.content), strings.ToLower(query.Get("q")))
			}) {
				found = append(found, conv)
			}
		}
		reply(http.StatusOK, map[string]any{"data": map[string]any{"payload": f.page(r, found)}})
	case path == "conversations/filter":
		if f.attributeGone {
			reply(http.StatusUnprocessableEntity, map[string]any{"error": "Invalid attribute key"})
			return
		}
		body, _ := io.ReadAll(r.Body)
		var filter struct {
			Payload []struct {
				Key    string   `json:"attribute_key"`
				Op     string   `json:"filter_operator"`
				Values []string `json:"values"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(body, &filter)
		if len(filter.Payload) != 1 || filter.Payload[0].Op != "equal_to" || len(filter.Payload[0].Values) != 1 {
			reply(http.StatusUnprocessableEntity, map[string]any{"error": "unexpected filter"})
			return
		}
		var found []fakeConversation
		for _, conv := range f.conversations {
			if conv.attrs[filter.Payload[0].Key] == filter.Payload[0].Values[0] {
				found = append(found, conv)
			}
		}
		reply(http.StatusOK, map[string]any{"payload": f.page(r, found)})
	case parts[0] == "conversations" && len(parts) >= 2:
		for _, conv := range f.conversations {
			if strconv.FormatInt(conv.id, 10) != parts[1] {
				continue
			}
			if len(parts) == 2 {
				reply(http.StatusOK, f.conversationJSON(conv))
				return
			}
			if r.Method == http.MethodPost {
				reply(http.StatusOK, messageJSON(conv.id, fakeMessage{id: 9999, content: "sent"}))
				return
			}
			older := conv.messages
			if before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64); err == nil {
				older = slices.DeleteFunc(slices.Clone(older), func(m fakeMessage) bool { return m.id >= before })
			}
			out := []map[string]any{}
			for _, msg := range older[max(0, len(older)-fakeMessagePage):] {
				out = append(out, messageJSON(conv.id, msg))
			}
			reply(http.StatusOK, map[string]any{"payload": out})
			return
		}
		reply(http.StatusNotFound, map[string]any{"error": "Resource could not be found"})
	default:
		reply(http.StatusTeapot, map[string]any{"error": "unexpected request " + path})
	}
}

func newAccessServer(t *testing.T, fake *fakeChatwoot) *Server {
	t.Helper()
	upstream := httptest.NewServer(fake)
	t.Cleanup(upstream.Close)
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return NewServer(Config{
		Logger: logger,
		Metrics: &ServerMetrics{
			GRPCRequests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "requests"}, []string{"method", "status"}),
			GRPCDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "duration"}, []string{"method"}),
		},
		ChatwootBaseURL: upstream.URL, ChatwootToken: "token", ChatwootAccount: 1, ChatwootInbox: 1,
	})
}

func callerContext(authType, tenantID string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
	return context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
}

func conversationFor(id, contact int64, tenantID, content string) fakeConversation {
	return fakeConversation{
		id: id, contact: contact, attrs: map[string]string{"tenant_id": tenantID},
		messages: []fakeMessage{{id: id * 100, content: content}},
	}
}

func conversationIDs(convs []*deckhandpb.DeckhandConversation) []string {
	ids := make([]string, 0, len(convs))
	for _, conv := range convs {
		ids = append(ids, conv.GetId())
	}
	return ids
}

func TestSearchReadsOnlyTheCallersConversations(t *testing.T) {
	requests := map[int]int{}
	for _, foreign := range []int{0, 600} {
		fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}, {id: 2, identifier: tenantB}}}
		for i := range foreign {
			fake.conversations = append(fake.conversations, conversationFor(int64(1000+i), 2, tenantB, "the player shows an error"))
		}
		fake.conversations = append(fake.conversations, conversationFor(7, 1, tenantA, "my player shows an error"))
		s := newAccessServer(t, fake)

		resp, err := s.SearchConversations(callerContext("jwt", tenantA), &deckhandpb.SearchConversationsRequest{TenantId: tenantA, Query: "Player"})
		if err != nil {
			t.Fatal(err)
		}
		if got := conversationIDs(resp.GetConversations()); !slices.Equal(got, []string{"7"}) {
			t.Errorf("with %d foreign matches the search returned %v, want the caller's conversation 7", foreign, got)
		}
		if fake.unscoped != 0 {
			t.Errorf("with %d foreign matches the search ran %d queries over every customer's conversations", foreign, fake.unscoped)
		}
		requests[foreign] = len(fake.requests)
	}
	if requests[0] != requests[600] {
		t.Errorf("the search made %d upstream requests without foreign matches and %d with them", requests[0], requests[600])
	}
}

func TestSearchFindsAllOfTheCallersConversations(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}, {id: 2, identifier: tenantB}}}
	want := map[string]bool{}
	add := func(conv fakeConversation, matches bool) {
		fake.conversations = append(fake.conversations, conv)
		if matches {
			want[strconv.FormatInt(conv.id, 10)] = true
		}
	}
	for i := range 60 {
		add(conversationFor(int64(100+i), 1, tenantA, "stream drops"), true)
	}
	// Known by its contact only.
	add(fakeConversation{id: 200, contact: 1, messages: []fakeMessage{{id: 1, content: "stream drops"}}}, true)
	// Recorded for the caller under a contact that is not the caller's, with the
	// match far from the newest message.
	older := conversationFor(300, 3, tenantA, "Stream drops")
	for i := range 45 {
		older.messages = append(older.messages, fakeMessage{id: int64(40000 + i), content: "reply"})
	}
	add(older, true)
	add(conversationFor(301, 3, tenantA, "something else"), false)
	note := conversationFor(302, 3, tenantA, "something else")
	note.messages = append(note.messages, fakeMessage{id: 50000, content: "stream drops", private: true})
	add(note, false)
	// Recorded for another customer under the caller's contact.
	add(conversationFor(400, 1, tenantB, "stream drops"), false)

	s := newAccessServer(t, fake)
	got := map[string]bool{}
	for page := int32(1); page <= 10; page++ {
		resp, err := s.SearchConversations(callerContext("jwt", tenantA), &deckhandpb.SearchConversationsRequest{Query: "stream drops", Page: page, PerPage: 25})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range conversationIDs(resp.GetConversations()) {
			if got[id] {
				t.Errorf("conversation %s is on more than one page", id)
			}
			got[id] = true
		}
	}
	for id := range want {
		if !got[id] {
			t.Errorf("conversation %s was not found", id)
		}
	}
	for id := range got {
		if !want[id] {
			t.Errorf("conversation %s was returned but does not match or belongs to another customer", id)
		}
	}
}

func TestSearchWithoutContactFindsRecordedConversations(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 3, identifier: "former"}}}
	fake.conversations = append(fake.conversations, conversationFor(300, 3, tenantA, "stream drops"))
	s := newAccessServer(t, fake)
	resp, err := s.SearchConversations(callerContext("jwt", tenantA), &deckhandpb.SearchConversationsRequest{Query: "stream"})
	if err != nil {
		t.Fatal(err)
	}
	if got := conversationIDs(resp.GetConversations()); !slices.Equal(got, []string{"300"}) {
		t.Fatalf("search returned %v, want conversation 300", got)
	}
}

func TestSearchWithoutTenantAttributeDefinitionUsesTheContact(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}}, attributeGone: true}
	fake.conversations = append(fake.conversations, conversationFor(7, 1, tenantA, "stream drops"))
	s := newAccessServer(t, fake)
	resp, err := s.SearchConversations(callerContext("jwt", tenantA), &deckhandpb.SearchConversationsRequest{Query: "stream"})
	if err != nil {
		t.Fatal(err)
	}
	if got := conversationIDs(resp.GetConversations()); !slices.Equal(got, []string{"7"}) {
		t.Fatalf("search returned %v, want conversation 7", got)
	}
}

func TestListConversationsLeavesOutOtherCustomers(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}}}
	fake.conversations = append(fake.conversations,
		conversationFor(7, 1, tenantA, "mine"), conversationFor(8, 1, tenantB, "not mine"))
	s := newAccessServer(t, fake)
	resp, err := s.ListConversations(callerContext("jwt", tenantA), &deckhandpb.ListConversationsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := conversationIDs(resp.GetConversations()); !slices.Equal(got, []string{"7"}) || resp.GetTotalCount() != 1 {
		t.Fatalf("list returned %v (total %d), want only conversation 7", got, resp.GetTotalCount())
	}
}

// Chatwoot lists only a contact's 20 most recent conversations.
func TestListReturnsEveryConversationOfTheCaller(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}, {id: 2, identifier: tenantB}}}
	want := map[string]bool{}
	for id := int64(100); id < 160; id++ {
		contact := int64(1)
		if id%10 == 0 {
			contact = 2
		}
		conv := conversationFor(id, contact, tenantA, "mine")
		conv.messages[0].at = 1000 + id
		if id%10 == 1 {
			conv.attrs = nil
		}
		fake.conversations = append(fake.conversations, conv)
		want[strconv.FormatInt(id, 10)] = true
	}
	fake.conversations = append(fake.conversations, conversationFor(900, 1, tenantB, "not mine"), conversationFor(901, 2, tenantB, "not mine"))
	s := newAccessServer(t, fake)
	resp, err := s.ListConversations(callerContext("jwt", tenantA), &deckhandpb.ListConversationsRequest{PerPage: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := conversationIDs(resp.GetConversations())
	for _, id := range got {
		if !want[id] {
			t.Errorf("the list holds conversation %s twice or of another customer", id)
		}
		delete(want, id)
	}
	if len(want) != 0 || resp.GetTotalCount() != 60 {
		t.Fatalf("the list holds %d conversations with total %d and lacks %d of 60", len(got), resp.GetTotalCount(), len(want))
	}
	if got[0] != "159" || got[len(got)-1] != "100" {
		t.Errorf("the list runs from %s to %s, want 159 to 100", got[0], got[len(got)-1])
	}
}

func TestSharedEmailDoesNotMoveAnotherCustomersContact(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA, email: "billing@example.test"}}}
	s := newAccessServer(t, fake)
	contact, err := s.chatwoot.FindOrCreateContact(context.Background(), tenantB, "B", "billing@example.test")
	if err != nil {
		t.Fatal(err)
	}
	if contact.ID == 1 || contact.Identifier != tenantB {
		t.Errorf("the second customer got contact %d with identifier %q, want one of its own", contact.ID, contact.Identifier)
	}
	if fake.contacts[0].identifier != tenantA {
		t.Errorf("the first customer's contact now identifies %q", fake.contacts[0].identifier)
	}
}

func TestUnknownAndForeignConversationsAnswerAlike(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}, {id: 2, identifier: tenantB}, {id: 4}}}
	fake.conversations = append(fake.conversations,
		conversationFor(7, 1, tenantA, "mine"),
		conversationFor(8, 2, tenantB, "foreign by attribute"),
		fakeConversation{id: 9, contact: 2, messages: []fakeMessage{{id: 1, content: "foreign by contact"}}},
		fakeConversation{id: 10, contact: 4, messages: []fakeMessage{{id: 2, content: "no customer recorded"}}})
	s := newAccessServer(t, fake)
	methods := map[string]func(context.Context, string) error{
		"GetConversation": func(ctx context.Context, id string) error {
			_, err := s.GetConversation(ctx, &deckhandpb.GetConversationRequest{ConversationId: id})
			return err
		},
		"ListMessages": func(ctx context.Context, id string) error {
			_, err := s.ListMessages(ctx, &deckhandpb.ListMessagesRequest{ConversationId: id})
			return err
		},
		"SendMessage": func(ctx context.Context, id string) error {
			_, err := s.SendMessage(ctx, &deckhandpb.SendMessageRequest{ConversationId: id, Content: "hello"})
			return err
		},
	}
	for name, call := range methods {
		ctx := callerContext("jwt", tenantA)
		if err := call(ctx, "7"); err != nil {
			t.Errorf("%s on the caller's own conversation: %v", name, err)
		}
		unknown := call(ctx, "424242")
		if status.Code(unknown) != codes.NotFound {
			t.Errorf("%s on an unknown conversation: %v", name, unknown)
		}
		for _, id := range []string{"8", "9", "10"} {
			if foreign := call(ctx, id); foreign == nil || foreign.Error() != unknown.Error() {
				t.Errorf("%s answers conversation %s with %v and an unknown one with %v", name, id, foreign, unknown)
			}
		}
		noTenant := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
		if known, missing := call(noTenant, "8"), call(noTenant, "424242"); known == nil || known.Error() != missing.Error() {
			t.Errorf("%s without a customer answers %v for a known conversation and %v for an unknown one", name, known, missing)
		}
	}
	fake.contactsDown = true
	if err := methods["GetConversation"](callerContext("jwt", tenantA), "10"); status.Code(err) != codes.Internal {
		t.Errorf("an upstream outage during the ownership check answered %v, want Internal", err)
	}
}

func TestTokenCallersActOnlyForTheirOwnCustomer(t *testing.T) {
	fake := &fakeChatwoot{contacts: []fakeContact{{id: 1, identifier: tenantA}, {id: 2, identifier: tenantB}}}
	fake.conversations = append(fake.conversations, conversationFor(7, 1, tenantA, "hello"), conversationFor(8, 2, tenantB, "hello"))
	s := newAccessServer(t, fake)
	methods := map[string]func(context.Context, string) ([]string, error){
		"ListConversations": func(ctx context.Context, tenantID string) ([]string, error) {
			resp, err := s.ListConversations(ctx, &deckhandpb.ListConversationsRequest{TenantId: tenantID})
			return conversationIDs(resp.GetConversations()), err
		},
		"SearchConversations": func(ctx context.Context, tenantID string) ([]string, error) {
			resp, err := s.SearchConversations(ctx, &deckhandpb.SearchConversationsRequest{TenantId: tenantID, Query: "hello"})
			return conversationIDs(resp.GetConversations()), err
		},
	}
	for name, call := range methods {
		for _, authType := range []string{"jwt", "api_token", "wallet"} {
			fake.requests = nil
			if got, err := call(callerContext(authType, tenantA), tenantB); status.Code(err) != codes.PermissionDenied || len(got) != 0 {
				t.Errorf("%s with a %s of one customer and the ID of another: %v, %v, want PermissionDenied", name, authType, got, err)
			}
			if len(fake.requests) != 0 {
				t.Errorf("%s refused a %s after upstream requests %v", name, authType, fake.requests)
			}
			for _, requested := range []string{"", tenantA} {
				if got, err := call(callerContext(authType, tenantA), requested); err != nil || !slices.Equal(got, []string{"7"}) {
					t.Errorf("%s with a %s and customer %q in the request: %v, %v", name, authType, requested, got, err)
				}
			}
			if _, err := call(callerContext(authType, ""), tenantB); err == nil {
				t.Errorf("%s accepted a %s without a customer", name, authType)
			}
		}
		for _, metadataTenant := range []string{"", tenantA} {
			if got, err := call(callerContext("service", metadataTenant), tenantB); err != nil || !slices.Equal(got, []string{"8"}) {
				t.Errorf("%s from a service naming a customer: %v, %v, want conversation 8", name, got, err)
			}
		}
	}
}
