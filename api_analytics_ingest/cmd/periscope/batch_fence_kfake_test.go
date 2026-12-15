package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"frameworks/api_analytics_ingest/internal/database/periscopeingestdb"
	"frameworks/api_analytics_ingest/internal/handlers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// sharedFinals stands in for viewer_sessions_final: it stores every inserted
// row's ingest_id and answers the write buffer's duplicate lookups, which is
// all the buffer's redelivery protection reads.
type sharedFinals struct {
	mu   sync.Mutex
	rows map[uuid.UUID]int
}

func (s *sharedFinals) count(id uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[id]
}

func (s *sharedFinals) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.rows {
		n += c
	}
	return n
}

// finalsConn is one Periscope ingest replica's ClickHouse connection to
// sharedFinals. holdLookup, when set, holds the replica's first duplicate
// lookup after it read the table until release closes.
type finalsConn struct {
	store      *sharedFinals
	holdLookup chan struct{}
	release    chan struct{}
	once       sync.Once
}

func (c *finalsConn) PrepareBatch(context.Context, string) (periscopeingestdb.Batch, error) {
	return &finalsBatch{conn: c}, nil
}

func (c *finalsConn) Query(_ context.Context, _ string, args ...interface{}) (periscopeingestdb.Rows, error) {
	c.store.mu.Lock()
	var found []uuid.UUID
	for _, arg := range args {
		if id, ok := arg.(uuid.UUID); ok && c.store.rows[id] > 0 {
			found = append(found, id)
		}
	}
	c.store.mu.Unlock()
	if c.holdLookup != nil {
		c.once.Do(func() {
			close(c.holdLookup)
			<-c.release
		})
	}
	return &idRows{ids: found, at: -1}, nil
}

type idRows struct {
	ids []uuid.UUID
	at  int
}

func (r *idRows) Next() bool   { r.at++; return r.at < len(r.ids) }
func (r *idRows) Close() error { return nil }
func (r *idRows) Err() error   { return nil }
func (r *idRows) Scan(dest ...interface{}) error {
	*dest[0].(*uuid.UUID) = r.ids[r.at]
	return nil
}

type finalsBatch struct {
	conn *finalsConn
	ids  []uuid.UUID
}

func (b *finalsBatch) Append(v ...any) error {
	id, _ := v[len(v)-1].(uuid.UUID)
	b.ids = append(b.ids, id)
	return nil
}

func (b *finalsBatch) Close() error { return nil }

func (b *finalsBatch) Send() error {
	b.conn.store.mu.Lock()
	defer b.conn.store.mu.Unlock()
	for _, id := range b.ids {
		b.conn.store.rows[id]++
	}
	return nil
}

var fenceTestTenant = uuid.MustParse("00000000-0000-0000-0000-0000000000f1")

// writeViewerFinal stands in for the USER_END projection: one
// viewer_sessions_final row per record.
func writeViewerFinal(ctx context.Context, msg kafka.Message) error {
	w, err := periscopeingestdb.PrepareViewerSessionFinal(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	if err := w.Append(periscopeingestdb.ViewerSessionFinalRow{
		TenantID: fenceTestTenant, NodeID: "edge-1", SessionID: string(msg.Value), SourceEventID: string(msg.Key),
		ProjectionVersionMS: time.Now().UnixMilli(),
	}); err != nil {
		return err
	}
	return w.Send()
}

func startIngestReplica(t *testing.T, cluster *kfake.Cluster, topic, group, clientID string, conn *finalsConn) *kafka.Consumer {
	t.Helper()
	logger := logging.NewLogger()
	metrics := &handlers.PeriscopeMetrics{}
	policy := consumerFailurePolicy{metrics: metrics, logger: logger}
	flusher := &ingestBatchFlusher{
		newBuffer: func(opts periscopeingestdb.WriteBufferOptions) *periscopeingestdb.WriteBuffer {
			return periscopeingestdb.NewWriteBuffer(conn, opts)
		},
		failures: policy, metrics: metrics, logger: logger,
	}
	consumer, err := kafka.NewConsumer(cluster.ListenAddrs(), group, "test", clientID, logger, kafka.WithBatchFlusher(flusher))
	if err != nil {
		t.Fatal(err)
	}
	consumer.AddHandler(topic, policy.wrap(clientID, writeViewerFinal, false))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = consumer.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = consumer.Close()
	})
	return consumer
}

func waitUntil(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", within, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A Periscope ingest replica cut off from the cluster keeps the poll batch it
// was flushing. The group coordinator expires it and hands its partition to
// the other replica, which handles the same records and inserts their rows.
// When the cut-off replica comes back, its flush must not insert those rows a
// second time: its duplicate lookup may have read the table before the new
// owner's insert landed, so only the group membership, checked before the
// insert, tells it the batch is no longer its own.
func TestIngestReplicaWhosePartitionMovedDoesNotInsertItsBatch(t *testing.T) {
	const topic, group = "decklog_raw_triggers", "periscope-ingest-fence"
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	admin, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	produce := func(key, value string) uuid.UUID {
		t.Helper()
		if err := admin.ProduceSync(context.Background(), &kgo.Record{Topic: topic, Key: []byte(key), Value: []byte(value)}).FirstErr(); err != nil {
			t.Fatal(err)
		}
		return periscopeingestdb.IngestID((&recordOrigin{msg: kafka.Message{Key: []byte(key), Value: []byte(value)}}).IngestIdentity(), "viewer_sessions_final", 0)
	}

	store := &sharedFinals{rows: map[uuid.UUID]int{}}
	stale := &finalsConn{store: store, holdLookup: make(chan struct{}), release: make(chan struct{})}
	replicaA := startIngestReplica(t, cluster, topic, group, "periscope-ingest-1", stale)

	userEnd := produce("user-end-1", "session-1")
	select {
	case <-stale.holdLookup:
	case <-time.After(30 * time.Second):
		t.Fatal("the first replica never looked up its batch's rows")
	}

	// The coordinator forgets the first replica, as it does once the replica
	// missed its session timeout behind a network cut.
	member, _ := replicaA.GetClient().GroupMetadata()
	leave := kmsg.NewPtrLeaveGroupRequest()
	leave.Group = group
	leave.Members = []kmsg.LeaveGroupRequestMember{{MemberID: member}}
	if _, err := leave.RequestWith(context.Background(), admin); err != nil {
		t.Fatal(err)
	}

	startIngestReplica(t, cluster, topic, group, "periscope-ingest-2", &finalsConn{store: store})
	waitUntil(t, "the surviving replica to insert the USER_END row", 30*time.Second, func() bool { return store.count(userEnd) == 1 })

	close(stale.release)
	next := produce("user-end-2", "session-2")
	waitUntil(t, "the next USER_END row", 30*time.Second, func() bool { return store.count(next) >= 1 })
	time.Sleep(500 * time.Millisecond)

	if got := store.count(userEnd); got != 1 {
		t.Fatalf("viewer_sessions_final holds %d rows of one USER_END record, want 1: the replica whose partition moved inserted its batch after the new owner did", got)
	}
	if got := store.total(); got != 2 {
		t.Fatalf("viewer_sessions_final holds %d rows, want one per USER_END record", got)
	}
}
