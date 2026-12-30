package control

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
)

// A publisher whose network vanished without closing its connection leaves its
// connector in Mist until Mist's idle limit, and Foghorn refuses the same stream
// key as a duplicate of it for as long. When the refused key's current publisher
// is a connector on this node, Helmsman holds the refusal while it watches that
// connector. One that falls silent for a whole watch is ended, and Foghorn
// is asked again once its PUSH_INPUT_CLOSE is in the WAL. A connector that
// delivers anything, or whose progress cannot be read, stays and the refusal
// stands.
//
// The hold can outlast one Mist delivery attempt. Any answer would end Mist's
// delivery, so an undecided attempt is left unanswered and Mist's next attempt,
// under the same trigger UUID, joins the hold it finds.

var (
	// silentPublisherWatch is how long a publisher must deliver nothing.
	silentPublisherWatch = 3 * time.Second
	// silentPublisherLimit bounds the time to become that silent. Mist reports
	// session counters as of five seconds ago, collected about once a second, so
	// those of a publisher that vanished just now still move for that long.
	silentPublisherLimit = 10 * time.Second
	// silentPublisherInterval separates the readings of one watch.
	silentPublisherInterval = time.Second
	// silentPublisherCloseWait bounds the wait for an ended connector's close.
	silentPublisherCloseWait = 8 * time.Second
	// silentPublisherRejoinWait covers the pause between two Mist attempts,
	// during which nobody waits on a hold.
	silentPublisherRejoinWait = time.Second
)

const (
	silentPublisherAPITimeout = 2 * time.Second
	closePollInterval         = 50 * time.Millisecond
)

// ErrPublisherHeld ends a Mist attempt whose publisher is still held; Mist's next
// attempt of the same trigger joins the hold.
var ErrPublisherHeld = errors.New("the attempt ended while the stream key's current publisher was watched")

// admittedPublisher is a publisher this Helmsman admitted.
type admittedPublisher struct {
	runtime, generation string
	connectorPID        int64
}

// publisherHold watches one publisher for the newcomers refused because of it.
type publisherHold struct {
	publisher admittedPublisher
	done      chan struct{}
	// released reports, once done is closed, that the publisher has ended.
	released bool
	// waiters counts the open Mist attempts; publisherHolds guards it.
	waiters int
}

// heldPush is one refused PUSH_REWRITE execution and the hold it waits on.
type heldPush struct {
	hold    *publisherHold
	refusal *MistTriggerResult
	at      time.Time
}

// publisherHolds has at most one running hold per publisher, and the hold of
// each refused execution until Mist can no longer deliver that execution.
var publisherHolds = struct {
	sync.Mutex
	running map[admittedPublisher]*publisherHold
	pushes  map[string]heldPush
}{running: make(map[admittedPublisher]*publisherHold), pushes: make(map[string]heldPush)}

// AdmitPublisherContext forwards a PUSH_REWRITE to Foghorn. A duplicate refusal
// caused by a publisher of this node that delivers nothing is not final: that
// publisher is ended and Foghorn is asked once more.
func AdmitPublisherContext(ctx context.Context, trigger *ipcpb.MistTrigger, logger logging.Logger) (*MistTriggerResult, error) {
	triggerUUID := strings.TrimSpace(trigger.GetTriggerUuid())
	push, held := heldPushFor(triggerUUID)
	if !held {
		incumbent, known := admittedPublisherForKey(pushAdmissionKey(trigger.GetPushRewrite().GetStreamName()))
		result, err := SendMistTriggerContext(ctx, trigger, logger)
		if err != nil || !known || triggerUUID == "" || !result.Abort ||
			result.ErrorCode != ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST {
			return result, err
		}
		push = holdPush(triggerUUID, incumbent, result, logger)
	}
	defer leaveHold(push.hold)
	select {
	case <-push.hold.done:
	case <-ctx.Done():
		return &MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT, Forwarded: true},
			fmt.Errorf("%w: %w", ErrPublisherHeld, ctx.Err())
	}
	if !push.hold.released {
		return push.refusal, nil
	}
	return SendMistTriggerContext(ctx, trigger, logger)
}

