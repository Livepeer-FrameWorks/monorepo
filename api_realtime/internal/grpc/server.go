package grpc

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"frameworks/api_realtime/internal/metrics"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	signalmanpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/signalman"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SignalmanServer implements the gRPC SignalmanService
type SignalmanServer struct {
	signalmanpb.UnimplementedSignalmanServiceServer
	hub     *Hub
	logger  logging.Logger
	metrics *metrics.Metrics

	// shutdown is closed by Shutdown and ends every open Subscribe stream.
	shutdown     chan struct{}
	shutdownOnce sync.Once
}

// Hub manages all connected gRPC streaming clients
type Hub struct {
	clients    map[*Client]bool
	broadcast  chan *signalmanpb.SignalmanEvent
	register   chan *Client
	unregister chan *Client
	logger     logging.Logger
	metrics    *metrics.Metrics
	mutex      sync.RWMutex

	maxConnectionsPerTenant int
}

// Client represents a connected gRPC streaming client
type Client struct {
	stream   signalmanpb.SignalmanService_SubscribeServer
	channels []signalmanpb.Channel
	userID   string
	tenantID string
	// platformAudience is set for a service-token stream without a tenant,
	// the only kind of stream that may subscribe to CHANNEL_PLATFORM.
	platformAudience bool
	// sessionsAudience is set for a service-token stream, the only kind of
	// stream that may subscribe to CHANNEL_SESSIONS.
	sessionsAudience bool
	send             chan *signalmanpb.ServerMessage
	done             chan struct{}
	logger           logging.Logger
	mutex            sync.RWMutex
}

// clientRecv is one Recv result handed from the stream reader to Subscribe.
type clientRecv struct {
	msg *signalmanpb.ClientMessage
	err error
}

// NewSignalmanServer creates a new gRPC server for Signalman
func NewSignalmanServer(logger logging.Logger, m *metrics.Metrics) *SignalmanServer {
	hub := &Hub{
		clients:    make(map[*Client]bool),
		broadcast:  make(chan *signalmanpb.SignalmanEvent, 256),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		logger:     logger,
		metrics:    m,
	}

	server := &SignalmanServer{
		hub:      hub,
		logger:   logger,
		metrics:  m,
		shutdown: make(chan struct{}),
	}

	// Start hub event loop
	go hub.run()

	return server
}

// Shutdown ends every open Subscribe stream with codes.Unavailable so clients
// reconnect to another replica, and rejects new streams the same way. A
// Subscribe stream otherwise stays open until its client leaves, which would
// hold a graceful gRPC stop open. Safe to call more than once.
func (s *SignalmanServer) Shutdown() {
	s.shutdownOnce.Do(func() { close(s.shutdown) })
}

// GetHub returns the hub for external event broadcasting (e.g., from Kafka consumer)
func (s *SignalmanServer) GetHub() *Hub {
	return s.hub
}

// SetMaxConnectionsPerTenant configures the maximum number of active connections per tenant.
// A value <= 0 disables the limit.
func (h *Hub) SetMaxConnectionsPerTenant(limit int) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.maxConnectionsPerTenant = limit
}

// run is the main event loop for the hub
func (h *Hub) run() {
	for {
		select {
		case client := <-h.register:
			h.mutex.Lock()
			h.clients[client] = true
			h.mutex.Unlock()

			// Record metrics
			if h.metrics != nil {
				for _, ch := range client.channels {
					h.metrics.HubConnections.WithLabelValues(channelToString(ch)).Inc()
				}
			}

			h.logger.WithFields(logging.Fields{
				"client_count": len(h.clients),
				"channels":     client.channels,
				"user_id":      client.userID,
				"tenant_id":    client.tenantID,
			}).Info("gRPC client connected")

		case client := <-h.unregister:
			h.mutex.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.send)

				// Record metrics
				if h.metrics != nil {
					for _, ch := range client.channels {
						h.metrics.HubConnections.WithLabelValues(channelToString(ch)).Dec()
					}
				}
			}
			h.mutex.Unlock()

			h.logger.WithFields(logging.Fields{
				"client_count": len(h.clients),
			}).Info("gRPC client disconnected")

		case event := <-h.broadcast:
			h.broadcastEvent(event)
		}
	}
}

