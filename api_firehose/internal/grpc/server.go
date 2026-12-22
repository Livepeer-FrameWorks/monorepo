package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/analyticsevents"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"

	"github.com/prometheus/client_golang/prometheus"

	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"
	"github.com/google/uuid"
)

// DecklogMetrics holds all Prometheus metrics for Decklog. Decklog is a
// Kafka producer only — there is no consumer lag to track.
type DecklogMetrics struct {
	EventsIngested     *prometheus.CounterVec
	ProcessingDuration *prometheus.HistogramVec
	KafkaMessages      *prometheus.CounterVec
	GRPCRequests       *prometheus.CounterVec
	KafkaDuration      *prometheus.HistogramVec
}

type DecklogServer struct {
	ipcpb.UnimplementedDecklogServiceServer
	producer           kafka.ProducerInterface
	logger             logging.Logger
	metrics            *DecklogMetrics
	serviceEventsTopic string
	// rawTriggersTopic is the audit/replay topic that carries the original
	// MistTrigger envelope (one Kafka record per trigger Periscope ingests
	// into raw_mist_triggers). Decklog publishes to this topic only for
	// final/accounting triggers — see triggerTypesForRawJournal. Empty
	// disables raw-journal publishing.
	rawTriggersTopic string
	// SourceRegion / SourceClusterID identify this Decklog instance for
	// envelope v2 backfill. When a producer emits an event without stamping
	// source_region or source_cluster_id, Decklog fills them with these
	// values so MirrorMaker fan-in consumers always see a non-empty source.
	sourceRegion    string
	sourceClusterID string
}

// DecklogServerConfig carries optional construction parameters for the
// Decklog gRPC server. Zero-value fields fall back to defaults documented
// inline in NewDecklogServerWithConfig.
type DecklogServerConfig struct {
	ServiceEventsTopic string
	// RawTriggersTopic is the Kafka topic where Decklog republishes the
	// raw MistTrigger envelope for final/accounting triggers. Periscope
	// consumes it into the raw_mist_triggers audit table. Default
	// "analytics.raw_mist_triggers"; set to "-" to disable.
	RawTriggersTopic string
	SourceRegion     string
	SourceClusterID  string
}

func NewDecklogServer(producer kafka.ProducerInterface, logger logging.Logger, metrics *DecklogMetrics, serviceEventsTopic string) *DecklogServer {
	return NewDecklogServerWithConfig(producer, logger, metrics, DecklogServerConfig{ServiceEventsTopic: serviceEventsTopic})
}

func NewDecklogServerWithConfig(producer kafka.ProducerInterface, logger logging.Logger, metrics *DecklogMetrics, cfg DecklogServerConfig) *DecklogServer {
	topic := cfg.ServiceEventsTopic
	if topic == "" {
		topic = topology.TopicServiceEvents
	}
	rawTopic := cfg.RawTriggersTopic
	switch rawTopic {
	case "":
		rawTopic = topology.TopicRawMistTriggers
	case "-":
		rawTopic = ""
	}
	return &DecklogServer{
		producer:           producer,
		logger:             logger,
		metrics:            metrics,
		serviceEventsTopic: topic,
		rawTriggersTopic:   rawTopic,
		sourceRegion:       cfg.SourceRegion,
		sourceClusterID:    cfg.SourceClusterID,
	}
}

// triggerTypesForRawJournal is a subset of the durable-ack set Foghorn
// acks and Helmsman WALs (mist.IsDurableTriggerType in
// pkg/mist/triggers.go — PUSH_INPUT_CLOSE is durable but not
// journaled). Decklog republishes the raw MistTrigger envelope to
// rawTriggersTopic only for these trigger types so the audit table
// stays focused on final/accounting facts.
var triggerTypesForRawJournal = map[string]struct{}{
	"USER_END":                            {},
	"STREAM_END":                          {},
	"RECORDING_END":                       {},
	"RECORDING_SEGMENT":                   {},
	"LIVEPEER_SEGMENT_COMPLETE":           {},
	"PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE": {},
	"RESTREAM_STATUS_FINAL":               {},
}