// heldPushFor joins the hold of an execution Mist delivers again.
func heldPushFor(triggerUUID string) (heldPush, bool) {
	publisherHolds.Lock()
	defer publisherHolds.Unlock()
	push, ok := publisherHolds.pushes[triggerUUID]
	if ok {
		push.hold.waiters++
	}
	return push, ok
}

// holdPush joins a refused execution to the running hold of the publisher it was
// refused for, or starts one.
func holdPush(triggerUUID string, publisher admittedPublisher, refusal *MistTriggerResult, logger logging.Logger) heldPush {
	now := time.Now()
	publisherHolds.Lock()
	defer publisherHolds.Unlock()
	for id, push := range publisherHolds.pushes {
		if now.Sub(push.at) > 2*mist.BlockingTriggerLifetime {
			delete(publisherHolds.pushes, id)
		}
	}
	if push, ok := publisherHolds.pushes[triggerUUID]; ok {
		push.hold.waiters++
		return push
	}
	hold := publisherHolds.running[publisher]
	if hold == nil {
		hold = &publisherHold{publisher: publisher, done: make(chan struct{})}
		publisherHolds.running[publisher] = hold
		go hold.run(logger)
	}
	hold.waiters++
	push := heldPush{hold: hold, refusal: refusal, at: now}
	publisherHolds.pushes[triggerUUID] = push
	return push
}

func leaveHold(hold *publisherHold) {
	publisherHolds.Lock()
	hold.waiters--
	publisherHolds.Unlock()
}

func (h *publisherHold) awaited() bool {
	publisherHolds.Lock()
	defer publisherHolds.Unlock()
	return h.waiters > 0
}

func (h *publisherHold) run(logger logging.Logger) {
	started := time.Now()
	released, reason := h.decide(logger)
	publisherHolds.Lock()
	h.released = released
	delete(publisherHolds.running, h.publisher)
	publisherHolds.Unlock()
	close(h.done)

	entry := logger.WithFields(logging.Fields{
		"runtime_name":  h.publisher.runtime,
		"generation":    h.publisher.generation,
		"connector_pid": h.publisher.connectorPID,
		"held":          time.Since(started).String(),
		"reason":        reason,
	})
	if released {
		entry.Warn("Publisher that delivered nothing gave way to a new publisher of its stream key")
	} else {
		entry.Info("Duplicate publisher stays refused")
	}
}

// decide watches the publisher and ends it once it delivers nothing. Only the
// stream's media position is current: media that advances twice proves a live
// publisher, while moving session counters only prolong the watch. One advance
// can be the end of a track that is made of the publisher's last media.
func (h *publisherHold) decide(logger logging.Logger) (released bool, reason string) {
	cfg := currentConfig
	if cfg == nil {
		return false, "Helmsman is not configured"
	}
	client := mist.NewClient(logger, appconfig.MistClient())
	if cfg.MistServerURL != "" {
		client.BaseURL = cfg.MistServerURL
	}
	if !h.publisher.active() {
		return true, "the publisher ended by itself"
	}
	first, err := readPublisherProgress(client, h.publisher)
	if err != nil {
		return false, "progress unreadable: " + err.Error()
	}
	last, advances := first, 0
	started := time.Now()
	for quiet := started; time.Since(quiet) < silentPublisherWatch; {
		if time.Since(started) >= silentPublisherLimit {
			return false, "the publisher still delivers"
		}
		time.Sleep(silentPublisherInterval)
		if !h.publisher.active() {
			return true, "the publisher ended by itself"
		}
		next, readErr := readPublisherProgress(client, h.publisher)
		if readErr != nil {
			return false, "progress unreadable: " + readErr.Error()
		}
		if next.session != first.session {
			return false, "the publisher's session changed"
		}
		if next.lastMediaMs > last.lastMediaMs {
			if advances++; advances == 2 {
				return false, "the publisher delivers media"
			}
		}
		if next != last {
			last, quiet = next, time.Now()
		}
	}
	for rejoin := time.Now(); !h.awaited(); time.Sleep(closePollInterval) {
		if time.Since(rejoin) >= silentPublisherRejoinWait {
			return false, "no new publisher waits anymore"
		}
	}
	if err := h.publisher.stop(client, first.session); err != nil {
		return false, "ending the publisher failed: " + err.Error()
	}
	for stopped := time.Now(); h.publisher.active(); time.Sleep(closePollInterval) {
		if time.Since(stopped) >= silentPublisherCloseWait {
			return false, "the ended publisher did not close in time"
		}
	}
	return true, "the publisher delivered nothing"
}

