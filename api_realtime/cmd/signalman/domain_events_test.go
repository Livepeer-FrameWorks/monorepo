package main

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	signalmangrpc "frameworks/api_realtime/internal/grpc"
	"frameworks/api_realtime/internal/metrics"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	signalmanpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/signalman"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/sessionrevocations"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testServiceToken = "service-token"

type observingTenantHub func(string, signalmanpb.EventType, signalmanpb.Channel, *signalmanpb.EventData)

func (h observingTenantHub) BroadcastToTenant(tenant string, kind signalmanpb.EventType, channel signalmanpb.Channel, data *signalmanpb.EventData) {
	h(tenant, kind, channel, data)
}

func TestSignalmanAppliesLocalRevocationBeforeBroadcast(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{false: "user", true: "session"}[named], func(t *testing.T) {
			feed := sessionrevocations.Start(context.Background(), sessionrevocations.Config{})
			defer feed.Close()
			tenant, user, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
			revokedAt := time.Now()
			// A user-wide cutoff covers sessions issued up to its second, so the
			// checked session is one issued before the revocation, not at check time.
			issuedAt := revokedAt.Add(-time.Minute)
			var payload proto.Message = &internalv1.UserSessionsRevoked{UserId: user, RevokedAt: timestamppb.New(revokedAt)}
			if named {
				payload = &internalv1.AuthSessionRevoked{UserId: user, SessionId: sid, RevokedAt: timestamppb.New(revokedAt)}
			}
			record, _ := domainRecord(t, "domain.events", tenant, user, payload)
			broadcast := false
			hub := observingTenantHub(func(_ string, _ signalmanpb.EventType, _ signalmanpb.Channel, _ *signalmanpb.EventData) {
				broadcast = true
				if !feed.Cache().SessionRevoked(tenant, user, sid, issuedAt) {
					t.Fatal("Signalman broadcast revocation before applying its local authority")
				}
				if named && feed.Cache().SessionRevoked(tenant, user, "other-device", issuedAt) {
					t.Fatal("named event revoked another device")
				}
			})
			handler := newDomainEventHandler(hub, newEventIDWindow(signalmanEventDedupCapacity, signalmanEventDedupTTL), testDomainMetrics(), logging.NewLogger(), func(tenant string, event *signalmanpb.TenantEvent) {
				feed.Apply(sessionrevocations.Decode(tenant, event))
			})
			if err := handler(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			if !broadcast {
				t.Fatal("revocation was not broadcast")
			}
		})
	}
}

// startSignalman serves a real Signalman hub over bufconn behind the real
// stream auth interceptor, so subscribers carry their tenant the way the
// Gateway's streams do.
func startSignalman(t *testing.T) (*signalmangrpc.SignalmanServer, signalmanpb.SignalmanServiceClient) {
	t.Helper()
	server := signalmangrpc.NewSignalmanServer(logging.NewLogger(), nil)
	lis := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer(grpc.ChainStreamInterceptor(middleware.GRPCStreamAuthInterceptor(middleware.GRPCAuthConfig{
		ServiceToken:   testServiceToken,
		JWTSecret:      testJWTSecret,
		MetadataPolicy: middleware.MetadataPolicyAllow,
		Logger:         logging.NewLogger(),
	})))
	signalmanpb.RegisterSignalmanServiceServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		server.Shutdown()
		grpcServer.Stop()
		_ = lis.Close()
	})
	return server, signalmanpb.NewSignalmanServiceClient(conn)
}

// subscribeTenant opens a stream for tenantID on channels and waits for its
// confirmation.
func subscribeTenant(t *testing.T, client signalmanpb.SignalmanServiceClient, tenantID string, channels ...signalmanpb.Channel) signalmanpb.SignalmanService_SubscribeClient {
	t.Helper()
	md := metadata.Pairs("authorization", "Bearer "+testServiceToken)
	if tenantID != "" {
		md.Append("x-tenant-id", tenantID)
	}
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(context.Background(), md))
	t.Cleanup(cancel)
	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := stream.Send(&signalmanpb.ClientMessage{Message: &signalmanpb.ClientMessage_Subscribe{
		Subscribe: &signalmanpb.SubscribeRequest{Channels: channels},
	}}); err != nil {
		t.Fatalf("send subscribe: %v", err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("receive confirmation: %v", err)
		}
		if msg.GetSubscriptionConfirmed() != nil {
			return stream
		}
	}
}