// redactSensitiveData removes sensitive fields from event data before broadcast.
// Only redacts client-facing events (viewer connect/disconnect, client lifecycle, messaging content).
// Infrastructure IPs (nodes, load balancing) are NOT redacted.
func redactSensitiveData(event *signalmanpb.SignalmanEvent) {
	if event == nil || event.Data == nil {
		return
	}

	switch p := event.Data.Payload.(type) {
	case *signalmanpb.EventData_ViewerConnect:
		if p.ViewerConnect != nil {
			p.ViewerConnect.Host = "" // Redact client IP
		}
	case *signalmanpb.EventData_ViewerDisconnect:
		if p.ViewerDisconnect != nil {
			p.ViewerDisconnect.Host = "" // Redact client IP
		}
	case *signalmanpb.EventData_ClientLifecycle:
		if p.ClientLifecycle != nil {
			p.ClientLifecycle.Host = "" // Redact client IP
		}
		// LoadBalancingData, NodeLifecycleUpdate - do NOT redact (infrastructure IPs)
	case *signalmanpb.EventData_MessageLifecycle:
		if p.MessageLifecycle != nil {
			p.MessageLifecycle.Content = nil
			p.MessageLifecycle.Subject = nil
		}
	}
}

// broadcastEvent sends an event to all relevant clients
func (h *Hub) broadcastEvent(event *signalmanpb.SignalmanEvent) {
	if event == nil {
		h.logger.Warn("Skipping broadcast of nil event")
		return
	}
	if event.Timestamp == nil {
		event.Timestamp = timestamppb.Now()
	}
	// Redact sensitive fields before broadcasting
	redactSensitiveData(event)

	h.mutex.RLock()
	defer h.mutex.RUnlock()

	messagesSent := 0
	for client := range h.clients {
		if !client.shouldReceive(event) {
			continue
		}

		msg := &signalmanpb.ServerMessage{
			Message: &signalmanpb.ServerMessage_Event{
				Event: event,
			},
		}

		select {
		case client.send <- msg:
			messagesSent++
			// Track message delivery lag
			if h.metrics != nil {
				deliveryLag := time.Since(event.Timestamp.AsTime()).Seconds()
				h.metrics.MessageDeliveryLag.WithLabelValues(
					channelToString(event.Channel),
					eventTypeToString(event.EventType),
				).Observe(deliveryLag)
			}
		default:
			// Client buffer full, mark for disconnect
			h.logger.Warn("Client send buffer full, dropping message")
		}
	}

	// Track hub message metrics
	if h.metrics != nil && messagesSent > 0 {
		h.metrics.HubMessages.WithLabelValues(
			channelToString(event.Channel),
			eventTypeToString(event.EventType),
		).Add(float64(messagesSent))
	}
}

// BroadcastEvent allows external callers (e.g., Kafka consumer) to broadcast events
func (h *Hub) BroadcastEvent(event *signalmanpb.SignalmanEvent) {
	h.broadcast <- event
}

// BroadcastToTenant broadcasts an event to clients of a specific tenant
func (h *Hub) BroadcastToTenant(tenantID string, eventType signalmanpb.EventType, channel signalmanpb.Channel, data *signalmanpb.EventData) {
	event := &signalmanpb.SignalmanEvent{
		EventType: eventType,
		Channel:   channel,
		Data:      data,
		Timestamp: timestamppb.Now(),
		TenantId:  &tenantID,
	}
	if h.metrics != nil && h.metrics.EventsPublished != nil {
		h.metrics.EventsPublished.WithLabelValues(eventType.String(), channelToString(channel)).Inc()
	}
	h.broadcast <- event
}

