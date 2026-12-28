package kafka

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Message represents a generic Kafka message
type Message struct {
	Key       []byte
	Value     []byte
	Headers   map[string]string
	Topic     string
	Partition int32
	Offset    int64
	Timestamp time.Time
}

// Handler is a function that processes a Kafka message
type Handler func(ctx context.Context, msg Message) error

const defaultMaxPollRecords = 500

type consumerPoller interface {
	PollRecords(ctx context.Context, maxPollRecords int) kgo.Fetches
	CommitRecords(ctx context.Context, records ...*kgo.Record) error
	AllowRebalance()
	SetOffsets(offsets map[string]map[int32]kgo.EpochOffset)
	PauseFetchPartitions(partitions map[string][]int32) map[string][]int32
	ResumeFetchPartitions(partitions map[string][]int32)
	GroupMetadata() (string, int32)
	CommitOffsetsSync(ctx context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error))
}

// Consumer implements a generic Kafka consumer that routes messages to handlers
type Consumer struct {
	client    *kgo.Client
	poller    consumerPoller
	logger    *logrus.Logger
	clusterID string
	groupID   string
	handlers  map[string]Handler
	mu        sync.RWMutex

	// lagTracker is non-nil when the caller passed WithLagTracker.
	// Start() launches a sibling goroutine that periodically samples
	// end-offset vs committed-offset per (topic, partition) and
	// publishes the difference to lagTracker.Gauge.
	lagTracker *LagTrackerConfig
	resetAtEnd bool
	lagSeries  map[string]struct{}
	flusher    BatchFlusher
	erased     func(tenantID string) (bool, error)

	// stopRun cancels the running Start loop and runDone closes when it has
	// returned, so Close can stop polling before it leaves the group.
	runMu   sync.Mutex
	stopRun context.CancelFunc
	runDone chan struct{}

	// running is true while Start runs. batchSince is the UnixNano time the
	// poll batch being handled was returned, zero while Start waits in a poll.
	running    atomic.Bool
	batchSince atomic.Int64
	// stallBound is how long the consumer may be outside a Stable group or
	// hold one poll batch before ConsumingHealth fails.
	stallBound time.Duration
	healthMu   sync.Mutex
	// lastConsuming is when ConsumingHealth last saw Start running as a
	// member of the Stable group; construction time until then.
	lastConsuming time.Time
}

// The group session and rebalance timeouts every consumer joins with; they
// are franz-go's defaults, set explicitly because ConsumingHealth derives its
// stall bound from them.
const (
	groupSessionTimeout   = 45 * time.Second
	groupRebalanceTimeout = 60 * time.Second
)

// consumerStallBound is how long a consumer may stop consuming before its
// health fails. A member whose session was lost waits up to the session
// timeout for the coordinator to expire it and up to the rebalance timeout
// for its rejoin to complete, and a normal rebalance ends within the
// rebalance timeout; together they bound every outage the group recovers
// from on its own. A poll batch holds the rebalance block, so one longer than
// the rebalance timeout already costs the member its place at the next
// rebalance.
func consumerStallBound(sessionTimeout, rebalanceTimeout time.Duration) time.Duration {
	return sessionTimeout + rebalanceTimeout
}

// consumerCloseTimeout bounds each step of a consumer's or producer's Close:
// waiting for Start to return, leaving the consumer group and closing the
// client.
const consumerCloseTimeout = 5 * time.Second

// ConsumerOption configures a Consumer at construction time. Callers wanting
// non-default behaviour (e.g. broadcast/fanout consumer groups that must not
// replay history) pass these to NewConsumer.
type ConsumerOption func(*consumerOptions)

type consumerOptions struct {
	resetOffset kgo.Offset
	resetAtEnd  bool
	lagTracker  *LagTrackerConfig
	flusher     BatchFlusher
	auth        Auth
	erased      func(tenantID string) (bool, error)

	sessionTimeout   time.Duration
	rebalanceTimeout time.Duration
}

// WithoutErasedTenants drops messages whose tenant_id header names an erased
// account. When erased fails, the message is not handled and is fetched again.
func WithoutErasedTenants(erased func(tenantID string) (bool, error)) ConsumerOption {
	return func(o *consumerOptions) { o.erased = erased }
}

