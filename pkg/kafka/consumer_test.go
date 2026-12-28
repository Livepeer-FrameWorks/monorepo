package kafka

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/sirupsen/logrus"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestConsumerProcessRecordsBlocksPartitionOnFailure(t *testing.T) {
	logger := logrus.New()
	consumer := &Consumer{
		logger:   logger,
		handlers: make(map[string]Handler),
	}

	var handled []string
	consumer.handlers["events"] = func(_ context.Context, msg Message) error {
		handled = append(handled, formatRecordKey(msg.Topic, msg.Partition, msg.Offset))
		if msg.Partition == 0 && msg.Offset == 1 {
			return errors.New("handler failure")
		}
		return nil
	}

	records := []*kgo.Record{
		{Topic: "events", Partition: 0, Offset: 0},
		{Topic: "events", Partition: 0, Offset: 1},
		{Topic: "events", Partition: 0, Offset: 2},
		{Topic: "events", Partition: 1, Offset: 0},
		{Topic: "events", Partition: 1, Offset: 1},
	}

	commitRecords := consumer.processRecords(context.Background(), records)

	sort.Strings(handled)
	expectedHandled := []string{
		formatRecordKey("events", 0, 0),
		formatRecordKey("events", 0, 1),
		formatRecordKey("events", 1, 0),
		formatRecordKey("events", 1, 1),
	}
	sort.Strings(expectedHandled)

	if len(handled) != len(expectedHandled) {
		t.Fatalf("handled records = %v, want %v", handled, expectedHandled)
	}
	for i, value := range handled {
		if value != expectedHandled[i] {
			t.Fatalf("handled records = %v, want %v", handled, expectedHandled)
		}
	}

	commitKeys := make([]string, 0, len(commitRecords))
	for _, record := range commitRecords {
		commitKeys = append(commitKeys, formatRecordKey(record.Topic, record.Partition, record.Offset))
	}
	sort.Strings(commitKeys)

	expectedCommitKeys := []string{
		formatRecordKey("events", 0, 0),
		formatRecordKey("events", 1, 1),
	}
	sort.Strings(expectedCommitKeys)

	if len(commitKeys) != len(expectedCommitKeys) {
		t.Fatalf("commit records = %v, want %v", commitKeys, expectedCommitKeys)
	}
	for i, value := range commitKeys {
		if value != expectedCommitKeys[i] {
			t.Fatalf("commit records = %v, want %v", commitKeys, expectedCommitKeys)
		}
	}
}

func TestIsRecoverableGroupCommitError(t *testing.T) {
	for _, err := range []error{
		kerr.UnknownMemberID,
		kerr.IllegalGeneration,
		kerr.RebalanceInProgress,
		kerr.FencedInstanceID,
		fmt.Errorf("wrapped: %w", kerr.UnknownMemberID),
	} {
		if !isRecoverableGroupCommitError(err) {
			t.Fatalf("expected %v to be classified as recoverable group commit error", err)
		}
	}

	if isRecoverableGroupCommitError(errors.New("network timeout")) {
		t.Fatal("ordinary commit errors should not be classified as group membership loss")
	}
}

type fakeConsumerPoller struct {
	noSeek
	batch      kgo.Fetches
	commitErr  error
	cancel     context.CancelFunc
	polls      int
	maxRecords int
	committed  []*kgo.Record
	rebalances int
}

func (f *fakeConsumerPoller) PollRecords(ctx context.Context, maxRecords int) kgo.Fetches {
	f.polls++
	f.maxRecords = maxRecords
	if f.polls == 1 {
		return f.batch
	}
	f.cancel()
	<-ctx.Done()
	return nil
}

func (f *fakeConsumerPoller) CommitRecords(_ context.Context, records ...*kgo.Record) error {
	f.committed = append(f.committed, records...)
	return f.commitErr
}

func (f *fakeConsumerPoller) AllowRebalance() {
	f.rebalances++
}

// noSeek gives a fake poller the partition seek, pause and batch fence calls,
// which its tests do not exercise; its fence always passes.
type noSeek struct{}

