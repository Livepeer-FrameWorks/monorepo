package grpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_ticketing/internal/chatwoot"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
	"github.com/prometheus/client_golang/prometheus"
)

func TestSupportBudgetBoundsEachTenant(t *testing.T) {
	b, now := newSupportBudget(conversationsPerWindow), time.Now()
	for i := range conversationsPerWindow {
		if !b.take("tenant-a", now) {
			t.Fatalf("conversation %d refused", i+1)
		}
	}
	if b.take("tenant-a", now.Add(supportWindow-time.Second)) {
		t.Fatal("a conversation past the budget was allowed")
	}
	if !b.take("tenant-b", now) {
		t.Fatal("another tenant was refused")
	}
	if !b.take("tenant-a", now.Add(supportWindow)) {
		t.Fatal("the next window was refused")
	}
	if len(b.windows) != 1 {
		t.Fatalf("%d windows kept, want only the open one", len(b.windows))
	}
}

// Neither an over-long message nor one past the hourly budget reaches the
// support inbox, in a new conversation and in an open one.
func TestSupportRefusalsNeverReachTheInbox(t *testing.T) {
	calls := 0
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer inbox.Close()
	s := &Server{
		logger: logging.NewLogger(), chatwoot: chatwoot.NewClient(chatwoot.Config{BaseURL: inbox.URL}),
		metrics: &ServerMetrics{
			GRPCRequests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "requests"}, []string{"method", "status"}),
			GRPCDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "duration"}, []string{"method"}),
		},
		opened: newSupportBudget(0), sent: newSupportBudget(0),
	}
	ctx := context.WithValue(context.Background(), ctxkeys.KeyTenantID, "tenant-a")
	long := strings.Repeat("é", maxMessageRunes+1)
	create := func(message string) error {
		_, err := s.CreateConversation(ctx, &deckhandpb.CreateConversationRequest{InitialMessage: message})
		return err
	}
	send := func(message string) error {
		_, err := s.SendMessage(ctx, &deckhandpb.SendMessageRequest{ConversationId: "7", Content: message})
		return err
	}
	for name, tc := range map[string]struct {
		err  error
		want grpcutil.UsageRefusal
	}{
		"new conversation, too long":    {create(long), grpcutil.MessageTooLong},
		"new conversation, past budget": {create("hello"), grpcutil.SupportRateLimited},
		"reply, too long":               {send(long), grpcutil.MessageTooLong},
		"reply, past budget":            {send("hello"), grpcutil.SupportRateLimited},
	} {
		if got, _, _ := grpcutil.UsageRefusalState(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %s", name, tc.err, tc.want)
		}
	}
	if calls != 0 {
		t.Errorf("%d requests reached the inbox", calls)
	}
}

func TestBoundedAttributesCutsLongValues(t *testing.T) {
	got := boundedAttributes(map[string]string{"page_url": strings.Repeat("é", maxAttributeRunes+5), "other": "x"})
	if got["page_url"] != strings.Repeat("é", maxAttributeRunes) || got["other"] != "x" {
		t.Fatalf("attributes = %d bytes, %q", len(got["page_url"]), got["other"])
	}
}