// BatchFlusher lets handlers defer side effects to one flush per poll batch.
// A non-empty poll batch runs BeginBatch, every record's handler with the
// returned context, FlushBatch, and then the offset commit, so an offset is
// committed only after the batch's deferred effects are durable.
type BatchFlusher interface {
	// BeginBatch returns the context the batch's handlers run with.
	BeginBatch(ctx context.Context) context.Context
	// FlushBatch completes the batch begun with ctx. A returned record is
	// treated as a failed handler call: its partition commits only the
	// records before the earliest one. An ErrBatchFenced error commits
	// nothing and fetches the batch's partitions again from its first records;
	// any other error commits nothing and stops the consumer, so the batch is
	// delivered again after a restart.
	FlushBatch(ctx context.Context) ([]Message, error)
}

// ErrBatchFenced reports that the consumer running a poll batch is no longer
// the group member that fetched it: the coordinator expired its session or
// the group moved to another generation, so the batch's partitions may
// already belong to another member that handles the same records.
var ErrBatchFenced = errors.New("kafka: poll batch fenced: the consumer no longer owns its partitions")

type batchFenceKey struct{}

// batchFence checks, with the group coordinator, that the member a poll batch
// was fetched by still holds the group generation it was fetched in.
type batchFence struct {
	poller     consumerPoller
	memberID   string
	generation int32
	// starts holds the offset of each partition's first record in the batch.
	starts map[string]map[int32]kgo.EpochOffset
}

func newBatchFence(poller consumerPoller, records []*kgo.Record) *batchFence {
	f := &batchFence{poller: poller, starts: make(map[string]map[int32]kgo.EpochOffset)}
	f.memberID, f.generation = poller.GroupMetadata()
	for _, r := range records {
		partitions := f.starts[r.Topic]
		if partitions == nil {
			partitions = make(map[int32]kgo.EpochOffset)
			f.starts[r.Topic] = partitions
		}
		if at, seen := partitions[r.Partition]; !seen || r.Offset < at.Offset {
			partitions[r.Partition] = kgo.EpochOffset{Epoch: r.LeaderEpoch, Offset: r.Offset}
		}
	}
	return f
}

// verify commits each partition's first batch offset under the member and
// generation the batch was fetched with. Every record before those offsets
// is already handled and flushed, so the commit moves no partition past a
// record still to be handled; the coordinator refuses it once the member was
// expired or the group rebalanced, which is the ownership check.
func (f *batchFence) verify(ctx context.Context) error {
	if member, generation := f.poller.GroupMetadata(); member != f.memberID || generation != f.generation {
		return fmt.Errorf("%w: group member %q generation %d is now %q generation %d", ErrBatchFenced, f.memberID, f.generation, member, generation)
	}
	var commitErr error
	f.poller.CommitOffsetsSync(ctx, f.starts, func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, resp *kmsg.OffsetCommitResponse, err error) {
		if err != nil {
			commitErr = err
			return
		}
		for _, topic := range resp.Topics {
			for _, partition := range topic.Partitions {
				if err := kerr.ErrorForCode(partition.ErrorCode); err != nil {
					commitErr = err
					return
				}
			}
		}
	})
	if commitErr != nil {
		return fmt.Errorf("%w: %w", ErrBatchFenced, commitErr)
	}
	return nil
}

// VerifyBatchOwnership reports whether the consumer running the poll batch of
// ctx is still the group member that fetched it, asking the group
// coordinator. A BatchFlusher calls it right before the batch's deferred
// writes become visible, after any duplicate check: a member the coordinator
// expired gets ErrBatchFenced and must not write, because the partition's new
// owner may be writing the same records. Outside a poll batch it returns nil.
func VerifyBatchOwnership(ctx context.Context) error {
	if f, ok := ctx.Value(batchFenceKey{}).(*batchFence); ok {
		return f.verify(ctx)
	}
	return nil
}

