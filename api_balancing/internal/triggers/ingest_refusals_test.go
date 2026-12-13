package triggers

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/encoding/protojson"
)

type capturedServiceEvents struct {
	events []*ipcpb.ServiceEvent
}

func (c *capturedServiceEvents) send(event *ipcpb.ServiceEvent) error {
	c.events = append(c.events, event)
	return nil
}

func pushRewriteFrom(uuid, streamKey, host, connector string) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{
		NodeId: "edge-node-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{PushRewrite: &ipcpb.PushRewriteTrigger{
			Pid: 42, TriggerUuid: uuid, TriggerUnixMillis: 1,
			StreamName: streamKey, Hostname: host, ObservedConnector: connector,
		}},
	}
}

// A refused publish with a key that names no tenant is counted per publisher
// /24, protocol and reason in a platform-scoped batch that carries neither
// the stream key nor the publisher's address.
func TestRefusedPublishOfUnknownKeyIsCountedPerNetworkWithoutTenant(t *testing.T) {
	invalid := &commodorepb.ValidateStreamKeyResponse{
		Valid: false, Error: "invalid stream key",
		RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY,
	}
	commodoreClient, cleanup, _ := setupCommodoreClientWithStub(t, invalid, nil)
	t.Cleanup(cleanup)
	p := newTestProcessor(t)
	p.commodoreClient = commodoreClient
	sink := &capturedServiceEvents{}
	p.ingestRefusals = newIngestRefusalRecorder(sink.send, "foghorn-1", p.logger)

	for i, host := range []string{"203.0.113.9", "203.0.113.200"} {
		if _, abort, err := p.handlePushRewrite(pushRewriteFrom("guess-"+string(rune('a'+i)), "sk-guessed-secret", host, "RTMP")); err == nil || !abort {
			t.Fatalf("unknown key must be refused: abort=%v err=%v", abort, err)
		}
	}
	p.ingestRefusals.flush()

	if len(sink.events) != 1 {
		t.Fatalf("sent %d batches, want 1", len(sink.events))
	}
	event := sink.events[0]
	if event.GetEventType() != serviceevents.IngestRefusalBatch || event.GetTenantId() != "" || event.GetSource() != "foghorn" {
		t.Fatalf("event type=%q tenant=%q source=%q, want a platform-scoped ingest_refusal_batch from foghorn", event.GetEventType(), event.GetTenantId(), event.GetSource())
	}
	aggs := event.GetIngestRefusalBatch().GetAggregates()
	if len(aggs) != 1 {
		t.Fatalf("aggregates = %v, want one per network, protocol and reason", aggs)
	}
	if a := aggs[0]; a.GetIpPrefix() != "203.0.113.0/24" || a.GetProtocol() != "RTMP" || a.GetReason() != "invalid_stream_key" || a.GetTenantId() != "" || a.GetCount() != 2 {
		t.Fatalf("aggregate = %v", a)
	}
	encoded, err := protojson.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk-guessed-secret", "203.0.113.9", "203.0.113.200"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("batch carries %q: %s", secret, encoded)
		}
	}
}

