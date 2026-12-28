package handlers

import (
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
)

// The cluster owner's events name the account whose stream they are about.
func TestEventsAboutStreamsOfErasedAccountsAreNotStored(t *testing.T) {
	owner, erased, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	stream := uuid.NewString()
	for name, tc := range map[string]struct {
		stream string
		rows   int
	}{
		"another account": {stream: other, rows: 1},
		"erased":          {stream: erased},
	} {
		conn := newFakeClickhouseConn()
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		h.SkipErasedStreams(func(tenant string) bool { return tenant == erased })
		event := func(kind string, payload *ipcpb.MistTrigger) kafka.AnalyticsEvent {
			return kafka.AnalyticsEvent{EventID: uuid.NewString(), EventType: kind, TenantID: owner, Timestamp: time.Unix(1710000000, 0), Data: mustMistTriggerData(t, payload)}
		}
		federation := h.processFederationEvent(t.Context(), event("federation_event", &ipcpb.MistTrigger{TriggerPayload: &ipcpb.MistTrigger_FederationEventData{
			FederationEventData: &ipcpb.FederationEventData{StreamTenantId: &tc.stream, LocalCluster: "a"},
		}}))
		routing := h.processLoadBalancing(t.Context(), event("load_balancing", &ipcpb.MistTrigger{TriggerPayload: &ipcpb.MistTrigger_LoadBalancingData{
			LoadBalancingData: &ipcpb.LoadBalancingData{StreamId: &stream, StreamTenantId: &tc.stream, Status: "success"},
		}}))
		for table, err := range map[string]error{"federation_events": federation, "routing_decisions": routing} {
			if err != nil {
				t.Errorf("%s, %s: %v", name, table, err)
			}
			rows := 0
			if batch := conn.batches[table]; batch != nil {
				rows = len(batch.rows)
			}
			if rows != tc.rows {
				t.Errorf("%s: %s has %d rows, want %d", name, table, rows, tc.rows)
			}
		}
	}
}
