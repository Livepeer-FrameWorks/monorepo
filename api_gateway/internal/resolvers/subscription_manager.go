package resolvers

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/middleware"
	signalmanclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/signalman"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	signalmanpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/signalman"
)

const (
	// upstreamLinger keeps an unused upstream stream open briefly so a quick
	// resubscribe, such as a page reload, reuses it.
	upstreamLinger       = 5 * time.Second
	upstreamRetryInitial = 200 * time.Millisecond
	upstreamRetryMax     = 5 * time.Second
)

var errSubscriptionManagerClosed = errors.New("subscription manager is shut down")

// streamOpener opens upstream Signalman streams; *signalmanclient.Dialer
// implements it.
type streamOpener interface {
	Open(ctx context.Context, addr string, key signalmanclient.StreamKey) (signalmanclient.EventStream, error)
	Close() error
}

// SubscriptionManager serves GraphQL subscriptions from this region's Signalman
// replicas. Every GraphQL subscription for the same tenant and channel shares
// one upstream stream, whose events are fanned out to independently buffered
// subscribers. One reconnect loop per stream restores delivery after upstream
// failures without the subscribers resubscribing.
type SubscriptionManager struct {
	logger                    logging.Logger
	metrics                   *GraphQLMetrics
	addrs                     []string
	opener                    streamOpener
	maxSubscriptionsPerTenant int
	linger                    time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// sockets receives the credential revocations read from upstream
	// streams before their events reach any subscriber.
	sockets atomic.Pointer[credentialSocketsHolder]

	mu                  sync.Mutex
	closed              bool
	upstreams           map[signalmanclient.StreamKey]*upstreamEntry
	tenantSubscriptions map[string]int
}

// CredentialSockets closes this replica's GraphQL WebSockets whose credential
// was revoked; *middleware.WebsocketSessions implements it.
type CredentialSockets interface {
	CloseAPIToken(tenantID, tokenID string) int
	CloseUserSessions(tenantID, userID string, revokedAt time.Time) int
	CloseSession(tenantID, userID, sessionID string, revokedAt time.Time) int
	CloseDeactivatedUser(tenantID, userID string, revokedAt time.Time) int
}

type credentialSocketsHolder struct{ sockets CredentialSockets }

// SetCredentialSockets makes every upstream stream pass the api_token.revoked
// and user.sessions_revoked events it reads to sockets before fanning them
// out, so a revoked credential's sockets deliver none of them, nor anything
// after them.
func (sm *SubscriptionManager) SetCredentialSockets(sockets CredentialSockets) {
	sm.sockets.Store(&credentialSocketsHolder{sockets: sockets})
}

type upstreamEntry struct {
	key    signalmanclient.StreamKey
	fanout *signalmanclient.Fanout
	cancel context.CancelFunc
	linger *time.Timer
}

// ConnectionConfig identifies the authenticated caller of a subscription.
type ConnectionConfig struct {
	UserID   string
	TenantID string
	// JWT is not forwarded: upstream streams authenticate with the service
	// token and carry the tenant as metadata.
	JWT string
}

// SubscriptionManagerConfig configures a SubscriptionManager.
type SubscriptionManagerConfig struct {
	// SignalmanAddrs are this region's Signalman targets, tried in a
	// tenant-rotated order when an upstream stream opens.
	SignalmanAddrs []string
	ServiceToken   string
	// MaxSubscriptionsPerTenant caps concurrent GraphQL subscriptions per
	// tenant on this Bridge replica; zero disables the cap.
	MaxSubscriptionsPerTenant int
	Metrics                   *GraphQLMetrics
	// Dial configures the pooled Signalman connections.
	Dial SignalmanDialSettings
}

// SignalmanDialSettings configure the Signalman dialer. The dialer is built
// once, so the values apply from startup.
type SignalmanDialSettings struct {
	// OpenTimeout bounds how long an upstream stream waits for a ready
	// connection. Zero uses the Signalman dialer default.
	OpenTimeout   time.Duration
	AllowInsecure bool
	CACertFile    string
	TLSServerName string
}

// NewSubscriptionManager creates a subscription manager that opens upstream
// streams through a pooled Signalman dialer. A dialer configuration error is
// reported by every subscription attempt.
func NewSubscriptionManager(logger logging.Logger, cfg SubscriptionManagerConfig) *SubscriptionManager {
	dialer, err := signalmanclient.NewDialer(signalmanclient.DialerConfig{
		ServiceToken:  cfg.ServiceToken,
		AllowInsecure: cfg.Dial.AllowInsecure,
		CACertFile:    cfg.Dial.CACertFile,
		ServerName:    cfg.Dial.TLSServerName,
		Logger:        logger,
		OpenTimeout:   cfg.Dial.OpenTimeout,
	})
	var opener streamOpener = dialer
	if err != nil {
		logger.WithError(err).Error("Failed to configure Signalman dialer; subscriptions will fail")
		opener = failingOpener{err: err}
	}
	return newSubscriptionManager(logger, cfg, opener)
}