func waitForConnections(t *testing.T, client signalmanpb.SignalmanServiceClient, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stats, err := client.GetHubStats(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+testServiceToken), &signalmanpb.GetHubStatsRequest{})
		if err == nil && stats.GetTotalConnections() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("hub did not reach %d connections", want)
}

// streamEvents forwards every event a stream receives.
func streamEvents(stream signalmanpb.SignalmanService_SubscribeClient) <-chan *signalmanpb.SignalmanEvent {
	out := make(chan *signalmanpb.SignalmanEvent, 16)
	go func() {
		defer close(out)
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			if event := msg.GetEvent(); event != nil {
				out <- event
			}
		}
	}()
	return out
}

func nextEvent(events <-chan *signalmanpb.SignalmanEvent, timeout time.Duration) *signalmanpb.SignalmanEvent {
	select {
	case event := <-events:
		return event
	case <-time.After(timeout):
		return nil
	}
}

type topicRegistrar struct{ handlers map[string]kafka.Handler }

func (r *topicRegistrar) AddHandler(topic string, handler kafka.Handler) {
	if r.handlers == nil {
		r.handlers = map[string]kafka.Handler{}
	}
	r.handlers[topic] = handler
}

func testDomainMetrics() *metrics.Metrics {
	return &metrics.Metrics{
		KafkaDuplicateEvents: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kafka_duplicate_events_total"}, []string{"topic"}),
		DomainEventsDropped:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "domain_events_dropped_total"}, []string{"reason"}),
	}
}

// wireDomainEvents registers the production handler on the bare and mirrored
// topics against the real hub.
func wireDomainEvents(t *testing.T, server *signalmangrpc.SignalmanServer, m *metrics.Metrics, prefixes ...string) map[string]kafka.Handler {
	t.Helper()
	reg := &topicRegistrar{}
	handler := newDomainEventHandler(server.GetHub(), newEventIDWindow(signalmanEventDedupCapacity, signalmanEventDedupTTL), m, logging.NewLogger())
	topics := registerDomainEventSubscriptions(reg, prefixes, handler, func(_ string, h kafka.Handler) kafka.Handler { return h })
	if len(topics) != len(prefixes)+1 || len(reg.handlers) != len(topics) {
		t.Fatalf("registered topics %v, want the bare topic and one per prefix", topics)
	}
	return reg.handlers
}

func domainRecord(t *testing.T, topic, tenantID, aggregateID string, msg proto.Message) (kafka.Message, events.Event) {
	t.Helper()
	ev, err := events.New("foghorn", tenantID, aggregateID, msg)
	if err != nil {
		t.Fatalf("new %T: %v", msg, err)
	}
	key, headers, value, err := events.EncodeRecord(ev.Envelope())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	record := kafka.Message{Topic: topic, Key: key, Value: value, Headers: map[string]string{}}
	for _, header := range headers {
		record.Headers[header.Key] = string(header.Value)
	}
	return record, ev
}