// BroadcastInfrastructure broadcasts infrastructure events (no tenant scope)
func (h *Hub) BroadcastInfrastructure(eventType signalmanpb.EventType, data *signalmanpb.EventData) {
	event := &signalmanpb.SignalmanEvent{
		EventType: eventType,
		Channel:   signalmanpb.Channel_CHANNEL_SYSTEM,
		Data:      data,
		Timestamp: timestamppb.Now(),
	}
	if h.metrics != nil && h.metrics.EventsPublished != nil {
		h.metrics.EventsPublished.WithLabelValues(eventType.String(), channelToString(signalmanpb.Channel_CHANNEL_SYSTEM)).Inc()
	}
	h.broadcast <- event
}

// BroadcastPlatform broadcasts an event to platform operator audience streams.
// The event carries no tenant: it may describe any tenant's resources.
func (h *Hub) BroadcastPlatform(eventType signalmanpb.EventType, data *signalmanpb.EventData) {
	event := &signalmanpb.SignalmanEvent{
		EventType: eventType,
		Channel:   signalmanpb.Channel_CHANNEL_PLATFORM,
		Data:      data,
		Timestamp: timestamppb.Now(),
	}
	if h.metrics != nil && h.metrics.EventsPublished != nil {
		h.metrics.EventsPublished.WithLabelValues(eventType.String(), channelToString(signalmanpb.Channel_CHANNEL_PLATFORM)).Inc()
	}
	h.broadcast <- event
}

// shouldReceive determines if a client should receive an event
func (c *Client) shouldReceive(event *signalmanpb.SignalmanEvent) bool {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	// Platform events go only to platform audience streams that subscribed to
	// the channel by name, whatever tenant the event names.
	if event.Channel == signalmanpb.Channel_CHANNEL_PLATFORM {
		return c.platformAudience && slices.Contains(c.channels, signalmanpb.Channel_CHANNEL_PLATFORM)
	}

	// Session revocations go only to service streams that subscribed to the
	// channel by name: a tenantless one receives every tenant's, a tenant's
	// one only that tenant's.
	if event.Channel == signalmanpb.Channel_CHANNEL_SESSIONS {
		if !c.sessionsAudience || !slices.Contains(c.channels, signalmanpb.Channel_CHANNEL_SESSIONS) {
			return false
		}
		return c.tenantID == "" || (event.TenantId != nil && *event.TenantId == c.tenantID)
	}

	// Check channel subscription. CHANNEL_ALL covers the legacy channels only:
	// CHANNEL_EVENTS and CHANNEL_SESSIONS carry a different payload contract,
	// so their subscribers name them.
	subscribed := false
	for _, ch := range c.channels {
		if ch == event.Channel || (ch == signalmanpb.Channel_CHANNEL_ALL && event.Channel != signalmanpb.Channel_CHANNEL_EVENTS && event.Channel != signalmanpb.Channel_CHANNEL_SESSIONS) {
			subscribed = true
			break
		}
	}
	if !subscribed {
		return false
	}

	// Apply tenant isolation
	if event.TenantId != nil && *event.TenantId != "" {
		// Tenant-scoped event - only send to matching tenant
		if c.tenantID == "" || c.tenantID != *event.TenantId {
			return false
		}
		return true
	}
	// An event without a tenant describes the platform, so only the platform's
	// own service streams see it, and only on the system channel.
	return c.platformAudience && event.Channel == signalmanpb.Channel_CHANNEL_SYSTEM
}

