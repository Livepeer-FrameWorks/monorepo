package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"frameworks/api_analytics_ingest/internal/database/periscopeingestdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

const maxRestreamSessionDuration = 90 * 24 * time.Hour

// Finalized-fact parser. Reads MistTrigger envelopes from the raw audit
// topic (republished by Decklog for the seven final/accounting trigger
// types — see api_firehose triggerTypesForRawJournal) and projects them
// into the per-meter *_final tables.
//
// The contract this file implements is in docs/architecture/meter-contracts.md:
//
//   - Append-only projections. Every parser pass writes a new row;
//     readers materialize via min/argMax on projection_version_ms.
//   - Stable source_event_id flows end-to-end and is the cross-pipeline
//     identity (also stamped on raw_mist_triggers).
//   - edge_received_at_ms = raw_mist_triggers.received_at_ms (Helmsman
//     WAL accept). billable_at_ms is derived on read, not stored.
//   - Pure replay is permitted and expected; material divergence beyond
//     per-meter epsilon must be recorded in projection_divergences before
//     the newer projection is accepted.

// triggerTypesWithFinalProjection is a subset of api_firehose
// triggerTypesForRawJournal (itself a subset of the durable-ack set
// gated by mist.IsDurableTriggerType). Keep in sync.
var triggerTypesWithFinalProjection = map[string]struct{}{
	"USER_END":                            {},
	"STREAM_END":                          {},
	"LIVEPEER_SEGMENT_COMPLETE":           {},
	"PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE": {},
	"RESTREAM_STATUS_FINAL":               {},
	// RECORDING_END and RECORDING_SEGMENT travel through the WAL for audit but
	// are not projected into final-fact tables because they do not drive a
	// rated meter. Raw PUSH_END is deliberately non-durable and non-rated;
	// only its fenced, sanitized RESTREAM_STATUS_FINAL projection is durable.
}

// projectFinalFact dispatches by trigger_type to the right *_final
// projector. Called from HandleRawMistTriggerMessage after the
// raw_mist_triggers audit row has been written.
//
// Returns nil on success or on a no-op (trigger type not in the
// projection set). Returns an error on write or correction-guardrail
// failures that should retry the Kafka message; JSON/proto parse errors
// are logged and swallowed because the audit row is already in
// raw_mist_triggers for forensic replay.
func (h *AnalyticsHandler) projectFinalFact(ctx context.Context, trigger *ipcpb.MistTrigger, sourceEventID string, edgeReceivedAtMS int64) error {
	if trigger == nil || sourceEventID == "" {
		return nil
	}
	triggerType := trigger.GetTriggerType()
	if _, ok := triggerTypesWithFinalProjection[triggerType]; !ok {
		return nil
	}

	projectionVersionMS := time.Now().UnixMilli()

	switch triggerType {
	case "USER_END":
		return h.projectViewerSessionFinal(ctx, trigger, sourceEventID, edgeReceivedAtMS, projectionVersionMS)
	case "STREAM_END":
		return h.projectStreamSessionFinal(ctx, trigger, sourceEventID, edgeReceivedAtMS, projectionVersionMS)
	case "LIVEPEER_SEGMENT_COMPLETE", "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE":
		return h.projectProcessingSegmentFinal(ctx, trigger, sourceEventID, edgeReceivedAtMS, projectionVersionMS)
	case "RESTREAM_STATUS_FINAL":
		return h.projectRestreamSessionFinal(ctx, trigger, sourceEventID, edgeReceivedAtMS, projectionVersionMS)
	}
	return nil
}

// projectViewerSessionFinal writes a viewer_sessions_final projection row.
// Multi-stream/connector/host sessions land with their per-element
// breakdown arrays preserved (stream_times / connector_times / host_times)
// so per-stream and marketplace attribution can split a single session.
func (h *AnalyticsHandler) projectViewerSessionFinal(ctx context.Context, trigger *ipcpb.MistTrigger, sourceEventID string, edgeReceivedAtMS, projectionVersionMS int64) error {
	vd := trigger.GetViewerDisconnect()
	if vd == nil {
		return nil
	}

	tenantID, ok := parseTenantID(trigger.GetTenantId())
	if !ok {
		// Tenant enrichment should have happened at Foghorn; reject
		// here to avoid polluting the final-fact table with unattributable rows.
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"trigger_type":    "USER_END",
		}).Warn("Skipping USER_END projection: missing or invalid tenant_id")
		return nil
	}

	nodeID := trigger.GetNodeId()
	sessionID := vd.GetSessionId()
	if sessionID == "" {
		return nil
	}

	clusterID := trigger.GetClusterId()
	streamID := uuid.Nil
	if sid, err := uuid.Parse(vd.GetStreamId()); err == nil {
		streamID = sid
	}

	duration := vd.GetDuration()
	if duration < 0 {
		duration = 0
	}
	secondsConnected := vd.GetSecondsConnected()
	if secondsConnected > 0 && duration == 0 {
		duration = int64(secondsConnected)
	}

	sourceEndedAtMS := edgeReceivedAtMS
	sourceStartedAtMS := sourceEndedAtMS - duration*1000
	if sourceStartedAtMS < 0 {
		sourceStartedAtMS = 0
	}
	payloadRaw, err := proto.Marshal(trigger)
	if err != nil {
		return fmt.Errorf("marshal USER_END payload: %w", err)
	}

	mistUpBytes := vd.GetUpBytes()
	if mistUpBytes < 0 {
		mistUpBytes = 0
	}
	mistDownBytes := vd.GetDownBytes()
	if mistDownBytes < 0 {
		mistDownBytes = 0
	}

	row := viewerSessionFinalRow{
		tenantID:        tenantID,
		nodeID:          nodeID,
		sessionID:       sessionID,
		sourceEventID:   sourceEventID,
		clusterID:       clusterID,
		originClusterID: trigger.GetOriginClusterId(),
		controlCellID:   trigger.GetControlCellId(),
		streamID:        streamID,
		// A viewer of non-live content keeps the source stream Foghorn named
		// next to the artifact; the artifact hash marks the view as not live.
		artifactHash:        mistTriggerArtifactHash(trigger),
		streamName:          vd.GetStreamName(),
		connector:           vd.GetConnector(),
		host:                vd.GetHost(),
		countryCode:         normalizeCountryCode(vd.GetCountryCode()),
		city:                vd.GetCity(),
		latitude:            vd.GetLatitude(),
		longitude:           vd.GetLongitude(),
		tags:                vd.GetTags(),
		durationSeconds:     uint32(min64(duration, int64(^uint32(0)))),
		uploadedBytes:       uint64(mistDownBytes),
		downloadedBytes:     uint64(mistUpBytes),
		secondsConnected:    secondsConnected,
		sourceStartedAtMS:   sourceStartedAtMS,
		sourceEndedAtMS:     sourceEndedAtMS,
		edgeReceivedAtMS:    edgeReceivedAtMS,
		projectionVersionMS: projectionVersionMS,
		closedReason:        "final",
		streamTimes:         sessionTimeSharesToTuples(vd.GetStreamTimes()),
		connectorTimes:      sessionTimeSharesToTuples(vd.GetConnectorTimes()),
		hostTimes:           sessionTimeSharesToTuples(vd.GetHostTimes()),
		payloadRaw:          payloadRaw,
	}

	repeat, divergenceErr := h.checkViewerSessionDivergence(ctx, row)
	if divergenceErr != nil {
		return fmt.Errorf("viewer_sessions_final divergence guardrail: %w", divergenceErr)
	}
	if repeat {
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"node_id":         nodeID,
			"session_id":      sessionID,
		}).Debug("Keeping the projected viewer session over a repeated USER_END with the same rated values")
		return nil
	}

	batch, err := periscopeingestdb.PrepareViewerSessionFinal(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("viewer_sessions_final prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.ViewerSessionFinalRow{
		TenantID: row.tenantID, NodeID: row.nodeID, SessionID: row.sessionID, SourceEventID: row.sourceEventID,
		ClusterID: row.clusterID, OriginClusterID: row.originClusterID, ControlCellID: row.controlCellID,
		StreamID: row.streamID, ArtifactHash: row.artifactHash, StreamName: row.streamName, Connector: row.connector, Host: row.host,
		CountryCode: row.countryCode, City: row.city, Latitude: row.latitude, Longitude: row.longitude, Tags: row.tags,
		DurationSeconds: row.durationSeconds, UploadedBytes: row.uploadedBytes, DownloadedBytes: row.downloadedBytes, SecondsConnected: row.secondsConnected,
		SourceStartedAtMS: row.sourceStartedAtMS, SourceEndedAtMS: row.sourceEndedAtMS, EdgeReceivedAtMS: row.edgeReceivedAtMS, ProjectionVersionMS: row.projectionVersionMS,
		ClosedReason: row.closedReason, StreamTimes: row.streamTimes, ConnectorTimes: row.connectorTimes, HostTimes: row.hostTimes, PayloadRaw: row.payloadRaw,
	}); err != nil {
		return fmt.Errorf("viewer_sessions_final append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("viewer_sessions_final send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("viewer_sessions_final", "inserted").Inc()
	}
	return nil
}