func TestPublicDomainEventReachesItsTenantOnceAcrossBareAndMirroredTopics(t *testing.T) {
	server, client := startSignalman(t)
	m := testDomainMetrics()
	handlers := wireDomainEvents(t, server, m, "eu", "us-east")

	tenantA, tenantB, streamID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	owner := streamEvents(subscribeTenant(t, client, tenantA, signalmanpb.Channel_CHANNEL_EVENTS))
	otherTenant := streamEvents(subscribeTenant(t, client, tenantB, signalmanpb.Channel_CHANNEL_EVENTS, signalmanpb.Channel_CHANNEL_ALL))
	ownerAllOnly := streamEvents(subscribeTenant(t, client, tenantA, signalmanpb.Channel_CHANNEL_ALL))
	tenantless := streamEvents(subscribeTenant(t, client, "", signalmanpb.Channel_CHANNEL_EVENTS, signalmanpb.Channel_CHANNEL_ALL))
	waitForConnections(t, client, 4)

	live := &publicv1.StreamLive{StreamId: streamID}
	record, ev := domainRecord(t, "domain.events", tenantA, streamID, live)
	for _, topic := range []string{"domain.events", "eu.domain.events", "us-east.domain.events", "eu.domain.events"} {
		copied := record
		copied.Topic = topic
		if err := handlers[topic](context.Background(), copied); err != nil {
			t.Fatalf("deliver via %s: %v", topic, err)
		}
	}

	got := nextEvent(owner, 2*time.Second)
	if got == nil || got.GetChannel() != signalmanpb.Channel_CHANNEL_EVENTS || got.GetEventType() != signalmanpb.EventType_EVENT_TYPE_TENANT_EVENT || got.GetTenantId() != tenantA {
		t.Fatalf("owner received %v, want one tenant event on CHANNEL_EVENTS", got)
	}
	tenantEvent := got.GetData().GetTenantEvent()
	if tenantEvent.GetId() != ev.ID || tenantEvent.GetType() != "stream.live" || tenantEvent.GetSubject() != "streams/"+streamID {
		t.Fatalf("tenant event = %v", tenantEvent)
	}
	payload, err := tenantEvent.GetData().UnmarshalNew()
	if err != nil || !proto.Equal(payload, live) {
		t.Fatalf("payload = %v (%v), want the producer's message %v", payload, err, live)
	}
	if again := nextEvent(owner, 200*time.Millisecond); again != nil {
		t.Fatalf("owner received a second copy %v", again)
	}
	for name, stream := range map[string]<-chan *signalmanpb.SignalmanEvent{
		"another tenant": otherTenant, "CHANNEL_ALL subscriber": ownerAllOnly, "tenantless stream": tenantless,
	} {
		if leaked := nextEvent(stream, 100*time.Millisecond); leaked != nil {
			t.Fatalf("%s received %v", name, leaked)
		}
	}
	for topic, want := range map[string]float64{"eu.domain.events": 2, "us-east.domain.events": 1, "domain.events": 0} {
		if got := testutil.ToFloat64(m.KafkaDuplicateEvents.WithLabelValues(topic)); got != want {
			t.Fatalf("duplicates on %s = %v, want %v", topic, got, want)
		}
	}
}

func TestInternalDomainEventsNeverReachTenants(t *testing.T) {
	server, client := startSignalman(t)
	m := testDomainMetrics()
	handlers := wireDomainEvents(t, server, m, "eu")

	tenantID, streamID := uuid.NewString(), uuid.NewString()
	subscriber := streamEvents(subscribeTenant(t, client, tenantID, signalmanpb.Channel_CHANNEL_EVENTS, signalmanpb.Channel_CHANNEL_ALL))
	waitForConnections(t, client, 1)
	deliver := func(topic string, record kafka.Message) {
		t.Helper()
		if err := handlers[topic](context.Background(), record); err != nil {
			t.Fatalf("deliver via %s: %v", topic, err)
		}
	}
	chapter := &internalv1.ArtifactNodeCopyChanged{ArtifactHash: "chapter-1", NodeId: "node-1"}

	internal, _ := domainRecord(t, "domain.events", tenantID, "rec-1", chapter)
	if internal.Headers[events.HeaderVisibility] != events.VisibilityInternal {
		t.Fatalf("an internal event must be produced with ce_visibility=internal, got %q", internal.Headers[events.HeaderVisibility])
	}
	deliver("domain.events", internal)

	// Dropped on the header alone: a payload that cannot decode is not an error.
	undecodable, _ := domainRecord(t, "eu.domain.events", tenantID, "rec-1", chapter)
	undecodable.Value = []byte{0xff, 0xff, 0xff}
	deliver("eu.domain.events", undecodable)

	// A header claiming public does not override the registry.
	forged, _ := domainRecord(t, "eu.domain.events", tenantID, "rec-1", chapter)
	forged.Headers[events.HeaderVisibility] = events.VisibilityPublic
	deliver("eu.domain.events", forged)

	// A public type without the visibility header is not delivered either.
	unlabelled, _ := domainRecord(t, "domain.events", tenantID, streamID, &publicv1.StreamIdle{StreamId: streamID})
	delete(unlabelled.Headers, events.HeaderVisibility)
	deliver("domain.events", unlabelled)

	if leaked := nextEvent(subscriber, 200*time.Millisecond); leaked != nil {
		t.Fatalf("tenant received %v", leaked)
	}
	if got := testutil.ToFloat64(m.DomainEventsDropped.WithLabelValues(dropNotPublic)); got != 3 {
		t.Fatalf("not_public drops = %v, want 3", got)
	}
	if got := testutil.ToFloat64(m.DomainEventsDropped.WithLabelValues(dropRegistryInternal)); got != 1 {
		t.Fatalf("registry_internal drops = %v, want 1", got)
	}

	// The same subscriber receives a public event, so the silence above is
	// the filter and not a broken stream.
	public, ev := domainRecord(t, "domain.events", tenantID, streamID, &publicv1.StreamIdle{StreamId: streamID})
	deliver("domain.events", public)
	if got := nextEvent(subscriber, 2*time.Second); got.GetData().GetTenantEvent().GetId() != ev.ID {
		t.Fatalf("subscriber received %v, want public event %s", got, ev.ID)
	}
}