// convertProtobufToKafkaEvent converts any protobuf message to kafka.AnalyticsEvent with transparent JSON serialization
func (s *DecklogServer) convertProtobufToKafkaEvent(msg any, eventType, source, tenantID string) (*kafka.AnalyticsEvent, error) {
	// Tenant ID should be enriched by Foghorn; do not normalize to zero UUID.
	normalized := tenantID
	if normalized == "" || !isValidUUID(normalized) {
		// Reject to avoid polluting Kafka with un-attributed events.
		s.logger.WithFields(logging.Fields{
			"event_type": eventType,
			"tenant_id":  tenantID,
		}).Error("Rejected event: missing or invalid tenant_id")
		if s.metrics != nil && s.metrics.EventsIngested != nil {
			s.metrics.EventsIngested.WithLabelValues(eventType, "tenant_rejected").Inc()
		}
		return nil, fmt.Errorf("tenant_id required for event_type %s", eventType)
	}
	// Serialize the entire protobuf message to JSON transparently
	marshaler := protojson.MarshalOptions{
		UseProtoNames:   true,
		EmitUnpopulated: false,
	}

	protoMsg, ok := msg.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("unexpected message type %T", msg)
	}

	jsonBytes, err := marshaler.Marshal(protoMsg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal protobuf message: %w", err)
	}

	// Parse JSON into map for Data field - this is the transparent representation
	var dataMap map[string]any
	if err := json.Unmarshal(jsonBytes, &dataMap); err != nil {
		return nil, fmt.Errorf("failed to parse JSON to map: %w", err)
	}

	event := &kafka.AnalyticsEvent{
		EventID:         generateEventID(),
		EventType:       eventType,
		Timestamp:       time.Now(),
		Source:          source,
		TenantID:        normalized,
		Data:            dataMap, // Transparent protobuf message as JSON
		SourceRegion:    s.sourceRegion,
		SourceClusterID: s.sourceClusterID,
	}

	return event, nil
}

func isValidUUID(s string) bool {
	if s == "" {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}

func generateEventID() string {
	return uuid.New().String()
}

func stableMistTriggerEventID(trigger *ipcpb.MistTrigger) string {
	if trigger == nil {
		return ""
	}
	if eventID := trigger.GetEventId(); isValidUUID(eventID) {
		return eventID
	}
	if sourceEventID := trigger.GetRequestId(); sourceEventID != "" {
		return uuid.NewSHA1(uuid.NameSpaceURL, []byte("frameworks:mist-trigger:"+sourceEventID)).String()
	}
	return ""
}

// SendServiceEvent handles service-plane events and publishes to the service_events topic
func (s *DecklogServer) SendServiceEvent(ctx context.Context, event *ipcpb.ServiceEvent) (*emptypb.Empty, error) {
	start := time.Now()

	if s.metrics != nil {
		s.metrics.GRPCRequests.WithLabelValues("SendServiceEvent", "requested").Inc()
	}

	if event == nil {
		return nil, fmt.Errorf("service event cannot be nil")
	}

	eventID := event.GetEventId()
	if eventID == "" {
		eventID = generateEventID()
	}

	eventType := event.GetEventType()
	if eventType == "" {
		eventType = "unknown"
	}

	tenantID := event.GetTenantId()
	platformScoped := tenantID == "" && serviceevents.PlatformScoped(eventType)
	if !platformScoped && (tenantID == "" || !isValidUUID(tenantID)) {
		if s.metrics != nil && s.metrics.EventsIngested != nil {
			s.metrics.EventsIngested.WithLabelValues(eventType, "tenant_missing").Inc()
		}
		return nil, fmt.Errorf("tenant_id required for service event type %s", eventType)
	}

	timestamp := time.Now()
	if event.Timestamp != nil {
		timestamp = event.Timestamp.AsTime()
	}

	data, err := serviceEventPayloadToMap(event)
	if err != nil {
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendServiceEvent", "conversion_error").Inc()
		}
		return nil, fmt.Errorf("failed to convert service event payload: %w", err)
	}
	if data == nil {
		data = map[string]any{}
	}

	serviceEvent := &kafka.ServiceEvent{
		EventID:               eventID,
		EventType:             eventType,
		Timestamp:             timestamp,
		Source:                event.GetSource(),
		TenantID:              tenantID,
		UserID:                event.GetUserId(),
		ResourceType:          event.GetResourceType(),
		ResourceID:            event.GetResourceId(),
		Data:                  data,
		SourceRegion:          event.GetSourceRegion(),
		SourceClusterID:       event.GetSourceClusterId(),
		StreamOriginRegion:    event.GetStreamOriginRegion(),
		StreamOriginClusterID: event.GetStreamOriginClusterId(),
		SchemaVersion:         event.GetSchemaVersion(),
		CorrelationID:         event.GetCorrelationId(),
		CausationID:           event.GetCausationId(),
		ActorAuthType:         event.GetActorAuthType(),
		ActorTokenHash:        event.GetActorTokenHash(),
	}
	// Envelope v2 backfill: legacy producers don't stamp source_region or
	// source_cluster_id; fall back to Decklog's own identity so MirrorMaker
	// fan-in consumers always see a non-empty source.
	if serviceEvent.SourceRegion == "" {
		serviceEvent.SourceRegion = s.sourceRegion
	}
	if serviceEvent.SourceClusterID == "" {
		serviceEvent.SourceClusterID = s.sourceClusterID
	}

	payload, err := json.Marshal(serviceEvent)
	if err != nil {
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendServiceEvent", "conversion_error").Inc()
		}
		return nil, fmt.Errorf("failed to marshal service event: %w", err)
	}

	headers := map[string]string{
		"source":     serviceEvent.Source,
		"event_type": serviceEvent.EventType,
	}
	if tenantID != "" {
		headers["tenant_id"] = tenantID
	}
	if serviceEvent.SourceRegion != "" {
		headers["source_region"] = serviceEvent.SourceRegion
	}
	if serviceEvent.SourceClusterID != "" {
		headers["source_cluster_id"] = serviceEvent.SourceClusterID
	}
	if serviceEvent.StreamOriginRegion != "" {
		headers["stream_origin_region"] = serviceEvent.StreamOriginRegion
	}
	if serviceEvent.StreamOriginClusterID != "" {
		headers["stream_origin_cluster_id"] = serviceEvent.StreamOriginClusterID
	}

	kafkaStart := time.Now()
	if err := s.producer.ProduceMessage(s.serviceEventsTopic, []byte(eventID), payload, headers); err != nil {
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendServiceEvent", "kafka_error").Inc()
			s.metrics.KafkaMessages.WithLabelValues(s.serviceEventsTopic, "publish", "error").Inc()
		}
		return nil, fmt.Errorf("failed to publish service event: %w", err)
	}

	if s.metrics != nil {
		s.metrics.EventsIngested.WithLabelValues(eventType, "processed").Inc()
		s.metrics.ProcessingDuration.WithLabelValues(eventType).Observe(time.Since(start).Seconds())
		s.metrics.GRPCRequests.WithLabelValues("SendServiceEvent", "success").Inc()
		s.metrics.KafkaMessages.WithLabelValues(s.serviceEventsTopic, "publish", "success").Inc()
		s.metrics.KafkaDuration.WithLabelValues("publish").Observe(time.Since(kafkaStart).Seconds())
	}

	s.logger.WithFields(logging.Fields{
		"event_type": eventType,
		"tenant_id":  tenantID,
		"event_id":   eventID,
		"topic":      s.serviceEventsTopic,
	}).Debug("Service event sent to Kafka")

	return &emptypb.Empty{}, nil
}