func newSubscriptionManager(logger logging.Logger, cfg SubscriptionManagerConfig, opener streamOpener) *SubscriptionManager {
	addrs := make([]string, 0, len(cfg.SignalmanAddrs))
	for _, addr := range cfg.SignalmanAddrs {
		if addr = strings.TrimSpace(addr); addr != "" {
			addrs = append(addrs, addr)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &SubscriptionManager{
		logger:                    logger,
		metrics:                   cfg.Metrics,
		addrs:                     addrs,
		opener:                    opener,
		maxSubscriptionsPerTenant: cfg.MaxSubscriptionsPerTenant,
		linger:                    upstreamLinger,
		ctx:                       ctx,
		cancel:                    cancel,
		upstreams:                 make(map[signalmanclient.StreamKey]*upstreamEntry),
		tenantSubscriptions:       make(map[string]int),
	}
}

type failingOpener struct{ err error }

func (o failingOpener) Open(context.Context, string, signalmanclient.StreamKey) (signalmanclient.EventStream, error) {
	return nil, o.err
}

func (o failingOpener) Close() error { return nil }

// parseSignalmanAddrs parses a comma-separated list of "host:port" entries
// from SIGNALMAN_GRPC_ADDRS. Empty input returns nil.
func parseSignalmanAddrs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := []string{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			out = append(out, entry)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// rotateAddrs returns a copy of addrs rotated by hash(tenantID) so each tenant
// prefers a stable but tenant-dependent entry; later entries are failover
// candidates in order.
func rotateAddrs(addrs []string, tenantID string) []string {
	if len(addrs) <= 1 {
		out := make([]string, len(addrs))
		copy(out, addrs)
		return out
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(tenantID))
	off := int(h.Sum32()) % len(addrs)
	if off < 0 {
		off += len(addrs)
	}
	out := make([]string, 0, len(addrs))
	out = append(out, addrs[off:]...)
	out = append(out, addrs[:off]...)
	return out
}

// trackSubscriptionStart/End paired calls update the SubscriptionsActive gauge
// for one served GraphQL subscription.
func (sm *SubscriptionManager) trackSubscriptionStart(operation string) {
	if sm.metrics != nil && sm.metrics.SubscriptionsActive != nil {
		sm.metrics.SubscriptionsActive.WithLabelValues(operation).Inc()
	}
}

func (sm *SubscriptionManager) trackSubscriptionEnd(operation string) {
	if sm.metrics != nil && sm.metrics.SubscriptionsActive != nil {
		sm.metrics.SubscriptionsActive.WithLabelValues(operation).Dec()
	}
}

func (sm *SubscriptionManager) trackUpstream(tenantID string, delta float64) {
	if sm.metrics != nil && sm.metrics.SignalmanStreams != nil {
		sm.metrics.SignalmanStreams.WithLabelValues(tenantID).Add(delta)
	}
}

func (sm *SubscriptionManager) recordUpstreamOpen(outcome string) {
	if sm.metrics != nil && sm.metrics.WebSocketMessages != nil {
		sm.metrics.WebSocketMessages.WithLabelValues("outbound", outcome).Inc()
	}
}

// sendSubscriptionUpdate passes update to a subscription's output unless the
// subscription ended or its WebSocket's credential was revoked.
func sendSubscriptionUpdate[T any](ctx context.Context, output chan<- T, update T) bool {
	revoked := middleware.WebsocketCredentialRevoked(ctx)
	select {
	case <-revoked:
		return false
	default:
	}
	select {
	case output <- update:
		return true
	case <-ctx.Done():
		return false
	case <-revoked:
		return false
	}
}

// startSubscription attaches one GraphQL subscription to the upstream stream of
// every channel it needs and serves events to handle until ctx ends, handle
// returns false, or a subscriber is ended. closeOutput runs when serving stops.
func (sm *SubscriptionManager) startSubscription(ctx context.Context, operation string, config ConnectionConfig, channels []signalmanpb.Channel, closeOutput func(), handle func(*signalmanpb.SignalmanEvent) bool) error {
	subs, release, err := sm.attach(config, channels, true)
	if err != nil {
		return err
	}
	sm.trackSubscriptionStart(operation)
	go func() {
		defer sm.trackSubscriptionEnd(operation)
		defer closeOutput()
		defer release()
		sm.serve(ctx, operation, subs, handle)
	}()
	return nil
}

// attach subscribes to the upstream stream of every channel. A capped
// attachment is a GraphQL subscription and counts toward its tenant's cap.
func (sm *SubscriptionManager) attach(config ConnectionConfig, channels []signalmanpb.Channel, capped bool) ([]*signalmanclient.Subscriber, func(), error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.closed {
		return nil, nil, errSubscriptionManagerClosed
	}
	if len(sm.addrs) == 0 {
		return nil, nil, fmt.Errorf("no Signalman addresses configured")
	}
	tenantID := config.TenantID
	counted := ""
	if capped {
		counted = tenantID
	}
	if sm.maxSubscriptionsPerTenant > 0 && counted != "" && sm.tenantSubscriptions[counted] >= sm.maxSubscriptionsPerTenant {
		sm.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"limit":     sm.maxSubscriptionsPerTenant,
		}).Warn("Reached max GraphQL subscriptions for tenant")
		return nil, nil, fmt.Errorf("tenant %s has reached the max number of active subscriptions", tenantID)
	}

	entries := make([]*upstreamEntry, 0, len(channels))
	subs := make([]*signalmanclient.Subscriber, 0, len(channels))
	for _, channel := range channels {
		key := signalmanclient.StreamKey{TenantID: tenantID, Channel: channel}
		// Signalman admits only tenantless service streams to the platform
		// channel, so every operator on this replica shares one such stream;
		// the operator's tenant still counts toward the subscription cap.
		if channel == signalmanpb.Channel_CHANNEL_PLATFORM {
			key.TenantID = ""
		}
		entry := sm.upstreamLocked(key)
		sub, err := entry.fanout.Attach()
		if err != nil {
			for i, attached := range subs {
				sm.detachLocked(entries[i], attached)
			}
			return nil, nil, err
		}
		entries = append(entries, entry)
		subs = append(subs, sub)
	}
	if counted != "" {
		sm.tenantSubscriptions[counted]++
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			sm.mu.Lock()
			defer sm.mu.Unlock()
			for i, sub := range subs {
				sm.detachLocked(entries[i], sub)
			}
			if counted == "" {
				return
			}
			if sm.tenantSubscriptions[counted] <= 1 {
				delete(sm.tenantSubscriptions, counted)
			} else {
				sm.tenantSubscriptions[counted]--
			}
		})
	}
	return subs, release, nil
}

// upstreamLocked returns the live entry for key, starting its stream loop when
// none exists.
func (sm *SubscriptionManager) upstreamLocked(key signalmanclient.StreamKey) *upstreamEntry {
	if entry, ok := sm.upstreams[key]; ok {
		if entry.linger != nil {
			entry.linger.Stop()
			entry.linger = nil
		}
		return entry
	}
	ctx, cancel := context.WithCancel(sm.ctx)
	entry := &upstreamEntry{
		key:    key,
		fanout: signalmanclient.NewFanout(signalmanclient.SubscriberQueueDepth),
		cancel: cancel,
	}
	sm.upstreams[key] = entry
	sm.wg.Add(1)
	go sm.runUpstream(ctx, entry)
	return entry
}

