package triggers

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/ingesterrors"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// ingestRefusalFlushInterval is the window one ingest_refusal_batch covers.
	ingestRefusalFlushInterval = 30 * time.Second
	// maxIngestRefusalKeys bounds the distinct rows one window holds, so a
	// publisher spraying from many networks cannot grow the map without
	// limit. Further networks are counted under an empty prefix.
	maxIngestRefusalKeys = 4096
	// ingestRefusalRetryLimit is how many later flushes retry a batch whose
	// send failed before it is dropped.
	ingestRefusalRetryLimit = 3
)

// ingestRefusalKey is one row of ingest_refusal_batch.
type ingestRefusalKey struct {
	IPPrefix string
	Protocol string
	Reason   string
	TenantID string
}

type ingestRefusalCount struct {
	Count     uint32
	FirstSeen int64
	LastSeen  int64
}

type pendingIngestRefusalBatch struct {
	event    *ipcpb.ServiceEvent
	attempts int
}

// ingestRefusalRecorder counts the publishes Foghorn refused per coarse
// publisher network, protocol, reason and (when the stream key was valid)
// tenant, and sends each window as one platform-scoped ingest_refusal_batch.
// It never holds a publisher address or stream key.
type ingestRefusalRecorder struct {
	send       func(*ipcpb.ServiceEvent) error
	sourceNode string
	logger     logging.Logger
	now        func() time.Time
	// onFlush, when set, runs at every flush of the loop.
	onFlush func()

	mu      sync.Mutex
	started bool
	counts  map[ingestRefusalKey]*ingestRefusalCount
	pending []pendingIngestRefusalBatch

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func newIngestRefusalRecorder(send func(*ipcpb.ServiceEvent) error, sourceNode string, logger logging.Logger) *ingestRefusalRecorder {
	return &ingestRefusalRecorder{
		send: send, sourceNode: sourceNode, logger: logger, now: time.Now,
		stopCh: make(chan struct{}), doneCh: make(chan struct{}),
	}
}

// start runs the flush loop until Shutdown.
func (r *ingestRefusalRecorder) start() {
	r.mu.Lock()
	r.started = true
	r.mu.Unlock()
	go r.run()
}

func (r *ingestRefusalRecorder) run() {
	defer close(r.doneCh)
	ticker := time.NewTicker(ingestRefusalFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			r.flush()
			return
		case <-ticker.C:
			r.flush()
			if r.onFlush != nil {
				r.onFlush()
			}
		}
	}
}