// Subscribe implements bidirectional streaming for realtime events
func (s *SignalmanServer) Subscribe(stream signalmanpb.SignalmanService_SubscribeServer) error {
	ctx := stream.Context()
	userID := ctxkeys.GetUserID(ctx)
	tenantID := ctxkeys.GetTenantID(ctx)

	client := &Client{
		stream:           stream,
		channels:         []signalmanpb.Channel{},
		userID:           userID,
		tenantID:         tenantID,
		platformAudience: ctxkeys.GetAuthType(ctx) == "service" && tenantID == "",
		sessionsAudience: ctxkeys.GetAuthType(ctx) == "service",
		send:             make(chan *signalmanpb.ServerMessage, 256),
		done:             make(chan struct{}),
		logger:           s.logger,
	}

	// Enforce tenant limit atomically with registration.
	s.hub.mutex.Lock()
	if limit := s.hub.maxConnectionsPerTenant; limit > 0 && tenantID != "" {
		count := 0
		for c := range s.hub.clients {
			if c.tenantID == tenantID {
				count++
			}
		}
		if count >= limit {
			s.hub.mutex.Unlock()
			s.logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"limit":     limit,
			}).Warn("Tenant connection limit reached")
			time.Sleep(50 * time.Millisecond)
			return status.Error(codes.ResourceExhausted, "tenant connection limit reached")
		}
	}
	s.hub.clients[client] = true
	clientCount := len(s.hub.clients)
	s.hub.mutex.Unlock()

	s.logger.WithFields(logging.Fields{
		"client_count": clientCount,
		"channels":     client.channels,
		"user_id":      client.userID,
		"tenant_id":    client.tenantID,
	}).Info("gRPC client connected")

	// Start sender goroutine
	go client.sendLoop()

	// Ensure cleanup on exit
	defer func() {
		close(client.done)
		s.hub.mutex.Lock()
		if _, ok := s.hub.clients[client]; ok {
			delete(s.hub.clients, client)
			close(client.send)
		}
		clientCount := len(s.hub.clients)
		s.hub.mutex.Unlock()

		s.logger.WithFields(logging.Fields{
			"client_count": clientCount,
		}).Info("gRPC client disconnected")
	}()

	// Read client messages on a separate goroutine so Shutdown can end the
	// stream while Recv is blocked. Messages are still handled in order here.
	recvCh := make(chan clientRecv)
	go func() {
		for {
			msg, err := stream.Recv()
			select {
			case recvCh <- clientRecv{msg: msg, err: err}:
			case <-client.done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var received clientRecv
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-s.shutdown:
			return status.Error(codes.Unavailable, "signalman is shutting down")
		case received = <-recvCh:
		}
		msg, err := received.msg, received.err
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Internal, "receive error: %v", err)
		}

		switch m := msg.Message.(type) {
		case *signalmanpb.ClientMessage_Subscribe:
			client.handleSubscribe(m.Subscribe)
		case *signalmanpb.ClientMessage_Unsubscribe:
			client.handleUnsubscribe(m.Unsubscribe)
		case *signalmanpb.ClientMessage_Ping:
			client.handlePing(m.Ping)
		}
	}
}

// sendLoop sends messages to the client stream
func (c *Client) sendLoop() {
	for {
		select {
		case <-c.done:
			return
		case msg, ok := <-c.send:
			if !ok {
				return
			}
			if msg == nil {
				c.logger.Warn("Skipping nil server message")
				continue
			}
			if err := c.stream.Send(msg); err != nil {
				c.logger.WithError(err).Error("Failed to send message to client")
				return
			}
		}
	}
}