// WithBatchFlusher runs every poll batch through f.
func WithBatchFlusher(f BatchFlusher) ConsumerOption {
	return func(o *consumerOptions) {
		o.flusher = f
	}
}

// LagTrackerConfig configures the background lag tracker. Gauge labels
// must be ["topic", "partition"].
type LagTrackerConfig struct {
	Gauge    *prometheus.GaugeVec
	Interval time.Duration // defaults to 30s when zero
}

// WithLagTracker enables a background goroutine that samples consumer-group
// lag (end_offset - committed_offset) per (topic, partition) on a fixed
// interval and publishes the result to the provided GaugeVec. The tracker
// shares the consumer's existing kgo client via kadm; no second connection.
// The goroutine exits when the context passed to Start is cancelled.
func WithLagTracker(cfg LagTrackerConfig) ConsumerOption {
	return func(o *consumerOptions) {
		o.lagTracker = &cfg
	}
}

// WithResetOffsetLatest configures the consumer to start at the end of the
// log on first start (no committed offsets for the group). Use for per-instance
// broadcast/fanout groups where replaying retained history to live clients is
// not desired. Durable competing-consumer groups (analytics ingest, billing)
// must stay on the default (earliest).
func WithResetOffsetLatest() ConsumerOption {
	return func(o *consumerOptions) {
		o.resetOffset = kgo.NewOffset().AtEnd()
		o.resetAtEnd = true
	}
}

// withGroupTimeouts replaces the group session and rebalance timeouts, so
// tests can reach the stall bound in seconds.
func withGroupTimeouts(session, rebalance time.Duration) ConsumerOption {
	return func(o *consumerOptions) {
		o.sessionTimeout = session
		o.rebalanceTimeout = rebalance
	}
}

// NewConsumer creates a new Kafka consumer. Default reset offset is AtStart
// (earliest), which is correct for durable consumers; broadcast groups should
// pass WithResetOffsetLatest.
func NewConsumer(brokers []string, groupID string, clusterID string, clientID string, logger *logrus.Logger, options ...ConsumerOption) (*Consumer, error) {
	cfg := consumerOptions{
		resetOffset:      kgo.NewOffset().AtStart(),
		sessionTimeout:   groupSessionTimeout,
		rebalanceTimeout: groupRebalanceTimeout,
	}
	for _, opt := range options {
		opt(&cfg)
	}

	opts := []kgo.Opt{
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(groupID),
		kgo.ClientID(clientID),
		kgo.ConsumeResetOffset(cfg.resetOffset),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.SessionTimeout(cfg.sessionTimeout),
		kgo.RebalanceTimeout(cfg.rebalanceTimeout),
	}
	opts = append(opts, cfg.auth.clientOpts()...)

	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create kafka client: %w", err)
	}

	return &Consumer{
		client:        client,
		poller:        client,
		logger:        logger,
		clusterID:     clusterID,
		groupID:       groupID,
		handlers:      make(map[string]Handler),
		lagTracker:    cfg.lagTracker,
		resetAtEnd:    cfg.resetAtEnd,
		lagSeries:     make(map[string]struct{}),
		flusher:       cfg.flusher,
		erased:        cfg.erased,
		stallBound:    consumerStallBound(cfg.sessionTimeout, cfg.rebalanceTimeout),
		lastConsuming: time.Now(),
	}, nil
}

// AddHandler registers a handler for a specific topic and subscribes to it
func (c *Consumer) AddHandler(topic string, handler Handler) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.handlers[topic] = handler
	c.client.AddConsumeTopics(topic)
}