var testJWTSecret = []byte("signalman-test-jwt-secret")

// subscribeAs opens a stream authenticated with a tenant user's session token
// on channels and returns it with the channels its confirmation names.
func subscribeAs(t *testing.T, client signalmanpb.SignalmanServiceClient, userID, tenantID string, channels ...signalmanpb.Channel) (signalmanpb.SignalmanService_SubscribeClient, []signalmanpb.Channel) {
	t.Helper()
	token, err := auth.GenerateJWT(userID, tenantID, "user@example.com", "owner", testJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token)))
	t.Cleanup(cancel)
	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := stream.Send(&signalmanpb.ClientMessage{Message: &signalmanpb.ClientMessage_Subscribe{
		Subscribe: &signalmanpb.SubscribeRequest{Channels: channels},
	}}); err != nil {
		t.Fatalf("send subscribe: %v", err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("receive confirmation: %v", err)
		}
		if confirmed := msg.GetSubscriptionConfirmed(); confirmed != nil {
			return stream, confirmed.GetSubscribedChannels()
		}
	}
}

// user.sessions_revoked is internal, yet Bridge closes the user's WebSockets
// on it: Signalman delivers it on CHANNEL_SESSIONS to service streams only,
// those of its tenant and the tenantless ones every Bridge replica holds for
// all tenants. A tenant user's stream cannot subscribe to the channel, and
// neither CHANNEL_EVENTS nor CHANNEL_ALL carries it.
func TestSessionRevocationsReachOnlyServiceStreams(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{false: "user", true: "session"}[named], func(t *testing.T) { testSessionRevocationAudience(t, named) })
	}
}