// projectRestreamSessionFinal records one destination delivery attempt. A
// restream consumes the same delivery minutes and egress as playback, but it
// stays separate from viewer_sessions_final so audience counts remain human.
func (h *AnalyticsHandler) projectRestreamSessionFinal(ctx context.Context, trigger *ipcpb.MistTrigger, sourceEventID string, edgeReceivedAtMS, projectionVersionMS int64) error {
	report := trigger.GetRestreamStatus()
	if report == nil {
		return nil
	}
	tenantID, tenantOK := parseTenantID(trigger.GetTenantId())
	if !tenantOK {
		h.logger.WithField("source_event_id", sourceEventID).Warn("Skipping restream projection: missing or invalid tenant_id")
		return nil
	}
	clusterID := strings.TrimSpace(trigger.GetClusterId())
	if clusterID == "" {
		clusterID = strings.TrimSpace(trigger.GetOriginClusterId())
	}

	payloadRaw, err := proto.Marshal(trigger)
	if err != nil {
		return fmt.Errorf("marshal RESTREAM_STATUS_FINAL payload: %w", err)
	}
	streamID, streamErr := uuid.Parse(report.GetStreamId())
	generationID, generationErr := uuid.Parse(report.GetSourceGeneration())
	targetID, targetErr := uuid.Parse(report.GetTargetId())
	identityValid := streamErr == nil && streamID != uuid.Nil && generationErr == nil && generationID != uuid.Nil && targetErr == nil && targetID != uuid.Nil
	reportEventID := strings.TrimSpace(report.GetSourceEventId())
	if reportEventID != "" && reportEventID != sourceEventID {
		identityValid = false
	}
	platform, _ := restream.NormalizePlatform(report.GetPlatform())
	if !identityValid {
		return h.projectRestreamSessionAnomalous(ctx, periscopeingestdb.RestreamSessionAnomalousRow{
			TenantID: tenantID, NodeID: trigger.GetNodeId(), SourceEventID: sourceEventID,
			ClusterID: clusterID, StreamID: streamID, SourceGeneration: generationID,
			TargetID: targetID, TargetRevision: report.GetTargetRevision(), Platform: platform,
			ObservedAtMS: edgeReceivedAtMS, Reason: "invalid_identity", Notes: "restream final fact has an invalid fenced identity",
			ProjectionVersionMS: projectionVersionMS, PayloadRaw: payloadRaw,
		})
	}
	if report.GetState() != ipcpb.RestreamState_RESTREAM_STATE_IDLE && report.GetState() != ipcpb.RestreamState_RESTREAM_STATE_FAILED {
		return h.projectRestreamSessionAnomalous(ctx, periscopeingestdb.RestreamSessionAnomalousRow{
			TenantID: tenantID, NodeID: trigger.GetNodeId(), SourceEventID: sourceEventID,
			ClusterID: clusterID, StreamID: streamID, SourceGeneration: generationID,
			TargetID: targetID, TargetRevision: report.GetTargetRevision(), Platform: platform,
			ObservedAtMS: edgeReceivedAtMS, Reason: "non_terminal_state", Notes: "restream final fact has a non-terminal runtime state",
			ProjectionVersionMS: projectionVersionMS, PayloadRaw: payloadRaw,
		})
	}

	endedAtMS := report.GetEndedAtMs()
	if endedAtMS <= 0 {
		endedAtMS = edgeReceivedAtMS
	}
	durationMS := report.GetDurationMs()
	if durationMS < 0 {
		durationMS = 0
	}
	startedAtMS := report.GetStartedAtMs()
	if startedAtMS <= 0 && durationMS > 0 {
		startedAtMS = endedAtMS - durationMS
	}
	if startedAtMS <= 0 || endedAtMS <= startedAtMS || endedAtMS-startedAtMS > maxRestreamSessionDuration.Milliseconds() {
		return h.projectRestreamSessionAnomalous(ctx, periscopeingestdb.RestreamSessionAnomalousRow{
			TenantID: tenantID, NodeID: trigger.GetNodeId(), SourceEventID: sourceEventID,
			ClusterID: clusterID, StreamID: streamID, SourceGeneration: generationID,
			TargetID: targetID, TargetRevision: report.GetTargetRevision(), Platform: platform,
			ObservedAtMS: edgeReceivedAtMS, Reason: "invalid_time_range", Notes: "restream session has an invalid or unbounded time range",
			ProjectionVersionMS: projectionVersionMS, PayloadRaw: payloadRaw,
		})
	}
	if durationMS == 0 && endedAtMS > startedAtMS {
		durationMS = endedAtMS - startedAtMS
	}
	if spanMS := endedAtMS - startedAtMS; durationMS > spanMS {
		durationMS = spanMS
	}
	bytesSent := report.GetBytesSent()
	if !report.GetBytesObserved() {
		if anomalyErr := h.projectRestreamSessionAnomalous(ctx, periscopeingestdb.RestreamSessionAnomalousRow{
			TenantID: tenantID, NodeID: trigger.GetNodeId(), SourceEventID: sourceEventID,
			ClusterID: clusterID, StreamID: streamID, SourceGeneration: generationID,
			TargetID: targetID, TargetRevision: report.GetTargetRevision(), Platform: platform,
			ObservedAtMS: edgeReceivedAtMS, Reason: "bytes_unobserved", Notes: "Mist did not supply a trustworthy byte counter; byte usage was not billed",
			ProjectionVersionMS: projectionVersionMS, PayloadRaw: payloadRaw,
		}); anomalyErr != nil {
			return anomalyErr
		}
		bytesSent = 0
	}

	row := restreamSessionFinalRow{
		tenantID: tenantID, nodeID: trigger.GetNodeId(), sourceEventID: sourceEventID,
		clusterID: clusterID, streamID: streamID, targetID: targetID,
		platform: platform, durationMS: uint64(durationMS), bytesSent: bytesSent,
	}
	if divergenceErr := h.checkRestreamSessionDivergence(ctx, row); divergenceErr != nil {
		return fmt.Errorf("restream_sessions_final divergence guardrail: %w", divergenceErr)
	}

	batch, err := periscopeingestdb.PrepareRestreamSessionFinal(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("restream_sessions_final prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	state := strings.TrimPrefix(strings.ToLower(report.GetState().String()), "restream_state_")
	reason := strings.TrimPrefix(strings.ToLower(report.GetReason().String()), "restream_reason_")
	if err := batch.Append(periscopeingestdb.RestreamSessionFinalRow{
		TenantID: tenantID, NodeID: trigger.GetNodeId(), SourceEventID: sourceEventID,
		ClusterID: clusterID, OriginClusterID: trigger.GetOriginClusterId(), ControlCellID: trigger.GetControlCellId(),
		StreamID: streamID, StreamName: report.GetStreamName(), SourceGeneration: generationID,
		TargetID: targetID, TargetRevision: report.GetTargetRevision(), MistPushID: report.GetMistPushId(),
		Platform: platform, State: state, Reason: reason,
		DurationMS: uint64(durationMS), BytesSent: bytesSent, SourceStartedAtMS: startedAtMS,
		SourceEndedAtMS: endedAtMS, EdgeReceivedAtMS: edgeReceivedAtMS, ProjectionVersionMS: projectionVersionMS,
		PayloadRaw: payloadRaw,
	}); err != nil {
		return fmt.Errorf("restream_sessions_final append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("restream_sessions_final send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("restream_sessions_final", "inserted").Inc()
	}
	return nil
}

func (h *AnalyticsHandler) projectRestreamSessionAnomalous(ctx context.Context, row periscopeingestdb.RestreamSessionAnomalousRow) error {
	batch, err := periscopeingestdb.PrepareRestreamSessionAnomalous(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("restream_sessions_anomalous prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.RestreamSessionAnomalousRow{
		TenantID: row.TenantID, NodeID: row.NodeID, SourceEventID: row.SourceEventID,
		ClusterID: row.ClusterID, StreamID: row.StreamID, SourceGeneration: row.SourceGeneration,
		TargetID: row.TargetID, TargetRevision: row.TargetRevision, Platform: row.Platform,
		ObservedAtMS: row.ObservedAtMS, Reason: row.Reason, Notes: row.Notes,
		ProjectionVersionMS: row.ProjectionVersionMS, PayloadRaw: row.PayloadRaw,
	}); err != nil {
		return fmt.Errorf("restream_sessions_anomalous append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("restream_sessions_anomalous send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("restream_sessions_anomalous", row.Reason).Inc()
	}
	return nil
}

// projectStreamSessionFinal writes a stream_sessions_final projection row.
func (h *AnalyticsHandler) projectStreamSessionFinal(ctx context.Context, trigger *ipcpb.MistTrigger, sourceEventID string, edgeReceivedAtMS, projectionVersionMS int64) error {
	se := trigger.GetStreamEnd()
	if se == nil {
		return nil
	}

	tenantID, ok := parseTenantID(trigger.GetTenantId())
	if !ok {
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"trigger_type":    "STREAM_END",
		}).Warn("Skipping STREAM_END projection: missing or invalid tenant_id")
		return nil
	}

	streamID := uuid.Nil
	if rawStreamID := strings.TrimSpace(mistTriggerStreamID(trigger)); rawStreamID != "" {
		if parsedStreamID, parseErr := uuid.Parse(rawStreamID); parseErr == nil {
			streamID = parsedStreamID
		}
	}
	if streamID == uuid.Nil {
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"trigger_type":    "STREAM_END",
			"stream_name":     se.GetStreamName(),
		}).Warn("Skipping STREAM_END projection: missing/invalid stream_id")
		return nil
	}

	nodeID := trigger.GetNodeId()
	if nodeID == "" {
		nodeID = se.GetNodeId()
	}

	clusterID := trigger.GetClusterId()

	streamName := se.GetStreamName()
	internalName := mist.ExtractInternalName(streamName)
	sourceEndedAtMS := edgeReceivedAtMS
	// The session start comes from the stream's event log and current state,
	// which this poll batch may have written already.
	for _, table := range []string{"stream_event_log", "stream_state_current"} {
		if err := h.flushBeforeRead(ctx, table, nil); err != nil {
			return err
		}
	}
	payloadRaw, err := proto.Marshal(trigger)
	if err != nil {
		return fmt.Errorf("marshal STREAM_END payload: %w", err)
	}
	prior, err := h.currentStreamSessionFinal(ctx, tenantID, nodeID, streamID, sourceEventID)
	if err != nil {
		return err
	}
	candidate := streamSessionEnd{inferred: se.GetInferred(), endedAtMS: sourceEndedAtMS, payload: payloadRaw}
	if prior != nil && prior.end.outranks(candidate) {
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"node_id":         nodeID,
			"stream_id":       streamID.String(),
		}).Debug("Keeping the session's projected end over a repeated STREAM_END")
		return nil
	}
	sessionStart := h.lookupStreamStart(ctx, streamStartLookup{
		tenantID:     tenantID,
		streamID:     streamID,
		nodeID:       nodeID,
		clusterID:    clusterID,
		internalName: internalName,
		endEventID:   sourceEventID,
	}, sourceEndedAtMS)
	if prior != nil {
		sessionStart = prior.keepStart(sessionStart, sourceEndedAtMS)
	}
	sourceStartedAtMS := sessionStart.startedAtMS
	if sourceStartedAtMS <= 0 || sourceStartedAtMS >= sourceEndedAtMS {
		if err = h.projectStreamSessionAnomalous(ctx, tenantID, nodeID, streamID, clusterID, streamName, sourceEndedAtMS, projectionVersionMS, "missing_start", "STREAM_END start could not be resolved"); err != nil {
			return err
		}
		h.logger.WithFields(logging.Fields{
			"tenant_id":       tenantID.String(),
			"node_id":         nodeID,
			"stream_id":       streamID.String(),
			"source_event_id": sourceEventID,
			"stream_name":     streamName,
			"ended_at_ms":     sourceEndedAtMS,
		}).Warn("Skipping STREAM_END final projection: missing resolved stream start")
		return nil
	}
	viewerSeconds := se.GetViewerSeconds()
	if viewerSeconds < 0 {
		viewerSeconds = 0
	}

	row := streamSessionFinalRow{
		tenantID:            tenantID,
		nodeID:              nodeID,
		streamID:            streamID,
		sourceEventID:       sourceEventID,
		clusterID:           clusterID,
		originClusterID:     trigger.GetOriginClusterId(),
		controlCellID:       trigger.GetControlCellId(),
		streamName:          streamName,
		downloadedBytes:     se.GetDownloadedBytes(),
		uploadedBytes:       se.GetUploadedBytes(),
		totalViewers:        se.GetTotalViewers(),
		totalInputs:         se.GetTotalInputs(),
		totalOutputs:        se.GetTotalOutputs(),
		viewerSeconds:       viewerSeconds,
		sourceStartedAtMS:   sourceStartedAtMS,
		sourceEndedAtMS:     sourceEndedAtMS,
		edgeReceivedAtMS:    edgeReceivedAtMS,
		projectionVersionMS: projectionVersionMS,
		closedReason:        "final",
		payloadRaw:          payloadRaw,
		ingestSessionID:     sessionStart.ingestSessionID,
	}
	if divergenceErr := h.checkStreamSessionDivergence(ctx, row, prior); divergenceErr != nil {
		return fmt.Errorf("stream_sessions_final divergence guardrail: %w", divergenceErr)
	}

	batch, err := periscopeingestdb.PrepareStreamSessionFinal(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("stream_sessions_final prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.StreamSessionFinalRow{
		TenantID: row.tenantID, NodeID: row.nodeID, StreamID: row.streamID, SourceEventID: row.sourceEventID,
		ClusterID: row.clusterID, OriginClusterID: row.originClusterID, ControlCellID: row.controlCellID, StreamName: row.streamName,
		DownloadedBytes: row.downloadedBytes, UploadedBytes: row.uploadedBytes, TotalViewers: row.totalViewers,
		TotalInputs: row.totalInputs, TotalOutputs: row.totalOutputs, ViewerSeconds: row.viewerSeconds,
		SourceStartedAtMS: row.sourceStartedAtMS, SourceEndedAtMS: row.sourceEndedAtMS,
		EdgeReceivedAtMS: row.edgeReceivedAtMS, ProjectionVersionMS: row.projectionVersionMS,
		ClosedReason: row.closedReason, PayloadRaw: row.payloadRaw, IngestSessionID: row.ingestSessionID,
	}); err != nil {
		return fmt.Errorf("stream_sessions_final append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("stream_sessions_final send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("stream_sessions_final", "inserted").Inc()
	}
	return nil
}