// Close stops Start, leaves the consumer group and closes the client. Leaving
// the group waits until no poll blocks rebalancing, so Start is stopped first
// and every step, closing the client included, is bounded by
// consumerCloseTimeout: a handler that ignores cancellation, an unreachable
// broker or a coordinator holding a JoinGroup cannot hold shutdown. A member
// that could not leave in time is expired by the broker after the session
// timeout.
func (c *Consumer) Close() error {
	c.runMu.Lock()
	stop, done := c.stopRun, c.runDone
	c.runMu.Unlock()
	if stop != nil {
		stop()
		select {
		case <-done:
		case <-time.After(consumerCloseTimeout):
			c.logger.WithField("group", c.groupID).Warn("Kafka consumer handler still running at close; leaving the group without it")
		}
	}
	if c.client == nil {
		return nil
	}
	c.client.AllowRebalance()
	leaveCtx, cancel := context.WithTimeout(context.Background(), consumerCloseTimeout)
	defer cancel()
	if err := c.client.LeaveGroupContext(leaveCtx); err != nil {
		c.logger.WithError(err).WithField("group", c.groupID).Warn("Kafka consumer did not leave its group before close")
	}
	closeClient(c.client, c.logger, logrus.Fields{"group": c.groupID})
	return nil
}

// closeClient closes client, waiting at most consumerCloseTimeout. kgo's
// Close cannot be cancelled: it waits for the group lifecycle goroutine and
// in-flight requests on their own timeouts, and a JoinGroup the coordinator
// holds during a rebalance lasts up to the rebalance timeout plus the request
// overhead (70 s by default). Past the bound the client keeps closing in the
// background while shutdown continues.
func closeClient(client *kgo.Client, logger *logrus.Logger, fields logrus.Fields) {
	done := make(chan struct{})
	go func() {
		client.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(consumerCloseTimeout):
		if logger != nil {
			logger.WithFields(fields).Warn("Kafka client still closing at the close timeout; continuing shutdown without waiting for it")
		}
	}
}

// lagFetcher is the minimal slice of kadm.Client used by the lag tracker.
// Defined as an interface so tests can inject a fake without a broker.
type lagFetcher interface {
	ListEndOffsets(ctx context.Context, topics ...string) (kadm.ListedOffsets, error)
	FetchOffsetsForTopics(ctx context.Context, group string, topics ...string) (kadm.OffsetResponses, error)
}

// topics returns the topics this consumer has handlers registered for.
func (c *Consumer) topics() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, len(c.handlers))
	for topic := range c.handlers {
		out = append(out, topic)
	}
	return out
}

// publishLag samples end_offset - committed_offset for each (topic,
// partition) the consumer reads and updates the configured gauge. Returns
// an error only when both admin calls fail; partial data still gets
// published. Tests inject lagFetcher so no broker is required.
func (c *Consumer) publishLag(ctx context.Context, fetcher lagFetcher, topics []string) error {
	if c.lagTracker == nil || c.lagTracker.Gauge == nil || len(topics) == 0 {
		return nil
	}

	ends, err := fetcher.ListEndOffsets(ctx, topics...)
	if err != nil {
		return fmt.Errorf("lag fetch end offsets: %w", err)
	}
	commits, err := fetcher.FetchOffsetsForTopics(ctx, c.groupID, topics...)
	if err != nil {
		return fmt.Errorf("lag fetch committed offsets: %w", err)
	}

	committedByTP := make(map[string]map[int32]int64)
	commits.Each(func(r kadm.OffsetResponse) {
		if r.Err != nil || r.At < 0 {
			return
		}
		if _, ok := committedByTP[r.Topic]; !ok {
			committedByTP[r.Topic] = make(map[int32]int64)
		}
		committedByTP[r.Topic][r.Partition] = r.At
	})

	currentSeries := make(map[string]struct{})
	ends.Each(func(o kadm.ListedOffset) {
		if o.Err != nil {
			return
		}
		committed := int64(0)
		if c.resetAtEnd {
			committed = o.Offset
		}
		if perTopic, ok := committedByTP[o.Topic]; ok {
			if v, ok2 := perTopic[o.Partition]; ok2 {
				committed = v
			}
		}
		lag := o.Offset - committed
		if lag < 0 {
			lag = 0
		}
		partition := strconv.Itoa(int(o.Partition))
		c.lagTracker.Gauge.WithLabelValues(o.Topic, partition).Set(float64(lag))
		currentSeries[o.Topic+"\x00"+partition] = struct{}{}
	})
	for series := range c.lagSeries {
		if _, ok := currentSeries[series]; ok {
			continue
		}
		parts := strings.SplitN(series, "\x00", 2)
		if len(parts) == 2 {
			c.lagTracker.Gauge.DeleteLabelValues(parts[0], parts[1])
		}
	}
	c.lagSeries = currentSeries
	return nil
}