func serviceEventPayloadToMap(event *ipcpb.ServiceEvent) (map[string]any, error) {
	if event == nil {
		return map[string]any{}, nil
	}

	switch payload := event.GetPayload().(type) {
	case *ipcpb.ServiceEvent_ApiRequestBatch:
		return protoMessageToMap(payload.ApiRequestBatch)
	case *ipcpb.ServiceEvent_AuthEvent:
		return protoMessageToMap(payload.AuthEvent)
	case *ipcpb.ServiceEvent_TenantEvent:
		return protoMessageToMap(payload.TenantEvent)
	case *ipcpb.ServiceEvent_ClusterEvent:
		return protoMessageToMap(payload.ClusterEvent)
	case *ipcpb.ServiceEvent_StreamChangeEvent:
		return protoMessageToMap(payload.StreamChangeEvent)
	case *ipcpb.ServiceEvent_BillingEvent:
		return protoMessageToMap(payload.BillingEvent)
	case *ipcpb.ServiceEvent_SupportEvent:
		return protoMessageToMap(payload.SupportEvent)
	case *ipcpb.ServiceEvent_ArtifactEvent:
		return protoMessageToMap(payload.ArtifactEvent)
	case *ipcpb.ServiceEvent_ArtifactNodeCopyEvent:
		return protoMessageToMap(payload.ArtifactNodeCopyEvent)
	case *ipcpb.ServiceEvent_IncidentEvent:
		return protoMessageToMap(payload.IncidentEvent)
	case *ipcpb.ServiceEvent_ApiAuthFailureBatch:
		return protoMessageToMap(payload.ApiAuthFailureBatch)
	case *ipcpb.ServiceEvent_IngestRefusalBatch:
		return protoMessageToMap(payload.IngestRefusalBatch)
	case *ipcpb.ServiceEvent_AuthorizationDenialBatch:
		return protoMessageToMap(payload.AuthorizationDenialBatch)
	case *ipcpb.ServiceEvent_OperatorActionEvent:
		return protoMessageToMap(payload.OperatorActionEvent)
	default:
		return map[string]any{}, nil
	}
}

func protoMessageToMap(msg proto.Message) (map[string]any, error) {
	if msg == nil {
		return map[string]any{}, nil
	}

	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}

	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("unmarshal payload: %w", err)
	}

	return out, nil
}