// handleSubscribe processes a subscribe request. A CHANNEL_PLATFORM request
// from a stream outside the platform audience, or a CHANNEL_SESSIONS request
// from a stream outside the sessions audience, is refused with an error
// message and left out of the confirmation.
func (c *Client) handleSubscribe(req *signalmanpb.SubscribeRequest) {
	c.mutex.Lock()
	existing := make(map[signalmanpb.Channel]struct{}, len(c.channels))
	for _, ch := range c.channels {
		existing[ch] = struct{}{}
	}
	refusedPlatform, refusedSessions := false, false
	for _, ch := range req.Channels {
		if ch == signalmanpb.Channel_CHANNEL_PLATFORM && !c.platformAudience {
			refusedPlatform = true
			continue
		}
		if ch == signalmanpb.Channel_CHANNEL_SESSIONS && !c.sessionsAudience {
			refusedSessions = true
			continue
		}
		if _, ok := existing[ch]; ok {
			continue
		}
		existing[ch] = struct{}{}
		c.channels = append(c.channels, ch)
	}
	currentChannels := make([]signalmanpb.Channel, len(c.channels))
	copy(currentChannels, c.channels)
	c.mutex.Unlock()

	if refusedPlatform {
		c.logger.WithFields(logging.Fields{
			"user_id":   c.userID,
			"tenant_id": c.tenantID,
		}).Warn("Refused platform channel subscription outside the platform audience")
		refusal := &signalmanpb.ServerMessage{
			Message: &signalmanpb.ServerMessage_Error{
				Error: &signalmanpb.SignalmanError{
					Code:    "permission_denied",
					Message: "platform channel requires a tenantless service stream",
				},
			},
		}
		select {
		case c.send <- refusal:
		default:
			c.logger.Warn("Failed to send platform channel refusal - buffer full")
		}
	}
	if refusedSessions {
		c.logger.WithFields(logging.Fields{
			"user_id":   c.userID,
			"tenant_id": c.tenantID,
		}).Warn("Refused sessions channel subscription outside the sessions audience")
		refusal := &signalmanpb.ServerMessage{
			Message: &signalmanpb.ServerMessage_Error{
				Error: &signalmanpb.SignalmanError{
					Code:    "permission_denied",
					Message: "sessions channel requires a service stream",
				},
			},
		}
		select {
		case c.send <- refusal:
		default:
			c.logger.Warn("Failed to send sessions channel refusal - buffer full")
		}
	}

	c.logger.WithFields(logging.Fields{
		"channels":  req.Channels,
		"user_id":   c.userID,
		"tenant_id": c.tenantID,
	}).Info("Client subscribed to channels")

	// Send confirmation
	confirmation := &signalmanpb.ServerMessage{
		Message: &signalmanpb.ServerMessage_SubscriptionConfirmed{
			SubscriptionConfirmed: &signalmanpb.SubscriptionConfirmation{
				SubscribedChannels: currentChannels,
			},
		},
	}

	select {
	case c.send <- confirmation:
	default:
		c.logger.Warn("Failed to send subscription confirmation - buffer full")
	}
}

// handleUnsubscribe processes an unsubscribe request
func (c *Client) handleUnsubscribe(req *signalmanpb.UnsubscribeRequest) {
	c.mutex.Lock()
	// Remove channels
	for _, toRemove := range req.Channels {
		filtered := c.channels[:0]
		for _, ch := range c.channels {
			if ch != toRemove {
				filtered = append(filtered, ch)
			}
		}
		c.channels = filtered
	}
	currentChannels := make([]signalmanpb.Channel, len(c.channels))
	copy(currentChannels, c.channels)
	c.mutex.Unlock()

	c.logger.WithFields(logging.Fields{
		"unsubscribed": req.Channels,
		"remaining":    currentChannels,
	}).Info("Client unsubscribed from channels")

	// Send confirmation
	confirmation := &signalmanpb.ServerMessage{
		Message: &signalmanpb.ServerMessage_SubscriptionConfirmed{
			SubscriptionConfirmed: &signalmanpb.SubscriptionConfirmation{
				SubscribedChannels: currentChannels,
			},
		},
	}

	select {
	case c.send <- confirmation:
	default:
		c.logger.Warn("Failed to send unsubscription confirmation - buffer full")
	}
}

// handlePing processes a ping request
func (c *Client) handlePing(ping *signalmanpb.Ping) {
	pong := &signalmanpb.ServerMessage{
		Message: &signalmanpb.ServerMessage_Pong{
			Pong: &signalmanpb.Pong{
				TimestampMs: ping.TimestampMs,
			},
		},
	}

	select {
	case c.send <- pong:
	default:
		c.logger.Warn("Failed to send pong - buffer full")
	}
}

// GetHubStats returns hub statistics
func (s *SignalmanServer) GetHubStats(ctx context.Context, req *signalmanpb.GetHubStatsRequest) (*signalmanpb.HubStats, error) {
	s.hub.mutex.RLock()
	defer s.hub.mutex.RUnlock()

	channelStats := make(map[string]int32)
	for client := range s.hub.clients {
		client.mutex.RLock()
		for _, ch := range client.channels {
			channelStats[channelToString(ch)]++
		}
		client.mutex.RUnlock()
	}

	return &signalmanpb.HubStats{
		TotalConnections:     int32(len(s.hub.clients)),
		TotalClients:         int32(len(s.hub.clients)),
		ChannelSubscriptions: channelStats,
	}, nil
}