// runLagTracker is the background goroutine launched from Start when the
// consumer was constructed with WithLagTracker.
func (c *Consumer) runLagTracker(ctx context.Context) {
	interval := c.lagTracker.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	adm := kadm.NewClient(c.client)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			topics := c.topics()
			if len(topics) == 0 {
				continue
			}
			if err := c.publishLag(ctx, adm, topics); err != nil {
				// Admin errors are transient (broker rolling, network blip);
				// keep previous gauge values and try again next tick.
				if ctx.Err() == nil {
					c.logger.WithError(err).Debug("kafka lag sample failed")
				}
			}
		}
	}
}

// Start polls and handles records until ctx is cancelled, Close stops it, or
// polling fails. It returns ctx's error after cancellation and nil once Close
// stopped it.
func (c *Consumer) Start(parent context.Context) error {
	poller := c.poller
	if poller == nil {
		if c.client == nil {
			return fmt.Errorf("kafka consumer client is nil")
		}
		poller = c.client
	}
	ctx, stop := context.WithCancel(parent)
	done := make(chan struct{})
	c.runMu.Lock()
	c.stopRun, c.runDone = stop, done
	c.runMu.Unlock()
	// Under BlockRebalanceOnPoll every poll blocks rebalancing until
	// AllowRebalance, including the poll answered with the context's error
	// that ends this loop. Releasing it on return lets Close leave the group.
	c.running.Store(true)
	defer func() {
		c.running.Store(false)
		c.batchSince.Store(0)
		poller.AllowRebalance()
		stop()
		close(done)
	}()
	if c.lagTracker != nil && c.lagTracker.Gauge != nil {
		go c.runLagTracker(ctx)
	}
	retries := newPartitionRetries()
	for {
		select {
		case <-ctx.Done():
			return parent.Err()
		default:
			// A poll waits no longer than the next paused partition's resume,
			// so a partition held back after a failure is fetched again even
			// when no other partition has records.
			pollCtx, cancelPoll := ctx, context.CancelFunc(func() {})
			if wait := retries.resumeDue(poller, time.Now()); wait > 0 {
				pollCtx, cancelPoll = context.WithTimeout(ctx, wait)
			}
			c.batchSince.Store(0)
			fetches := poller.PollRecords(pollCtx, defaultMaxPollRecords)
			c.batchSince.Store(time.Now().UnixNano())
			pollTimedOut := pollCtx.Err() != nil && ctx.Err() == nil
			cancelPoll()
			if errs := fetches.Errors(); len(errs) > 0 && !pollTimedOut {
				if ctx.Err() != nil {
					return parent.Err()
				}
				// A closed client returns immediately on every poll; shutdown
				// can close it before cancelling ctx, so stop instead of spinning.
				if fetches.IsClientClosed() {
					return kgo.ErrClientClosed
				}
				c.logger.Errorf("errors while polling: %v", errs)
			}

			iter := fetches.RecordIter()
			records := make([]*kgo.Record, 0)
			for !iter.Done() {
				records = append(records, iter.Next())
			}

			commitRecords, failedAt, flushErr := c.processBatchDetailed(ctx, records)
			if flushErr != nil {
				if ctx.Err() != nil {
					return parent.Err()
				}
				return fmt.Errorf("flush poll batch: %w", flushErr)
			}
			// Records already handled are committed even when shutdown began
			// during the batch, so a restart does not deliver them again.
			var commitErr error
			if len(commitRecords) > 0 {
				commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), consumerCloseTimeout)
				commitErr = poller.CommitRecords(commitCtx, commitRecords...)
				cancelCommit()
			}
			// The client's fetch position is already past a failed record;
			// without the rewind the next commit of its partition would skip it.
			retries.rewind(poller, records, failedAt, time.Now())

			// BlockRebalanceOnPoll keeps partition ownership stable while handlers
			// run. Every poll that returned a fetch holds that block, including
			// one carrying only an error such as a lost group session or the
			// poll's own timeout. Release it after each of them, also after failed
			// commit attempts: a held block stops the group from ever rejoining.
			if len(fetches) > 0 {
				poller.AllowRebalance()
			}

			if commitErr != nil {
				if isRecoverableGroupCommitError(commitErr) {
					c.logger.WithError(commitErr).Warn("Kafka group changed while committing records; uncommitted offsets may be replayed")
					continue
				}
				c.logger.WithError(commitErr).Error("failed to commit records")
			}
		}
	}
}