func (noSeek) SetOffsets(map[string]map[int32]kgo.EpochOffset)            {}
func (noSeek) PauseFetchPartitions(map[string][]int32) map[string][]int32 { return nil }
func (noSeek) ResumeFetchPartitions(map[string][]int32)                   {}
func (noSeek) GroupMetadata() (string, int32)                             { return "", 0 }
func (noSeek) CommitOffsetsSync(_ context.Context, _ map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
	onDone(nil, kmsg.NewPtrOffsetCommitRequest(), kmsg.NewPtrOffsetCommitResponse(), nil)
}

func TestConsumerStartAllowsRebalanceAndRecoversMembershipCommitError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	record := &kgo.Record{Topic: "events", Partition: 0, Offset: 12}
	poller := &fakeConsumerPoller{
		batch: kgo.Fetches{{Topics: []kgo.FetchTopic{{
			Topic: "events",
			Partitions: []kgo.FetchPartition{{
				Partition: 0,
				Records:   []*kgo.Record{record},
			}},
		}}}},
		commitErr: kerr.UnknownMemberID,
		cancel:    cancel,
	}
	consumer := &Consumer{
		poller:   poller,
		logger:   logrus.New(),
		handlers: map[string]Handler{"events": func(context.Context, Message) error { return nil }},
	}

	err := consumer.Start(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error = %v, want context cancellation after recovering commit error", err)
	}
	if poller.maxRecords != defaultMaxPollRecords {
		t.Fatalf("PollRecords max = %d, want %d", poller.maxRecords, defaultMaxPollRecords)
	}
	// One release after the batch, one when Start returns.
	if poller.rebalances != 2 {
		t.Fatalf("AllowRebalance calls = %d, want 2", poller.rebalances)
	}
	if len(poller.committed) != 1 || poller.committed[0] != record {
		t.Fatalf("committed records = %v, want original record", poller.committed)
	}
}

type closedClientPoller struct {
	noSeek
	polls int
}

func (p *closedClientPoller) PollRecords(context.Context, int) kgo.Fetches {
	p.polls++
	return kgo.NewErrFetch(kgo.ErrClientClosed)
}

func (p *closedClientPoller) CommitRecords(context.Context, ...*kgo.Record) error { return nil }

func (p *closedClientPoller) AllowRebalance() {}

// A closed client answers every poll at once. Shutdown can close it before
// cancelling the consumer's context; Start must stop, not spin logging errors.
func TestConsumerStartStopsOnClosedClient(t *testing.T) {
	poller := &closedClientPoller{}
	consumer := &Consumer{poller: poller, logger: logrus.New(), handlers: map[string]Handler{}}
	if err := consumer.Start(context.Background()); !errors.Is(err, kgo.ErrClientClosed) {
		t.Fatalf("Start error = %v, want ErrClientClosed", err)
	}
	if poller.polls != 1 {
		t.Fatalf("Start polled a closed client %d times, want 1", poller.polls)
	}
}

func formatRecordKey(topic string, partition int32, offset int64) string {
	return topic + ":" + formatInt32(partition) + ":" + formatInt64(offset)
}

func formatInt32(value int32) string {
	return formatInt64(int64(value))
}

func formatInt64(value int64) string {
	return strconv.FormatInt(value, 10)
}

type fakeLagFetcher struct {
	ends    kadm.ListedOffsets
	commits kadm.OffsetResponses
	endErr  error
	commErr error
}

func (f *fakeLagFetcher) ListEndOffsets(_ context.Context, _ ...string) (kadm.ListedOffsets, error) {
	return f.ends, f.endErr
}

func (f *fakeLagFetcher) FetchOffsetsForTopics(_ context.Context, _ string, _ ...string) (kadm.OffsetResponses, error) {
	return f.commits, f.commErr
}

func buildEnds(entries map[string]map[int32]int64) kadm.ListedOffsets {
	out := make(kadm.ListedOffsets)
	for topic, parts := range entries {
		out[topic] = make(map[int32]kadm.ListedOffset)
		for p, off := range parts {
			out[topic][p] = kadm.ListedOffset{Topic: topic, Partition: p, Offset: off}
		}
	}
	return out
}

func buildCommits(entries map[string]map[int32]int64) kadm.OffsetResponses {
	out := make(kadm.OffsetResponses)
	for topic, parts := range entries {
		out[topic] = make(map[int32]kadm.OffsetResponse)
		for p, off := range parts {
			out[topic][p] = kadm.OffsetResponse{Offset: kadm.Offset{Topic: topic, Partition: p, At: off}}
		}
	}
	return out
}