func testSessionRevocationAudience(t *testing.T, named bool) {
	t.Helper()
	server, client := startSignalman(t)
	m := testDomainMetrics()
	handlers := wireDomainEvents(t, server, m)

	tenantID, otherTenantID, userID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	bridge := streamEvents(subscribeTenant(t, client, tenantID, signalmanpb.Channel_CHANNEL_SESSIONS))
	platformWide := streamEvents(subscribeTenant(t, client, "", signalmanpb.Channel_CHANNEL_SESSIONS))
	tenantlessOther := streamEvents(subscribeTenant(t, client, "", signalmanpb.Channel_CHANNEL_PLATFORM, signalmanpb.Channel_CHANNEL_ALL))
	otherTenantBridge := streamEvents(subscribeTenant(t, client, otherTenantID, signalmanpb.Channel_CHANNEL_SESSIONS))
	publicOnly := streamEvents(subscribeTenant(t, client, tenantID, signalmanpb.Channel_CHANNEL_EVENTS, signalmanpb.Channel_CHANNEL_ALL))
	userStream, confirmed := subscribeAs(t, client, userID, tenantID, signalmanpb.Channel_CHANNEL_SESSIONS, signalmanpb.Channel_CHANNEL_ALL)
	if slices.Contains(confirmed, signalmanpb.Channel_CHANNEL_SESSIONS) {
		t.Fatalf("a tenant user's stream was subscribed to CHANNEL_SESSIONS: %v", confirmed)
	}
	user := streamEvents(userStream)
	waitForConnections(t, client, 6)

	var revoked proto.Message = &internalv1.UserSessionsRevoked{
		UserId: userID, RevokedAt: timestamppb.Now(), Reason: internalv1.SessionRevocationReason_SESSION_REVOCATION_REASON_LOGOUT,
	}
	eventType := "user.sessions_revoked"
	if named {
		revoked = &internalv1.AuthSessionRevoked{UserId: userID, SessionId: uuid.NewString(), RevokedAt: timestamppb.Now(), Reason: internalv1.SessionRevocationReason_SESSION_REVOCATION_REASON_LOGOUT}
		eventType = "auth_session.revoked"
	}
	record, ev := domainRecord(t, "domain.events", tenantID, userID, revoked)
	if record.Headers[events.HeaderVisibility] != events.VisibilityInternal {
		t.Fatalf("user.sessions_revoked must be produced as internal, got %q", record.Headers[events.HeaderVisibility])
	}
	if err := handlers["domain.events"](context.Background(), record); err != nil {
		t.Fatalf("deliver: %v", err)
	}

	got := nextEvent(bridge, 2*time.Second)
	if got == nil || got.GetChannel() != signalmanpb.Channel_CHANNEL_SESSIONS || got.GetTenantId() != tenantID {
		t.Fatalf("the tenant's service stream received %v, want the revocation on CHANNEL_SESSIONS", got)
	}
	tenantEvent := got.GetData().GetTenantEvent()
	payload, err := tenantEvent.GetData().UnmarshalNew()
	if tenantEvent.GetId() != ev.ID || tenantEvent.GetType() != eventType || err != nil || !proto.Equal(payload, revoked) {
		t.Fatalf("tenant event = %v (%v), want %s carrying %v", tenantEvent, err, ev.ID, revoked)
	}
	if got := nextEvent(platformWide, 2*time.Second); got.GetTenantId() != tenantID || got.GetData().GetTenantEvent().GetId() != ev.ID {
		t.Fatalf("the platform-wide service stream received %v, want the revocation stamped with tenant %s", got, tenantID)
	}
	for name, stream := range map[string]<-chan *signalmanpb.SignalmanEvent{
		"another tenant's service stream": otherTenantBridge, "a CHANNEL_EVENTS/CHANNEL_ALL stream": publicOnly, "a tenant user's stream": user,
		"a tenantless stream without CHANNEL_SESSIONS": tenantlessOther,
	} {
		if leaked := nextEvent(stream, 100*time.Millisecond); leaked != nil {
			t.Fatalf("%s received %v", name, leaked)
		}
	}
}

func TestStreamIntegrationEventsReachTenantSubscriber(t *testing.T) {
	server, client := startSignalman(t)
	handlers := wireDomainEvents(t, server, testDomainMetrics(), "eu")
	tenant := uuid.NewString()
	subscriber := streamEvents(subscribeTenant(t, client, tenant, signalmanpb.Channel_CHANNEL_EVENTS))
	waitForConnections(t, client, 1)
	for _, name := range []string{"stream.ended", "stream.ingest_disconnected", "recording.chapter_ready"} {
		spec, ok := events.Lookup(name)
		if !ok || !spec.Public() {
			t.Fatalf("missing public contract %s", name)
		}
		record, ev := domainRecord(t, "domain.events", tenant, "stream-1", spec.NewMessage())
		if err := handlers["domain.events"](t.Context(), record); err != nil {
			t.Fatal(err)
		}
		got := nextEvent(subscriber, 2*time.Second).GetData().GetTenantEvent()
		if got.GetId() != ev.ID || got.GetType() != name {
			t.Fatalf("received %v, want %s event %s", got, name, ev.ID)
		}
	}
}
