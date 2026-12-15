package coordinator

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"frameworks/api_network_observer/internal/store"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func (a *API) Gateway(ctx context.Context, message kafka.Message) error {
	var event kafka.AnalyticsEvent
	if err := json.Unmarshal(message.Value, &event); err != nil {
		return err
	}
	if event.EventType != "orchestrator_discovery_observed" && event.EventType != "orchestrator_state_update" && event.EventType != "orchestrator_observer_report" {
		return nil
	}
	d := event.Data
	if d["producer_kind"] != "gateway" || fmt.Sprint(d["cluster_owner_tenant_id"]) != a.Store.TenantID || fmt.Sprint(d["network_id"]) != a.Engine.Network || fmt.Sprint(d["environment"]) != a.Engine.Environment {
		return nil
	}
	if _, err := uuid.Parse(event.EventID); err != nil {
		return err
	}
	id, ok := d["gateway_id"].(string)
	if !ok || id == "" || len(id) > 128 {
		return errors.New("invalid gateway identity")
	}
	sum := sha256.Sum256(message.Value)
	receipt := store.Receipt{ID: event.EventID, Digest: hex.EncodeToString(sum[:]), Observer: "gateway:" + id, Kind: "gateway", Payload: message.Value}
	if batch, ok := ctx.Value(gatewayBatchKey{}).(*gatewayBatch); ok {
		batch.add(message, receipt)
		return nil
	}
	return a.Store.Receive(ctx, receipt.ID, receipt.Digest, receipt.Observer, receipt.Kind, receipt.Payload)
}

type gatewayBatchKey struct{}

// gatewayBatch collects one Kafka poll batch's gateway receipts. The database
// sits a network round trip away and a receipt transaction takes several, so
// one transaction per record capped consumption at a few dozen records a
// second; the batch is received in one transaction per gateway instead.
type gatewayBatch struct {
	order    []string
	messages map[string][]kafka.Message
	receipts map[string][]store.Receipt
}

func (b *gatewayBatch) add(message kafka.Message, receipt store.Receipt) {
	if _, seen := b.receipts[receipt.Observer]; !seen {
		b.order = append(b.order, receipt.Observer)
	}
	b.messages[receipt.Observer] = append(b.messages[receipt.Observer], message)
	b.receipts[receipt.Observer] = append(b.receipts[receipt.Observer], receipt)
}

// BeginBatch implements kafka.BatchFlusher.
func (a *API) BeginBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, gatewayBatchKey{}, &gatewayBatch{messages: map[string][]kafka.Message{}, receipts: map[string][]store.Receipt{}})
}

// FlushBatch implements kafka.BatchFlusher. A record whose receipt was not
// stored is returned as failed, so its partition is fetched again from it
// after a backoff; receipts already stored deduplicate the redelivery.
func (a *API) FlushBatch(ctx context.Context) ([]kafka.Message, error) {
	batch, ok := ctx.Value(gatewayBatchKey{}).(*gatewayBatch)
	if !ok {
		return nil, nil
	}
	var failed []kafka.Message
	for _, observer := range batch.order {
		messages := batch.messages[observer]
		codes, err := a.Store.ReceiveMany(ctx, batch.receipts[observer])
		if err != nil {
			failed = append(failed, messages...)
			a.logReceiveFailure(observer, len(messages), err)
			continue
		}
		conflicts := 0
		for i, code := range codes {
			if code != "" {
				failed = append(failed, messages[i])
				conflicts++
			}
		}
		if conflicts > 0 {
			a.logReceiveFailure(observer, conflicts, store.ErrConflict)
		}
	}
	return failed, nil
}

func (a *API) logReceiveFailure(observer string, records int, err error) {
	if a.Logger == nil || errors.Is(err, context.Canceled) {
		return
	}
	a.Logger.WithError(err).WithFields(logging.Fields{"observer": observer, "records": records}).Error("Gateway observations not received; their partitions are fetched again from them")
}

// Process applies a fair group atomically with its outbox and final dispositions.
func (a *API) Process(ctx context.Context) error { _, err := a.ProcessBatch(ctx); return err }

func (a *API) ProcessBatch(ctx context.Context) (int, error) {
	count := 0
	err := a.Store.Update(ctx, func(s *store.State, tx *sql.Tx) error {
		items, err := a.Store.Pending(ctx, tx)
		if err != nil {
			return err
		}
		count = len(items)
		codes := make([]string, len(items))
		var events []encodedEvent
		now := time.Now().UTC()
		for i, item := range items {
			if item.Kind == "gateway" {
				var event kafka.AnalyticsEvent
				if json.Unmarshal(item.Payload, &event) != nil {
					codes[i] = "GATEWAY_PAYLOAD_INVALID"
					continue
				}
				if err := a.applyGateway(s, event); err != nil {
					codes[i] = rejectionCode(err)
				}
				continue
			}
			var b obs.Batch
			if json.Unmarshal(item.Payload, &b) != nil {
				codes[i] = "BATCH_INVALID"
				continue
			}
			view := *s
			view.Assignments = maps.Clone(s.Assignments)
			if err := a.resolveAssignments(&view, b, now); err != nil {
				codes[i] = rejectionCode(err)
				continue
			}
			if err := a.Engine.Validate(&view, b, now); err != nil {
				codes[i] = rejectionCode(err)
				continue
			}
			encoded, err := a.encodeBatch(&view, b)
			if err != nil {
				codes[i] = "TELEMETRY_INVALID"
				continue
			}
			// Page by expanded output before mutation; even an empty outbox
			// cannot accept an unbounded expansion of individually valid records.
			if len(events) > 0 && len(events)+len(encoded) > 4096 {
				items, codes = items[:i], codes[:i]
				count = i
				break
			}
			if err := a.Engine.Apply(&view, b, now); err != nil {
				return err
			}
			s.Assignments = view.Assignments
			events = append(events, encoded...)
		}
		if len(events) > 0 {
			var outboxCount int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM network_observer.telemetry_outbox WHERE tenant_id=$1", a.Store.TenantID).Scan(&outboxCount); err != nil {
				return err
			}
			if outboxCount+len(events) > 100000 {
				return errors.New("telemetry outbox capacity reached")
			}
			ids := make([]string, len(events))
			payloads := make(pq.ByteaArray, len(events))
			for i, event := range events {
				ids[i] = event.ID
				payloads[i] = event.Payload
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO network_observer.telemetry_outbox(tenant_id,id,payload)
			 SELECT $1,e.id,e.payload FROM unnest($2::uuid[],$3::bytea[]) e(id,payload) ON CONFLICT(tenant_id,id) DO NOTHING`, a.Store.TenantID, pq.Array(ids), payloads); err != nil {
				return err
			}
		}
		if err := a.Store.Complete(ctx, tx, items, codes); err != nil {
			return err
		}
		a.Engine.Schedule(s, now)
		return nil
	})
	return count, err
}
