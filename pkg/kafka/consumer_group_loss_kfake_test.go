package kafka_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/sirupsen/logrus"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// A consumer whose group session is lost, for example because the coordinator
// expired its member under load, must rejoin and keep handling records. The
// client reports the loss as a record-less poll; that poll holds the group's
// rebalance gate like any other, so the consumer must release it or the group
// can never be joined again.
func TestConsumerRejoinsAfterLosingItsGroupSession(t *testing.T) {
	const topic, group = "events", "group-loss"
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	producer, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(producer.Close)
	produce := func(value string) {
		t.Helper()
		if produceErr := producer.ProduceSync(context.Background(), &kgo.Record{Topic: topic, Value: []byte(value)}).FirstErr(); produceErr != nil {
			t.Fatal(produceErr)
		}
	}

	var mu sync.Mutex
	handled := map[string]bool{}
	seen := func(value string) bool {
		mu.Lock()
		defer mu.Unlock()
		return handled[value]
	}
	waitFor := func(value string, within time.Duration) {
		t.Helper()
		deadline := time.Now().Add(within)
		for !seen(value) {
			if time.Now().After(deadline) {
				t.Fatalf("record %q not handled within %s", value, within)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	lossPolled := make(chan struct{})
	logger := logrus.New()
	logger.AddHook(&pollErrorHook{polled: lossPolled})
	consumer, err := kafka.NewConsumer(cluster.ListenAddrs(), group, "test", "group-loss-test", logger)
	if err != nil {
		t.Fatal(err)
	}
	consumer.AddHandler(topic, func(_ context.Context, msg kafka.Message) error {
		mu.Lock()
		defer mu.Unlock()
		handled[string(msg.Value)] = true
		return nil
	})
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

	// The coordinator forgets the member on one heartbeat, as it does when the
	// member missed its session timeout, and then refuses the first rejoin with
	// a non-retriable error. The refusal waits until the consumer polled the
	// first loss, so the rejoin fails while that poll holds the rebalance gate
	// and no partition is assigned: the state Signalman stopped consuming in.
	var armed atomic.Bool
	var expired, refused atomic.Int32
	cluster.ControlKey(int16(kmsg.Heartbeat), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if !armed.Load() || expired.Load() > 0 {
			return nil, nil, false
		}
		expired.Add(1)
		// The coordinator really forgets the member, so the rejoin does not
		// wait for it to time out.
		heartbeat := req.(*kmsg.HeartbeatRequest)
		go func() {
			leave := kmsg.NewPtrLeaveGroupRequest()
			leave.Group = heartbeat.Group
			leave.Members = []kmsg.LeaveGroupRequestMember{{MemberID: heartbeat.MemberID}}
			_, _ = leave.RequestWith(context.Background(), producer)
		}()
		resp := req.ResponseKind().(*kmsg.HeartbeatResponse)
		resp.ErrorCode = kerr.UnknownMemberID.Code
		return resp, nil, true
	})
	cluster.ControlKey(int16(kmsg.JoinGroup), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if expired.Load() == 0 || refused.Load() > 0 {
			return nil, nil, false
		}
		refused.Add(1)
		select {
		case <-lossPolled:
		case <-time.After(10 * time.Second):
		}
		resp := req.ResponseKind().(*kmsg.JoinGroupResponse)
		resp.ErrorCode = kerr.GroupMaxSizeReached.Code
		return resp, nil, true
	})

	produce("before")
	waitFor("before", 30*time.Second)

	armed.Store(true)
	deadline := time.Now().Add(30 * time.Second)
	for refused.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("group session not lost and refused: %d heartbeats expired, %d joins refused", expired.Load(), refused.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
	produce("after")
	waitFor("after", 30*time.Second)
}

// pollErrorHook closes polled once the consumer logged a poll that reported
// a group session error.
type pollErrorHook struct {
	once   sync.Once
	polled chan struct{}
}

func (h *pollErrorHook) Levels() []logrus.Level { return []logrus.Level{logrus.ErrorLevel} }

func (h *pollErrorHook) Fire(entry *logrus.Entry) error {
	if strings.Contains(entry.Message, "unable to join group session") {
		h.once.Do(func() { close(h.polled) })
	}
	return nil
}