// unwrapMistTrigger returns the envelope with its analytics_events type and
// tenant. The type is empty for a payload no analytics_events consumer
// handles (analyticsevents.UnroutedTriggerPayloads).
func (s *DecklogServer) unwrapMistTrigger(trigger *ipcpb.MistTrigger) (proto.Message, string, string) {
	tenantID := ""
	if trigger.TenantId != nil {
		tenantID = *trigger.TenantId
	}
	eventType, routed := analyticsevents.TriggerEventType(trigger)
	if !routed {
		eventType = ""
	}

	switch payload := trigger.GetTriggerPayload().(type) {
	case *ipcpb.MistTrigger_StreamLifecycleUpdate:
		if payload.StreamLifecycleUpdate.TenantId != nil {
			tenantID = *payload.StreamLifecycleUpdate.TenantId
		}
	case *ipcpb.MistTrigger_ClientLifecycleBatch:
		if payload.ClientLifecycleBatch.TenantId != nil {
			tenantID = *payload.ClientLifecycleBatch.TenantId
		}
	case *ipcpb.MistTrigger_PlaybackBootTrace:
		if payload.PlaybackBootTrace.TenantId != nil {
			tenantID = *payload.PlaybackBootTrace.TenantId
		}
	case *ipcpb.MistTrigger_PlaybackSessionQoe:
		if payload.PlaybackSessionQoe.TenantId != nil {
			tenantID = *payload.PlaybackSessionQoe.TenantId
		}
	case *ipcpb.MistTrigger_NodeLifecycleUpdate:
		if payload.NodeLifecycleUpdate.TenantId != nil {
			tenantID = *payload.NodeLifecycleUpdate.TenantId
		}
	case *ipcpb.MistTrigger_LoadBalancingData:
		if payload.LoadBalancingData.TenantId != nil {
			tenantID = *payload.LoadBalancingData.TenantId
		}
	case *ipcpb.MistTrigger_ClipLifecycleData:
		if payload.ClipLifecycleData.TenantId != nil {
			tenantID = *payload.ClipLifecycleData.TenantId
		}
	case *ipcpb.MistTrigger_DvrLifecycleData:
		if payload.DvrLifecycleData.TenantId != nil {
			tenantID = *payload.DvrLifecycleData.TenantId
		}
	case *ipcpb.MistTrigger_StorageLifecycleData:
		if payload.StorageLifecycleData.TenantId != nil {
			tenantID = *payload.StorageLifecycleData.TenantId
		}
	case *ipcpb.MistTrigger_ProcessBilling:
		if payload.ProcessBilling.TenantId != nil {
			tenantID = *payload.ProcessBilling.TenantId
		}
	case *ipcpb.MistTrigger_StorageSnapshot:
		if payload.StorageSnapshot.TenantId != nil {
			tenantID = *payload.StorageSnapshot.TenantId
		}
	case *ipcpb.MistTrigger_VodLifecycleData:
		if payload.VodLifecycleData.TenantId != nil {
			tenantID = *payload.VodLifecycleData.TenantId
		}
	case *ipcpb.MistTrigger_FederationEventData:
		if payload.FederationEventData.TenantId != nil {
			tenantID = *payload.FederationEventData.TenantId
		}
	}

	return trigger, eventType, tenantID
}