func gaugeValue(t *testing.T, vec *prometheus.GaugeVec, labels ...string) float64 {
	t.Helper()
	g, err := vec.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("get gauge: %v", err)
	}
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatalf("write gauge: %v", err)
	}
	return m.GetGauge().GetValue()
}

func newLagTrackerConsumer(t *testing.T) (*Consumer, *prometheus.GaugeVec) {
	t.Helper()
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_lag"}, []string{"topic", "partition"})
	c := &Consumer{
		logger:     logrus.New(),
		groupID:    "test-group",
		handlers:   map[string]Handler{"events": nil, "billing": nil},
		lagTracker: &LagTrackerConfig{Gauge: gauge},
	}
	return c, gauge
}

func TestPublishLag_SetsLagPerTopicPartition(t *testing.T) {
	c, gauge := newLagTrackerConsumer(t)
	fetcher := &fakeLagFetcher{
		ends: buildEnds(map[string]map[int32]int64{
			"events":  {0: 100, 1: 50},
			"billing": {0: 200},
		}),
		commits: buildCommits(map[string]map[int32]int64{
			"events":  {0: 80, 1: 50},
			"billing": {0: 150},
		}),
	}

	if err := c.publishLag(context.Background(), fetcher, []string{"events", "billing"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := gaugeValue(t, gauge, "events", "0"); got != 20 {
		t.Fatalf("events/0 lag = %v, want 20", got)
	}
	if got := gaugeValue(t, gauge, "events", "1"); got != 0 {
		t.Fatalf("events/1 lag = %v, want 0", got)
	}
	if got := gaugeValue(t, gauge, "billing", "0"); got != 50 {
		t.Fatalf("billing/0 lag = %v, want 50", got)
	}
}

func TestPublishLag_MissingCommitDefaultsToZero(t *testing.T) {
	c, gauge := newLagTrackerConsumer(t)
	fetcher := &fakeLagFetcher{
		ends: buildEnds(map[string]map[int32]int64{"events": {0: 42}}),
		// No commits returned: treat as committed=0, so lag = end.
		commits: kadm.OffsetResponses{},
	}

	if err := c.publishLag(context.Background(), fetcher, []string{"events"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := gaugeValue(t, gauge, "events", "0"); got != 42 {
		t.Fatalf("events/0 lag = %v, want 42", got)
	}
}

func TestPublishLag_MissingCommitUsesLatestResetPolicy(t *testing.T) {
	c, gauge := newLagTrackerConsumer(t)
	c.resetAtEnd = true
	fetcher := &fakeLagFetcher{
		ends:    buildEnds(map[string]map[int32]int64{"events": {0: 2125}}),
		commits: buildCommits(map[string]map[int32]int64{"events": {0: -1}}),
	}

	if err := c.publishLag(context.Background(), fetcher, []string{"events"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := gaugeValue(t, gauge, "events", "0"); got != 0 {
		t.Fatalf("latest-reset uncommitted partition lag = %v, want 0", got)
	}
}

func TestPublishLagRemovesPartitionsMissingFromNextSample(t *testing.T) {
	c, gauge := newLagTrackerConsumer(t)
	first := &fakeLagFetcher{
		ends:    buildEnds(map[string]map[int32]int64{"events": {0: 10, 1: 20}}),
		commits: buildCommits(map[string]map[int32]int64{"events": {0: 5, 1: 15}}),
	}
	if err := c.publishLag(context.Background(), first, []string{"events"}); err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if got := testutil.CollectAndCount(gauge); got != 2 {
		t.Fatalf("first sample series = %d, want 2", got)
	}

	second := &fakeLagFetcher{
		ends:    buildEnds(map[string]map[int32]int64{"events": {0: 12}}),
		commits: buildCommits(map[string]map[int32]int64{"events": {0: 8}}),
	}
	if err := c.publishLag(context.Background(), second, []string{"events"}); err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if got := testutil.CollectAndCount(gauge); got != 1 {
		t.Fatalf("second sample series = %d, want stale partition removed", got)
	}
}

func TestPublishLag_EndOffsetErrorReturnsError(t *testing.T) {
	c, gauge := newLagTrackerConsumer(t)
	gauge.WithLabelValues("events", "0").Set(12)
	fetcher := &fakeLagFetcher{endErr: errors.New("broker unavailable")}

	if err := c.publishLag(context.Background(), fetcher, []string{"events"}); err == nil {
		t.Fatalf("expected error when end-offset fetch fails")
	}
	if got := gaugeValue(t, gauge, "events", "0"); got != 12 {
		t.Fatalf("lag gauge changed on end-offset error: got %v, want 12", got)
	}
}

func TestPublishLag_CommitErrorLeavesPreviousValue(t *testing.T) {
	c, gauge := newLagTrackerConsumer(t)
	gauge.WithLabelValues("events", "0").Set(99)
	fetcher := &fakeLagFetcher{
		ends:    buildEnds(map[string]map[int32]int64{"events": {0: 7}}),
		commErr: errors.New("offset api transient"),
	}

	if err := c.publishLag(context.Background(), fetcher, []string{"events"}); err == nil {
		t.Fatalf("expected error when committed-offset fetch fails")
	}
	if got := gaugeValue(t, gauge, "events", "0"); got != 99 {
		t.Fatalf("lag gauge changed on commit error: got %v, want 99", got)
	}
}

func TestPublishLag_NoLagTrackerIsNoop(t *testing.T) {
	c := &Consumer{
		logger:   logrus.New(),
		groupID:  "test-group",
		handlers: map[string]Handler{"events": nil},
	}
	fetcher := &fakeLagFetcher{
		ends: buildEnds(map[string]map[int32]int64{"events": {0: 100}}),
	}
	if err := c.publishLag(context.Background(), fetcher, []string{"events"}); err != nil {
		t.Fatalf("expected nil error when lag tracker not configured, got %v", err)
	}
}

func TestRunLagTrackerStopsWhenContextIsCancelled(t *testing.T) {
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_lag_shutdown"}, []string{"topic", "partition"})
	c := &Consumer{
		client:     nil,
		logger:     logrus.New(),
		groupID:    "test-group",
		handlers:   map[string]Handler{"events": nil},
		lagTracker: &LagTrackerConfig{Gauge: gauge, Interval: time.Hour},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.runLagTracker(ctx)
		close(done)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("lag tracker did not stop after context cancellation")
	}
}

type erasedList struct {
	tenants []string
	err     error
}

func (l erasedList) ErasedTenants(context.Context) ([]string, error) { return l.tenants, l.err }

// A late event of an erased account must not reach a handler. A list that cannot
// be read holds up nobody's events.
func TestConsumerDropsOnlyEventsOfErasedTenants(t *testing.T) {
	record := func(offset int64, tenant string) *kgo.Record {
		return &kgo.Record{Topic: "t", Offset: offset, Headers: []kgo.RecordHeader{{Key: "tenant_id", Value: []byte(tenant)}}}
	}
	for name, tc := range map[string]struct {
		list    erasedList
		unread  bool
		handled []int64
	}{
		"listed":                  {list: erasedList{tenants: []string{"erased"}}, handled: []int64{0, 2}},
		"no answer":               {list: erasedList{err: errors.New("offline")}, handled: []int64{0, 1, 2, 3}},
		"older Commodore":         {list: erasedList{err: status.Error(codes.Unimplemented, "unknown service")}, handled: []int64{0, 1, 2, 3}},
		"before the first answer": {unread: true, handled: []int64{0, 1, 2, 3}},
	} {
		fence := erasure.NewFence(tc.list, logrus.New())
		if !tc.unread {
			ctx, stop := context.WithCancel(t.Context())
			stop()
			fence.Run(ctx)
		}
		var options consumerOptions
		WithoutErasedTenants(fence.Erased)(&options)
		var handled []int64
		consumer := &Consumer{logger: logrus.New(), erased: options.erased, handlers: map[string]Handler{"t": func(_ context.Context, msg Message) error {
			handled = append(handled, msg.Offset)
			return nil
		}}}
		commit, failedAt := consumer.handleRecords(t.Context(), []*kgo.Record{record(0, "live"), record(1, "erased"), record(2, ""), record(3, "erased")})
		if !slices.Equal(handled, tc.handled) || len(failedAt) != 0 || len(commit) != 1 || commit[0].Offset != 3 {
			t.Errorf("%s: handled %v, failed %v, commit %v; want %v handled and offset 3 committed", name, handled, failedAt, commit, tc.handled)
		}
	}
}
