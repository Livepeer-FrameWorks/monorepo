package email

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeJMAP answers like RFC 8620 and 8621 describe: the session resource,
// Email/query, Email/get and Email/set.
type fakeJMAP struct {
	messages []jmapMessage
	status   int    // answer of every API call
	method   string // method that fails with a JMAP error
	refuse   string // reason for which no message is destroyed
	vanish   bool   // messages are gone before they are destroyed
	hang     bool
}

func (f *fakeJMAP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/session" {
		fmt.Fprint(w, `{"apiUrl":"/api","primaryAccounts":{"urn:ietf:params:jmap:mail":"u1"}}`)
		return
	}
	if f.hang {
		time.Sleep(300 * time.Millisecond)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		fmt.Fprint(w, `{"type":"urn:ietf:params:jmap:error:limit","limit":"maxConcurrentRequests"}`)
		return
	}
	var request struct {
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	var method string
	var arguments struct {
		Position int      `json:"position"`
		Limit    int      `json:"limit"`
		IDs      []string `json:"ids"`
		Destroy  []string `json:"destroy"`
		Filter   struct {
			Conditions []struct {
				To string `json:"to"`
			} `json:"conditions"`
		} `json:"filter"`
	}
	_ = json.Unmarshal(request.MethodCalls[0][0], &method)
	_ = json.Unmarshal(request.MethodCalls[0][1], &arguments)
	answer := map[string]any{}
	switch method {
	case f.method:
		method, answer = "error", map[string]any{"type": "serverUnavailable"}
	case "Email/query":
		var ids []string
		for _, message := range f.messages {
			for _, a := range append(slices.Clone(message.To), message.ReplyTo...) {
				if strings.Contains(strings.ToLower(a.Email), arguments.Filter.Conditions[0].To) {
					ids = append(ids, message.ID)
					break
				}
			}
		}
		start := min(arguments.Position, len(ids))
		answer["ids"] = ids[start:min(start+arguments.Limit, len(ids))]
	case "Email/get":
		var list []jmapMessage
		for _, message := range f.messages {
			if slices.Contains(arguments.IDs, message.ID) {
				list = append(list, message)
			}
		}
		answer["list"] = list
	case "Email/set":
		destroyed, not := []string{}, map[string]any{}
		for _, id := range arguments.Destroy {
			if f.refuse != "" {
				not[id] = map[string]string{"type": f.refuse}
				continue
			}
			f.messages = slices.DeleteFunc(f.messages, func(m jmapMessage) bool { return m.ID == id })
			if f.vanish {
				not[id] = map[string]string{"type": "notFound"}
				continue
			}
			destroyed = append(destroyed, id)
		}
		answer["destroyed"], answer["notDestroyed"] = destroyed, not
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{method, answer, "0"}}, "sessionState": "s"})
}

func newFakeMailbox(t *testing.T, fake *fakeJMAP) *Mailbox {
	t.Helper()
	server := httptest.NewTLSServer(fake)
	t.Cleanup(server.Close)
	mailbox, err := NewMailbox(server.URL+"/session", "token")
	if err != nil {
		t.Fatal(err)
	}
	mailbox.client = server.Client()
	mailbox.client.Timeout = 200 * time.Millisecond
	return mailbox
}

func at(address string) []jmapAddress { return []jmapAddress{{Email: address}} }

func filledMailbox() *fakeJMAP {
	fake := &fakeJMAP{messages: []jmapMessage{
		{ID: "other sender", From: at("friend@example.org"), To: at("a@example.com")},
		{ID: "longer address", From: at("no-reply@platform.test"), To: at("aa@example.com")},
		{ID: "contact form", From: at("contact@platform.test"), To: at("support@platform.test"), ReplyTo: at("A@example.com")},
	}}
	for i := range 250 {
		fake.messages = append(fake.messages, jmapMessage{ID: fmt.Sprint(i), From: at("no-reply@platform.test"), To: at("a@example.com")})
	}
	return fake
}

func TestDeleteSentDeletesOnlyThePlatformsMailToTheAddress(t *testing.T) {
	for name, vanish := range map[string]bool{"deleted": false, "deleted by somebody else": true} {
		t.Run(name, func(t *testing.T) {
			fake := filledMailbox()
			fake.vanish = vanish
			mailbox := newFakeMailbox(t, fake)
			deleted, err := mailbox.DeleteSent(t.Context(), "platform.test", "a@example.com")
			if err != nil || !vanish && deleted != 251 || len(fake.messages) != 2 {
				t.Fatalf("deleted %d, %v; left %d", deleted, err, len(fake.messages))
			}
			if deleted, err = mailbox.DeleteSent(t.Context(), "platform.test", "a@example.com"); err != nil || deleted != 0 {
				t.Fatalf("repeat deleted %d, %v", deleted, err)
			}
		})
	}
}

func TestDeleteSentDoesNotTakeAFailureForSuccess(t *testing.T) {
	for name, spoil := range map[string]func(*fakeJMAP){
		"rate limit":         func(f *fakeJMAP) { f.status = http.StatusTooManyRequests },
		"server error":       func(f *fakeJMAP) { f.status = http.StatusInternalServerError },
		"search unavailable": func(f *fakeJMAP) { f.method = "Email/query" },
		"deletion refused":   func(f *fakeJMAP) { f.refuse = "forbidden" },
		"timeout":            func(f *fakeJMAP) { f.hang = true },
	} {
		t.Run(name, func(t *testing.T) {
			fake := filledMailbox()
			spoil(fake)
			if _, err := newFakeMailbox(t, fake).DeleteSent(t.Context(), "platform.test", "a@example.com"); err == nil || strings.Contains(err.Error(), "a@example.com") {
				t.Fatalf("err = %v, want a failure without the address", err)
			}
		})
	}
}

func TestNewMailboxRefusesAnUnprotectedSession(t *testing.T) {
	if _, err := NewMailbox("http://mail.example.com/session", "token"); err == nil {
		t.Fatal("the token would travel unprotected")
	}
}
