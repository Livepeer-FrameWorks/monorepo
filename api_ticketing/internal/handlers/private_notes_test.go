package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster/events"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type recordedEvents struct {
	quartermasterpb.UnimplementedServiceRegistryServiceServer
	count int
	last  []byte
}

func (r *recordedEvents) EnqueueServiceEvent(_ context.Context, req *quartermasterpb.EnqueueServiceEventRequest) (*quartermasterpb.EnqueueServiceEventResponse, error) {
	r.count++
	r.last = req.GetEvent()
	return &quartermasterpb.EnqueueServiceEventResponse{}, nil
}

func initWithEvents(t *testing.T, chatwootURL string) *recordedEvents {
	t.Helper()
	recorded := &recordedEvents{}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	quartermasterpb.RegisterServiceRegistryServiceServer(server, recorded)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	counter := func(name string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name}, labels)
	}
	previous := deps
	t.Cleanup(func() { deps = previous })
	Init(Dependencies{
		Logger: logger, QuartermasterEvents: events.New(conn), ChatwootBaseURL: chatwootURL, ChatwootToken: "token",
		Metrics: &Metrics{
			WebhooksReceived: counter("received", "event"), EnrichmentCalls: counter("enrichment", "service", "status"),
			ChatwootAPICalls: counter("calls", "operation", "status"), MessagesSent: counter("sent", "status"),
		},
	})
	return recorded
}

func postWebhook(t *testing.T, body string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/chatwoot", strings.NewReader(body))
	HandleChatwootWebhook(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("webhook answered %d: %s", recorder.Code, recorder.Body)
	}
}

// A live event names the message and its time, so a private note publishes
// none, whether it is added, edited or deleted.
func TestPrivateNotesPublishNoLiveEvent(t *testing.T) {
	for _, event := range []string{"message_created", "message_updated"} {
		for private, want := range map[string]int{"true": 0, "false": 1} {
			recorded := initWithEvents(t, "")
			postWebhook(t, `{"event":"`+event+`","id":5,"message_type":"outgoing","private":`+private+`,"content":"text",
				"conversation":{"id":7,"custom_attributes":{"tenant_id":"tenant-a"}}}`)
			if recorded.count != want {
				t.Errorf("%s with private=%s published %d live events, want %d", event, private, recorded.count, want)
			}
		}
	}
}

// Chatwoot counts incoming messages as unread, private ones too, so the note
// with customer context is not one.
func TestContextNoteIsNotAnUnreadMessage(t *testing.T) {
	var sent struct {
		MessageType string `json:"message_type"`
		Private     bool   `json:"private"`
	}
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer inbox.Close()
	initWithEvents(t, inbox.URL)
	postWebhook(t, `{"event":"conversation_created","id":7,"custom_attributes":{"tenant_id":"tenant-a"}}`)
	if !sent.Private || sent.MessageType != "outgoing" {
		t.Fatalf("context note sent as %q private=%t, want a private outgoing message", sent.MessageType, sent.Private)
	}
}