// detachLocked removes sub from entry. When it was the last subscriber the
// upstream stream closes after the linger period unless a new subscriber
// attaches first.
func (sm *SubscriptionManager) detachLocked(entry *upstreamEntry, sub *signalmanclient.Subscriber) {
	if entry.fanout.Detach(sub) > 0 || sm.upstreams[entry.key] != entry || entry.linger != nil {
		return
	}
	entry.linger = time.AfterFunc(sm.linger, func() {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		if sm.upstreams[entry.key] != entry || entry.fanout.Len() > 0 {
			return
		}
		delete(sm.upstreams, entry.key)
		entry.cancel()
		entry.fanout.Close(nil)
	})
}

// runUpstream keeps one upstream stream open for entry until its context ends,
// reopening with jittered exponential backoff after failures. Subscribers stay
// attached to the fanout across reconnects.
func (sm *SubscriptionManager) runUpstream(ctx context.Context, entry *upstreamEntry) {
	defer sm.wg.Done()
	sm.trackUpstream(entry.key.TenantID, 1)
	defer sm.trackUpstream(entry.key.TenantID, -1)

	retry := upstreamRetryInitial
	for {
		stream, addr, err := sm.openUpstream(ctx, entry.key)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			sm.recordUpstreamOpen("connection_error")
			sm.logger.WithError(err).WithFields(logging.Fields{
				"tenant_id": entry.key.TenantID,
				"channel":   entry.key.Channel.String(),
				"retry_in":  retry.String(),
			}).Warn("Failed to open Signalman stream")
			if !sleepContext(ctx, jitter(retry)) {
				return
			}
			retry = min(retry*2, upstreamRetryMax)
			continue
		}
		sm.recordUpstreamOpen("connection_success")
		retry = upstreamRetryInitial
		entry.fanout.SetLive(true)

		for {
			event, recvErr := stream.Recv()
			if recvErr != nil {
				if ctx.Err() == nil {
					sm.logger.WithError(recvErr).WithFields(logging.Fields{
						"tenant_id":      entry.key.TenantID,
						"channel":        entry.key.Channel.String(),
						"signalman_addr": addr,
					}).Warn("Signalman stream ended; reconnecting")
				}
				break
			}
			sm.applyCredentialRevocation(entry.key, event)
			if slow := entry.fanout.Publish(event); slow > 0 {
				sm.logger.WithFields(logging.Fields{
					"tenant_id": entry.key.TenantID,
					"channel":   entry.key.Channel.String(),
					"ended":     slow,
				}).Warn("Ended GraphQL subscriptions that fell behind")
			}
		}
		entry.fanout.SetLive(false)
		stream.Close()
		if !sleepContext(ctx, jitter(retry)) {
			return
		}
	}
}

// applyCredentialRevocation passes a credential revocation read from key's
// stream to the credential sockets. It runs on the stream's goroutine before
// the event is fanned out, so the revoked sockets stop delivering before any
// subscription sees the revocation or a later event of the stream.
func (sm *SubscriptionManager) applyCredentialRevocation(key signalmanclient.StreamKey, event *signalmanpb.SignalmanEvent) {
	holder := sm.sockets.Load()
	if holder == nil || holder.sockets == nil {
		return
	}
	switch key.Channel {
	case signalmanpb.Channel_CHANNEL_EVENTS:
		if key.TenantID == "" {
			return
		}
		if tokenID := revokedAPITokenID(key.TenantID, event); tokenID != "" {
			holder.sockets.CloseAPIToken(key.TenantID, tokenID)
		}
	case signalmanpb.Channel_CHANNEL_SESSIONS:
		// The tenantless stream carries every tenant's revocations, each
		// stamped with its tenant.
		tenantID := key.TenantID
		if tenantID == "" {
			tenantID = event.GetTenantId()
		}
		if revocation, ok := revokedUserSessions(tenantID, event); ok {
			if revocation.GetAccountDeactivated() {
				holder.sockets.CloseDeactivatedUser(tenantID, revocation.GetUserId(), revocation.GetRevokedAt().AsTime())
			} else if revocation.GetSessionId() != "" {
				holder.sockets.CloseSession(tenantID, revocation.GetUserId(), revocation.GetSessionId(), revocation.GetRevokedAt().AsTime())
			} else {
				holder.sockets.CloseUserSessions(tenantID, revocation.GetUserId(), revocation.GetRevokedAt().AsTime())
			}
		}
	}
}

func (sm *SubscriptionManager) openUpstream(ctx context.Context, key signalmanclient.StreamKey) (signalmanclient.EventStream, string, error) {
	var lastErr error
	for _, addr := range rotateAddrs(sm.addrs, key.TenantID) {
		stream, err := sm.opener.Open(ctx, addr, key)
		if err == nil {
			return stream, addr, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, "", fmt.Errorf("open Signalman %s stream on %d replica(s): %w", key.Channel, len(sm.addrs), lastErr)
}

func jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	return d/2 + rand.N(d/2)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// serve delivers events from subs to handle, one at a time, until ctx ends,
// handle returns false, or any subscriber ends.
func (sm *SubscriptionManager) serve(ctx context.Context, operation string, subs []*signalmanclient.Subscriber, handle func(*signalmanpb.SignalmanEvent) bool) {
	if len(subs) == 1 {
		sub := subs[0]
		for {
			select {
			case <-ctx.Done():
				return
			case <-sub.Done():
				sm.logSubscriberEnded(operation, sub.Err())
				return
			case event := <-sub.Events():
				if !handle(event) {
					return
				}
			}
		}
	}

	merged := make(chan *signalmanpb.SignalmanEvent)
	ended := make(chan error, len(subs))
	stop := make(chan struct{})
	defer close(stop)
	for _, sub := range subs {
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-sub.Done():
					ended <- sub.Err()
					return
				case event := <-sub.Events():
					select {
					case merged <- event:
					case <-stop:
						return
					}
				}
			}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-ended:
			sm.logSubscriberEnded(operation, err)
			return
		case event := <-merged:
			if !handle(event) {
				return
			}
		}
	}
}