// Helper functions

func channelToString(ch signalmanpb.Channel) string {
	switch ch {
	case signalmanpb.Channel_CHANNEL_STREAMS:
		return "streams"
	case signalmanpb.Channel_CHANNEL_ANALYTICS:
		return "analytics"
	case signalmanpb.Channel_CHANNEL_SYSTEM:
		return "system"
	case signalmanpb.Channel_CHANNEL_ALL:
		return "all"
	case signalmanpb.Channel_CHANNEL_MESSAGING:
		return "messaging"
	case signalmanpb.Channel_CHANNEL_AI:
		return "ai"
	case signalmanpb.Channel_CHANNEL_PLATFORM:
		return "platform"
	case signalmanpb.Channel_CHANNEL_EVENTS:
		return "events"
	case signalmanpb.Channel_CHANNEL_SESSIONS:
		return "sessions"
	default:
		return "unknown"
	}
}

func eventTypeToString(et signalmanpb.EventType) string {
	switch et {
	// Stream events
	case signalmanpb.EventType_EVENT_TYPE_STREAM_LIFECYCLE_UPDATE:
		return "stream_lifecycle_update"
	case signalmanpb.EventType_EVENT_TYPE_STREAM_TRACK_LIST:
		return "stream_track_list"
	case signalmanpb.EventType_EVENT_TYPE_STREAM_BUFFER:
		return "stream_buffer"
	case signalmanpb.EventType_EVENT_TYPE_STREAM_END:
		return "stream_end"
	case signalmanpb.EventType_EVENT_TYPE_STREAM_SOURCE:
		return "stream_source"
	case signalmanpb.EventType_EVENT_TYPE_PLAY_REWRITE:
		return "play_rewrite"
	// System events
	case signalmanpb.EventType_EVENT_TYPE_NODE_LIFECYCLE_UPDATE:
		return "node_lifecycle_update"
	case signalmanpb.EventType_EVENT_TYPE_LOAD_BALANCING:
		return "load_balancing"
	case signalmanpb.EventType_EVENT_TYPE_INCIDENT_UPDATED:
		return "incident_updated"
	// Analytics events
	case signalmanpb.EventType_EVENT_TYPE_VIEWER_CONNECT:
		return "viewer_connect"
	case signalmanpb.EventType_EVENT_TYPE_VIEWER_DISCONNECT:
		return "viewer_disconnect"
	case signalmanpb.EventType_EVENT_TYPE_CLIENT_LIFECYCLE_UPDATE:
		return "client_lifecycle_update"
	case signalmanpb.EventType_EVENT_TYPE_CLIP_LIFECYCLE:
		return "clip_lifecycle"
	case signalmanpb.EventType_EVENT_TYPE_DVR_LIFECYCLE:
		return "dvr_lifecycle"
	case signalmanpb.EventType_EVENT_TYPE_PUSH_REWRITE:
		return "push_rewrite"
	case signalmanpb.EventType_EVENT_TYPE_PUSH_OUT_START:
		return "push_out_start"
	case signalmanpb.EventType_EVENT_TYPE_PUSH_END:
		return "push_end"
	case signalmanpb.EventType_EVENT_TYPE_RECORDING_COMPLETE:
		return "recording_complete"
	case signalmanpb.EventType_EVENT_TYPE_STORAGE_LIFECYCLE:
		return "storage_lifecycle"
	case signalmanpb.EventType_EVENT_TYPE_PROCESS_BILLING:
		return "process_billing"
	case signalmanpb.EventType_EVENT_TYPE_STORAGE_SNAPSHOT:
		return "storage_snapshot"
	case signalmanpb.EventType_EVENT_TYPE_MESSAGE_LIFECYCLE:
		return "message_lifecycle"
	case signalmanpb.EventType_EVENT_TYPE_SKIPPER_INVESTIGATION:
		return "skipper_investigation"
	case signalmanpb.EventType_EVENT_TYPE_TENANT_EVENT:
		return "tenant_event"
	default:
		return "unknown"
	}
}