// SendEvent handles all enriched events through a unified MistTrigger envelope
func (s *DecklogServer) SendEvent(ctx context.Context, trigger *ipcpb.MistTrigger) (*emptypb.Empty, error) {
	start := time.Now()

	// Track gRPC request
	if s.metrics != nil {
		s.metrics.GRPCRequests.WithLabelValues("SendEvent", "requested").Inc()
	}
	if trigger == nil {
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendEvent", "invalid_request").Inc()
		}
		return nil, fmt.Errorf("mist trigger cannot be nil")
	}
	trigger = sanitizePushLifecycleEnvelope(trigger)
	trigger = mist.SanitizeViewerTelemetry(trigger)

	// Unwrap inner payload and determine event type + tenant
	msg, eventType, tenantID := s.unwrapMistTrigger(trigger)
	if eventType == "" {
		// A declared-unrouted payload is acknowledged without publishing: a
		// sender from an older release may still forward it during a rollout,
		// and nothing downstream would consume it.
		if payload, unrouted := analyticsevents.UnroutedTriggerPayload(trigger); unrouted {
			if s.metrics != nil {
				if s.metrics.EventsIngested != nil {
					s.metrics.EventsIngested.WithLabelValues(payload, "unrouted").Inc()
				}
				s.metrics.GRPCRequests.WithLabelValues("SendEvent", "unrouted").Inc()
			}
			s.logger.WithFields(logging.Fields{
				"trigger_type": trigger.GetTriggerType(),
				"payload":      payload,
				"node_id":      trigger.GetNodeId(),
			}).Debug("Acknowledged MistTrigger payload that no analytics_events consumer handles")
			return &emptypb.Empty{}, nil
		}
		if s.metrics != nil {
			if s.metrics.EventsIngested != nil {
				s.metrics.EventsIngested.WithLabelValues("unknown", "rejected").Inc()
			}
			s.metrics.GRPCRequests.WithLabelValues("SendEvent", "invalid_request").Inc()
		}
		s.logger.WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"node_id":      trigger.GetNodeId(),
		}).Warn("Rejected MistTrigger with an empty or unknown payload")
		return nil, status.Error(codes.InvalidArgument, "MistTrigger payload is empty or unknown to this Decklog")
	}
	if s.metrics != nil && s.metrics.EventsIngested != nil {
		s.metrics.EventsIngested.WithLabelValues(eventType, "received").Inc()
	}

	// Convert to analytics event with transparent protobuf serialization of the full envelope
	analyticsEvent, err := s.convertProtobufToKafkaEvent(msg, eventType, "foghorn", tenantID)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"node_id":      trigger.GetNodeId(),
		}).Error("Failed to convert event to analytics message")
		if s.metrics != nil {
			if s.metrics.EventsIngested != nil {
				s.metrics.EventsIngested.WithLabelValues(eventType, "conversion_error").Inc()
			}
			s.metrics.GRPCRequests.WithLabelValues("SendEvent", "conversion_error").Inc()
		}
		return nil, err
	}

	// Mist timestamps can be epoch seconds or milliseconds. Typed events and raw
	// accounting facts must share the observation clock across delayed forwarding and replay.
	if observed := trigger.GetTimestamp(); observed > 0 {
		if observed < 1_000_000_000_000 {
			analyticsEvent.Timestamp = time.Unix(observed, 0).UTC()
		} else {
			analyticsEvent.Timestamp = time.UnixMilli(observed).UTC()
		}
	}

	// Envelope v2 fields from the MistTrigger override Decklog-level defaults.
	// cluster_id (33) / origin_cluster_id (37) on the trigger play the
	// source_cluster_id / stream_origin_cluster_id roles; the new region
	// fields complete the pair. Producer-stamped values win; otherwise the
	// Decklog instance's local source identity stands (set in convert).
	if v := trigger.GetSourceRegion(); v != "" {
		analyticsEvent.SourceRegion = v
	}
	if v := trigger.GetClusterId(); v != "" {
		analyticsEvent.SourceClusterID = v
	}
	if v := trigger.GetStreamOriginRegion(); v != "" {
		analyticsEvent.StreamOriginRegion = v
	}
	if v := trigger.GetOriginClusterId(); v != "" {
		analyticsEvent.StreamOriginClusterID = v
	}
	if v := trigger.GetSchemaVersion(); v != 0 {
		analyticsEvent.SchemaVersion = v
	}
	if v := trigger.GetCorrelationId(); v != "" {
		analyticsEvent.CorrelationID = v
	}
	if v := trigger.GetCausationId(); v != "" {
		analyticsEvent.CausationID = v
	}
	if v := stableMistTriggerEventID(trigger); v != "" {
		analyticsEvent.EventID = v
	}

	// Note: stream-level fields are in the protobuf data, not top-level Kafka fields

	// Publish to Kafka
	kafkaStart := time.Now()
	if err := s.producer.PublishTypedEvent(analyticsEvent); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"node_id":      trigger.GetNodeId(),
		}).Error("Failed to publish event")
		if s.metrics != nil {
			if s.metrics.EventsIngested != nil {
				s.metrics.EventsIngested.WithLabelValues(eventType, "publish_error").Inc()
			}
			s.metrics.GRPCRequests.WithLabelValues("SendEvent", "kafka_error").Inc()
			s.metrics.KafkaMessages.WithLabelValues("analytics_events", "publish", "error").Inc()
		}
		return nil, err
	}

	// Track success
	if s.metrics != nil {
		// Operation label = publish, topic accounted in KafkaMessages
		s.metrics.KafkaDuration.WithLabelValues("publish").Observe(time.Since(kafkaStart).Seconds())
		// event_type label should use the derived eventType, not the source
		s.metrics.EventsIngested.WithLabelValues(eventType, "processed").Inc()
		s.metrics.ProcessingDuration.WithLabelValues(eventType).Observe(time.Since(start).Seconds())
		s.metrics.GRPCRequests.WithLabelValues("SendEvent", "success").Inc()
		s.metrics.KafkaMessages.WithLabelValues("analytics_events", "publish", "success").Inc()
	}

	s.logger.WithFields(logging.Fields{
		"trigger_type": trigger.GetTriggerType(),
		"node_id":      trigger.GetNodeId(),
		"tenant_id":    tenantID,
		"event_id":     analyticsEvent.EventID,
	}).Debug("Event sent to Kafka")

	// For final/accounting triggers, republish the raw MistTrigger envelope
	// to the audit topic so Periscope can populate raw_mist_triggers. If this
	// fails, return the error so Helmsman's WAL retries. The typed event_id is
	// deterministic for durable triggers, so retrying cannot double-insert the
	// typed fact downstream.
	if err := s.publishRawMistTrigger(trigger, tenantID); err != nil {
		return nil, err
	}

	return &emptypb.Empty{}, nil
}

func sanitizePushLifecycleEnvelope(trigger *ipcpb.MistTrigger) *ipcpb.MistTrigger {
	if trigger == nil || (trigger.GetPushOutStart() == nil && trigger.GetPushEnd() == nil) {
		return trigger
	}
	clean, ok := proto.Clone(trigger).(*ipcpb.MistTrigger)
	if !ok {
		return trigger
	}
	if start := clean.GetPushOutStart(); start != nil {
		start.PushTarget = ""
	}
	if end := clean.GetPushEnd(); end != nil {
		end.TargetUriBefore = ""
		end.TargetUriAfter = ""
		end.LogMessages = ""
	}
	return clean
}

