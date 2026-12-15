package coordinator

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"frameworks/api_network_observer/internal/store"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/google/uuid"
)

func gatewayReport(t *testing.T, tenant, gateway string) kafka.Message {
	t.Helper()
	event := kafka.AnalyticsEvent{EventID: uuid.NewString(), EventType: "orchestrator_observer_report", Timestamp: time.Now().UTC(), Data: map[string]any{"producer_kind": "gateway", "cluster_owner_tenant_id": tenant, "network_id": "42161", "environment": "test", "gateway_id": gateway, "healthy": true}}
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return kafka.Message{Topic: "analytics_events", Value: raw}
}

// runGatewayPoll hands messages to the API the way the Kafka consumer hands
// it one poll batch.
func runGatewayPoll(t *testing.T, a *API, messages []kafka.Message) []kafka.Message {
	t.Helper()
	ctx := context.Background()
	flusher, batched := any(a).(kafka.BatchFlusher)
	if batched {
		ctx = flusher.BeginBatch(ctx)
	}
	for _, message := range messages {
		if err := a.Gateway(ctx, message); err != nil {
			t.Fatalf("gateway handler: %v", err)
		}
	}
	if !batched {
		return nil
	}
	failed, err := flusher.FlushBatch(ctx)
	if err != nil {
		t.Fatalf("flush: %v", err)
	}
	return failed
}

func eventIDs(t *testing.T, messages []kafka.Message) []string {
	t.Helper()
	var ids []string
	for _, m := range messages {
		var event kafka.AnalyticsEvent
		if err := json.Unmarshal(m.Value, &event); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, event.EventID)
	}
	return ids
}

func expectReceiptInsert(mock sqlmock.Sqlmock, ids []string) {
	mock.ExpectBegin()
	rows := sqlmock.NewRows([]string{"id"})
	for _, id := range ids {
		rows.AddRow(id)
	}
	mock.ExpectQuery("INSERT INTO network_observer.ingest_receipts").WillReturnRows(rows)
}

// Each record of a poll batch used to cost one serial database transaction,
// which capped the consumer at the database round trip rate; a poll batch is
// received in one transaction per gateway.
func TestGatewayPollBatchIsReceivedInOneTransactionPerGateway(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tenant := uuid.NewString()
	a := &API{Store: &store.Store{DB: db, TenantID: tenant}, Engine: Engine{Network: "42161", Environment: "test"}}
	messages := []kafka.Message{gatewayReport(t, tenant, "gw-a"), gatewayReport(t, tenant, "gw-b"), gatewayReport(t, tenant, "gw-a"), gatewayReport(t, tenant, "gw-a")}
	receipts := eventIDs(t, messages)
	for _, group := range [][]string{{receipts[0], receipts[2], receipts[3]}, {receipts[1]}} {
		expectReceiptInsert(mock, group)
		for range 2 {
			mock.ExpectQuery("INSERT INTO network_observer.inbox_limits").WillReturnRows(sqlmock.NewRows([]string{"observer_id"}).AddRow("x"))
		}
		mock.ExpectExec("INSERT INTO network_observer.observation_inbox").WillReturnResult(sqlmock.NewResult(0, int64(len(group))))
		mock.ExpectCommit()
	}
	if failed := runGatewayPoll(t, a, messages); len(failed) != 0 {
		t.Fatalf("failed records: %d", len(failed))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A full inbox fails the gateway's records so their partitions are fetched
// again after a backoff, as a failed handler call did.
func TestGatewayPollBatchFailsRecordsWhenInboxIsFull(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tenant := uuid.NewString()
	a := &API{Store: &store.Store{DB: db, TenantID: tenant}, Engine: Engine{Network: "42161", Environment: "test"}}
	if _, batched := any(a).(kafka.BatchFlusher); !batched {
		t.Fatal("the gateway handler does not batch poll records")
	}
	messages := []kafka.Message{gatewayReport(t, tenant, "gw-a"), gatewayReport(t, tenant, "gw-a")}
	expectReceiptInsert(mock, eventIDs(t, messages))
	mock.ExpectQuery("INSERT INTO network_observer.inbox_limits").WillReturnRows(sqlmock.NewRows([]string{"observer_id"}))
	mock.ExpectRollback()
	failed := runGatewayPoll(t, a, messages)
	if len(failed) != len(messages) {
		t.Fatalf("failed records = %d, want %d", len(failed), len(messages))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