// streamSessionEnd is one observation of a stream session's end. Repeated
// observations carry the session's end event id.
type streamSessionEnd struct {
	inferred  bool
	endedAtMS int64
	payload   []byte
	// undecodable marks a stored end whose kind is unknown. It outranks nothing.
	undecodable bool
}

// outranks reports whether e, not other, is the session's end. The order is
// total, so the outcome does not depend on arrival order.
//
// Mist reports when its stream stopped, with the stream's counters. An
// inferred end only knows when Foghorn saw the stream missing from the node's
// stream list, so Mist's end outranks it whatever the two times say.
//
// Foghorn gives an end to the node's latest session started by then. An
// earlier end under the same id can belong to the Mist lifetime the session's
// publisher replaced, while no later one can precede the session, so the later
// end of one kind is the session's. Payload bytes break the remaining ties.
func (e streamSessionEnd) outranks(other streamSessionEnd) bool {
	if e.undecodable != other.undecodable {
		return other.undecodable
	}
	if e.inferred != other.inferred {
		return !e.inferred
	}
	if e.endedAtMS != other.endedAtMS {
		return e.endedAtMS > other.endedAtMS
	}
	return bytes.Compare(e.payload, other.payload) > 0
}

// streamClockSkew bounds how far an edge clock may run ahead of Periscope's.
// Session times come from edges, projection versions from Periscope.
const streamClockSkew = 24 * time.Hour

// projectedStreamSession is a stream session's current stream_sessions_final
// row and the version of its first one.
type projectedStreamSession struct {
	end                       streamSessionEnd
	start                     streamStart
	clusterID                 string
	versionMS, firstVersionMS int64
}

// keepStart returns the start of a repeated end: resolved, unless it cannot be
// the session's. It has no ingest session when the rows naming it are gone.
// And a session starts before its first end is projected, so a later start is
// another's; the ledger rebuild relies on that to find a session's earlier
// finals from its start on.
func (p *projectedStreamSession) keepStart(resolved streamStart, endedAtMS int64) streamStart {
	if p.start.startedAtMS <= 0 || p.start.startedAtMS >= endedAtMS {
		return resolved
	}
	lostSession := resolved.ingestSessionID == "" && p.start.ingestSessionID != ""
	afterFirstEnd := resolved.startedAtMS > p.firstVersionMS+streamClockSkew.Milliseconds()
	if lostSession || afterFirstEnd {
		return p.start
	}
	return resolved
}