// publishRawMistTrigger forwards the original MistTrigger envelope to the
// audit/replay topic: the final/accounting trigger types in
// triggerTypesForRawJournal, and every durable trigger Helmsman could not
// parse, whose raw body can only be reparsed from this journal.
func (s *DecklogServer) publishRawMistTrigger(trigger *ipcpb.MistTrigger, tenantID string) error {
	if s.rawTriggersTopic == "" {
		return nil
	}
	triggerType := trigger.GetTriggerType()
	_, accounting := triggerTypesForRawJournal[triggerType]
	if !accounting && trigger.GetRawMistWebhook() == nil {
		return nil
	}
	sourceEventID := trigger.GetRequestId()
	if sourceEventID == "" {
		// Without the stable source_event_id we cannot dedupe downstream;
		// fail the durable path rather than acking an unkeyed final trigger.
		if s.metrics != nil && s.metrics.KafkaMessages != nil {
			s.metrics.KafkaMessages.WithLabelValues(s.rawTriggersTopic, "publish", "missing_source_id").Inc()
		}
		return fmt.Errorf("missing source_event_id for raw MistTrigger")
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"trigger_type":    triggerType,
			"source_event_id": sourceEventID,
		}).Warn("Failed to marshal MistTrigger for raw journal")
		if s.metrics != nil && s.metrics.KafkaMessages != nil {
			s.metrics.KafkaMessages.WithLabelValues(s.rawTriggersTopic, "publish", "marshal_error").Inc()
		}
		return fmt.Errorf("marshal raw MistTrigger: %w", err)
	}
	headers := map[string]string{
		"trigger_type":    triggerType,
		"node_id":         trigger.GetNodeId(),
		"source_event_id": sourceEventID,
		"tenant_id":       tenantID,
	}
	if err := s.producer.ProduceMessage(s.rawTriggersTopic, []byte(sourceEventID), payload, headers); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"trigger_type":    triggerType,
			"source_event_id": sourceEventID,
			"topic":           s.rawTriggersTopic,
		}).Warn("Failed to publish raw MistTrigger to audit topic")
		if s.metrics != nil && s.metrics.KafkaMessages != nil {
			s.metrics.KafkaMessages.WithLabelValues(s.rawTriggersTopic, "publish", "error").Inc()
		}
		return fmt.Errorf("publish raw MistTrigger: %w", err)
	}
	if s.metrics != nil && s.metrics.KafkaMessages != nil {
		s.metrics.KafkaMessages.WithLabelValues(s.rawTriggersTopic, "publish", "success").Inc()
	}
	return nil
}