// A refusal after the stream key validated names the key's tenant.
func TestRefusedPublishOfValidKeyIsAttributedToItsTenant(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(context.Background(), "edge-node-1", "edge-node-1:18090", "", "demo-media", nil)
	previousRegistry := control.StreamRegistryInstance
	control.SetStreamRegistry(control.NewStreamRegistry(nil, "demo-media", 0))
	t.Cleanup(func() { control.SetStreamRegistry(previousRegistry) })
	mock := installControlDBForTest(t)
	mock.ExpectQuery(`FROM foghorn\.ingest_sessions`).WillReturnError(sql.ErrNoRows)

	identity := &commodorepb.ValidateStreamKeyResponse{
		Valid: true, TenantId: "5eed0005-7a11-4e5e-8001-5eed0000000a", UserId: "user-1", StreamId: "stream-1", InternalName: "internal-1",
	}
	duplicate := &commodorepb.ValidateStreamKeyResponse{
		Valid: false, Error: "stream already has an active publisher",
		RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_DUPLICATE_INGEST,
	}
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, identity, nil)
	t.Cleanup(cleanup)
	stub.SetValidateResponseQueue(identity, duplicate)
	p := newTestProcessor(t)
	p.commodoreClient = commodoreClient
	sink := &capturedServiceEvents{}
	p.ingestRefusals = newIngestRefusalRecorder(sink.send, "foghorn-1", p.logger)

	if _, abort, err := p.handlePushRewrite(pushRewriteFrom("duplicate-race", "sk-demo", "2001:db8:1:2::7", "SRT")); err == nil || !abort {
		t.Fatalf("duplicate claim race must be refused: abort=%v err=%v", abort, err)
	}
	p.ingestRefusals.flush()

	if len(sink.events) != 1 {
		t.Fatalf("sent %d batches, want 1", len(sink.events))
	}
	aggs := sink.events[0].GetIngestRefusalBatch().GetAggregates()
	if len(aggs) != 1 {
		t.Fatalf("aggregates = %v", aggs)
	}
	if a := aggs[0]; a.GetIpPrefix() != "2001:db8:1::/48" || a.GetProtocol() != "SRT" || a.GetReason() != "duplicate_ingest" ||
		a.GetTenantId() != identity.GetTenantId() || a.GetCount() != 1 {
		t.Fatalf("aggregate = %v", a)
	}
}

// A batch whose send failed is retried on the next flush with its event ID.
func TestIngestRefusalBatchRetriesWithStableEventID(t *testing.T) {
	var attempts []*ipcpb.ServiceEvent
	fail := true
	r := newIngestRefusalRecorder(func(event *ipcpb.ServiceEvent) error {
		attempts = append(attempts, event)
		if fail {
			fail = false
			return context.DeadlineExceeded
		}
		return nil
	}, "foghorn-1", nil)
	r.Record("198.51.100.4", "RTMP", context.Canceled, "")
	r.flush()
	r.flush()
	if len(attempts) != 2 || attempts[0].GetEventId() == "" || attempts[0].GetEventId() != attempts[1].GetEventId() {
		t.Fatalf("attempts = %d, event IDs differ or are empty", len(attempts))
	}
	if a := attempts[1].GetIngestRefusalBatch().GetAggregates(); len(a) != 1 || a[0].GetReason() != "internal" {
		t.Fatalf("aggregates = %v", a)
	}
}

// A publish refused because the account is suspended feeds the abuse
// refusal counter that AbuseSuspendedPublisherRetrying alerts on; a mistyped
// key does not.
func TestSuspendedPublishRefusalFeedsAbuseCounter(t *testing.T) {
	suspended := &commodorepb.ValidateStreamKeyResponse{
		Valid: false, Error: "Tenant is suspended",
		RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED,
	}
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, suspended, nil)
	t.Cleanup(cleanup)
	stub.SetValidateResponseQueue(suspended, &commodorepb.ValidateStreamKeyResponse{
		Valid: false, Error: "invalid stream key", RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY,
	})
	p := newTestProcessor(t)
	p.commodoreClient = commodoreClient
	metrics := &abuse.Metrics{PublishRefusals: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "foghorn_abuse_publish_refusals_total"}, []string{"tenant_id", "reason"})}
	abuse.SetRefusalMetrics(metrics)
	t.Cleanup(func() { abuse.SetRefusalMetrics(nil) })

	for i := range 2 {
		if _, abort, err := p.handlePushRewrite(pushRewriteFrom("suspended-"+string(rune('a'+i)), "sk-suspended", "203.0.113.9", "RTMP")); err == nil || !abort {
			t.Fatalf("publish %d must be refused: abort=%v err=%v", i, abort, err)
		}
	}
	if got := testutil.ToFloat64(metrics.PublishRefusals.WithLabelValues("", "account_suspended")); got != 1 {
		t.Fatalf("account_suspended refusals = %v, want 1", got)
	}
	if got := testutil.CollectAndCount(metrics.PublishRefusals); got != 1 {
		t.Fatalf("refusal series = %d, want 1 (invalid keys are not abuse signals)", got)
	}
}