func isRecoverableGroupCommitError(err error) bool {
	return errors.Is(err, kerr.UnknownMemberID) ||
		errors.Is(err, kerr.IllegalGeneration) ||
		errors.Is(err, kerr.RebalanceInProgress) ||
		errors.Is(err, kerr.FencedInstanceID)
}

// processBatch handles records and returns the records to commit. With a
// BatchFlusher the batch's deferred effects are flushed first, and a record
// the flush failed holds back its partition's commit like a handler failure.
func (c *Consumer) processBatch(ctx context.Context, records []*kgo.Record) ([]*kgo.Record, error) {
	commit, _, err := c.processBatchDetailed(ctx, records)
	return commit, err
}

type topicPartition struct {
	topic     string
	partition int32
}

// processBatchDetailed is processBatch that also returns, per partition, the
// offset of the earliest record that failed and was not settled. Records from
// that offset on are not committed and must be fetched again.
func (c *Consumer) processBatchDetailed(ctx context.Context, records []*kgo.Record) ([]*kgo.Record, map[topicPartition]int64, error) {
	if c.flusher == nil || len(records) == 0 {
		commit, failedAt := c.handleRecords(ctx, records)
		return commit, failedAt, nil
	}
	if poller := c.batchPoller(); poller != nil {
		ctx = context.WithValue(ctx, batchFenceKey{}, newBatchFence(poller, records))
	}
	batchCtx := c.flusher.BeginBatch(ctx)
	commit, failedAt := c.handleRecords(batchCtx, records)
	failed, err := c.flusher.FlushBatch(batchCtx)
	if errors.Is(err, ErrBatchFenced) {
		c.logger.WithError(err).Warn("Poll batch fenced: another group member owns its partitions now; dropping it without committing")
		return nil, batchStarts(records), nil
	}
	if err != nil {
		return nil, nil, err
	}
	if len(failed) == 0 {
		return commit, failedAt, nil
	}
	for _, msg := range failed {
		tp := topicPartition{topic: msg.Topic, partition: msg.Partition}
		if offset, ok := failedAt[tp]; !ok || msg.Offset < offset {
			failedAt[tp] = msg.Offset
		}
	}
	kept := make([]*kgo.Record, 0, len(commit))
	for _, last := range commit {
		tp := topicPartition{topic: last.Topic, partition: last.Partition}
		limit, ok := failedAt[tp]
		if !ok || last.Offset < limit {
			kept = append(kept, last)
			continue
		}
		var before *kgo.Record
		for _, record := range records {
			if record.Topic == tp.topic && record.Partition == tp.partition && record.Offset < limit {
				before = record
			}
		}
		if before != nil {
			kept = append(kept, before)
		}
	}
	return kept, failedAt, nil
}

// batchPoller is the poller Start polls with.
func (c *Consumer) batchPoller() consumerPoller {
	if c.poller != nil {
		return c.poller
	}
	if c.client != nil {
		return c.client
	}
	return nil
}

// batchStarts returns the offset of each partition's first record, the
// offsets a dropped batch is fetched again from.
func batchStarts(records []*kgo.Record) map[topicPartition]int64 {
	starts := make(map[topicPartition]int64)
	for _, r := range records {
		tp := topicPartition{topic: r.Topic, partition: r.Partition}
		if at, seen := starts[tp]; !seen || r.Offset < at {
			starts[tp] = r.Offset
		}
	}
	return starts
}

func (c *Consumer) processRecords(ctx context.Context, records []*kgo.Record) []*kgo.Record {
	commit, _ := c.handleRecords(ctx, records)
	return commit
}