// SendGatewayTelemetry handles per-orchestrator telemetry from Livepeer
// gateways. Discovery/state events are attributed to the cluster owner;
// transcode/AI outcome events are attributed to the stream tenant and also
// carry cluster-owner metadata for dual-attribution joins.
func (s *DecklogServer) SendGatewayTelemetry(ctx context.Context, event *ipcpb.GatewayTelemetryEvent) (*emptypb.Empty, error) {
	start := time.Now()

	if s.metrics != nil {
		s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "requested").Inc()
	}
	if event == nil {
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "invalid_request").Inc()
		}
		return nil, fmt.Errorf("gateway telemetry event cannot be nil")
	}
	if event.GetSchemaVersion() >= 3 {
		if event.GetNetworkId() == "" || event.GetEnvironment() == "" || (event.GetProducerKind() != "gateway" && event.GetProducerKind() != "prober") || event.GetGatewayId() == "" || event.GetClusterId() == "" {
			return nil, fmt.Errorf("schema v3 requires an explicit network, environment and producer identity")
		}
		if event.GetTimestamp() == nil || event.GetTimestamp().CheckValid() != nil {
			return nil, fmt.Errorf("schema v3 requires a valid observation timestamp")
		}
	}

	clusterOwnerTenantID := event.GetClusterOwnerTenantId()
	if !isValidUUID(clusterOwnerTenantID) {
		s.logger.WithFields(logging.Fields{
			"gateway_id":              event.GetGatewayId(),
			"cluster_id":              event.GetClusterId(),
			"stream_tenant_id":        event.GetStreamTenantId(),
			"cluster_owner_tenant_id": clusterOwnerTenantID,
		}).Error("Rejected gateway telemetry: missing or invalid cluster_owner_tenant_id")
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "tenant_rejected").Inc()
		}
		return nil, fmt.Errorf("gateway telemetry: cluster_owner_tenant_id (valid UUID) is required")
	}

	var (
		payload           proto.Message
		effectiveTenantID = clusterOwnerTenantID
	)
	eventType, _ := analyticsevents.GatewayTelemetryEventType(event)
	switch p := event.GetPayload().(type) {
	case *ipcpb.GatewayTelemetryEvent_Discovery:
		payload = p.Discovery
	case *ipcpb.GatewayTelemetryEvent_State:
		payload = p.State
	case *ipcpb.GatewayTelemetryEvent_Transcode:
		payload = p.Transcode
		if !isValidUUID(event.GetStreamTenantId()) {
			s.logger.WithFields(logging.Fields{
				"gateway_id":              event.GetGatewayId(),
				"cluster_id":              event.GetClusterId(),
				"stream_tenant_id":        event.GetStreamTenantId(),
				"cluster_owner_tenant_id": clusterOwnerTenantID,
			}).Error("Rejected gateway transcode telemetry: missing or invalid stream_tenant_id")
			if s.metrics != nil {
				s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "tenant_rejected").Inc()
			}
			return nil, fmt.Errorf("gateway telemetry: stream_tenant_id (valid UUID) is required for transcode outcomes")
		}
		effectiveTenantID = event.GetStreamTenantId()
	case *ipcpb.GatewayTelemetryEvent_Ai:
		payload = p.Ai
		if !isValidUUID(event.GetStreamTenantId()) {
			s.logger.WithFields(logging.Fields{
				"gateway_id":              event.GetGatewayId(),
				"cluster_id":              event.GetClusterId(),
				"stream_tenant_id":        event.GetStreamTenantId(),
				"cluster_owner_tenant_id": clusterOwnerTenantID,
			}).Error("Rejected gateway AI telemetry: missing or invalid stream_tenant_id")
			if s.metrics != nil {
				s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "tenant_rejected").Inc()
			}
			return nil, fmt.Errorf("gateway telemetry: stream_tenant_id (valid UUID) is required for AI outcomes")
		}
		effectiveTenantID = event.GetStreamTenantId()
	case *ipcpb.GatewayTelemetryEvent_Decision:
		payload = p.Decision
	case *ipcpb.GatewayTelemetryEvent_SegmentResult:
		payload = p.SegmentResult
		if !isValidUUID(event.GetStreamTenantId()) {
			return nil, fmt.Errorf("segment result requires stream_tenant_id")
		}
		effectiveTenantID = event.GetStreamTenantId()
	case *ipcpb.GatewayTelemetryEvent_ObserverReport:
		payload = p.ObserverReport
	default:
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "unknown_event_type").Inc()
		}
		return nil, fmt.Errorf("gateway telemetry: payload oneof is empty or unknown")
	}
	if payload == nil {
		if s.metrics != nil {
			s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "unknown_event_type").Inc()
		}
		return nil, fmt.Errorf("gateway telemetry: payload oneof contains nil %s payload", eventType)
	}

	if s.metrics != nil && s.metrics.EventsIngested != nil {
		s.metrics.EventsIngested.WithLabelValues(eventType, "received").Inc()
	}

	// Serialize the payload using the same transparent protojson approach
	// SendEvent uses, then supplement Data with the gateway/cluster identity
	// so Periscope can query without re-parsing the original wire envelope.
	dataMap, err := protoMessageToMap(payload)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"event_type": eventType,
			"gateway_id": event.GetGatewayId(),
		}).Error("Failed to serialise gateway telemetry payload")
		if s.metrics != nil {
			if s.metrics.EventsIngested != nil {
				s.metrics.EventsIngested.WithLabelValues(eventType, "conversion_error").Inc()
			}
			s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "conversion_error").Inc()
		}
		return nil, err
	}
	dataMap["network_id"] = event.GetNetworkId()
	dataMap["environment"] = event.GetEnvironment()
	dataMap["producer_kind"] = event.GetProducerKind()
	dataMap["gateway_id"] = event.GetGatewayId()
	dataMap["gateway_region"] = event.GetGatewayRegion()
	dataMap["cluster_id"] = event.GetClusterId()
	dataMap["cluster_owner_tenant_id"] = event.GetClusterOwnerTenantId()
	if streamTenant := event.GetStreamTenantId(); streamTenant != "" {
		dataMap["stream_tenant_id"] = streamTenant
	}

	ts := time.Now()
	if event.GetTimestamp() != nil {
		ts = event.GetTimestamp().AsTime()
	}

	eventID := event.GetEventId()
	if eventID == "" {
		if event.GetSchemaVersion() >= 3 {
			return nil, fmt.Errorf("schema v3 requires event_id")
		}
		eventID = generateEventID()
	} else if !isValidUUID(eventID) {
		return nil, fmt.Errorf("invalid event_id")
	}
	producerKind := event.GetProducerKind()
	if producerKind == "" {
		producerKind = "gateway"
	}
	analyticsEvent := &kafka.AnalyticsEvent{
		EventID:         eventID,
		EventType:       eventType,
		Timestamp:       ts,
		Source:          "livepeer-" + producerKind,
		SchemaVersion:   event.GetSchemaVersion(),
		SourceRegion:    event.GetGatewayRegion(),
		SourceClusterID: event.GetClusterId(),
		TenantID:        effectiveTenantID,
		Data:            dataMap,
	}

	kafkaStart := time.Now()
	if err := s.producer.PublishTypedEvent(analyticsEvent); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"event_type": eventType,
			"gateway_id": event.GetGatewayId(),
		}).Error("Failed to publish gateway telemetry")
		if s.metrics != nil {
			if s.metrics.EventsIngested != nil {
				s.metrics.EventsIngested.WithLabelValues(eventType, "publish_error").Inc()
			}
			s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "kafka_error").Inc()
			s.metrics.KafkaMessages.WithLabelValues("analytics_events", "publish", "error").Inc()
		}
		return nil, err
	}

	if s.metrics != nil {
		s.metrics.KafkaDuration.WithLabelValues("publish").Observe(time.Since(kafkaStart).Seconds())
		s.metrics.EventsIngested.WithLabelValues(eventType, "processed").Inc()
		s.metrics.ProcessingDuration.WithLabelValues(eventType).Observe(time.Since(start).Seconds())
		s.metrics.GRPCRequests.WithLabelValues("SendGatewayTelemetry", "success").Inc()
		s.metrics.KafkaMessages.WithLabelValues("analytics_events", "publish", "success").Inc()
	}

	s.logger.WithFields(logging.Fields{
		"event_type": eventType,
		"gateway_id": event.GetGatewayId(),
		"orch_addr":  dataMap["orch_addr"],
		"tenant_id":  effectiveTenantID,
	}).Debug("Gateway telemetry sent to Kafka")

	return &emptypb.Empty{}, nil
}

