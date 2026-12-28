package control

import (
	"errors"
	"io/fs"
	"strconv"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// MistProcAV reports one PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE per process about every second.
// Helmsman folds a process's samples into one durable billing event per wall-clock window, so an
// always-on multi-rendition stream costs one WAL entry and one Foghorn round trip per rendition
// every processBillingWindow instead of every second.
//
// Every sample is durable before the handler answers: the window's running total is rewritten in
// the WAL staging area on each sample and sealed for delivery when the window ends or the process
// reports its final sample. The totals are sums of the per-sample deltas, so Periscope bills the
// window exactly as it billed the samples.
const processBillingWindow = 10 * time.Second

// processBillingWAL is the part of the trigger WAL that holds and seals billing windows.
type processBillingWAL interface {
	Stage(trigger *ipcpb.MistTrigger) error
	Seal(sourceEventID string, sealedAt time.Time) error
}

type processBillingWindowState struct {
	id      string
	start   time.Time
	trigger *ipcpb.MistTrigger
}

// processBillingAggregator keeps one open window per process. mu guards the maps and is never held
// across disk I/O; the lock of a process key serialises that process's samples and the sealing of
// its windows, so the samples of different processes stage concurrently.
type processBillingAggregator struct {
	mu   sync.Mutex
	keys storage.KeyedMutex
	open map[string]*processBillingWindowState
	// unsealed holds windows, by source_event_id, whose seal failed; the sweeper retries them.
	unsealed map[string]*processBillingWindowState
	// bootID separates this process lifetime's windows from those of an earlier one. A window
	// sealed and delivered before a restart must never share an id with a window that starts
	// after it, or downstream deduplication would drop the later window's usage.
	bootID string
	now    func() time.Time
}

var processBilling = newProcessBillingAggregator()

func newProcessBillingAggregator() *processBillingAggregator {
	return &processBillingAggregator{
		open:     make(map[string]*processBillingWindowState),
		unsealed: make(map[string]*processBillingWindowState),
		bootID:   uuid.NewString(),
		now:      time.Now,
	}
}

// RecordProcessBillingSample durably adds one MistProcAV billing sample to its process's current
// window and returns the window's source_event_id. processKey identifies one process output: the
// same key must never be used by two processes at once.
func RecordProcessBillingSample(processKey string, sample *ipcpb.MistTrigger) (string, error) {
	if !triggerForwarderStarted.Load() || triggerWAL == nil {
		return "", errTriggerForwarderUnready
	}
	return processBilling.add(triggerWAL, processKey, sample)
}

func (a *processBillingAggregator) add(wal processBillingWAL, processKey string, sample *ipcpb.MistTrigger) (string, error) {
	triggerType := sample.GetTriggerType()
	unlock := a.keys.Lock(processKey)
	defer unlock()

	a.mu.Lock()
	now := a.now()
	start := now.Truncate(processBillingWindow)
	window := a.open[processKey]
	var ended *processBillingWindowState
	if window != nil && !window.start.Equal(start) {
		delete(a.open, processKey)
		ended, window = window, nil
	}
	a.mu.Unlock()
	if ended != nil {
		a.seal(wal, ended, now)
	}

	fresh := window == nil
	if fresh {
		window = &processBillingWindowState{
			id: storage.ComputeSourceEventID(sample.GetNodeId(), triggerType, []byte(processKey),
				a.bootID+":"+strconv.FormatInt(start.UnixMilli(), 10)),
			start: start,
		}
	}
	merged := mergeProcessBillingSample(window.trigger, sample)
	merged.RequestId = window.id
	merged.EventId = storage.ComputeTypedEventID(window.id)
	if err := wal.Stage(merged); err != nil {
		TriggerWALAppends.WithLabelValues(triggerType, "error").Inc()
		return window.id, err
	}
	window.trigger = merged
	if fresh {
		TriggerWALAppends.WithLabelValues(triggerType, "appended").Inc()
	} else {
		TriggerWALAppends.WithLabelValues(triggerType, "aggregated").Inc()
	}
	if merged.GetProcessBilling().GetIsFinal() {
		// A final window is sealed now, so the window-end sweep must not seal it again.
		a.mu.Lock()
		delete(a.open, processKey)
		a.mu.Unlock()
		a.seal(wal, window, now)
		return window.id, nil
	}
	a.mu.Lock()
	a.open[processKey] = window
	a.mu.Unlock()
	return window.id, nil
}

// seal hands a window that is no longer open to the forwarder. A window whose seal fails stays
// staged on disk and is retried by the sweeper; a restart seals it as well.
func (a *processBillingAggregator) seal(wal processBillingWAL, window *processBillingWindowState, now time.Time) {
	if err := wal.Seal(window.id, now); err != nil {
		// A window without its staged file can never be sealed; retrying it would only repeat the
		// failure every sweep.
		if errors.Is(err, fs.ErrNotExist) {
			if pkgLogger != nil {
				pkgLogger.WithError(err).WithFields(logging.Fields{
					"source_event_id": window.id,
					"window_start":    window.start.UTC().Format(time.RFC3339),
				}).Error("Process billing window has no staged event to seal; dropping it")
			}
			return
		}
		a.mu.Lock()
		a.unsealed[window.id] = window
		a.mu.Unlock()
		if pkgLogger != nil {
			pkgLogger.WithError(err).WithFields(logging.Fields{
				"source_event_id": window.id,
				"window_start":    window.start.UTC().Format(time.RFC3339),
			}).Warn("Failed to seal a process billing window; retrying")
		}
		return
	}
	updateTriggerWALDepthGauge()
	wakeupTriggerForwarder()
}

// sweep seals every window that has ended and retries failed seals. A window is sealed under its
// process key's lock, so a sample of that process in flight finishes staging before the seal.
func (a *processBillingAggregator) sweep(wal processBillingWAL) {
	a.mu.Lock()
	now := a.now()
	retry := make([]*processBillingWindowState, 0, len(a.unsealed))
	for id, window := range a.unsealed {
		delete(a.unsealed, id)
		retry = append(retry, window)
	}
	var ended []string
	for key, window := range a.open {
		if !now.Before(window.start.Add(processBillingWindow)) {
			ended = append(ended, key)
		}
	}
	a.mu.Unlock()

	for _, window := range retry {
		a.seal(wal, window, now)
	}
	for _, key := range ended {
		a.sweepKey(wal, key, now)
	}
}

func (a *processBillingAggregator) sweepKey(wal processBillingWAL, key string, now time.Time) {
	unlock := a.keys.Lock(key)
	defer unlock()
	a.mu.Lock()
	window := a.open[key]
	if window == nil || now.Before(window.start.Add(processBillingWindow)) {
		a.mu.Unlock()
		return
	}
	delete(a.open, key)
	a.mu.Unlock()
	a.seal(wal, window, now)
}

func processBillingSweepLoop(wal processBillingWAL) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		processBilling.sweep(wal)
	}
}