// handleRecords runs each record's handler in order and returns the last
// handled record of every partition, to commit, and the offset of each
// partition's first failed record.
func (c *Consumer) handleRecords(ctx context.Context, records []*kgo.Record) ([]*kgo.Record, map[topicPartition]int64) {
	failedAt := make(map[topicPartition]int64)
	lastSuccess := make(map[topicPartition]*kgo.Record)

	for _, record := range records {
		tp := topicPartition{topic: record.Topic, partition: record.Partition}
		if _, blocked := failedAt[tp]; blocked {
			// A prior message in this topic/partition failed. Later offsets
			// are neither handled nor committed; the partition is fetched
			// again from the failed record.
			continue
		}

		c.mu.RLock()
		handler, exists := c.handlers[record.Topic]
		c.mu.RUnlock()

		if !exists {
			// No handler registered - still commit to avoid reprocessing
			c.logger.WithField("topic", record.Topic).Warn("No handler registered for topic")
			lastSuccess[tp] = record
			continue
		}

		hdrs := make(map[string]string, len(record.Headers))
		for _, h := range record.Headers {
			hdrs[h.Key] = string(h.Value)
		}

		msg := Message{
			Key:       record.Key,
			Value:     record.Value,
			Headers:   hdrs,
			Topic:     record.Topic,
			Partition: record.Partition,
			Offset:    record.Offset,
			Timestamp: record.Timestamp,
		}

		// An event of an erased account would bring its data back.
		if tenant := hdrs["tenant_id"]; c.erased != nil && tenant != "" {
			erased, err := c.erased(tenant)
			if err != nil {
				c.logger.WithError(err).WithField("topic", record.Topic).Warn("Cannot tell whether the account of a message was erased; its partition waits")
				failedAt[tp] = record.Offset
				continue
			}
			if erased {
				lastSuccess[tp] = record
				continue
			}
		}

		if err := handler(ctx, msg); err != nil {
			c.logger.WithError(err).WithFields(logrus.Fields{
				"topic":     record.Topic,
				"partition": record.Partition,
				"offset":    record.Offset,
			}).Error("Failed to handle message; its partition is fetched again from it")
			failedAt[tp] = record.Offset
			continue
		}

		lastSuccess[tp] = record
	}

	if len(lastSuccess) == 0 {
		return nil, failedAt
	}

	commitRecords := make([]*kgo.Record, 0, len(lastSuccess))
	for _, record := range lastSuccess {
		commitRecords = append(commitRecords, record)
	}
	return commitRecords, failedAt
}

// failedRecordBackoff is the pause before a partition whose record failed is
// fetched again, doubling per consecutive failure of that partition.
func failedRecordBackoff(attempt int) time.Duration {
	delay := 500 * time.Millisecond
	for i := 1; i < attempt && delay < 30*time.Second; i++ {
		delay *= 2
	}
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return delay
}

// partitionRetries rewinds and pauses partitions whose record failed, and
// resumes them after their backoff.
type partitionRetries struct {
	attempts map[topicPartition]int
	resumeAt map[topicPartition]time.Time
}

func newPartitionRetries() *partitionRetries {
	return &partitionRetries{attempts: make(map[topicPartition]int), resumeAt: make(map[topicPartition]time.Time)}
}

// rewind seeks every failed partition back to its failed offset and pauses it.
// A partition handled without failure resets its backoff.
func (r *partitionRetries) rewind(poller consumerPoller, records []*kgo.Record, failedAt map[topicPartition]int64, now time.Time) {
	for _, record := range records {
		tp := topicPartition{topic: record.Topic, partition: record.Partition}
		if _, failed := failedAt[tp]; !failed {
			delete(r.attempts, tp)
		}
	}
	if len(failedAt) == 0 {
		return
	}
	offsets := make(map[string]map[int32]kgo.EpochOffset)
	pause := make(map[string][]int32)
	for tp, offset := range failedAt {
		if offsets[tp.topic] == nil {
			offsets[tp.topic] = make(map[int32]kgo.EpochOffset)
		}
		offsets[tp.topic][tp.partition] = kgo.EpochOffset{Epoch: -1, Offset: offset}
		pause[tp.topic] = append(pause[tp.topic], tp.partition)
		r.attempts[tp]++
		r.resumeAt[tp] = now.Add(failedRecordBackoff(r.attempts[tp]))
	}
	poller.PauseFetchPartitions(pause)
	poller.SetOffsets(offsets)
}