func (sm *SubscriptionManager) logSubscriberEnded(operation string, err error) {
	if err == nil {
		return
	}
	fields := logging.Fields{"operation": operation}
	if errors.Is(err, signalmanclient.ErrSlowSubscriber) {
		sm.logger.WithError(err).WithFields(fields).Warn("GraphQL subscription ended because it fell behind")
		return
	}
	sm.logger.WithError(err).WithFields(fields).Info("GraphQL subscription ended")
}

func streamScoped(streamID *string, event *signalmanpb.SignalmanEvent) bool {
	if streamID == nil {
		return true
	}
	msgStreamID := getStreamIDFromProtoEvent(event)
	return msgStreamID != "" && msgStreamID == *streamID
}

// SubscribeToStreams subscribes to stream events and returns a channel of updates
// Returns model.StreamEvent (canonical live stream event shape)
func (sm *SubscriptionManager) SubscribeToStreams(ctx context.Context, config ConnectionConfig, streamID *string) (<-chan *model.StreamEvent, error) {
	updates := make(chan *model.StreamEvent, 10)
	err := sm.startSubscription(ctx, "streams", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_STREAMS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_STREAM_LIFECYCLE_UPDATE &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_STREAM_END &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_STREAM_BUFFER &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_STREAM_TRACK_LIST &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_PUSH_REWRITE &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_STREAM_SOURCE &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_PLAY_REWRITE {
			return true
		}
		if tenantMismatch(config.TenantID, event) || !streamScoped(streamID, event) {
			return true
		}
		update := mapSignalmanStreamEvent(event)
		if update == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, update)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToAnalytics subscribes to analytics events and returns a channel of updates
func (sm *SubscriptionManager) SubscribeToAnalytics(ctx context.Context, config ConnectionConfig, streamID *string) (<-chan *ipcpb.ClientLifecycleUpdate, error) {
	updates := make(chan *ipcpb.ClientLifecycleUpdate, 10)
	err := sm.startSubscription(ctx, "analytics", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_ANALYTICS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_CLIENT_LIFECYCLE_UPDATE || tenantMismatch(config.TenantID, event) {
			return true
		}
		if !streamScoped(streamID, event) || event.Data == nil {
			return true
		}
		cl := event.Data.GetClientLifecycle()
		if cl == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, cl)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToConnections subscribes to viewer connection events and returns a channel of updates
func (sm *SubscriptionManager) SubscribeToConnections(ctx context.Context, config ConnectionConfig, streamID *string) (<-chan *periscopepb.ConnectionEvent, error) {
	updates := make(chan *periscopepb.ConnectionEvent, 10)
	err := sm.startSubscription(ctx, "connections", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_ANALYTICS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_VIEWER_CONNECT &&
			event.EventType != signalmanpb.EventType_EVENT_TYPE_VIEWER_DISCONNECT {
			return true
		}
		if tenantMismatch(config.TenantID, event) || !streamScoped(streamID, event) {
			return true
		}
		ce := mapSignalmanConnectionEvent(event)
		if ce == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, ce)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToStorageEvents subscribes to storage lifecycle events and returns a channel of updates
func (sm *SubscriptionManager) SubscribeToStorageEvents(ctx context.Context, config ConnectionConfig, streamID *string) (<-chan *periscopepb.StorageEvent, error) {
	updates := make(chan *periscopepb.StorageEvent, 10)
	err := sm.startSubscription(ctx, "storage_events", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_ANALYTICS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_STORAGE_LIFECYCLE || tenantMismatch(config.TenantID, event) {
			return true
		}
		if !streamScoped(streamID, event) {
			return true
		}
		update := mapSignalmanStorageEvent(event)
		if update == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, update)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToProcessingEvents subscribes to processing/transcoding events and returns a channel of updates
func (sm *SubscriptionManager) SubscribeToProcessingEvents(ctx context.Context, config ConnectionConfig, streamID *string) (<-chan *periscopepb.ProcessingUsageRecord, error) {
	updates := make(chan *periscopepb.ProcessingUsageRecord, 10)
	err := sm.startSubscription(ctx, "processing_events", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_ANALYTICS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_PROCESS_BILLING || tenantMismatch(config.TenantID, event) {
			return true
		}
		if !streamScoped(streamID, event) {
			return true
		}
		update := mapSignalmanProcessingEvent(event)
		if update == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, update)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToSystem subscribes to system events and returns a channel of updates
func (sm *SubscriptionManager) SubscribeToSystem(ctx context.Context, config ConnectionConfig) (<-chan *ipcpb.NodeLifecycleUpdate, error) {
	updates := make(chan *ipcpb.NodeLifecycleUpdate, 10)
	err := sm.startSubscription(ctx, "system", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_SYSTEM}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_NODE_LIFECYCLE_UPDATE || tenantMismatch(config.TenantID, event) {
			return true
		}
		if event.Data == nil {
			return true
		}
		nl := event.Data.GetNodeLifecycle()
		if nl == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, nl)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToIncidents delivers incident updates for the subscriber's tenant.
// Incident events always carry a tenant, so an event without one is dropped
// instead of being treated as a broadcast.
func (sm *SubscriptionManager) SubscribeToIncidents(ctx context.Context, config ConnectionConfig) (<-chan *model.IncidentUpdatedEvent, error) {
	updates := make(chan *model.IncidentUpdatedEvent, 10)
	err := sm.startSubscription(ctx, "incidents", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_SYSTEM}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_INCIDENT_UPDATED || !incidentEventForTenant(config.TenantID, event) {
			return true
		}
		update := incidentUpdatedFromIPC(event.GetData().GetIncidentUpdated())
		if update == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, update)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToPlatformIncidents delivers every incident change, of any scope and
// tenant, from Signalman's platform operator channel. Callers must have
// verified the platform operator grant.
func (sm *SubscriptionManager) SubscribeToPlatformIncidents(ctx context.Context, config ConnectionConfig) (<-chan *model.IncidentUpdatedEvent, error) {
	updates := make(chan *model.IncidentUpdatedEvent, 10)
	err := sm.startSubscription(ctx, "platform_incidents", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_PLATFORM}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.Channel != signalmanpb.Channel_CHANNEL_PLATFORM || event.EventType != signalmanpb.EventType_EVENT_TYPE_INCIDENT_UPDATED {
			return true
		}
		update := incidentUpdatedFromIPC(event.GetData().GetIncidentUpdated())
		if update == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, update)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

func incidentEventForTenant(tenantID string, event *signalmanpb.SignalmanEvent) bool {
	if tenantID == "" || event.TenantId == nil || *event.TenantId != tenantID {
		return false
	}
	return event.GetData().GetIncidentUpdated().GetTenantId() == tenantID
}

// SubscribeToTrackList subscribes to track list events and returns a channel of updates
func (sm *SubscriptionManager) SubscribeToTrackList(ctx context.Context, config ConnectionConfig, streamID string) (<-chan *ipcpb.StreamTrackListTrigger, error) {
	updates := make(chan *ipcpb.StreamTrackListTrigger, 10)
	err := sm.startSubscription(ctx, "track_list", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_STREAMS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_STREAM_TRACK_LIST || tenantMismatch(config.TenantID, event) {
			return true
		}
		if msgStreamID := getStreamIDFromProtoEvent(event); msgStreamID == "" || msgStreamID != streamID {
			return true
		}
		if event.Data == nil {
			return true
		}
		tl := event.Data.GetTrackList()
		if tl == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, tl)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToTenantEvents subscribes to the tenant's public domain events on
// CHANNEL_EVENTS and returns those that pass filter. An event is delivered only
// when it is stamped with the subscriber's tenant (tenantless events never
// match) and names a registered public type whose payload is that type's
// message.
func (sm *SubscriptionManager) SubscribeToTenantEvents(ctx context.Context, config ConnectionConfig, filter TenantEventFilter) (<-chan *signalmanpb.TenantEvent, error) {
	if config.TenantID == "" {
		return nil, fmt.Errorf("tenant events require a tenant")
	}
	updates := make(chan *signalmanpb.TenantEvent, 10)
	err := sm.startSubscription(ctx, "tenant_events", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_EVENTS}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if event.EventType != signalmanpb.EventType_EVENT_TYPE_TENANT_EVENT || event.GetTenantId() != config.TenantID {
			return true
		}
		tenantEvent := event.GetData().GetTenantEvent()
		if tenantEvent == nil || !isRegisteredPublic(tenantEvent) || !filter.Matches(tenantEvent) {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, tenantEvent)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// WatchAPITokenRevocations keeps tenantID's CHANNEL_EVENTS stream open until
// ctx ends. Every Signalman replica fills it from the domain event backbone,
// so it carries api_token.revoked committed through any Bridge replica; the
// upstream loop hands those to the credential sockets (SetCredentialSockets).
// The watch shares the stream with the tenant's subscriptions without
// counting toward their cap.
func (sm *SubscriptionManager) WatchAPITokenRevocations(ctx context.Context, tenantID string, resumed func()) {
	if tenantID == "" {
		return
	}
	sm.watchRevocationStream(ctx, signalmanclient.StreamKey{TenantID: tenantID, Channel: signalmanpb.Channel_CHANNEL_EVENTS}, resumed)
}

// WatchSessionRevocations keeps one tenantless CHANNEL_SESSIONS stream open
// until ctx ends. Signalman delivers every tenant's user.sessions_revoked on
// it, and the upstream loop hands each to the credential sockets, so this
// replica learns every sign-out whichever replica handled it.
func (sm *SubscriptionManager) WatchSessionRevocations(ctx context.Context, resumed func()) {
	sm.watchRevocationStream(ctx, signalmanclient.StreamKey{Channel: signalmanpb.Channel_CHANNEL_SESSIONS}, resumed)
}

// watchRevocationStream keeps key's upstream stream attached until ctx ends,
// discarding its events, which the upstream loop already applied. resumed is
// called each time the stream becomes subscribed, at attach and after every
// upstream reconnect, and after the watch re-attaches because its subscriber
// ended: a revocation committed while the stream was not subscribed never
// arrives.
func (sm *SubscriptionManager) watchRevocationStream(ctx context.Context, key signalmanclient.StreamKey, resumed func()) {
	retry := upstreamRetryInitial
	for {
		subs, release, err := sm.attach(ConnectionConfig{TenantID: key.TenantID}, []signalmanpb.Channel{key.Channel}, false)
		if errors.Is(err, errSubscriptionManagerClosed) {
			return
		}
		if err != nil {
			sm.logger.WithError(err).WithFields(logging.Fields{
				"tenant_id": key.TenantID,
				"channel":   key.Channel.String(),
			}).Warn("Failed to watch credential revocations")
		} else {
			retry = upstreamRetryInitial
			sub := subs[0]
		follow:
			for {
				select {
				case <-ctx.Done():
					break follow
				case <-sub.Done():
					sm.logSubscriberEnded("credential_revocations", sub.Err())
					break follow
				case <-sub.Live():
					resumed()
				case <-sub.Events():
				}
			}
			release()
		}
		if !sleepContext(ctx, jitter(retry)) {
			return
		}
		retry = min(retry*2, upstreamRetryMax)
	}
}

// revokedUserSessions decodes only the matching tenant's session-revocation event.
func revokedUserSessions(tenantID string, event *signalmanpb.SignalmanEvent) (*commodorepb.SessionRevocation, bool) {
	if event.GetEventType() != signalmanpb.EventType_EVENT_TYPE_TENANT_EVENT || event.GetTenantId() != tenantID {
		return nil, false
	}
	tenantEvent := event.GetData().GetTenantEvent()
	result := &commodorepb.SessionRevocation{TenantId: tenantID}
	switch tenantEvent.GetType() {
	case "user.sessions_revoked":
		var payload internalv1.UserSessionsRevoked
		if err := tenantEvent.GetData().UnmarshalTo(&payload); err != nil {
			return nil, false
		}
		result.UserId, result.RevokedAt = payload.GetUserId(), payload.GetRevokedAt()
		result.AccountDeactivated = payload.GetReason() == internalv1.SessionRevocationReason_SESSION_REVOCATION_REASON_OPERATOR_DEACTIVATION
	case "auth_session.revoked":
		var payload internalv1.AuthSessionRevoked
		if err := tenantEvent.GetData().UnmarshalTo(&payload); err != nil || payload.GetSessionId() == "" {
			return nil, false
		}
		result.UserId, result.SessionId, result.RevokedAt = payload.GetUserId(), payload.GetSessionId(), payload.GetRevokedAt()
	default:
		return nil, false
	}
	if result.GetUserId() == "" || !result.GetRevokedAt().IsValid() {
		return nil, false
	}
	return result, true
}

// revokedAPITokenID returns the revoked token's ID when event is tenantID's
// api_token.revoked, and "" otherwise.
func revokedAPITokenID(tenantID string, event *signalmanpb.SignalmanEvent) string {
	if event.GetEventType() != signalmanpb.EventType_EVENT_TYPE_TENANT_EVENT || event.GetTenantId() != tenantID {
		return ""
	}
	tenantEvent := event.GetData().GetTenantEvent()
	if tenantEvent.GetType() != "api_token.revoked" {
		return ""
	}
	var payload publicv1.ApiTokenRevoked
	if err := tenantEvent.GetData().UnmarshalTo(&payload); err != nil {
		return ""
	}
	return payload.GetTokenId()
}

// SubscribeToMessages subscribes to messaging events and returns a channel
// Returns model.Message (mapped from MessageLifecycleData)
func (sm *SubscriptionManager) SubscribeToMessages(ctx context.Context, config ConnectionConfig, conversationID string) (<-chan *model.Message, error) {
	updates := make(chan *model.Message, 10)
	err := sm.startSubscription(ctx, "messages", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_MESSAGING}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		ml := messageLifecycleFor(event, config.TenantID, conversationID)
		if ml == nil || ml.EventType != ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_CREATED {
			return true
		}
		msg := mapMessageLifecycleToMessage(ml)
		if msg == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, msg)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// SubscribeToConversations subscribes to messaging events and returns conversation updates
func (sm *SubscriptionManager) SubscribeToConversations(ctx context.Context, config ConnectionConfig, conversationID string) (<-chan *model.Conversation, error) {
	updates := make(chan *model.Conversation, 10)
	err := sm.startSubscription(ctx, "conversations", config, []signalmanpb.Channel{signalmanpb.Channel_CHANNEL_MESSAGING}, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		ml := messageLifecycleFor(event, config.TenantID, conversationID)
		if ml == nil {
			return true
		}
		switch ml.EventType {
		case ipcpb.MessageLifecycleData_EVENT_TYPE_CONVERSATION_CREATED,
			ipcpb.MessageLifecycleData_EVENT_TYPE_CONVERSATION_UPDATED,
			ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_CREATED,
			ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_UPDATED:
		default:
			return true
		}
		conv := mapMessageLifecycleToConversation(ml)
		if conv == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, conv)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// messageLifecycleFor returns the message lifecycle payload of event when it
// belongs to tenantID (when set) and conversationID (when set).
func messageLifecycleFor(event *signalmanpb.SignalmanEvent, tenantID, conversationID string) *ipcpb.MessageLifecycleData {
	if event.EventType != signalmanpb.EventType_EVENT_TYPE_MESSAGE_LIFECYCLE || event.Data == nil {
		return nil
	}
	ml := event.Data.GetMessageLifecycle()
	if ml == nil {
		return nil
	}
	if tenantID != "" && (ml.TenantId == nil || *ml.TenantId != tenantID) {
		return nil
	}
	if conversationID != "" && ml.GetConversationId() != conversationID {
		return nil
	}
	return ml
}

// SubscribeToFirehose subscribes to the streams, analytics, system, and AI
// channels and returns every tenant event on one channel.
func (sm *SubscriptionManager) SubscribeToFirehose(ctx context.Context, config ConnectionConfig) (<-chan *model.TenantEvent, error) {
	updates := make(chan *model.TenantEvent, 50)
	channels := []signalmanpb.Channel{
		signalmanpb.Channel_CHANNEL_STREAMS,
		signalmanpb.Channel_CHANNEL_ANALYTICS,
		signalmanpb.Channel_CHANNEL_SYSTEM,
		signalmanpb.Channel_CHANNEL_AI,
	}
	err := sm.startSubscription(ctx, "firehose", config, channels, func() { close(updates) }, func(event *signalmanpb.SignalmanEvent) bool {
		if tenantMismatch(config.TenantID, event) {
			return true
		}
		tenantEvent := sm.convertProtoToTenantEvent(event)
		if tenantEvent == nil {
			return true
		}
		return sendSubscriptionUpdate(ctx, updates, tenantEvent)
	})
	if err != nil {
		return nil, err
	}
	return updates, nil
}

// convertProtoToTenantEvent converts any Signalman proto event to a unified TenantEvent
// Uses proto enum strings for event type (e.g., EVENT_TYPE_STREAM_LIFECYCLE_UPDATE)
// Passes proto types directly where possible via gqlgen.yml bindings
func (sm *SubscriptionManager) convertProtoToTenantEvent(event *signalmanpb.SignalmanEvent) *model.TenantEvent {
	if event == nil {
		return nil
	}

	timestamp := time.Now()
	if event.Timestamp != nil {
		timestamp = event.Timestamp.AsTime()
	}

	// Use proto enum string directly (EVENT_TYPE_STREAM_LIFECYCLE_UPDATE, etc.)
	eventType := event.EventType.String()
	channel := sm.getChannelForEventType(event.EventType)
	if event.Channel != signalmanpb.Channel_CHANNEL_UNSPECIFIED {
		channel = channelToTenantChannel(event.Channel)
	}

	tenantEvent := &model.TenantEvent{
		Type:      eventType,
		Channel:   channel,
		Timestamp: timestamp,
	}

	if event.Data == nil {
		return tenantEvent
	}

	// Populate the appropriate event type based on the channel/event type
	// Pass proto types directly where possible via gqlgen.yml bindings
	switch event.EventType {
	case signalmanpb.EventType_EVENT_TYPE_STREAM_LIFECYCLE_UPDATE,
		signalmanpb.EventType_EVENT_TYPE_STREAM_END,
		signalmanpb.EventType_EVENT_TYPE_STREAM_BUFFER,
		signalmanpb.EventType_EVENT_TYPE_PUSH_REWRITE,
		signalmanpb.EventType_EVENT_TYPE_STREAM_SOURCE,
		signalmanpb.EventType_EVENT_TYPE_PLAY_REWRITE:
		tenantEvent.StreamEvent = mapSignalmanStreamEvent(event)

	case signalmanpb.EventType_EVENT_TYPE_VIEWER_CONNECT,
		signalmanpb.EventType_EVENT_TYPE_VIEWER_DISCONNECT:
		tenantEvent.ConnectionEvent = mapSignalmanConnectionEvent(event)

	case signalmanpb.EventType_EVENT_TYPE_CLIENT_LIFECYCLE_UPDATE:
		// Pass proto ClientLifecycleUpdate directly (bound to ViewerMetrics)
		tenantEvent.ViewerMetrics = event.Data.GetClientLifecycle()

	case signalmanpb.EventType_EVENT_TYPE_STREAM_TRACK_LIST:
		// Pass proto StreamTrackListTrigger directly (bound to TrackListUpdate)
		tenantEvent.TrackListUpdate = event.Data.GetTrackList()

	case signalmanpb.EventType_EVENT_TYPE_NODE_LIFECYCLE_UPDATE:
		// Pass proto NodeLifecycleUpdate directly (bound to SystemHealthEvent)
		tenantEvent.SystemHealthEvent = event.Data.GetNodeLifecycle()

	case signalmanpb.EventType_EVENT_TYPE_LOAD_BALANCING:
		tenantEvent.RoutingEvent = mapSignalmanRoutingEvent(event)

	case signalmanpb.EventType_EVENT_TYPE_STORAGE_LIFECYCLE:
		tenantEvent.StorageEvent = mapSignalmanStorageEvent(event)

	case signalmanpb.EventType_EVENT_TYPE_PROCESS_BILLING:
		tenantEvent.ProcessingEvent = mapSignalmanProcessingEvent(event)
	case signalmanpb.EventType_EVENT_TYPE_STORAGE_SNAPSHOT:
		tenantEvent.StorageSnapshot = event.Data.GetStorageSnapshot()

	case signalmanpb.EventType_EVENT_TYPE_SKIPPER_INVESTIGATION:
		tenantEvent.SkipperInvestigation = &model.SkipperInvestigationEvent{
			ReportID:     "",
			ResourceType: "skipper_investigation",
		}

	case signalmanpb.EventType_EVENT_TYPE_INCIDENT_UPDATED:
		if event.TenantId != nil && incidentEventForTenant(*event.TenantId, event) {
			tenantEvent.IncidentUpdated = incidentUpdatedFromIPC(event.Data.GetIncidentUpdated())
		}
	}

	return tenantEvent
}

// getChannelForEventType returns the channel name for a given event type
func (sm *SubscriptionManager) getChannelForEventType(eventType signalmanpb.EventType) string {
	switch eventType {
	case signalmanpb.EventType_EVENT_TYPE_STREAM_LIFECYCLE_UPDATE,
		signalmanpb.EventType_EVENT_TYPE_STREAM_TRACK_LIST,
		signalmanpb.EventType_EVENT_TYPE_STREAM_BUFFER,
		signalmanpb.EventType_EVENT_TYPE_STREAM_END,
		signalmanpb.EventType_EVENT_TYPE_PUSH_REWRITE,
		signalmanpb.EventType_EVENT_TYPE_STREAM_SOURCE,
		signalmanpb.EventType_EVENT_TYPE_PLAY_REWRITE:
		return "STREAMS"

	case signalmanpb.EventType_EVENT_TYPE_NODE_LIFECYCLE_UPDATE,
		signalmanpb.EventType_EVENT_TYPE_LOAD_BALANCING,
		signalmanpb.EventType_EVENT_TYPE_INCIDENT_UPDATED:
		return "SYSTEM"
	case signalmanpb.EventType_EVENT_TYPE_STORAGE_LIFECYCLE,
		signalmanpb.EventType_EVENT_TYPE_PROCESS_BILLING,
		signalmanpb.EventType_EVENT_TYPE_STORAGE_SNAPSHOT:
		return "ANALYTICS"
	case signalmanpb.EventType_EVENT_TYPE_MESSAGE_LIFECYCLE:
		return "MESSAGING"
	case signalmanpb.EventType_EVENT_TYPE_SKIPPER_INVESTIGATION:
		return "AI"

	default:
		return "ANALYTICS"
	}
}

func channelToTenantChannel(channel signalmanpb.Channel) string {
	switch channel {
	case signalmanpb.Channel_CHANNEL_STREAMS:
		return "STREAMS"
	case signalmanpb.Channel_CHANNEL_ANALYTICS:
		return "ANALYTICS"
	case signalmanpb.Channel_CHANNEL_SYSTEM:
		return "SYSTEM"
	case signalmanpb.Channel_CHANNEL_ALL:
		return "ALL"
	case signalmanpb.Channel_CHANNEL_MESSAGING:
		return "MESSAGING"
	case signalmanpb.Channel_CHANNEL_AI:
		return "AI"
	default:
		return "ANALYTICS"
	}
}

func tenantMismatch(tenantID string, event *signalmanpb.SignalmanEvent) bool {
	if tenantID == "" || event == nil {
		return false
	}
	// Some system/infrastructure broadcasts are emitted without a tenant id.
	// Keep delivering those to tenant-scoped subscribers.
	if event.TenantId == nil {
		return false
	}
	return *event.TenantId != tenantID
}

// mapMessageLifecycleToMessage converts proto MessageLifecycleData to GraphQL Message
func mapMessageLifecycleToMessage(ml *ipcpb.MessageLifecycleData) *model.Message {
	if ml == nil {
		return nil
	}

	rawConversationID := ml.GetConversationId()
	if rawConversationID == "" {
		return nil
	}

	// Parse sender - default to AGENT if unknown
	sender := deckhandpb.MessageSender_MESSAGE_SENDER_AGENT
	if ml.Sender != nil {
		switch *ml.Sender {
		case "USER":
			sender = deckhandpb.MessageSender_MESSAGE_SENDER_USER
		case "AGENT":
			sender = deckhandpb.MessageSender_MESSAGE_SENDER_AGENT
		case "SYSTEM":
			sender = deckhandpb.MessageSender_MESSAGE_SENDER_SYSTEM
		}
	}

	// Get message ID (use conversation ID as fallback)
	msgID := rawConversationID
	if ml.MessageId != nil && *ml.MessageId != "" {
		msgID = *ml.MessageId
	}

	// Get content
	content := ""
	if ml.Content != nil {
		content = *ml.Content
	}

	return &model.Message{
		ID:             globalid.EncodeComposite(globalid.TypeMessage, rawConversationID, msgID),
		ConversationID: globalid.Encode(globalid.TypeConversation, rawConversationID),
		Content:        content,
		Sender:         sender,
		CreatedAt:      time.Unix(ml.Timestamp, 0),
	}
}

func mapMessageLifecycleToConversation(ml *ipcpb.MessageLifecycleData) *model.Conversation {
	if ml == nil {
		return nil
	}

	rawConversationID := ml.GetConversationId()
	if rawConversationID == "" {
		return nil
	}

	status := parseConversationStatus(ml.Status)
	subject := (*string)(nil)
	if ml.Subject != nil && *ml.Subject != "" {
		subject = ml.Subject
	}

	timestamp := ml.Timestamp
	var updatedAt time.Time
	if timestamp > 0 {
		updatedAt = time.Unix(timestamp, 0)
	} else {
		updatedAt = time.Now()
	}

	var lastMessage *model.Message
	switch ml.EventType {
	case ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_CREATED,
		ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_UPDATED:
		lastMessage = mapMessageLifecycleToMessage(ml)
	}

	return &model.Conversation{
		ID:          globalid.Encode(globalid.TypeConversation, rawConversationID),
		Subject:     subject,
		Status:      status,
		LastMessage: lastMessage,
		UnreadCount: 0,
		CreatedAt:   updatedAt,
		UpdatedAt:   updatedAt,
	}
}

func parseConversationStatus(status *string) deckhandpb.ConversationStatus {
	if status == nil || *status == "" {
		return deckhandpb.ConversationStatus_CONVERSATION_STATUS_OPEN
	}

	switch strings.ToUpper(*status) {
	case "OPEN":
		return deckhandpb.ConversationStatus_CONVERSATION_STATUS_OPEN
	case "RESOLVED":
		return deckhandpb.ConversationStatus_CONVERSATION_STATUS_RESOLVED
	case "PENDING":
		return deckhandpb.ConversationStatus_CONVERSATION_STATUS_PENDING
	default:
		return deckhandpb.ConversationStatus_CONVERSATION_STATUS_OPEN
	}
}

// Shutdown ends every served subscription, closes the upstream streams, and
// waits for their loops to exit.
func (sm *SubscriptionManager) Shutdown() error {
	sm.mu.Lock()
	if sm.closed {
		sm.mu.Unlock()
		return nil
	}
	sm.closed = true
	for key, entry := range sm.upstreams {
		if entry.linger != nil {
			entry.linger.Stop()
		}
		entry.cancel()
		entry.fanout.Close(errSubscriptionManagerClosed)
		delete(sm.upstreams, key)
	}
	sm.mu.Unlock()

	sm.cancel()
	sm.wg.Wait()
	err := sm.opener.Close()
	sm.logger.Info("Subscription manager shutdown completed")
	return err
}

// getStreamIDFromProtoEvent extracts stream ID from a proto SignalmanEvent
func getStreamIDFromProtoEvent(event *signalmanpb.SignalmanEvent) string {
	if event.Data == nil {
		return ""
	}

	// Check each possible payload type for stream identification
	raw := ""
	if cl := event.Data.GetClientLifecycle(); cl != nil {
		raw = cl.GetStreamId()
	} else if tl := event.Data.GetTrackList(); tl != nil {
		raw = tl.GetStreamId()
	} else if lb := event.Data.GetLoadBalancing(); lb != nil {
		raw = lb.GetStreamId()
	} else if pr := event.Data.GetPushRewrite(); pr != nil {
		raw = pr.GetStreamId()
	} else if pr := event.Data.GetPlayRewrite(); pr != nil {
		raw = pr.GetStreamId()
	} else if ss := event.Data.GetStreamSource(); ss != nil {
		raw = ss.GetStreamId()
	} else if pos := event.Data.GetPushOutStart(); pos != nil {
		raw = pos.GetStreamId()
	} else if pe := event.Data.GetPushEnd(); pe != nil {
		raw = pe.GetStreamId()
	} else if vc := event.Data.GetViewerConnect(); vc != nil {
		raw = vc.GetStreamId()
	} else if vd := event.Data.GetViewerDisconnect(); vd != nil {
		raw = vd.GetStreamId()
	} else if se := event.Data.GetStreamEnd(); se != nil {
		raw = se.GetStreamId()
	} else if event.Data.GetRecording() != nil {
		raw = ""
	} else if buf := event.Data.GetStreamBuffer(); buf != nil {
		raw = buf.GetStreamId()
	} else if sl := event.Data.GetStreamLifecycle(); sl != nil {
		raw = sl.GetStreamId()
	} else if change := event.Data.GetStreamChange(); change != nil {
		raw = change.GetStreamId()
	} else if st := event.Data.GetStorageLifecycle(); st != nil {
		raw = st.GetStreamId()
	} else if pbill := event.Data.GetProcessBilling(); pbill != nil {
		raw = pbill.GetStreamId()
	}

	if raw == "" {
		return ""
	}
	return raw
}
