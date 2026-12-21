package handlers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"frameworks/api_analytics_ingest/internal/database/periscopeingestdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/google/uuid"
)

// processAuthorizationDenialBatch writes Bridge's refused API operations to
// authorization_denials. The batch is platform telemetry and never reaches a
// tenant's audit log.
func (h *AnalyticsHandler) processAuthorizationDenialBatch(ctx context.Context, event kafka.ServiceEvent) error {
	const handler = "authorization_denial_batch"
	outcome := func(result string) {
		if h.metrics != nil {
			h.metrics.HandlerWrites.WithLabelValues(handler, result).Inc()
		}
	}
	batchID, err := uuid.Parse(strings.TrimSpace(event.EventID))
	if err != nil {
		return fmt.Errorf("%s service event missing stable event_id", handler)
	}
	outcome("attempt")
	sourceNode, region := getStringFromMap(event.Data, "source_node"), serviceEnvelopeColumns(event).sourceRegion

	batch, err := periscopeingestdb.PrepareAuthorizationDenial(ctx, h.clickhouse)
	if err != nil {
		outcome("error")
		return err
	}
	defer batch.Close()

	at := func(item map[string]interface{}, key string) time.Time {
		if ms := getUint64FromMap(item, key); ms > 0 {
			return time.UnixMilli(int64(ms))
		}
		return event.Timestamp
	}
	rows := 0
	for index, item := range objectList(event.Data, "denials") {
		eventID, tenantID := parseUUID(getStringFromMap(item, "event_id")), parseUUID(getStringFromMap(item, "tenant_id"))
		action, result := getStringFromMap(item, "action"), getStringFromMap(item, "result")
		if eventID == uuid.Nil || tenantID == uuid.Nil || action == "" || result == "" {
			continue
		}
		if err := batch.Append(periscopeingestdb.AuthorizationDenialRow{
			Timestamp: at(item, "occurred_at_ms"), EventID: eventID, TenantID: tenantID,
			PrincipalType: getStringFromMap(item, "principal_type"), PrincipalRef: getStringFromMap(item, "principal_ref"),
			Action: action, Result: result,
			TargetClass: getStringFromMap(item, "target_class"), TargetRef: getStringFromMap(item, "target_ref"),
			SourceNode: sourceNode, SourceRegion: region, SourceEventID: fmt.Sprintf("%s:%d", event.EventID, index),
		}); err != nil {
			outcome("error")
			return fmt.Errorf("%s append: %w", handler, err)
		}
		rows++
	}
	for index, item := range objectList(event.Data, "dropped") {
		tenantID, count := parseUUID(getStringFromMap(item, "tenant_id")), uint32(getUint64FromMap(item, "count"))
		if tenantID == uuid.Nil || count == 0 {
			continue
		}
		sourceEventID := fmt.Sprintf("%s:dropped:%d", event.EventID, index)
		if err := batch.Append(periscopeingestdb.AuthorizationDenialRow{
			// A mirrored copy of the batch derives the same row ID.
			Timestamp: at(item, "first_at_ms"), EventID: uuid.NewSHA1(batchID, []byte(sourceEventID)), TenantID: tenantID,
			DroppedCount: count, SourceNode: sourceNode, SourceRegion: region, SourceEventID: sourceEventID,
		}); err != nil {
			outcome("error")
			return fmt.Errorf("%s append: %w", handler, err)
		}
		rows++
	}
	if rows == 0 {
		outcome("skip")
		return nil
	}
	if err := batch.Send(); err != nil {
		outcome("error")
		return err
	}
	outcome("success")
	return nil
}

// objectList returns the objects of a list field; an element of another type
// is nil, so indexes match the producer's list.
func objectList(data map[string]interface{}, key string) []map[string]interface{} {
	list, ok := data[key].([]interface{})
	if !ok {
		return nil
	}
	objects := make([]map[string]interface{}, len(list))
	for i, raw := range list {
		if object, isObject := raw.(map[string]interface{}); isObject {
			objects[i] = object
		}
	}
	return objects
}