// resumeDue resumes the partitions whose backoff ended and returns how long
// until the next paused partition is due, or zero when none is paused.
func (r *partitionRetries) resumeDue(poller consumerPoller, now time.Time) time.Duration {
	resume := make(map[string][]int32)
	var next time.Duration
	for tp, at := range r.resumeAt {
		if !now.Before(at) {
			resume[tp.topic] = append(resume[tp.topic], tp.partition)
			delete(r.resumeAt, tp)
			continue
		}
		if wait := at.Sub(now); next == 0 || wait < next {
			next = wait
		}
	}
	if len(resume) > 0 {
		poller.ResumeFetchPartitions(resume)
	}
	return next
}

// HealthCheck pings the broker
func (c *Consumer) HealthCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.client.Ping(ctx); err != nil {
		return fmt.Errorf("kafka health check failed: %w", err)
	}
	return nil
}

// ErrNotConsuming wraps the ConsumingHealth errors of a consumer that has
// stopped consuming for longer than its stall bound, as opposed to a broker
// that cannot be reached.
var ErrNotConsuming = errors.New("kafka consumer not consuming")

// ConsumingHealth returns an error when the consumer is not consuming. An
// unreachable broker fails at once. The poll loop holding one batch, or Start
// not running as a member of the group in the Stable state, fails only once
// it has lasted longer than the stall bound, so a normal rebalance never
// fails it. Membership comes from the coordinator, because a member whose
// session was lost still holds its old member ID and generation locally.
func (c *Consumer) ConsumingHealth(ctx context.Context) error {
	if c == nil || c.client == nil {
		return errors.New("kafka consumer client is nil")
	}
	if err := c.client.Ping(ctx); err != nil {
		return fmt.Errorf("kafka consumer ping failed: %w", err)
	}
	now := time.Now()
	if since := c.batchSince.Load(); since != 0 {
		if held := now.Sub(time.Unix(0, since)); held > c.stallBound {
			return fmt.Errorf("%w: group %s has been handling one poll batch for %s", ErrNotConsuming, c.groupID, held.Round(time.Second))
		}
	}
	reason := c.notConsumingReason(ctx)
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	if reason == "" {
		c.lastConsuming = now
		return nil
	}
	if out := now.Sub(c.lastConsuming); out > c.stallBound {
		return fmt.Errorf("%w: group %s: %s for %s", ErrNotConsuming, c.groupID, reason, out.Round(time.Second))
	}
	return nil
}

// notConsumingReason returns why the consumer is not a consuming member of
// its group, or "" when Start runs and the coordinator lists this member in
// the Stable group.
func (c *Consumer) notConsumingReason(ctx context.Context) string {
	if !c.running.Load() {
		return "poll loop is not running"
	}
	memberID, _ := c.client.GroupMetadata()
	described, err := kadm.NewClient(c.client).DescribeGroups(ctx, c.groupID)
	if err != nil {
		return fmt.Sprintf("describing the group failed: %v", err)
	}
	group, ok := described[c.groupID]
	if !ok {
		return "coordinator did not describe the group"
	}
	if group.Err != nil {
		return fmt.Sprintf("describing the group failed: %v", group.Err)
	}
	if group.State != "Stable" {
		return fmt.Sprintf("group is %s", group.State)
	}
	if memberID == "" {
		return "not a member of the group"
	}
	for _, member := range group.Members {
		if member.MemberID == memberID {
			return ""
		}
	}
	return "member " + memberID + " is not in the group"
}

func (c *Consumer) GetClient() *kgo.Client {
	return c.client
}

func (c *Consumer) GetMetrics() (map[string]interface{}, error) {
	metrics := map[string]interface{}{
		"cluster_id": c.clusterID,
		"group_id":   c.groupID,
	}
	return metrics, nil
}