// mergeProcessBillingSample returns the window total after sample. Per-window deltas and durations
// are summed; cumulative counters, dimensions and timestamps take the latest sample; rates are
// recomputed over the whole window; the window is final once any sample is.
func mergeProcessBillingSample(total, sample *ipcpb.MistTrigger) *ipcpb.MistTrigger {
	merged := proto.CloneOf(sample)
	if total == nil {
		return merged
	}
	prev, next, out := total.GetProcessBilling(), sample.GetProcessBilling(), merged.GetProcessBilling()
	if prev == nil || next == nil || out == nil {
		return merged
	}
	out.DurationMs = prev.GetDurationMs() + next.GetDurationMs()
	out.InputFramesDelta = sumOptional(prev.InputFramesDelta, next.InputFramesDelta)
	out.OutputFramesDelta = sumOptional(prev.OutputFramesDelta, next.OutputFramesDelta)
	out.InputBytesDelta = sumOptional(prev.InputBytesDelta, next.InputBytesDelta)
	out.OutputBytesDelta = sumOptional(prev.OutputBytesDelta, next.OutputBytesDelta)
	out.SourceAdvancedMs = sumOptional(prev.SourceAdvancedMs, next.SourceAdvancedMs)
	out.SinkAdvancedMs = sumOptional(prev.SinkAdvancedMs, next.SinkAdvancedMs)
	if prev.GetIsFinal() || next.GetIsFinal() {
		final := true
		out.IsFinal = &final
	}
	if durationMs := out.GetDurationMs(); durationMs > 0 {
		seconds := float64(durationMs) / 1000
		if out.SourceAdvancedMs != nil {
			rtf := float64(out.GetSourceAdvancedMs()) / float64(durationMs)
			out.RtfIn = &rtf
		}
		if out.SinkAdvancedMs != nil {
			rtf := float64(out.GetSinkAdvancedMs()) / float64(durationMs)
			out.RtfOut = &rtf
		}
		if out.OutputFramesDelta != nil {
			fps := float64(out.GetOutputFramesDelta()) / seconds
			out.OutputFpsMeasured = &fps
		}
		if out.OutputBytesDelta != nil {
			bitrate := int64(float64(out.GetOutputBytesDelta()*8) / seconds)
			out.OutputBitrateBps = &bitrate
		}
	}
	return merged
}

func sumOptional(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	var sum int64
	if a != nil {
		sum += *a
	}
	if b != nil {
		sum += *b
	}
	return &sum
}
