package kafka

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/monitoring"
	"github.com/sirupsen/logrus"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// The group timeouts the health tests run with: the session timeout is
// kfake's minimum, so the stall bound is 10 s.
const (
	healthTestSessionTimeout   = 6 * time.Second
	healthTestRebalanceTimeout = 4 * time.Second
	healthTestStallBound       = healthTestSessionTimeout + healthTestRebalanceTimeout
)

type healthTestRig struct {
	t        *testing.T
	cluster  *kfake.Cluster
	producer *kgo.Client
	topic    string
	group    string

	mu      sync.Mutex
	handled map[string]bool
}

func newHealthTestRig(t *testing.T, topic, group string, partitions int32) *healthTestRig {
	t.Helper()
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(partitions, topic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	producer, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(producer.Close)
	return &healthTestRig{t: t, cluster: cluster, producer: producer, topic: topic, group: group, handled: map[string]bool{}}
}

func (r *healthTestRig) produce(value string) {
	r.t.Helper()
	if err := r.producer.ProduceSync(context.Background(), &kgo.Record{Topic: r.topic, Value: []byte(value)}).FirstErr(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *healthTestRig) waitHandled(value string, within time.Duration) {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for {
		r.mu.Lock()
		done := r.handled[value]
		r.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("record %q not handled within %s", value, within)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// start runs a consumer of the rig's group whose handler records every value
// after block returns.
func (r *healthTestRig) start(clientID string, block func()) (*Consumer, monitoring.HealthCheck) {
	r.t.Helper()
	consumer, err := NewConsumer(r.cluster.ListenAddrs(), r.group, "test", clientID, logrus.New(),
		withGroupTimeouts(healthTestSessionTimeout, healthTestRebalanceTimeout))
	if err != nil {
		r.t.Fatal(err)
	}
	consumer.AddHandler(r.topic, func(_ context.Context, msg Message) error {
		if block != nil {
			block()
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.handled[string(msg.Value)] = true
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = consumer.Start(ctx)
	}()
	r.t.Cleanup(func() {
		cancel()
		<-done
		_ = consumer.Close()
	})
	return consumer, monitoring.KafkaConsumerHealthCheck(consumer)
}

// waitUnhealthy polls check until it reports unhealthy and fails the test
// when that takes longer than within.
func waitUnhealthy(t *testing.T, check monitoring.HealthCheck, within time.Duration) monitoring.CheckResult {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		result := check()
		if result.Status == monitoring.StatusUnhealthy {
			return result
		}
		if time.Now().After(deadline) {
			t.Fatalf("health check still %s after %s: %s", result.Status, within, result.Message)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// A consumer that lost its group session and is refused every rejoin
// consumes nothing; its health check must fail once that outlasts the
// session and rebalance timeouts.
func TestConsumerHealthFailsWhileItsGroupStaysLost(t *testing.T) {
	rig := newHealthTestRig(t, "events", "health-group-loss", 1)
	_, check := rig.start("health-group-loss-test", nil)
	rig.produce("before")
	rig.waitHandled("before", 30*time.Second)
	if result := check(); result.Status != monitoring.StatusHealthy {
		t.Fatalf("consuming consumer reported %s: %s", result.Status, result.Message)
	}

	// The coordinator forgets the member on one heartbeat and then refuses
	// every JoinGroup, so the consumer stays outside its group.
	var expired, refused atomic.Int32
	rig.cluster.ControlKey(int16(kmsg.Heartbeat), func(req kmsg.Request) (kmsg.Response, error, bool) {
		rig.cluster.KeepControl()
		if expired.Load() > 0 {
			return nil, nil, false
		}
		expired.Add(1)
		heartbeat := req.(*kmsg.HeartbeatRequest)
		go func() {
			leave := kmsg.NewPtrLeaveGroupRequest()
			leave.Group = heartbeat.Group
			leave.Members = []kmsg.LeaveGroupRequestMember{{MemberID: heartbeat.MemberID}}
			_, _ = leave.RequestWith(context.Background(), rig.producer)
		}()
		resp := req.ResponseKind().(*kmsg.HeartbeatResponse)
		resp.ErrorCode = kerr.UnknownMemberID.Code
		return resp, nil, true
	})
	rig.cluster.ControlKey(int16(kmsg.JoinGroup), func(req kmsg.Request) (kmsg.Response, error, bool) {
		rig.cluster.KeepControl()
		if expired.Load() == 0 {
			return nil, nil, false
		}
		refused.Add(1)
		resp := req.ResponseKind().(*kmsg.JoinGroupResponse)
		resp.ErrorCode = kerr.GroupMaxSizeReached.Code
		return resp, nil, true
	})

	lostAt := time.Now()
	result := waitUnhealthy(t, check, healthTestStallBound+15*time.Second)
	if refused.Load() == 0 {
		t.Fatalf("health check failed before any rejoin was refused: %s", result.Message)
	}
	if elapsed := time.Since(lostAt); elapsed < healthTestStallBound {
		t.Fatalf("health check failed %s after the session was lost, inside the %s stall bound: %s", elapsed, healthTestStallBound, result.Message)
	}
	t.Logf("unhealthy %s after the session was lost: %s", time.Since(lostAt).Round(time.Second), result.Message)
}

// A handler that never returns holds the poll loop, so nothing more is
// consumed while the member stays in its group.
func TestConsumerHealthFailsWhileAPollBatchHangs(t *testing.T) {
	rig := newHealthTestRig(t, "events", "health-hung-batch", 1)
	release := make(chan struct{})
	var hang atomic.Bool
	_, check := rig.start("health-hung-batch-test", func() {
		if hang.Load() {
			<-release
		}
	})
	// Registered after start, so it runs before the consumer's cleanup waits
	// for Start to return.
	t.Cleanup(func() { close(release) })
	rig.produce("before")
	rig.waitHandled("before", 30*time.Second)

	hang.Store(true)
	rig.produce("stuck")
	hungAt := time.Now()
	result := waitUnhealthy(t, check, healthTestStallBound+15*time.Second)
	if !strings.Contains(result.Message, "poll batch") {
		t.Fatalf("unexpected unhealthy reason: %s", result.Message)
	}
	t.Logf("unhealthy %s after the batch hung: %s", time.Since(hungAt).Round(time.Second), result.Message)
}

// Members joining and leaving rebalance the group; a consumer that takes part
// in those rebalances keeps consuming and must stay healthy throughout.
func TestConsumerHealthStaysHealthyThroughRebalances(t *testing.T) {
	rig := newHealthTestRig(t, "events", "health-rebalance", 4)
	consumer, check := rig.start("health-rebalance-a", nil)
	rig.produce("before")
	rig.waitHandled("before", 30*time.Second)

	stopSampling := make(chan struct{})
	samplingDone := make(chan struct{})
	var samples, outside atomic.Int32
	var unhealthy atomic.Value
	go func() {
		defer close(samplingDone)
		for {
			select {
			case <-stopSampling:
				return
			default:
			}
			if result := check(); result.Status != monitoring.StatusHealthy {
				unhealthy.CompareAndSwap(nil, result.Status+": "+result.Message)
			}
			samples.Add(1)
			// Counts the samples taken while a rebalance had the consumer
			// outside a Stable group, proving the check ran during them.
			if consumer.notConsumingReason(context.Background()) != "" {
				outside.Add(1)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// Members join and leave until more than the stall bound has passed.
	end := time.Now().Add(healthTestStallBound + 5*time.Second)
	for time.Now().Before(end) {
		joiner, err := kgo.NewClient(
			kgo.SeedBrokers(rig.cluster.ListenAddrs()...),
			kgo.ConsumerGroup(rig.group),
			kgo.ConsumeTopics(rig.topic),
		)
		if err != nil {
			t.Fatal(err)
		}
		pollCtx, cancelPoll := context.WithTimeout(context.Background(), 4*time.Second)
		for pollCtx.Err() == nil {
			joiner.PollFetches(pollCtx)
		}
		cancelPoll()
		joiner.Close()
		time.Sleep(time.Second)
	}
	rig.produce("after")
	rig.waitHandled("after", 30*time.Second)
	close(stopSampling)
	<-samplingDone

	if reason := unhealthy.Load(); reason != nil {
		t.Fatalf("health check left healthy during rebalances: %v", reason)
	}
	if outside.Load() == 0 {
		t.Fatalf("no sample of %d saw the consumer outside a Stable group; no rebalance was observed", samples.Load())
	}
	t.Logf("healthy in all %d samples across rebalances, %d of them taken outside a Stable group", samples.Load(), outside.Load())
}