// admittedPublisherForKey is the active publisher the key was last admitted for.
func admittedPublisherForKey(admissionKey string) (admittedPublisher, bool) {
	runtime, known := admittedRuntimeForKey(admissionKey)
	if admissionKey == "" || !known {
		return admittedPublisher{}, false
	}
	fence, ok := lockIngestFence(runtime, false)
	if !ok {
		return admittedPublisher{}, false
	}
	defer fence.Unlock()
	return admittedPublisher{runtime: runtime, generation: fence.generation, connectorPID: fence.connectorPID}, fence.active
}

// active reports whether the publisher's PUSH_INPUT_CLOSE has not been recorded.
func (p admittedPublisher) active() bool {
	fence, ok := lockIngestFence(p.runtime, false)
	if !ok {
		return false
	}
	defer fence.Unlock()
	return p.isCurrent(fence)
}

func (p admittedPublisher) isCurrent(fence *lockedIngestGenerationFence) bool {
	return fence.active && fence.generation == p.generation && fence.connectorPID == p.connectorPID
}

// stop ends the publisher's own Mist session. The runtime's fence is held, so no
// other publisher is admitted into the runtime between the check and the stop.
func (p admittedPublisher) stop(client *mist.Client, session string) error {
	fence, ok := lockIngestFence(p.runtime, false)
	if !ok {
		return nil
	}
	defer fence.Unlock()
	if !p.isCurrent(fence) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), silentPublisherAPITimeout)
	defer cancel()
	return client.StopSessionID(ctx, session)
}

// publisherProgress is everything that moves while a publisher delivers. Two
// equal readings of one session mean that nothing arrived between them.
type publisherProgress struct {
	session           string
	received, packets uint64
	lastMediaMs       uint64
}

// readPublisherProgress reads the progress of exactly this publisher. A runtime
// bound to one publisher generation proves whose session it is by its name; in a
// runtime publishers share, Mist must name the admitted PID as a source of the
// stream's tracks. The media position spans every track of the stream, so
// renditions still being made of buffered media count as progress.
func readPublisherProgress(client *mist.Client, publisher admittedPublisher) (publisherProgress, error) {
	ctx, cancel := context.WithTimeout(context.Background(), silentPublisherAPITimeout)
	defer cancel()
	response, err := client.GetActiveStreamsFilteredContext(ctx, []string{publisher.runtime})
	if err != nil {
		return publisherProgress{}, err
	}
	streams, ok := response["active_streams"].(map[string]any)
	if !ok {
		return publisherProgress{}, errors.New("the stream list is missing")
	}
	stream, ok := streams[publisher.runtime].(map[string]any)
	if !ok {
		return publisherProgress{}, errors.New("the stream is not listed")
	}
	last, ok := stream["lastms"].(float64)
	if !ok || math.IsNaN(last) || last < 0 {
		return publisherProgress{}, errors.New("the stream's media position is missing")
	}
	if !runtimeBoundTo(publisher) && !listsSourcePID(stream["sourcepids"], publisher.connectorPID) {
		return publisherProgress{}, errors.New("the admitted connector is not listed as a source of the stream")
	}
	sessions, err := client.PublisherSessions(ctx, publisher.runtime)
	if err != nil {
		return publisherProgress{}, err
	}
	if len(sessions) != 1 {
		return publisherProgress{}, fmt.Errorf("the stream has %d publisher sessions, not one", len(sessions))
	}
	return publisherProgress{
		session: sessions[0].SessionID, received: sessions[0].Received, packets: sessions[0].Packets, lastMediaMs: uint64(last),
	}, nil
}

func runtimeBoundTo(publisher admittedPublisher) bool {
	binding, ok := streamident.ParseRuntimeBinding(publisher.runtime)
	return ok && binding.Role == streamident.RuntimePublisher && binding.ExecutionID == publisher.generation
}

func listsSourcePID(raw any, pid int64) bool {
	values, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, value := range values {
		if number, isNumber := value.(float64); isNumber && number == float64(pid) {
			return true
		}
	}
	return false
}