// GRPCServerConfig contains configuration for creating a Decklog gRPC server
type GRPCServerConfig struct {
	Producer             kafka.ProducerInterface
	Logger               logging.Logger
	Metrics              *DecklogMetrics
	CertFile             string
	KeyFile              string
	AllowInsecure        bool
	ServiceToken         string
	ServiceTokenAccepted string
	MetadataPolicy       middleware.ServiceTokenMetadataPolicy
	// ServiceEventsTopic overrides the topic for ServiceEvent publishing.
	ServiceEventsTopic string
	// RawTriggersTopic overrides the topic Decklog uses to republish the
	// original MistTrigger envelope for the seven final/accounting trigger
	// types. Empty falls back to "analytics.raw_mist_triggers"; "-" disables
	// the journal entirely.
	RawTriggersTopic string
	// SourceRegion / SourceClusterID identify this Decklog instance for
	// envelope v2 backfill. Empty values mean "no backfill at this instance"
	// and the consumer-side dedupe relies on producer-stamped values.
	SourceRegion    string
	SourceClusterID string
}

// NewGRPCServer creates a new gRPC server with proper TLS configuration. It
// waits up to two minutes for the TLS files, and stops waiting when ctx ends.
func NewGRPCServer(ctx context.Context, cfg GRPCServerConfig) (*grpc.Server, error) {
	var opts []grpc.ServerOption

	tlsCfg := grpcutil.ServerTLSConfig{
		CertFile:      cfg.CertFile,
		KeyFile:       cfg.KeyFile,
		AllowInsecure: cfg.AllowInsecure,
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := grpcutil.WaitForServerTLSFiles(waitCtx, tlsCfg, cfg.Logger); err != nil {
		return nil, fmt.Errorf("wait for Decklog gRPC TLS files: %w", err)
	}
	tlsOpt, err := grpcutil.ServerTLS(tlsCfg, cfg.Logger)
	if err != nil {
		return nil, err
	}
	if tlsOpt != nil {
		opts = append(opts, tlsOpt)
	}

	// Chain auth interceptor with logging interceptor
	authInterceptor := middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
		ServiceToken:         cfg.ServiceToken,
		ServiceTokenAccepted: cfg.ServiceTokenAccepted,
		MetadataPolicy:       cfg.MetadataPolicy,
		Logger:               cfg.Logger,
		SkipMethods: []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
		},
	})

	// Add interceptors for logging, metrics, etc.
	opts = append(opts, grpc.ChainUnaryInterceptor(unaryInterceptor(cfg.Logger), authInterceptor))
	opts = append(opts, grpc.StreamInterceptor(streamInterceptor(cfg.Logger)))

	server := grpcutil.NewServer(opts...)
	ipcpb.RegisterDecklogServiceServer(server, NewDecklogServerWithConfig(cfg.Producer, cfg.Logger, cfg.Metrics, DecklogServerConfig{
		ServiceEventsTopic: cfg.ServiceEventsTopic,
		RawTriggersTopic:   cfg.RawTriggersTopic,
		SourceRegion:       cfg.SourceRegion,
		SourceClusterID:    cfg.SourceClusterID,
	}))
	// Register gRPC health checking service
	hs := health.NewServer()
	fwserver.RegisterHealthServer(server, hs)
	reflection.Register(server)
	return server, nil
}

// Interceptors for logging and metrics
func unaryInterceptor(logger logging.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		logger.WithFields(logging.Fields{
			"method":   info.FullMethod,
			"duration": time.Since(start),
			"error":    err,
		}).Debug("gRPC request processed")
		return resp, grpcutil.SanitizeError(err)
	}
}

func streamInterceptor(logger logging.Logger) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		start := time.Now()
		err := handler(srv, stream)
		logger.WithFields(logging.Fields{
			"method":   info.FullMethod,
			"duration": time.Since(start),
			"error":    err,
		}).Debug("gRPC stream processed")
		return grpcutil.SanitizeError(err)
	}
}
