package chatwoot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

const erasedTenant = "8e1ecb9a-26d2-4c52-93bf-41e8ed9acdd1"

// erasureChatwoot answers like the documented Chatwoot API: contact search,
// conversation filter, and deletion of a contact or a conversation, with 15
// contacts and 25 conversations a page.
type erasureChatwoot struct {
	contacts      []Contact
	conversations []Conversation
	undefined     bool
	online        bool
	fail          int // status of every deletion
	hang          bool
	filterStatus  int
}

func page[T any](items []T, r *http.Request, size int) []T {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 {
		n = 1
	}
	return items[min((n-1)*size, len(items)):min(n*size, len(items))]
}

func (f *erasureChatwoot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/accounts/1/")
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodDelete {
		if f.hang {
			time.Sleep(300 * time.Millisecond)
			return
		}
		if f.fail != 0 {
			w.WriteHeader(f.fail)
			return
		}
		kind, raw, _ := strings.Cut(path, "/")
		id, _ := strconv.ParseInt(raw, 10, 64)
		if kind == "contacts" && f.online {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		before := len(f.contacts) + len(f.conversations)
		if kind == "contacts" {
			f.contacts = slices.DeleteFunc(f.contacts, func(c Contact) bool { return c.ID == id })
		} else {
			f.conversations = slices.DeleteFunc(f.conversations, func(c Conversation) bool { return c.ID == id })
		}
		if len(f.contacts)+len(f.conversations) == before {
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	switch path {
	case "contacts/search":
		var found []Contact
		for _, contact := range f.contacts {
			if q := r.URL.Query().Get("q"); strings.Contains(contact.Identifier, q) || strings.Contains(strings.ToLower(contact.Email), q) {
				found = append(found, contact)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"payload": page(found, r, 15)})
	case "conversations/filter":
		if f.filterStatus != 0 {
			w.WriteHeader(f.filterStatus)
			return
		}
		if f.undefined {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"payload": page(f.conversations, r, 25)})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newErasureChatwoot(t *testing.T, fake *erasureChatwoot) *Client {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client := NewClient(Config{BaseURL: server.URL, APIToken: "test", AccountID: 1, InboxID: 1})
	client.httpClient.Timeout = 100 * time.Millisecond
	return client
}

func filledChatwoot() *erasureChatwoot {
	fake := &erasureChatwoot{contacts: []Contact{
		{ID: 1, Identifier: erasedTenant, Email: "owner@example.com"},
		{ID: 2, Email: "Owner@example.com"},
		{ID: 3, Email: "co-owner@example.com"},
		{ID: 4, Identifier: "another tenant", Email: "owner@example.com"},
	}}
	for i := range 20 {
		fake.contacts = append([]Contact{{ID: int64(100 + i), Email: fmt.Sprintf("%downer@example.com", i)}}, fake.contacts...)
	}
	for i := range 30 {
		fake.conversations = append(fake.conversations, Conversation{ID: int64(i + 1), CustomAttributes: map[string]string{"tenant_id": erasedTenant}})
	}
	return fake
}

func TestEraseTenantDeletesItsContactsAndConversations(t *testing.T) {
	fake := filledChatwoot()
	client := newErasureChatwoot(t, fake)
	request := erasureserver.OutsideRequest{TenantID: erasedTenant, Emails: []string{"owner@example.com"}}
	got, err := client.EraseTenant(t.Context(), request)
	if err != nil || got.Deleted != 32 || len(got.Waiting) != 2 {
		t.Fatalf("result = %+v, %v", got, err)
	}
	if len(fake.conversations) != 0 || len(fake.contacts) != 22 {
		t.Fatalf("left %d conversations and %d contacts; other people's contacts must stay", len(fake.conversations), len(fake.contacts))
	}
	if len(got.Unconfirmed) != 1 {
		t.Fatalf("unconfirmed = %v, want the contact of another tenant", got.Unconfirmed)
	}
	if got, err = client.EraseTenant(t.Context(), request); err != nil || got.Deleted != 0 || len(got.Waiting) != 0 {
		t.Fatalf("repeat = %+v, %v", got, err)
	}
}

func TestEraseTenantWaitsForAContactThatIsOnline(t *testing.T) {
	fake := &erasureChatwoot{contacts: []Contact{{ID: 1, Identifier: erasedTenant}}, online: true}
	got, err := newErasureChatwoot(t, fake).EraseTenant(t.Context(), erasureserver.OutsideRequest{TenantID: erasedTenant})
	if err != nil || got.Deleted != 0 || len(got.Waiting) != 1 {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestEraseTenantNamesWhatChatwootCannotFind(t *testing.T) {
	got, err := newErasureChatwoot(t, &erasureChatwoot{undefined: true}).EraseTenant(t.Context(), erasureserver.OutsideRequest{TenantID: erasedTenant})
	if err != nil || len(got.Waiting) != 0 || len(got.Unconfirmed) != 1 {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestEraseTenantDoesNotTakeAFailureForSuccess(t *testing.T) {
	for name, spoil := range map[string]func(*erasureChatwoot){
		"rate limit":       func(f *erasureChatwoot) { f.fail = http.StatusTooManyRequests },
		"server error":     func(f *erasureChatwoot) { f.fail = http.StatusInternalServerError },
		"token refused":    func(f *erasureChatwoot) { f.fail = http.StatusUnauthorized },
		"timeout":          func(f *erasureChatwoot) { f.hang = true },
		"filter is failed": func(f *erasureChatwoot) { f.filterStatus = http.StatusBadGateway },
	} {
		t.Run(name, func(t *testing.T) {
			fake := filledChatwoot()
			spoil(fake)
			_, err := newErasureChatwoot(t, fake).EraseTenant(t.Context(), erasureserver.OutsideRequest{TenantID: erasedTenant, Emails: []string{"owner@example.com"}})
			if err == nil || strings.Contains(err.Error(), "owner") {
				t.Fatalf("err = %v, want a failure without the address", err)
			}
		})
	}
}
