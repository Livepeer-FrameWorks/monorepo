package grpc

import (
	"context"
	"strings"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"
)

func TestSendServiceEventAcceptsPlatformScopedClusterEventWithoutTenant(t *testing.T) {
	producer := &fakeProducer{}
	server := newTestServer(producer)

	event := &ipcpb.ServiceEvent{
		EventId:      "event-platform-cluster",
		EventType:    "cluster_created",
		Source:       "quartermaster",
		ResourceType: "cluster",
		ResourceId:   "edge-eu",
		Payload:      &ipcpb.ServiceEvent_ClusterEvent{ClusterEvent: &ipcpb.ClusterEvent{ClusterId: "edge-eu"}},
	}
	if _, err := server.SendServiceEvent(context.Background(), event); err != nil {
		t.Fatalf("platform-scoped cluster event rejected: %v", err)
	}
	if len(producer.produceCalls) != 1 {
		t.Fatalf("expected 1 kafka message, got %d", len(producer.produceCalls))
	}
}

// Bridge's auth failure batch names no tenant and must reach Kafka with its
// aggregates.
func TestSendServiceEventPublishesTenantlessAuthFailureBatch(t *testing.T) {
	producer := &fakeProducer{}
	server := newTestServer(producer)
	event := &ipcpb.ServiceEvent{
		EventId: "0193a6b4-8f00-7000-8000-000000000002", EventType: serviceevents.APIAuthFailureBatch, Source: "bridge",
		Payload: &ipcpb.ServiceEvent_ApiAuthFailureBatch{ApiAuthFailureBatch: &ipcpb.APIAuthFailureBatch{
			SourceNode: "bridge-1",
			Aggregates: []*ipcpb.APIAuthFailureAggregate{{IpPrefix: "203.0.113.0/24", Surface: "/auth/login", Reason: "invalid_credential", Count: 3}},
		}},
	}
	if _, err := server.SendServiceEvent(context.Background(), event); err != nil {
		t.Fatalf("auth failure batch rejected: %v", err)
	}
	if len(producer.produceCalls) != 1 || !strings.Contains(string(producer.produceCalls[0].value), `"ip_prefix":"203.0.113.0/24"`) {
		t.Fatalf("published %d records without the aggregate payload", len(producer.produceCalls))
	}
}

// Foghorn's refused-publish batch names no envelope tenant and must reach
// Kafka with its aggregates, including a tenant named inside one.
func TestSendServiceEventPublishesTenantlessIngestRefusalBatch(t *testing.T) {
	producer := &fakeProducer{}
	server := newTestServer(producer)
	event := &ipcpb.ServiceEvent{
		EventId: "0193a6b4-8f00-7000-8000-000000000003", EventType: serviceevents.IngestRefusalBatch, Source: "foghorn",
		Payload: &ipcpb.ServiceEvent_IngestRefusalBatch{IngestRefusalBatch: &ipcpb.IngestRefusalBatch{
			SourceNode: "foghorn-1",
			Aggregates: []*ipcpb.IngestRefusalAggregate{{IpPrefix: "198.51.100.0/24", Protocol: "RTMP", Reason: "duplicate_ingest",
				TenantId: "5eed0005-7a11-4e5e-8001-5eed0000000a", Count: 2}},
		}},
	}
	if _, err := server.SendServiceEvent(context.Background(), event); err != nil {
		t.Fatalf("ingest refusal batch rejected: %v", err)
	}
	if len(producer.produceCalls) != 1 {
		t.Fatalf("published %d records, want 1", len(producer.produceCalls))
	}
	value := string(producer.produceCalls[0].value)
	if !strings.Contains(value, `"ip_prefix":"198.51.100.0/24"`) || !strings.Contains(value, `"tenant_id":"5eed0005-7a11-4e5e-8001-5eed0000000a"`) {
		t.Fatalf("published record without the aggregate payload: %s", value)
	}
}

func TestSendServiceEventAcceptsPayloadFreeStewardActivity(t *testing.T) {
	producer := &fakeProducer{}
	server := newTestServer(producer)

	event := &ipcpb.ServiceEvent{
		EventId:      "event-contact",
		EventType:    serviceevents.MarketingContactDelivered,
		Source:       "steward",
		ResourceType: "marketing",
	}
	if _, err := server.SendServiceEvent(context.Background(), event); err != nil {
		t.Fatalf("platform-scoped Steward activity rejected: %v", err)
	}
	if len(producer.produceCalls) != 1 {
		t.Fatalf("expected 1 Kafka message, got %d", len(producer.produceCalls))
	}
	if got := string(producer.produceCalls[0].value); got == "" || stringContainsAny(got, "email", "message", "ip") {
		t.Fatalf("unexpected Steward event payload: %s", got)
	}
}

func stringContainsAny(value string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(value, needle) {
			return true
		}
	}
	return false
}

func TestSendServiceEventRejectsTenantlessTenantScopedClusterEvent(t *testing.T) {
	producer := &fakeProducer{}
	server := newTestServer(producer)

	event := &ipcpb.ServiceEvent{
		EventId:   "event-invite",
		EventType: "cluster_invite_created",
		Source:    "quartermaster",
		Payload:   &ipcpb.ServiceEvent_ClusterEvent{ClusterEvent: &ipcpb.ClusterEvent{ClusterId: "edge-eu"}},
	}
	if _, err := server.SendServiceEvent(context.Background(), event); err == nil {
		t.Fatal("expected tenantless cluster_invite_created to be rejected")
	}
	if len(producer.produceCalls) != 0 {
		t.Fatalf("expected no kafka messages, got %d", len(producer.produceCalls))
	}
}