// currentStreamSessionFinal returns the session's newest projection, nil when
// it has none.
//
// A session's end can be delivered again at any time: the edge and Kafka both
// hold ends with no age limit this lookup could use. It therefore reads every
// retained final of the tenant, once per end, and only the columns it needs.
// The payload is read by the projection's full sort key.
func (h *AnalyticsHandler) currentStreamSessionFinal(ctx context.Context, tenantID uuid.UUID, nodeID string, streamID uuid.UUID, sourceEventID string) (*projectedStreamSession, error) {
	if err := h.flushBeforeRead(ctx, "stream_sessions_final", func(pending any) bool {
		row, ok := pending.(periscopeingestdb.StreamSessionFinalRow)
		return ok && row.TenantID == tenantID && row.NodeID == nodeID && row.StreamID == streamID && row.SourceEventID == sourceEventID
	}); err != nil {
		return nil, err
	}
	session, err := h.newestStreamSessionVersion(ctx, tenantID, nodeID, streamID, sourceEventID)
	if err != nil || session == nil {
		return nil, err
	}
	rows, err := h.clickhouse.Query(ctx, `
		SELECT payload_raw
		FROM periscope.stream_sessions_final AS session_payload
		WHERE tenant_id = ? AND projection_version_ms = ? AND node_id = ? AND stream_id = ? AND source_event_id = ?
		LIMIT 1`,
		tenantID, session.versionMS, nodeID, streamID, sourceEventID)
	if err != nil {
		return nil, fmt.Errorf("lookup current stream session payload: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return session, rows.Err()
	}
	var payload string
	if scanErr := rows.Scan(&payload); scanErr != nil {
		return nil, fmt.Errorf("scan current stream session payload: %w", scanErr)
	}
	var trigger ipcpb.MistTrigger
	if unmarshalErr := proto.Unmarshal([]byte(payload), &trigger); unmarshalErr != nil {
		// Retrying cannot repair a stored payload. Ranked below every end, the
		// new end replaces it and is compared with it for billing.
		h.logger.WithError(unmarshalErr).WithField("source_event_id", sourceEventID).Error("Stored stream session payload does not decode; projecting the new end over it")
		session.end.undecodable = true
		return session, rows.Err()
	}
	session.end.inferred = trigger.GetStreamEnd().GetInferred()
	session.end.payload = []byte(payload)
	return session, rows.Err()
}

func (h *AnalyticsHandler) newestStreamSessionVersion(ctx context.Context, tenantID uuid.UUID, nodeID string, streamID uuid.UUID, sourceEventID string) (*projectedStreamSession, error) {
	rows, err := h.clickhouse.Query(ctx, `
		SELECT
			argMax(cluster_id,           projection_version_ms),
			argMax(source_started_at_ms, projection_version_ms),
			argMax(source_ended_at_ms,   projection_version_ms),
			max(projection_version_ms),
			min(projection_version_ms),
			argMax(ingest_session_id,    projection_version_ms)
		FROM periscope.stream_sessions_final AS current_session
		WHERE tenant_id = ? AND node_id = ? AND stream_id = ? AND source_event_id = ?
		GROUP BY tenant_id, node_id, stream_id, source_event_id`,
		tenantID, nodeID, streamID, sourceEventID)
	if err != nil {
		return nil, fmt.Errorf("lookup prior stream session projection: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var session projectedStreamSession
	if scanErr := rows.Scan(&session.clusterID, &session.start.startedAtMS, &session.end.endedAtMS,
		&session.versionMS, &session.firstVersionMS, &session.start.ingestSessionID); scanErr != nil {
		return nil, fmt.Errorf("scan prior stream session projection: %w", scanErr)
	}
	session.start.ingestSessionID = ingestSessionID(session.start.ingestSessionID)
	return &session, rows.Err()
}

func (h *AnalyticsHandler) projectStreamSessionAnomalous(
	ctx context.Context,
	tenantID uuid.UUID,
	nodeID string,
	streamID uuid.UUID,
	clusterID string,
	streamName string,
	closedAtMS int64,
	projectionVersionMS int64,
	closedReason string,
	notes string,
) error {
	batch, err := periscopeingestdb.PrepareStreamSessionAnomalous(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("stream_sessions_anomalous prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.StreamSessionAnomalousRow{
		TenantID: tenantID, NodeID: nodeID, StreamID: streamID,
		ClusterID: clusterID, StreamName: streamName,
		ClosedAtMS: closedAtMS, ClosedReason: closedReason, ProjectionVersionMS: projectionVersionMS, Notes: notes,
	}); err != nil {
		return fmt.Errorf("stream_sessions_anomalous append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("stream_sessions_anomalous send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("stream_sessions_anomalous", "inserted").Inc()
	}
	return nil
}

// projectProcessingSegmentFinal handles both LIVEPEER_SEGMENT_COMPLETE
// and PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE. Empty output_codec triggers a
// quarantine; no row written here, audit row in raw_mist_triggers stands.
func (h *AnalyticsHandler) projectProcessingSegmentFinal(ctx context.Context, trigger *ipcpb.MistTrigger, sourceEventID string, edgeReceivedAtMS, projectionVersionMS int64) error {
	pb_ := trigger.GetProcessBilling()
	if pb_ == nil {
		return nil
	}

	tenantID, ok := parseTenantID(trigger.GetTenantId())
	if !ok {
		if pb_.GetTenantId() != "" {
			if t, perr := uuid.Parse(pb_.GetTenantId()); perr == nil && t != uuid.Nil {
				tenantID = t
				ok = true
			}
		}
	}
	if !ok {
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"trigger_type":    trigger.GetTriggerType(),
		}).Warn("Skipping processing segment projection: missing or invalid tenant_id")
		return nil
	}

	processType := strings.TrimSpace(pb_.GetProcessType())
	outputCodec := strings.TrimSpace(pb_.GetOutputCodec())
	if outputCodec == "" {
		// Quarantine: empty output_codec would silently bucket into ''
		// in the analytics ledger. Don't write to *_final.
		h.logger.WithFields(logging.Fields{
			"source_event_id": sourceEventID,
			"trigger_type":    trigger.GetTriggerType(),
			"process_type":    pb_.GetProcessType(),
		}).Warn("Quarantining processing segment with empty output_codec")
		if h.metrics != nil && h.metrics.HandlerWrites != nil {
			h.metrics.HandlerWrites.WithLabelValues("processing_segments_final", "quarantined_empty_codec").Inc()
		}
		return nil
	}

	streamID := uuid.Nil
	if pb_.GetStreamId() != "" {
		if sid, err := uuid.Parse(pb_.GetStreamId()); err == nil {
			streamID = sid
		}
	}
	nodeID := pb_.GetNodeId()
	if nodeID == "" {
		nodeID = trigger.GetNodeId()
	}
	clusterID := strings.TrimSpace(pb_.GetClusterId())
	if clusterID == "" {
		clusterID = strings.TrimSpace(trigger.GetClusterId())
	}

	// media_seconds = input media duration. For AV virtual segments
	// MistServer emits both wall-clock seconds_since_last (in DurationMs)
	// and the input-media advance (in SourceAdvancedMs). The latter is
	// the correct billable quantity: wall-clock diverges from media when
	// the processor stalls, catches up, or runs faster/slower than
	// realtime. For Livepeer segment events DurationMs is already the
	// per-segment input duration so we keep it. See
	// docs/architecture/meter-contracts.md.
	var billableDurationMS int64
	if processType == "AV" && pb_.SourceAdvancedMs != nil {
		billableDurationMS = pb_.GetSourceAdvancedMs()
	} else {
		billableDurationMS = pb_.GetDurationMs()
	}
	if billableDurationMS < 0 {
		billableDurationMS = 0
	}
	rawDurationSeconds := float64(billableDurationMS) / 1000.0

	sourceEndedAtMS := edgeReceivedAtMS
	sourceStartedAtMS := sourceEndedAtMS - billableDurationMS
	if sourceStartedAtMS < 0 {
		sourceStartedAtMS = 0
	}
	payloadRaw, err := proto.Marshal(trigger)
	if err != nil {
		return fmt.Errorf("marshal processing segment payload: %w", err)
	}

	isFinal := uint8(0)
	if pb_.GetIsFinal() {
		isFinal = 1
	}

	trackType := strings.TrimSpace(pb_.GetTrackType())
	// segment_number is informational only; the natural key for dedupe
	// is source_event_id (see processing_segments_final ORDER BY /
	// processing_segments_final_v GROUP BY). AV virtual segments don't
	// carry a real segment_number and that's fine: distinct AV
	// triggers have distinct source_event_ids and can't collapse.
	segmentNumber := pb_.GetSegmentNumber()
	row := processingSegmentFinalRow{
		tenantID:      tenantID,
		nodeID:        nodeID,
		streamID:      streamID,
		processType:   processType,
		outputCodec:   outputCodec,
		trackType:     trackType,
		sourceEventID: sourceEventID,
		clusterID:     clusterID,
		mediaSeconds:  rawDurationSeconds,
	}
	if divergenceErr := h.checkProcessingSegmentDivergence(ctx, row); divergenceErr != nil {
		return fmt.Errorf("processing_segments_final divergence guardrail: %w", divergenceErr)
	}

	batch, err := periscopeingestdb.PrepareProcessingSegmentFinal(ctx, h.clickhouse)
	if err != nil {
		return fmt.Errorf("processing_segments_final prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.ProcessingSegmentFinalRow{
		TenantID: tenantID, NodeID: nodeID, StreamID: streamID, ProcessType: processType, OutputCodec: outputCodec, TrackType: trackType,
		SegmentNumber: segmentNumber, SourceEventID: sourceEventID,
		ClusterID: clusterID, OriginClusterID: trigger.GetOriginClusterId(), ControlCellID: trigger.GetControlCellId(),
		StreamName: pb_.GetStreamName(), InputCodec: pb_.GetInputCodec(), MediaSeconds: rawDurationSeconds,
		Width: pb_.GetWidth(), Height: pb_.GetHeight(), RenditionCount: pb_.GetRenditionCount(), InputBytes: pb_.GetInputBytes(),
		OutputBytesTotal: pb_.GetOutputBytesTotal(), TurnaroundMS: pb_.GetTurnaroundMs(), SpeedFactor: pb_.GetSpeedFactor(),
		LivepeerSessionID: pb_.GetLivepeerSessionId(), RenditionsJSON: pb_.GetRenditionsJson(),
		InputFrames: pb_.GetInputFrames(), OutputFrames: pb_.GetOutputFrames(), InputFramesDelta: pb_.GetInputFramesDelta(),
		OutputFramesDelta: pb_.GetOutputFramesDelta(), InputBytesDelta: pb_.GetInputBytesDelta(), OutputBytesDelta: pb_.GetOutputBytesDelta(),
		RTFIn: pb_.GetRtfIn(), RTFOut: pb_.GetRtfOut(), IsFinal: isFinal,
		SourceStartedAtMS: sourceStartedAtMS, SourceEndedAtMS: sourceEndedAtMS, EdgeReceivedAtMS: edgeReceivedAtMS,
		ProjectionVersionMS: projectionVersionMS, PayloadRaw: payloadRaw,
	}); err != nil {
		return fmt.Errorf("processing_segments_final append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("processing_segments_final send: %w", err)
	}
	if h.metrics != nil && h.metrics.HandlerWrites != nil {
		h.metrics.HandlerWrites.WithLabelValues("processing_segments_final", "inserted").Inc()
	}
	return nil
}

// --- divergence detection ---

// viewerSessionFinalRow mirrors the storage shape of a single projection
// row so the divergence helper has typed access to the rated fields.
type viewerSessionFinalRow struct {
	tenantID            uuid.UUID
	nodeID              string
	sessionID           string
	sourceEventID       string
	clusterID           string
	originClusterID     string
	controlCellID       string
	streamID            uuid.UUID
	artifactHash        string
	streamName          string
	connector           string
	host                string
	countryCode         string
	city                string
	latitude            float64
	longitude           float64
	tags                string
	durationSeconds     uint32
	uploadedBytes       uint64
	downloadedBytes     uint64
	secondsConnected    uint64
	sourceStartedAtMS   int64
	sourceEndedAtMS     int64
	edgeReceivedAtMS    int64
	projectionVersionMS int64
	closedReason        string
	streamTimes         [][]any
	connectorTimes      [][]any
	hostTimes           [][]any
	payloadRaw          []byte
}

type streamSessionFinalRow struct {
	tenantID            uuid.UUID
	nodeID              string
	streamID            uuid.UUID
	sourceEventID       string
	clusterID           string
	originClusterID     string
	controlCellID       string
	streamName          string
	downloadedBytes     int64
	uploadedBytes       int64
	totalViewers        int64
	totalInputs         int64
	totalOutputs        int64
	viewerSeconds       int64
	sourceStartedAtMS   int64
	sourceEndedAtMS     int64
	edgeReceivedAtMS    int64
	projectionVersionMS int64
	closedReason        string
	payloadRaw          []byte
	ingestSessionID     string
}

type restreamSessionFinalRow struct {
	tenantID      uuid.UUID
	nodeID        string
	sourceEventID string
	clusterID     string
	streamID      uuid.UUID
	targetID      uuid.UUID
	platform      string
	durationMS    uint64
	bytesSent     uint64
}

func (h *AnalyticsHandler) checkRestreamSessionDivergence(ctx context.Context, row restreamSessionFinalRow) error {
	if err := h.flushBeforeRead(ctx, "restream_sessions_final", func(pending any) bool {
		prior, ok := pending.(periscopeingestdb.RestreamSessionFinalRow)
		return ok && prior.TenantID == row.tenantID && prior.NodeID == row.nodeID && prior.SourceEventID == row.sourceEventID
	}); err != nil {
		return err
	}
	rows, err := h.clickhouse.Query(ctx, `
		SELECT argMax(duration_ms, projection_version_ms),
		       argMax(bytes_sent, projection_version_ms),
		       argMax(cluster_id, projection_version_ms),
		       max(projection_version_ms)
		FROM periscope.restream_sessions_final
		WHERE tenant_id = ? AND node_id = ? AND source_event_id = ?
		GROUP BY tenant_id, node_id, source_event_id`, row.tenantID, row.nodeID, row.sourceEventID)
	if err != nil {
		return fmt.Errorf("lookup prior restream projection: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return rows.Err()
	}
	var priorDuration, priorBytes uint64
	var priorCluster string
	var priorProjectionVersionMS int64
	if scanErr := rows.Scan(&priorDuration, &priorBytes, &priorCluster, &priorProjectionVersionMS); scanErr != nil {
		return fmt.Errorf("scan prior restream projection: %w", scanErr)
	}
	type divergence struct {
		field string
		meter string
		prior any
		newer any
	}
	var divergences []divergence
	if priorCluster != row.clusterID {
		divergences = append(divergences, divergence{
			"cluster_id", "delivered_minutes",
			map[string]any{"cluster_id": priorCluster, "duration_ms": priorDuration, "bytes_sent": priorBytes},
			map[string]any{"cluster_id": row.clusterID, "duration_ms": row.durationMS, "bytes_sent": row.bytesSent},
		})
	} else {
		if absDeltaUint64(priorDuration, row.durationMS) >= 1000 {
			divergences = append(divergences, divergence{"duration_ms", "delivered_minutes", priorDuration, row.durationMS})
		}
		if absDeltaUint64(priorBytes, row.bytesSent) >= 1024 {
			divergences = append(divergences, divergence{"bytes_sent", "egress_gb", priorBytes, row.bytesSent})
		}
	}
	if len(divergences) == 0 {
		return nil
	}
	naturalKeyJSON, err := json.Marshal(map[string]string{
		"tenant_id": row.tenantID.String(), "node_id": row.nodeID, "source_event_id": row.sourceEventID,
		"stream_id": row.streamID.String(), "target_id": row.targetID.String(), "cluster_id": row.clusterID,
		"platform": row.platform,
	})
	if err != nil {
		return err
	}
	for _, d := range divergences {
		priorJSON, marshalErr := json.Marshal(d.prior)
		if marshalErr != nil {
			return fmt.Errorf("marshal prior restream divergence: %w", marshalErr)
		}
		newJSON, marshalErr := json.Marshal(d.newer)
		if marshalErr != nil {
			return fmt.Errorf("marshal new restream divergence: %w", marshalErr)
		}
		if recordErr := h.recordProjectionDivergence(ctx, time.Now().UnixMilli(), priorProjectionVersionMS, "restream_sessions_final", d.meter, d.field, string(naturalKeyJSON), string(priorJSON), string(newJSON), row.sourceEventID); recordErr != nil {
			return recordErr
		}
		if h.metrics != nil && h.metrics.ProjectionDivergences != nil {
			h.metrics.ProjectionDivergences.WithLabelValues("restream_sessions_final", d.meter, d.field).Inc()
		}
	}
	return nil
}

// checkViewerSessionDivergence looks up the prior materialized row for
// this session lifecycle (the natural key plus the USER_END
// source_event_id) and, if found, compares rated fields to the new
// projection. Material divergence must be durably recorded before the
// newer projection is written because the billing cursor does not revisit
// already-seen logical facts. It reports true for a prior projection the new one
// does not diverge from: the same end delivered again, which adds no row.
func (h *AnalyticsHandler) checkViewerSessionDivergence(ctx context.Context, row viewerSessionFinalRow) (bool, error) {
	if err := h.flushBeforeRead(ctx, "viewer_sessions_final", func(pending any) bool {
		prior, ok := pending.(periscopeingestdb.ViewerSessionFinalRow)
		return ok && prior.TenantID == row.tenantID && prior.NodeID == row.nodeID && prior.SessionID == row.sessionID && prior.SourceEventID == row.sourceEventID
	}); err != nil {
		return false, err
	}
	rows, err := h.clickhouse.Query(ctx, `
		SELECT
			argMax(duration_seconds,    projection_version_ms),
			argMax(uploaded_bytes,      projection_version_ms),
			argMax(downloaded_bytes,    projection_version_ms),
			argMax(cluster_id,          projection_version_ms),
			max(projection_version_ms)
		FROM periscope.viewer_sessions_final
		WHERE tenant_id = ? AND node_id = ? AND session_id = ? AND source_event_id = ?
		GROUP BY tenant_id, node_id, session_id, source_event_id`,
		row.tenantID, row.nodeID, row.sessionID, row.sourceEventID)
	if err != nil {
		return false, fmt.Errorf("lookup prior viewer session projection: %w", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		if iterErr := rows.Err(); iterErr != nil {
			return false, fmt.Errorf("iterate prior viewer session projection: %w", iterErr)
		}
		return false, nil
	}
	var priorDuration uint32
	var priorUp, priorDown uint64
	var priorCluster string
	var priorProjectionVersionMS int64
	if scanErr := rows.Scan(&priorDuration, &priorUp, &priorDown, &priorCluster, &priorProjectionVersionMS); scanErr != nil {
		return false, fmt.Errorf("scan prior viewer session projection: %w", scanErr)
	}

	type divergence struct {
		field string
		prior any
		newer any
	}
	var found []divergence

	const byteEpsilon = uint64(1024) // 1 KiB
	clusterChanged := priorCluster != row.clusterID
	if clusterChanged {
		found = append(found, divergence{
			"cluster_id",
			map[string]any{
				"cluster_id":       priorCluster,
				"duration_seconds": priorDuration,
				"uploaded_bytes":   priorUp,
				"downloaded_bytes": priorDown,
			},
			map[string]any{
				"cluster_id":       row.clusterID,
				"duration_seconds": row.durationSeconds,
				"uploaded_bytes":   row.uploadedBytes,
				"downloaded_bytes": row.downloadedBytes,
			},
		})
	} else {
		if absDeltaUint32(priorDuration, row.durationSeconds) >= 1 {
			found = append(found, divergence{"duration_seconds", priorDuration, row.durationSeconds})
		}
		if absDeltaUint64(priorUp, row.uploadedBytes) >= byteEpsilon {
			found = append(found, divergence{"uploaded_bytes", priorUp, row.uploadedBytes})
		}
		if absDeltaUint64(priorDown, row.downloadedBytes) >= byteEpsilon {
			found = append(found, divergence{"downloaded_bytes", priorDown, row.downloadedBytes})
		}
	}

	if len(found) == 0 {
		return true, nil
	}

	naturalKey := map[string]string{
		"tenant_id":       row.tenantID.String(),
		"node_id":         row.nodeID,
		"session_id":      row.sessionID,
		"source_event_id": row.sourceEventID,
		"cluster_id":      row.clusterID,
	}
	naturalKeyJSON, err := json.Marshal(naturalKey)
	if err != nil {
		return false, fmt.Errorf("marshal viewer session divergence natural key: %w", err)
	}

	observedAtMS := time.Now().UnixMilli()
	for _, d := range found {
		priorJSON, err := json.Marshal(d.prior)
		if err != nil {
			return false, fmt.Errorf("marshal viewer session divergence prior value: %w", err)
		}
		newJSON, err := json.Marshal(d.newer)
		if err != nil {
			return false, fmt.Errorf("marshal viewer session divergence new value: %w", err)
		}
		if err := h.recordProjectionDivergence(ctx, observedAtMS, priorProjectionVersionMS, "viewer_sessions_final", "delivered_minutes", d.field, string(naturalKeyJSON), string(priorJSON), string(newJSON), row.sourceEventID); err != nil {
			return false, fmt.Errorf("record viewer session divergence for field %s: %w", d.field, err)
		}
		if h.metrics != nil && h.metrics.ProjectionDivergences != nil {
			h.metrics.ProjectionDivergences.WithLabelValues("viewer_sessions_final", "delivered_minutes", d.field).Inc()
		}
	}
	return false, nil
}

func (h *AnalyticsHandler) checkStreamSessionDivergence(ctx context.Context, row streamSessionFinalRow, projected *projectedStreamSession) error {
	if projected == nil {
		return nil
	}
	priorCluster, priorProjectionVersionMS := projected.clusterID, projected.versionMS
	priorStartedAtMS, priorEndedAtMS := projected.start.startedAtMS, projected.end.endedAtMS

	priorSeconds := sourceRuntimeSeconds(priorStartedAtMS, priorEndedAtMS)
	newSeconds := sourceRuntimeSeconds(row.sourceStartedAtMS, row.sourceEndedAtMS)
	if priorCluster == row.clusterID && math.Abs(priorSeconds-newSeconds) < 1 {
		return nil
	}

	field := "runtime_seconds"
	var prior any = priorSeconds
	var newer any = newSeconds
	if priorCluster != row.clusterID {
		field = "cluster_id"
		prior = map[string]any{"cluster_id": priorCluster, "runtime_seconds": priorSeconds}
		newer = map[string]any{"cluster_id": row.clusterID, "runtime_seconds": newSeconds}
	}

	naturalKeyJSON, err := json.Marshal(map[string]string{
		"tenant_id":       row.tenantID.String(),
		"node_id":         row.nodeID,
		"stream_id":       row.streamID.String(),
		"source_event_id": row.sourceEventID,
		"cluster_id":      row.clusterID,
	})
	if err != nil {
		return fmt.Errorf("marshal stream session divergence natural key: %w", err)
	}
	priorJSON, err := json.Marshal(prior)
	if err != nil {
		return fmt.Errorf("marshal stream session divergence prior value: %w", err)
	}
	newJSON, err := json.Marshal(newer)
	if err != nil {
		return fmt.Errorf("marshal stream session divergence new value: %w", err)
	}
	if err := h.recordProjectionDivergence(ctx, time.Now().UnixMilli(), priorProjectionVersionMS, "stream_sessions_final", "stream_runtime_seconds", field, string(naturalKeyJSON), string(priorJSON), string(newJSON), row.sourceEventID); err != nil {
		return fmt.Errorf("record stream session divergence for field %s: %w", field, err)
	}
	if h.metrics != nil && h.metrics.ProjectionDivergences != nil {
		h.metrics.ProjectionDivergences.WithLabelValues("stream_sessions_final", "stream_runtime_seconds", field).Inc()
	}
	return nil
}

func sourceRuntimeSeconds(startedAtMS, endedAtMS int64) float64 {
	if endedAtMS <= startedAtMS {
		return 0
	}
	return float64(endedAtMS-startedAtMS) / 1000.0
}

// processingSegmentFinalRow carries the rated fields used by the
// processing-segment divergence check.
type processingSegmentFinalRow struct {
	tenantID                 uuid.UUID
	nodeID                   string
	streamID                 uuid.UUID
	processType, outputCodec string
	trackType                string
	sourceEventID            string
	clusterID                string
	mediaSeconds             float64
}

type processingDivergence struct {
	field string
	prior any
	newer any
}

// checkProcessingSegmentDivergence mirrors the viewer guardrail for
// processing_segments_final. source_event_id is the logical fact identity;
// process_type, output_codec, track_type, media_seconds, and cluster_id are
// materialized fields that can change if parser attribution is corrected.
func (h *AnalyticsHandler) checkProcessingSegmentDivergence(ctx context.Context, row processingSegmentFinalRow) error {
	if err := h.flushBeforeRead(ctx, "processing_segments_final", func(pending any) bool {
		prior, ok := pending.(periscopeingestdb.ProcessingSegmentFinalRow)
		return ok && prior.TenantID == row.tenantID && prior.NodeID == row.nodeID && prior.StreamID == row.streamID && prior.SourceEventID == row.sourceEventID
	}); err != nil {
		return err
	}
	rows, err := h.clickhouse.Query(ctx, `
		SELECT
			argMax(process_type,   projection_version_ms),
			argMax(output_codec,   projection_version_ms),
			argMax(track_type,     projection_version_ms),
			argMax(media_seconds, projection_version_ms),
			argMax(cluster_id,    projection_version_ms),
			max(projection_version_ms)
		FROM periscope.processing_segments_final
		WHERE tenant_id = ? AND node_id = ? AND stream_id = ?
		  AND source_event_id = ?
		GROUP BY tenant_id, node_id, stream_id, source_event_id`,
		row.tenantID, row.nodeID, row.streamID, row.sourceEventID)
	if err != nil {
		return fmt.Errorf("lookup prior processing segment projection: %w", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate prior processing segment projection: %w", err)
		}
		return nil
	}
	var priorProcessType, priorOutputCodec, priorTrackType string
	var priorMediaSeconds float64
	var priorCluster string
	var priorProjectionVersionMS int64
	if scanErr := rows.Scan(&priorProcessType, &priorOutputCodec, &priorTrackType, &priorMediaSeconds, &priorCluster, &priorProjectionVersionMS); scanErr != nil {
		return fmt.Errorf("scan prior processing segment projection: %w", scanErr)
	}

	var found []processingDivergence
	const mediaSecondsEpsilon = 0.05 // 50ms
	identityChanged := priorProcessType != row.processType || priorOutputCodec != row.outputCodec || priorTrackType != row.trackType
	if identityChanged {
		found = append(found, processingDivergence{
			"identity",
			map[string]any{
				"cluster_id":      priorCluster,
				"media_seconds":   priorMediaSeconds,
				"process_type":    priorProcessType,
				"output_codec":    priorOutputCodec,
				"track_type":      priorTrackType,
				"source_event_id": row.sourceEventID,
			},
			map[string]any{
				"cluster_id":      row.clusterID,
				"media_seconds":   row.mediaSeconds,
				"process_type":    row.processType,
				"output_codec":    row.outputCodec,
				"track_type":      row.trackType,
				"source_event_id": row.sourceEventID,
			},
		})
		return h.recordProcessingSegmentDivergences(ctx, row, priorProjectionVersionMS, found)
	}
	clusterChanged := priorCluster != row.clusterID
	if clusterChanged {
		found = append(found, processingDivergence{
			"cluster_id",
			map[string]any{
				"cluster_id":      priorCluster,
				"media_seconds":   priorMediaSeconds,
				"process_type":    row.processType,
				"output_codec":    row.outputCodec,
				"source_event_id": row.sourceEventID,
			},
			map[string]any{
				"cluster_id":      row.clusterID,
				"media_seconds":   row.mediaSeconds,
				"process_type":    row.processType,
				"output_codec":    row.outputCodec,
				"source_event_id": row.sourceEventID,
			},
		})
	} else if absDeltaFloat64(priorMediaSeconds, row.mediaSeconds) >= mediaSecondsEpsilon {
		found = append(found, processingDivergence{"media_seconds", priorMediaSeconds, row.mediaSeconds})
	}
	if len(found) == 0 {
		return nil
	}
	return h.recordProcessingSegmentDivergences(ctx, row, priorProjectionVersionMS, found)
}

func (h *AnalyticsHandler) recordProcessingSegmentDivergences(ctx context.Context, row processingSegmentFinalRow, priorProjectionVersionMS int64, found []processingDivergence) error {
	naturalKey := map[string]string{
		"tenant_id":       row.tenantID.String(),
		"node_id":         row.nodeID,
		"stream_id":       row.streamID.String(),
		"cluster_id":      row.clusterID,
		"process_type":    row.processType,
		"output_codec":    row.outputCodec,
		"track_type":      row.trackType,
		"source_event_id": row.sourceEventID,
	}
	naturalKeyJSON, err := json.Marshal(naturalKey)
	if err != nil {
		return fmt.Errorf("marshal processing segment divergence natural key: %w", err)
	}
	observedAtMS := time.Now().UnixMilli()
	for _, d := range found {
		priorJSON, mErr := json.Marshal(d.prior)
		if mErr != nil {
			return fmt.Errorf("marshal processing segment divergence prior value: %w", mErr)
		}
		newJSON, mErr := json.Marshal(d.newer)
		if mErr != nil {
			return fmt.Errorf("marshal processing segment divergence new value: %w", mErr)
		}
		if rErr := h.recordProjectionDivergence(ctx, observedAtMS, priorProjectionVersionMS, "processing_segments_final", "media_seconds", d.field, string(naturalKeyJSON), string(priorJSON), string(newJSON), row.sourceEventID); rErr != nil {
			return fmt.Errorf("record processing segment divergence for field %s: %w", d.field, rErr)
		}
		if h.metrics != nil && h.metrics.ProjectionDivergences != nil {
			h.metrics.ProjectionDivergences.WithLabelValues("processing_segments_final", "media_seconds", d.field).Inc()
		}
	}
	return nil
}

func (h *AnalyticsHandler) recordProjectionDivergence(ctx context.Context, observedAtMS, priorProjectionVersionMS int64, tableName, meter, field, naturalKeyJSON, priorJSON, newJSON, sourceEventID string) error {
	occurrenceID := ""
	keyWithOccurrence := naturalKeyJSON
	if tableName == "restream_sessions_final" {
		occurrenceID = projectionDivergenceOccurrenceID(tableName, field, naturalKeyJSON, newJSON, sourceEventID, priorProjectionVersionMS)
		var err error
		keyWithOccurrence, err = projectionDivergenceNaturalKey(naturalKeyJSON, occurrenceID)
		if err != nil {
			return fmt.Errorf("encode projection divergence occurrence key: %w", err)
		}
	}
	batch, err := periscopeingestdb.PrepareProjectionDivergence(ctx, h.clickhouse)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Append(periscopeingestdb.ProjectionDivergenceRow{
		ObservedAtMS: observedAtMS, TableName: tableName, Meter: meter, Field: field,
		NaturalKeyJSON: keyWithOccurrence, PriorValueJSON: priorJSON, NewValueJSON: newJSON, SourceEventID: sourceEventID,
		OccurrenceID: occurrenceID,
	}); err != nil {
		return err
	}
	return batch.Send()
}

func projectionDivergenceNaturalKey(naturalKeyJSON, occurrenceID string) (string, error) {
	var key map[string]any
	if err := json.Unmarshal([]byte(naturalKeyJSON), &key); err != nil {
		return "", err
	}
	key["_correction_occurrence"] = occurrenceID
	encoded, err := json.Marshal(key)
	return string(encoded), err
}

func projectionDivergenceOccurrenceID(tableName, field, naturalKeyJSON, newJSON, sourceEventID string, priorProjectionVersionMS int64) string {
	material := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d", tableName, field, naturalKeyJSON, newJSON, sourceEventID, priorProjectionVersionMS)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(material)))
}

// --- helpers ---

func parseTenantID(s string) (uuid.UUID, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return uuid.Nil, false
	}
	t, err := uuid.Parse(s)
	if err != nil || t == uuid.Nil {
		return uuid.Nil, false
	}
	return t, true
}

type streamStartLookup struct {
	tenantID     uuid.UUID
	streamID     uuid.UUID
	nodeID       string
	clusterID    string
	internalName string
	// endEventID is the event id of the session's own end. That end does not
	// bound the session's start. Empty for a live session.
	endEventID string
}

// streamStart is where a stream session's runtime begins and the Foghorn
// ingest session it belongs to, empty when no push session is known.
type streamStart struct {
	startedAtMS     int64
	ingestSessionID string
}

// lookupStreamStart resolves a session's start from the stream's event log,
// then from its current state. The ingest session is the one whose
// stream_start opens the event-log window the start came from; when that
// window holds no stream_start yet, the current state's session stands in, as
// the lifecycle reports that wrote it carry the same id.
func (h *AnalyticsHandler) lookupStreamStart(ctx context.Context, lookup streamStartLookup, fallbackEndedAtMS int64) streamStart {
	fromEvents := h.lookupStreamStartFromEventLog(ctx, lookup, fallbackEndedAtMS)
	if fromEvents.startedAtMS > 0 && fromEvents.startedAtMS < fallbackEndedAtMS && fromEvents.ingestSessionID != "" {
		return fromEvents
	}
	fromState := h.lookupStreamStartFromState(ctx, lookup, fallbackEndedAtMS)
	if fromEvents.startedAtMS > 0 && fromEvents.startedAtMS < fallbackEndedAtMS {
		fromEvents.ingestSessionID = fromState.ingestSessionID
		return fromEvents
	}
	if fromState.startedAtMS <= 0 {
		return streamStart{startedAtMS: fromEvents.startedAtMS}
	}
	return fromState
}

func (h *AnalyticsHandler) lookupStreamStartFromState(ctx context.Context, lookup streamStartLookup, fallbackEndedAtMS int64) streamStart {
	endedAt := time.UnixMilli(fallbackEndedAtMS).UTC()
	rows, err := h.clickhouse.Query(ctx, `
		SELECT toUnixTimestamp64Milli(toDateTime64(ifNull(started_at, updated_at), 3)), ingest_session_id
		FROM periscope.stream_state_current FINAL
		WHERE tenant_id = ? AND stream_id = ?
		  AND started_at IS NOT NULL
		  AND updated_at <= ?
		  AND (? = '' OR node_id = ?)
		  AND (? = '' OR internal_name = ?)
		LIMIT 1`,
		lookup.tenantID, lookup.streamID, endedAt,
		lookup.nodeID, lookup.nodeID,
		lookup.internalName, lookup.internalName)
	if err != nil {
		h.logger.WithError(err).Debug("Stream start current-state lookup failed")
		return streamStart{}
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return streamStart{}
	}
	var start streamStart
	if err := rows.Scan(&start.startedAtMS, &start.ingestSessionID); err != nil {
		h.logger.WithError(err).Debug("Stream start current-state lookup scan failed")
		return streamStart{}
	}
	if start.startedAtMS <= 0 || start.startedAtMS > fallbackEndedAtMS {
		return streamStart{}
	}
	start.ingestSessionID = ingestSessionID(start.ingestSessionID)
	return start
}

func (h *AnalyticsHandler) lookupStreamStartFromEventLog(ctx context.Context, lookup streamStartLookup, fallbackEndedAtMS int64) streamStart {
	type filterScope struct {
		nodeID       string
		clusterID    string
		internalName string
	}
	scopes := []filterScope{
		{nodeID: lookup.nodeID, clusterID: lookup.clusterID, internalName: lookup.internalName},
		{nodeID: lookup.nodeID, clusterID: lookup.clusterID},
		{nodeID: lookup.nodeID, internalName: lookup.internalName},
		{clusterID: lookup.clusterID, internalName: lookup.internalName},
		{nodeID: lookup.nodeID},
		{clusterID: lookup.clusterID},
		{internalName: lookup.internalName},
		{},
	}
	seen := make(map[filterScope]struct{}, len(scopes))
	for _, scope := range scopes {
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		if start := h.lookupStreamStartFromEventLogScope(ctx, lookup, fallbackEndedAtMS, scope.nodeID, scope.clusterID, scope.internalName); start.startedAtMS > 0 && start.startedAtMS < fallbackEndedAtMS {
			return start
		}
	}
	return streamStart{}
}

// lateReportScanLimit bounds how many report times of ended sessions a start
// lookup skips. Reports come every few seconds.
const lateReportScanLimit = 64

// lookupStreamStartFromEventLogScope returns the first live event after the
// stream's prior end and the ingest session of the window's first
// stream_start: Foghorn stamps a push session's stream_start with its ingest
// session id as event_id. A report of an already ended session that arrived
// after that session's end does not start the next one.
func (h *AnalyticsHandler) lookupStreamStartFromEventLogScope(ctx context.Context, lookup streamStartLookup, fallbackEndedAtMS int64, nodeID, clusterID, internalName string) streamStart {
	var after time.Time
	var start streamStart
	for range lateReportScanLimit {
		start = h.firstLiveEventInScope(ctx, lookup, fallbackEndedAtMS, after, nodeID, clusterID, internalName)
		if start.startedAtMS <= 0 {
			return streamStart{}
		}
		late, err := h.startsAtEndedSessionReport(ctx, lookup, start.startedAtMS)
		if err != nil {
			h.logger.WithError(err).Debug("Late stream report lookup failed")
			return start
		}
		if !late {
			return start
		}
		after = time.UnixMilli(start.startedAtMS).UTC()
	}
	return start
}

// firstLiveEventInScope returns the first live event of the session's window
// later than after.
func (h *AnalyticsHandler) firstLiveEventInScope(ctx context.Context, lookup streamStartLookup, fallbackEndedAtMS int64, after time.Time, nodeID, clusterID, internalName string) streamStart {
	endedAt := time.UnixMilli(fallbackEndedAtMS).UTC()
	// stream_event_log timestamps have one-second precision, while the durable
	// raw trigger fence has millisecond precision. Without truncating the prior
	// end boundary, this STREAM_END's own event-log row (for example 47.000)
	// compares less than its raw receipt time (47.277) and is mistaken for the
	// preceding session end, excluding every valid start.
	priorEndBefore := endedAt.Truncate(time.Second)
	// A node ends one session of a stream at a time, so its prior end bounds
	// the start whichever cluster that end was recorded under.
	priorEndClusterID := clusterID
	if nodeID != "" {
		priorEndClusterID = ""
	}
	if after.IsZero() {
		after = time.Unix(0, 0).UTC()
	}
	rows, err := h.clickhouse.Query(ctx, `
		SELECT
			toUnixTimestamp64Milli(toDateTime64(min(timestamp), 3)),
			argMinIf(toString(event_id), timestamp, event_type = 'stream_start')
		FROM periscope.stream_event_log
		WHERE tenant_id = ?
		  AND stream_id = ?
		  AND (? = '' OR node_id = ?)
		  AND (? = '' OR cluster_id = ?)
		  AND (? = '' OR internal_name = ?)
		  AND timestamp <= ?
		  AND timestamp > ?
		  AND timestamp > ifNull((
		      SELECT max(timestamp)
		      FROM periscope.stream_event_log
		      WHERE tenant_id = ?
		        AND stream_id = ?
		        AND (? = '' OR node_id = ?)
		        AND (? = '' OR cluster_id = ?)
		        AND (? = '' OR internal_name = ?)
		        AND event_type = 'stream_end'
		        AND toString(event_id) != ?
		        AND timestamp < ?
		  ), toDateTime(0))
		  AND (
		      event_type = 'stream_start'
		      OR (event_type IN ('stream_lifecycle', 'stream_buffer', 'track_list_update') AND status = 'live')
		  )
		LIMIT 1`,
		lookup.tenantID, lookup.streamID,
		nodeID, nodeID,
		clusterID, clusterID,
		internalName, internalName,
		endedAt, after,
		lookup.tenantID, lookup.streamID,
		nodeID, nodeID,
		priorEndClusterID, priorEndClusterID,
		internalName, internalName,
		lookup.endEventID, priorEndBefore)
	if err != nil {
		h.logger.WithError(err).Debug("Stream start event-log lookup failed")
		return streamStart{}
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return streamStart{}
	}
	var start streamStart
	if err := rows.Scan(&start.startedAtMS, &start.ingestSessionID); err != nil {
		h.logger.WithError(err).Debug("Stream start event-log lookup scan failed")
		return streamStart{}
	}
	if start.startedAtMS <= 0 || start.startedAtMS > fallbackEndedAtMS {
		return streamStart{}
	}
	start.ingestSessionID = ingestSessionID(start.ingestSessionID)
	return start
}

// startsAtEndedSessionReport reports whether the live events at startedAtMS
// are lifecycle reports of a session that another end than the looked-up
// session's closed. A stream_start at that time makes it a real start.
func (h *AnalyticsHandler) startsAtEndedSessionReport(ctx context.Context, lookup streamStartLookup, startedAtMS int64) (bool, error) {
	rows, err := h.clickhouse.Query(ctx, `
		SELECT event_type, JSONExtractString(event_data, 'ingest_generation') AS report_session_id,
			min(JSONExtractInt(event_data, 'started_at')) AS session_started_at
		FROM periscope.stream_event_log
		WHERE tenant_id = ? AND stream_id = ? AND timestamp = ?
		  AND (event_type = 'stream_start'
		       OR (event_type IN ('stream_lifecycle', 'stream_buffer', 'track_list_update') AND status = 'live'))
		GROUP BY event_type, report_session_id`,
		lookup.tenantID, lookup.streamID, time.UnixMilli(startedAtMS).UTC())
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var reported []liveStreamSession
	for rows.Next() {
		var eventType, sessionID string
		var sessionStartedAt int64
		if scanErr := rows.Scan(&eventType, &sessionID, &sessionStartedAt); scanErr != nil {
			return false, scanErr
		}
		sessionID = ingestSessionID(sessionID)
		if eventType != "stream_lifecycle" || sessionID == "" || ingestsession.EndEventID(sessionID) == lookup.endEventID {
			return false, nil
		}
		// A report without a start (the epoch) searches all retained ends.
		reported = append(reported, liveStreamSession{
			tenantID: lookup.tenantID.String(), streamID: lookup.streamID.String(), nodeID: lookup.nodeID,
			ingestSessionID: sessionID, startedAtMS: sessionStartedAt * 1000,
		})
	}
	if rowsErr := rows.Err(); rowsErr != nil || len(reported) == 0 {
		return false, rowsErr
	}
	ended, err := h.endedLiveSessions(ctx, reported)
	return err == nil && len(ended) == len(reported), err
}

// ingestSessionID normalizes a Foghorn ingest session id, a UUID, and reads
// anything else, including the zero UUID, as no session.
func ingestSessionID(raw string) string {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return ""
	}
	return id.String()
}

// normalizeCountryCode keys a session's country for the FixedString(2)
// column. A viewer without a known country gets "--", the marker viewer
// connection events and routing decisions store, so viewer-hours and geo
// rollups agree with viewer sessions.
func normalizeCountryCode(cc string) string {
	cc = strings.ToUpper(strings.TrimSpace(cc))
	if len(cc) < 2 {
		return "--"
	}
	return cc[:2]
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func absDeltaUint32(a, b uint32) uint32 {
	if a > b {
		return a - b
	}
	return b - a
}

func absDeltaUint64(a, b uint64) uint64 {
	if a > b {
		return a - b
	}
	return b - a
}

func absDeltaFloat64(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// sessionTimeSharesToTuples turns the proto's repeated SessionTimeShare into
// the [][]any shape the ClickHouse driver writes into
// Array(Tuple(name LowCardinality(String), seconds UInt32)). Returns nil if
// the input is empty so the column default ([]) applies.
func sessionTimeSharesToTuples(shares []*ipcpb.SessionTimeShare) [][]any {
	if len(shares) == 0 {
		return nil
	}
	out := make([][]any, 0, len(shares))
	for _, s := range shares {
		if s == nil {
			continue
		}
		out = append(out, []any{s.GetName(), s.GetSeconds()})
	}
	return out
}