// Shutdown sends the open window and stops the flush loop.
func (r *ingestRefusalRecorder) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	started := r.started
	r.mu.Unlock()
	if !started {
		r.flush()
		return nil
	}
	r.stopOnce.Do(func() { close(r.stopCh) })
	select {
	case <-r.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// refusalBlockedStream is the reason of a publish to a stream an operator
// blocked. A blocked publisher network has ingesterrors.CauseBlockedNetwork.
const refusalBlockedStream = "blocked_stream"

// ingestRefusalReason names a refusal by its public ingest error code, such
// as invalid_stream_key or duplicate_ingest; an untyped error is internal. The
// code for a block covers networks and streams, which are told apart here.
func ingestRefusalReason(err error) string {
	var ingestErr *ingesterrors.IngestError
	if !errors.As(err, &ingestErr) || ingestErr.Code == ipcpb.IngestErrorCode_INGEST_ERROR_NONE {
		return "internal"
	}
	if ingestErr.Cause != "" {
		return ingestErr.Cause
	}
	if ingestErr.Code == ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED {
		return refusalBlockedStream
	}
	return strings.ToLower(strings.TrimPrefix(ingestErr.Code.String(), "INGEST_ERROR_"))
}

// Record counts one refused publish from publisherAddress over protocol.
// tenantID is the tenant a validated stream key named, or empty.
func (r *ingestRefusalRecorder) Record(publisherAddress, protocol string, err error, tenantID string) {
	if r == nil || err == nil {
		return
	}
	at := r.now().Unix()
	key := ingestRefusalKey{
		IPPrefix: sharedmw.IPAuditPrefix(strings.TrimSpace(publisherAddress)),
		Protocol: strings.TrimSpace(protocol),
		Reason:   ingestRefusalReason(err),
		TenantID: tenantID,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counts == nil {
		r.counts = make(map[ingestRefusalKey]*ingestRefusalCount)
	}
	c, ok := r.counts[key]
	if !ok && len(r.counts) >= maxIngestRefusalKeys {
		key.IPPrefix = ""
		c, ok = r.counts[key]
	}
	if !ok {
		c = &ingestRefusalCount{FirstSeen: at}
		r.counts[key] = c
	}
	c.Count++
	c.LastSeen = at
}

// flush retries earlier failed batches, then sends the window's refusals.
func (r *ingestRefusalRecorder) flush() {
	r.mu.Lock()
	window := r.counts
	r.counts = nil
	retry := r.pending
	r.pending = nil
	r.mu.Unlock()

	var failed []pendingIngestRefusalBatch
	for _, batch := range retry {
		if err := r.send(batch.event); err != nil {
			batch.attempts++
			if batch.attempts <= ingestRefusalRetryLimit {
				failed = append(failed, batch)
			} else if r.logger != nil {
				r.logger.WithError(err).WithField("event_id", batch.event.GetEventId()).Error("Dropping ingest refusal batch after retries")
			}
		}
	}
	if event := r.batchEvent(window); event != nil {
		if err := r.send(event); err != nil {
			if r.logger != nil {
				r.logger.WithError(err).WithField("aggregates", len(window)).Warn("Failed to send ingest refusal batch; retrying next flush")
			}
			failed = append(failed, pendingIngestRefusalBatch{event: event})
		}
	}
	if len(failed) > 0 {
		r.mu.Lock()
		r.pending = append(r.pending, failed...)
		r.mu.Unlock()
	}
}

func (r *ingestRefusalRecorder) batchEvent(window map[ingestRefusalKey]*ingestRefusalCount) *ipcpb.ServiceEvent {
	if len(window) == 0 {
		return nil
	}
	aggregates := make([]*ipcpb.IngestRefusalAggregate, 0, len(window))
	for key, c := range window {
		aggregates = append(aggregates, &ipcpb.IngestRefusalAggregate{
			IpPrefix: key.IPPrefix, Protocol: key.Protocol, Reason: key.Reason, TenantId: key.TenantID,
			Count: c.Count, FirstSeen: c.FirstSeen, LastSeen: c.LastSeen,
		})
	}
	sort.Slice(aggregates, func(i, j int) bool {
		a, b := aggregates[i], aggregates[j]
		if a.IpPrefix != b.IpPrefix {
			return a.IpPrefix < b.IpPrefix
		}
		if a.Protocol != b.Protocol {
			return a.Protocol < b.Protocol
		}
		if a.Reason != b.Reason {
			return a.Reason < b.Reason
		}
		return a.TenantId < b.TenantId
	})
	flushedAt := r.now().Unix()
	// The event ID is minted once, so a retried batch keeps it and Periscope
	// keys its ingest_refusals rows on it.
	eventID := ""
	if id, err := uuid.NewV7(); err == nil {
		eventID = id.String()
	}
	return &ipcpb.ServiceEvent{
		EventId:   eventID,
		EventType: serviceevents.IngestRefusalBatch,
		Timestamp: timestamppb.New(time.Unix(flushedAt, 0)),
		Source:    "foghorn",
		Payload: &ipcpb.ServiceEvent_IngestRefusalBatch{IngestRefusalBatch: &ipcpb.IngestRefusalBatch{
			Timestamp: flushedAt, SourceNode: r.sourceNode, Aggregates: aggregates,
		}},
	}
}
