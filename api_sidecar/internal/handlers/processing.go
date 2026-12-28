package handlers

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/admission"
	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/leases"
	"frameworks/api_sidecar/internal/relay"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ProcessingJobHandler handles VOD processing jobs from Foghorn.
// Activates the processing+{hash} wildcard stream in MistServer.
// STREAM_SOURCE returns a local staged file for clip sources and
// unsafe-wrapper uploads, and the Helmsman read-through relay URL for
// regular safe-wrapper uploads. STREAM_PROCESS provides the MistProc*
// config (VP9/thumbs/audio) from Commodore.
type ProcessingJobHandler struct {
	logger         logging.Logger
	mistServerURL  string
	storagePath    string
	memorySnapshot func() (uint64, uint64, error)
	// background is the work a job leaves running after its result (a finalized chapter's DTSH
	// sidecar and its retries); stopBackground ends the retries' waits.
	background     sync.WaitGroup
	stopBackground chan struct{}
	// stopping ends when Helmsman stops; clips waiting for a place end with it.
	stopping context.Context
	stopWork context.CancelFunc
}

// stopBackgroundWork ends the background retries a handler started and waits for its background
// work to return.
func (h *ProcessingJobHandler) stopBackgroundWork() {
	if h.stopBackground != nil {
		close(h.stopBackground)
	}
	if h.stopWork != nil {
		h.stopWork()
	}
	h.background.Wait()
}

// pendingJobs tracks in-flight processing jobs, signaled by PUSH_END.
var (
	pendingJobs        = map[string]chan ProcessingPushEndEvent{}
	pendingJobIDs      = map[string]string{}
	pendingJobCancels  = map[string]context.CancelFunc{}
	pendingJobReleased = map[string]chan struct{}{}
	pendingJobsMu      sync.Mutex
)

var (
	pendingRecordingEnds   = map[string]chan ProcessingRecordingEndEvent{}
	pendingRecordingEndsMu sync.Mutex
)

// ProcessingPushEndEvent is the subset of Mist's PUSH_END trigger the
// processing pipeline needs before treating a push as terminal.
type ProcessingPushEndEvent struct {
	StreamName     string
	PushID         int64
	TargetBefore   string
	TargetAfter    string
	LogMessages    string
	PushStatus     string
	PushStatusText string
}

// pushEndListenerBuffer holds more than one PUSH_END because delivery is keyed
// only by stream name: the end of a push this attempt did not start (one the
// startup orphan sweep or a fallback restart killed) can land before the
// attempt's own. A single slot would let that stale event drop the real one.
const pushEndListenerBuffer = 8

// processingPushEndRetired reports whether a PUSH_END is another push's end.
// Mist numbers every push, so a PUSH_END whose id differs from the attempt's
// own push is not its recording output ending. Without the attempt's push id
// (the lookup after push_start missed) the stream name is all there is to go
// on, and the event is taken as the attempt's.
func processingPushEndRetired(evt ProcessingPushEndEvent, activePushID int) bool {
	return evt.PushID > 0 && activePushID > 0 && evt.PushID != int64(activePushID)
}

// ignoreRetiredPushEnd logs and reports a PUSH_END that belongs to another push.
func ignoreRetiredPushEnd(log *logrus.Entry, evt ProcessingPushEndEvent, activePushID int) bool {
	if !processingPushEndRetired(evt, activePushID) {
		return false
	}
	log.WithFields(logging.Fields{
		"push_id":        evt.PushID,
		"active_push_id": activePushID,
		"push_status":    evt.PushStatus,
	}).Warn("Ignoring PUSH_END from a retired push")
	return true
}

type ProcessingRecordingEndEvent struct {
	StreamName      string
	FilePath        string
	OutputProtocol  string
	BytesWritten    int64
	SecondsWriting  int64
	TimeStarted     int64
	TimeEnded       int64
	MediaDurationMs int64
	ExitReason      string
	HumanExitReason string
	Tracks          []processingMetaVideoTrack
	// FullTracks is the unreduced A/V track set from the RECORDING_END (codec/geometry/fps/
	// bitrate/channels/sample_rate). Tracks above is a video-only reduction for completeness
	// checks; FullTracks is what a completed job reports to Foghorn for durable persistence.
	FullTracks      []*ipcpb.StreamTrack
	ProcessingSpeed *ipcpb.ProcessingSpeedStats // Mist feeder speed stats, when reported
}

// processingSpeedSampler derives throughput multipliers from successive
// lastms observations (Δmedia/Δwall) on the progress ticker. Mist's own
// controller stats (RECORDING_END "speed" object) are authoritative when
// present; this sampler is the fallback and cross-check.
type processingSpeedSampler struct {
	prevMediaMs int64
	prevWallMs  int64
	minX, maxX  float64
	sumX        float64
	samples     int
}

func (s *processingSpeedSampler) observe(wallMs, mediaMs int64) {
	if s.prevWallMs > 0 && wallMs > s.prevWallMs && mediaMs > s.prevMediaMs {
		x := float64(mediaMs-s.prevMediaMs) / float64(wallMs-s.prevWallMs)
		if s.samples == 0 || x < s.minX {
			s.minX = x
		}
		if x > s.maxX {
			s.maxX = x
		}
		s.sumX += x
		s.samples++
	}
	s.prevWallMs = wallMs
	s.prevMediaMs = mediaMs
}

// processingSpeedTelemetry merges the job's speed observations into the
// result outputs map (string-valued, rides ProcessingJobResult.outputs to
// Foghorn for lifecycle enrichment) and returns the map plus matching log
// fields. Always assign the returned map: the input may be nil.
func processingSpeedTelemetry(outputs map[string]string, evt *ProcessingRecordingEndEvent, sampler *processingSpeedSampler, pushStartWallMs int64) (map[string]string, logging.Fields) {
	if outputs == nil {
		outputs = map[string]string{}
	}
	wallMs := time.Now().UnixMilli() - pushStartWallMs
	fields := logging.Fields{
		"processing_wall_ms": wallMs,
	}
	outputs["processing_wall_ms"] = strconv.FormatInt(wallMs, 10)
	var speedStats *ipcpb.ProcessingSpeedStats
	if evt != nil {
		fields["media_duration_ms"] = evt.MediaDurationMs
		speedStats = evt.ProcessingSpeed
	}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
	if sp := speedStats; sp != nil && sp.GetTicks() > 0 {
		outputs["speed_source"] = "mist"
		outputs["speed_min_x"] = f(sp.GetSpeedMin())
		outputs["speed_avg_x"] = f(sp.GetSpeedAvg())
		outputs["speed_max_x"] = f(sp.GetSpeedMax())
		outputs["speed_ticks"] = strconv.FormatUint(uint64(sp.GetTicks()), 10)
		outputs["hard_slow_ticks"] = strconv.FormatUint(uint64(sp.GetHardSlowTicks()), 10)
		outputs["regular_slow_ticks"] = strconv.FormatUint(uint64(sp.GetRegularSlowTicks()), 10)
		outputs["ramp_ups"] = strconv.FormatUint(uint64(sp.GetRampUps()), 10)
		outputs["lockout_ticks"] = strconv.FormatUint(uint64(sp.GetLockoutTicks()), 10)
		outputs["stale_hold_ticks"] = strconv.FormatUint(uint64(sp.GetStaleHoldTicks()), 10)
		fields["speed_source"] = "mist"
		fields["speed_min_x"] = sp.GetSpeedMin()
		fields["speed_avg_x"] = sp.GetSpeedAvg()
		fields["speed_max_x"] = sp.GetSpeedMax()
		fields["hard_slow_ticks"] = sp.GetHardSlowTicks()
		fields["stale_hold_ticks"] = sp.GetStaleHoldTicks()
		if sp.DrainMs != nil {
			outputs["drain_ms"] = strconv.FormatInt(sp.GetDrainMs(), 10)
			fields["drain_ms"] = sp.GetDrainMs()
		}
	} else if sampler != nil && sampler.samples > 0 {
		avg := sampler.sumX / float64(sampler.samples)
		outputs["speed_source"] = "sampled"
		outputs["speed_min_x"] = f(sampler.minX)
		outputs["speed_avg_x"] = f(avg)
		outputs["speed_max_x"] = f(sampler.maxX)
		fields["speed_source"] = "sampled"
		fields["speed_min_x"] = sampler.minX
		fields["speed_avg_x"] = avg
		fields["speed_max_x"] = sampler.maxX
	}
	return outputs, fields
}

var (
	processingProcessOverrides   = map[string]string{}
	processingOverrideRecords    = map[string]processingOverrideRecord{}
	processingProcessOverridesMu sync.Mutex
	processingOverrideStateDir   string
	processingOverrideLogger     logging.Logger
)

var (
	processingSourceOverrides   = map[string]string{}
	processingRetiringSources   = map[string]uint{}
	processingSourceOverridesMu sync.Mutex
)

// HasPendingJob returns true if a processing job is currently in-flight for the stream.
func HasPendingJob(streamName string) bool {
	pendingJobsMu.Lock()
	_, ok := pendingJobs[streamName]
	pendingJobsMu.Unlock()
	return ok
}

// ActiveProcessingJobIDs returns the ids of the processing jobs this process
// is running, sorted. Foghorn compares them at registration with the jobs it
// assigned to this node.
func ActiveProcessingJobIDs() []string {
	pendingJobsMu.Lock()
	ids := make([]string, 0, len(pendingJobIDs))
	for _, id := range pendingJobIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	pendingJobsMu.Unlock()
	sort.Strings(ids)
	return ids
}

// claimPendingJob atomically checks and reserves a processing stream. Keeping
// the check and insert under one lock prevents concurrent dispatches from
// booting the same Mist stream and writing the same output.
func claimPendingJob(streamName, jobID string, cancel ...context.CancelFunc) (ch chan ProcessingPushEndEvent, existingJobID string, claimed bool) {
	pendingJobsMu.Lock()
	defer pendingJobsMu.Unlock()
	if _, exists := pendingJobs[streamName]; exists {
		return nil, pendingJobIDs[streamName], false
	}
	ch = make(chan ProcessingPushEndEvent, pushEndListenerBuffer)
	pendingJobs[streamName] = ch
	pendingJobIDs[streamName] = jobID
	pendingJobReleased[streamName] = make(chan struct{})
	if len(cancel) > 0 && cancel[0] != nil {
		pendingJobCancels[streamName] = cancel[0]
	}
	return ch, "", true
}

func releasePendingJob(streamName, jobID string) {
	pendingJobsMu.Lock()
	defer pendingJobsMu.Unlock()
	if pendingJobIDs[streamName] != jobID {
		return
	}
	if released := pendingJobReleased[streamName]; released != nil {
		close(released)
	}
	delete(pendingJobs, streamName)
	delete(pendingJobIDs, streamName)
	delete(pendingJobCancels, streamName)
	delete(pendingJobReleased, streamName)
}

// replacePendingJobChannel swaps only the PUSH_END delivery channel while
// retaining the reservation owner. Processing fallback restarts a push within
// the same job; it must not reopen the stream to a competing dispatch.
func replacePendingJobChannel(streamName, jobID string) (chan ProcessingPushEndEvent, bool) {
	pendingJobsMu.Lock()
	defer pendingJobsMu.Unlock()
	if pendingJobIDs[streamName] != jobID {
		return nil, false
	}
	ch := make(chan ProcessingPushEndEvent, pushEndListenerBuffer)
	pendingJobs[streamName] = ch
	return ch, true
}

func chapterFinalizeAttemptFromJobID(jobID string) (int64, bool) {
	const prefix = "chapter-finalize-v2-"
	if !strings.HasPrefix(jobID, prefix) {
		return 0, false
	}
	rest := strings.TrimPrefix(jobID, prefix)
	separator := strings.IndexByte(rest, '-')
	if separator <= 0 || separator == len(rest)-1 {
		return 0, false
	}
	attempt, err := strconv.ParseInt(rest[:separator], 10, 32)
	return attempt, err == nil && attempt > 0
}

// supersedePendingChapterJob cancels and waits out an older chapter attempt.
// An attempt-less legacy owner is also retired during the rolling job-ID
// transition: Foghorn rejects its attempt-zero result, while waiting for local
// release prevents it from writing the same output as the replacement.
func supersedePendingChapterJob(ctx context.Context, streamName, jobID string) (duplicate bool, err error) {
	newAttempt, newChapter := chapterFinalizeAttemptFromJobID(jobID)
	waitCtx, cancelWait := context.WithTimeout(ctx, time.Minute)
	defer cancelWait()
	for {
		pendingJobsMu.Lock()
		_, exists := pendingJobs[streamName]
		existingID := pendingJobIDs[streamName]
		if !exists {
			pendingJobsMu.Unlock()
			return false, nil
		}
		if existingID == jobID {
			pendingJobsMu.Unlock()
			return true, nil
		}
		// An attempt-less dispatch from an older Foghorn may claim an idle
		// upgraded worker during rollout, but it has no ordering identity and
		// therefore may never displace different work that is already active.
		if !newChapter {
			pendingJobsMu.Unlock()
			return false, fmt.Errorf("chapter job ID %q has no attempt identity and cannot supersede active job %q", jobID, existingID)
		}
		oldAttempt, oldChapter := chapterFinalizeAttemptFromJobID(existingID)
		legacyChapter := strings.HasPrefix(existingID, "chapter-finalize-") && !oldChapter
		cancel := pendingJobCancels[streamName]
		released := pendingJobReleased[streamName]
		pendingJobsMu.Unlock()

		if (!oldChapter && !legacyChapter) || (oldChapter && newAttempt <= oldAttempt) || cancel == nil || released == nil {
			return false, fmt.Errorf("active processing job %q cannot be superseded by %q", existingID, jobID)
		}
		cancel()
		select {
		case <-released:
		case <-waitCtx.Done():
			return false, fmt.Errorf("timed out waiting for superseded chapter job %q to release: %w", existingID, waitCtx.Err())
		}
	}
}

// SignalProcessingComplete is called from HandlePushEnd when a processing+ push ends.
func SignalProcessingComplete(streamName string) {
	SignalProcessingPushEnd(ProcessingPushEndEvent{StreamName: streamName, PushStatus: "0"})
}

// SignalProcessingPushEnd is called from HandlePushEnd when a processing+ push
// ends. Mist reports failed mux/sink exits through PUSH_END status; treating
// every PUSH_END as success makes the job fail later as a vague missing output.
func SignalProcessingPushEnd(evt ProcessingPushEndEvent) {
	pendingJobsMu.Lock()
	ch, ok := pendingJobs[evt.StreamName]
	pendingJobsMu.Unlock()
	if ok {
		select {
		case ch <- evt:
		default:
		}
	}
}

func SignalProcessingRecordingEnd(evt ProcessingRecordingEndEvent) {
	pendingRecordingEndsMu.Lock()
	ch, ok := pendingRecordingEnds[evt.StreamName]
	pendingRecordingEndsMu.Unlock()
	if ok {
		select {
		case ch <- evt:
		default:
		}
	}
}

// recordingEndListenerBuffer holds more than one event because RECORDING_END is
// keyed only by stream name: after a Livepeer→local fallback a late event from
// the retired push can land in the freshly-registered channel alongside the
// restarted push's own event. A single slot would let the stale event starve the
// real one (the non-blocking send in SignalProcessingRecordingEnd drops on a full
// channel). One retired push emits one RECORDING_END; the headroom also absorbs
// Mist trigger redelivery. recordingEndPredatesPush discards the stale ones on
// receive.
const recordingEndListenerBuffer = 8

func registerProcessingRecordingEndListener(streamName string) chan ProcessingRecordingEndEvent {
	ch := make(chan ProcessingRecordingEndEvent, recordingEndListenerBuffer)
	pendingRecordingEndsMu.Lock()
	pendingRecordingEnds[streamName] = ch
	pendingRecordingEndsMu.Unlock()
	return ch
}

// recordingEndPredatesPush reports whether a RECORDING_END demonstrably belongs to
// a push that started before the current attempt. After a Livepeer→local fallback
// the retired push has usually run for seconds (rendition shortfall is detected at
// its PUSH_END; stalls hit a minute timeout), so its Mist recording-start is
// clearly older than pushStartedAt and this rejects it. Mist does not report the
// recording start directly: it derives time_started as the truncated epoch at exit
// minus the connection age in truncated boot seconds, so the live push can report
// one second before the pushStartedAt captured ahead of push_start. That second is
// accepted as live; rejecting it would discard the only completion event and stall
// the job at 0%. This is a best-effort discriminator, not a generation identity: a
// retired push starting within a second of the current one (or reporting
// time_started=0) is not caught here. Correctness does not depend on it: the
// published bytes come from the on-disk file (waitForProcessingOutput), and after a
// fallback the completeness gate validates the produced rendition tracks of the
// finished stream (livepeerRenditionsComplete), not the accepted event's reported
// duration — so a stale event cannot bless a truncated retry.
func recordingEndPredatesPush(timeStarted, pushStartedAt int64) bool {
	return timeStarted > 0 && pushStartedAt > 0 && timeStarted < pushStartedAt-1
}

func unregisterProcessingRecordingEndListener(streamName string) {
	pendingRecordingEndsMu.Lock()
	delete(pendingRecordingEnds, streamName)
	pendingRecordingEndsMu.Unlock()
}

func processingPushSucceeded(evt ProcessingPushEndEvent) bool {
	status := strings.TrimSpace(evt.PushStatus)
	if status == "" || status == "0" {
		return true
	}
	if strings.HasPrefix(status, "{") {
		// Mist's PUSH_END status field is always a JSON stats object for a
		// completed push; treat any well-formed object as non-failure.
		// Authoritative completion validation lives in RECORDING_END
		// (validateProcessingRecordingEnd: bytes>0, duration>0), not here.
		var parsed map[string]interface{}
		return json.Unmarshal([]byte(status), &parsed) == nil
	}
	return false
}

func validateProcessingRecordingEnd(evt ProcessingRecordingEndEvent, outputPath string) error {
	if strings.TrimSpace(evt.FilePath) != "" && strings.TrimSpace(outputPath) != "" {
		reported := strings.TrimSpace(evt.FilePath)
		if i := strings.IndexAny(reported, "?#"); i >= 0 {
			reported = reported[:i]
		}
		if filepath.Clean(reported) != filepath.Clean(outputPath) {
			return fmt.Errorf("recording target mismatch: got %s, want %s", evt.FilePath, outputPath)
		}
	}
	// Mist's machine exit reason is the authority for output success; the byte
	// and duration counts below are only sanity checks. A partially-flushed file
	// can report positive bytes/duration yet still have aborted (WRITE_FAILURE,
	// SEGFAULT, ...), so a non-CLEAN_* reason fails the recording outright.
	if !mist.IsCleanExitReason(evt.ExitReason) {
		reason := strings.TrimSpace(evt.ExitReason)
		if reason == "" {
			reason = "unknown"
		}
		if detail := strings.TrimSpace(evt.HumanExitReason); detail != "" {
			return fmt.Errorf("recording did not finish cleanly: %s (%s)", reason, detail)
		}
		return fmt.Errorf("recording did not finish cleanly: %s", reason)
	}
	if len(evt.FullTracks) == 0 && len(evt.Tracks) == 0 {
		return fmt.Errorf("recording selected no tracks")
	}
	if evt.BytesWritten <= 0 {
		return fmt.Errorf("recording wrote no bytes")
	}
	if evt.MediaDurationMs <= 0 {
		return fmt.Errorf("recording wrote no media duration")
	}
	return nil
}

func processingPushFailureMessage(evt ProcessingPushEndEvent) string {
	status := strings.TrimSpace(evt.PushStatus)
	if status == "" {
		status = "unknown"
	}
	msg := fmt.Sprintf("processing push failed: status=%s", status)
	if detail := strings.TrimSpace(evt.PushStatusText); detail != "" {
		msg += " " + detail
	}
	if logs := strings.TrimSpace(evt.LogMessages); logs != "" {
		msg += ": " + logs
	}
	return msg
}

type processingOverrideRecord struct {
	Version         int       `json:"version"`
	StreamName      string    `json:"stream_name"`
	ProcessesJSON   string    `json:"processes_json"`
	JobID           string    `json:"job_id,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	MemoryBytes     uint64    `json:"memory_bytes,omitempty"`
	SourceProbe     string    `json:"source_probe,omitempty"`
	ReplacementOnly bool      `json:"replacement_only,omitempty"`
}

const processingOverrideMaxLifetime = 25 * time.Hour

const processingOverrideReconcileInterval = time.Minute

func configureProcessingOverridePersistence(stateDir string, logger logging.Logger) error {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return errors.New("processing override persistence requires HELMSMAN_STATE_DIR")
	}
	dir := filepath.Join(stateDir, "processing-overrides")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create processing override directory: %w", err)
	}
	processingProcessOverridesMu.Lock()
	processingOverrideStateDir = dir
	processingOverrideLogger = logger
	processingProcessOverridesMu.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".processing-override-") {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				logger.WithError(err).WithField("file", entry.Name()).Warn("Could not remove interrupted processing override write")
			}
			continue
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		encoded, readErr := os.ReadFile(path)
		if readErr != nil {
			logger.WithError(readErr).WithField("file", entry.Name()).Error("Removing unreadable durable processing override")
			_ = os.Remove(path)
			continue
		}
		var record processingOverrideRecord
		if unmarshalErr := json.Unmarshal(encoded, &record); unmarshalErr != nil || strings.TrimSpace(record.StreamName) == "" || strings.TrimSpace(record.ProcessesJSON) == "" {
			logger.WithError(unmarshalErr).WithField("file", entry.Name()).Error("Removing invalid durable processing override")
			_ = os.Remove(path)
			continue
		}
		if record.ExpiresAt.IsZero() {
			if info, statErr := entry.Info(); statErr == nil {
				record.ExpiresAt = info.ModTime().Add(processingOverrideMaxLifetime)
			}
		}
		if record.ExpiresAt.IsZero() || (!record.ExpiresAt.After(time.Now()) && strings.TrimSpace(record.JobID) == "") {
			logger.WithFields(logging.Fields{"stream_name": record.StreamName, "job_id": record.JobID}).Warn("Removing expired durable processing override")
			_ = os.Remove(path)
			continue
		}
		processingProcessOverridesMu.Lock()
		processingProcessOverrides[record.StreamName] = record.ProcessesJSON
		processingOverrideRecords[record.StreamName] = record
		processingProcessOverridesMu.Unlock()
	}
	return nil
}

func processingOverridePath(dir, streamName string) string {
	sum := sha256.Sum256([]byte(streamName))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

func setProcessingProcessOverride(streamName, processesJSON, jobID string, expiresAt time.Time, memoryBytes ...uint64) error {
	if streamName == "" || processesJSON == "" {
		return errors.New("processing override requires stream name and processes_json")
	}
	processingProcessOverridesMu.Lock()
	defer processingProcessOverridesMu.Unlock()
	now := time.Now().UTC()
	if !expiresAt.After(now) {
		expiresAt = now.Add(processingOverrideMaxLifetime)
	}
	record := processingOverrideRecord{
		Version: 1, StreamName: streamName, ProcessesJSON: processesJSON,
		JobID: strings.TrimSpace(jobID), CreatedAt: now, ExpiresAt: expiresAt.UTC(),
	}
	if previous, ok := processingOverrideRecords[streamName]; ok {
		record.MemoryBytes = previous.MemoryBytes
	}
	if len(memoryBytes) > 0 {
		record.MemoryBytes = memoryBytes[0]
	}
	return persistProcessingOverrideLocked(record)
}

func persistProcessingOverrideLocked(record processingOverrideRecord) error {
	dir := processingOverrideStateDir
	if dir != "" {
		encoded, marshalErr := json.Marshal(record)
		if marshalErr != nil {
			return marshalErr
		}
		path := processingOverridePath(dir, record.StreamName)
		tmp, createErr := os.CreateTemp(dir, ".processing-override-*")
		if createErr != nil {
			return createErr
		}
		tmpPath := tmp.Name()
		defer func() { _ = os.Remove(tmpPath) }()
		if chmodErr := tmp.Chmod(0o600); chmodErr != nil {
			_ = tmp.Close()
			return chmodErr
		}
		if _, writeErr := tmp.Write(encoded); writeErr != nil {
			_ = tmp.Close()
			return writeErr
		}
		if syncErr := tmp.Sync(); syncErr != nil {
			_ = tmp.Close()
			return syncErr
		}
		if closeErr := tmp.Close(); closeErr != nil {
			return closeErr
		}
		if renameErr := os.Rename(tmpPath, path); renameErr != nil {
			return renameErr
		}
		dirHandle, openErr := os.Open(dir)
		if openErr != nil {
			return openErr
		}
		if syncErr := dirHandle.Sync(); syncErr != nil {
			_ = dirHandle.Close()
			return syncErr
		}
		if closeErr := dirHandle.Close(); closeErr != nil {
			return closeErr
		}
	}
	processingProcessOverrides[record.StreamName] = record.ProcessesJSON
	processingOverrideRecords[record.StreamName] = record
	return nil
}

func reconcileExpiredProcessingOverrides(activeStreams map[string]interface{}, now time.Time) {
	processingProcessOverridesMu.Lock()
	stale := make(map[string]processingOverrideRecord)
	for streamName, record := range processingOverrideRecords {
		if record.MemoryBytes == 0 && (record.ExpiresAt.IsZero() || record.ExpiresAt.After(now)) {
			continue
		}
		if _, active := activeStreams[streamName]; !active {
			stale[streamName] = record
		}
	}
	processingProcessOverridesMu.Unlock()
	for streamName, expected := range stale {
		if HasPendingJob(streamName) {
			continue
		}
		clearExpiredProcessingProcessOverride(streamName, expected, now)
	}
}

func reconcileProcessingOverridePersistence(mistServerURL string, logger logging.Logger) {
	processingProcessOverridesMu.Lock()
	hasExpired := false
	now := time.Now()
	for _, record := range processingOverrideRecords {
		if record.MemoryBytes > 0 || (!record.ExpiresAt.IsZero() && !record.ExpiresAt.After(now)) {
			hasExpired = true
			break
		}
	}
	processingProcessOverridesMu.Unlock()
	if !hasExpired || strings.TrimSpace(mistServerURL) == "" {
		return
	}
	clientConfig := appconfig.MistClient()
	clientConfig.BaseURL = mistServerURL
	client := mist.NewClient(logger, clientConfig)
	response, err := client.GetActiveStreams()
	if err != nil {
		logger.WithError(err).Warn("Could not reconcile expired processing policies with Mist; preserving local authority")
		return
	}
	activeStreams, ok := activeStreamsFromResponse(response)
	if !ok {
		logger.Warn("Mist active-stream response was incomplete; preserving expired processing policies")
		return
	}
	reconcileExpiredProcessingOverrides(activeStreams, now)
}

// nukeOrphanProcessingStreams stops processing+ streams that no job in this
// process owns. Processing streams are driven only by Helmsman jobs, and a new
// process starts with none, so any such stream at start belongs to a job the
// previous process lost; Foghorn re-dispatches that job after registration.
// It returns the streams it stopped.
func nukeOrphanProcessingStreams(client *mist.Client, logger logging.Logger) []string {
	response, err := client.GetActiveStreams()
	if err != nil {
		logger.WithError(err).Warn("Could not list Mist streams to stop orphaned processing streams")
		return nil
	}
	activeStreams, ok := response["active_streams"].(map[string]interface{})
	if !ok {
		if response["active_streams"] != nil {
			logger.WithField("active_streams", response["active_streams"]).Warn("Mist active stream list has an unexpected shape; not stopping orphaned processing streams")
		}
		return nil
	}
	var stopped []string
	for name := range activeStreams {
		if !strings.HasPrefix(name, "processing+") || HasPendingJob(name) {
			continue
		}
		if err := client.NukeStream(name); err != nil {
			logger.WithError(err).WithField("stream", name).Warn("Failed to stop orphaned processing stream")
			continue
		}
		stopped = append(stopped, name)
	}
	if len(stopped) > 0 {
		sort.Strings(stopped)
		logger.WithField("streams", stopped).Info("Stopped processing streams left by a previous Helmsman process")
	}
	return stopped
}

func startOrphanProcessingStreamCleanup(mistServerURL string, logger logging.Logger) {
	if strings.TrimSpace(mistServerURL) == "" {
		return
	}
	clientConfig := appconfig.MistClient()
	clientConfig.BaseURL = mistServerURL
	client := mist.NewClient(logger, clientConfig)
	go nukeOrphanProcessingStreams(client, logger)
}

func startProcessingOverridePersistenceReconciler(mistServerURL string, logger logging.Logger) {
	if strings.TrimSpace(mistServerURL) == "" {
		return
	}
	go func() {
		reconcileProcessingOverridePersistence(mistServerURL, logger)
		ticker := time.NewTicker(processingOverrideReconcileInterval)
		defer ticker.Stop()
		for range ticker.C {
			reconcileProcessingOverridePersistence(mistServerURL, logger)
		}
	}()
}

func processingOverrideExpiry(req *ipcpb.ProcessingJobRequest) time.Time {
	if req != nil && req.GetDeadlineUnixMs() > 0 {
		deadline := time.UnixMilli(req.GetDeadlineUnixMs()).UTC()
		if deadline.After(time.Now()) {
			return deadline.Add(5 * time.Minute)
		}
	}
	return time.Now().UTC().Add(processingOverrideMaxLifetime)
}

func clearProcessingProcessOverride(streamName string, ownerJobID ...string) {
	processingProcessOverridesMu.Lock()
	defer processingProcessOverridesMu.Unlock()
	if record, ok := processingOverrideRecords[streamName]; ok && record.MemoryBytes > 0 {
		return
	}
	dir := processingOverrideStateDir
	if len(ownerJobID) > 0 && strings.TrimSpace(ownerJobID[0]) != "" {
		owner := strings.TrimSpace(ownerJobID[0])
		if record, ok := processingOverrideRecords[streamName]; ok && strings.TrimSpace(record.JobID) != owner {
			return
		}
		if dir != "" {
			encoded, readErr := os.ReadFile(processingOverridePath(dir, streamName))
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				logProcessingOverrideCleanupError(readErr, streamName, "read durable processing override before owner cleanup")
				return
			}
			if readErr == nil {
				var durable processingOverrideRecord
				if err := json.Unmarshal(encoded, &durable); err != nil {
					logProcessingOverrideCleanupError(err, streamName, "parse durable processing override before owner cleanup")
					return
				}
				if strings.TrimSpace(durable.JobID) != owner {
					return
				}
			}
		}
	}
	removeProcessingProcessOverrideLocked(streamName)
}

func clearExpiredProcessingProcessOverride(streamName string, expected processingOverrideRecord, now time.Time) {
	processingProcessOverridesMu.Lock()
	defer processingProcessOverridesMu.Unlock()
	current, ok := processingOverrideRecords[streamName]
	if !ok || !processingOverrideRecordsEqual(current, expected) ||
		(current.MemoryBytes == 0 && (current.ExpiresAt.IsZero() || current.ExpiresAt.After(now))) {
		return
	}
	if dir := processingOverrideStateDir; dir != "" {
		encoded, readErr := os.ReadFile(processingOverridePath(dir, streamName))
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			logProcessingOverrideCleanupError(readErr, streamName, "read durable processing override before expiry cleanup")
			return
		}
		if readErr == nil {
			var durable processingOverrideRecord
			if err := json.Unmarshal(encoded, &durable); err != nil {
				logProcessingOverrideCleanupError(err, streamName, "parse durable processing override before expiry cleanup")
				return
			}
			if !processingOverrideRecordsEqual(durable, expected) {
				return
			}
		}
	}
	removeProcessingProcessOverrideLocked(streamName)
}

func processingOverrideRecordsEqual(a, b processingOverrideRecord) bool {
	return a.Version == b.Version && a.StreamName == b.StreamName && a.ProcessesJSON == b.ProcessesJSON &&
		a.JobID == b.JobID && a.MemoryBytes == b.MemoryBytes && a.ReplacementOnly == b.ReplacementOnly && a.CreatedAt.Equal(b.CreatedAt) && a.ExpiresAt.Equal(b.ExpiresAt)
}

func removeProcessingProcessOverrideLocked(streamName string) {
	dir := processingOverrideStateDir
	if dir != "" {
		if err := os.Remove(processingOverridePath(dir, streamName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			logProcessingOverrideCleanupError(err, streamName, "remove durable processing override")
		}
	}
	delete(processingProcessOverrides, streamName)
	delete(processingOverrideRecords, streamName)
	processingSourceOverridesMu.Lock()
	delete(processingSourceOverrides, streamName)
	processingSourceOverridesMu.Unlock()
}

func logProcessingOverrideCleanupError(err error, streamName, operation string) {
	if processingOverrideLogger != nil {
		processingOverrideLogger.WithError(err).WithFields(logging.Fields{
			"stream_name": streamName,
			"operation":   operation,
		}).Warn("Processing override cleanup failed closed")
	}
}

func getProcessingProcessOverride(streamName string) (string, bool) {
	processingProcessOverridesMu.Lock()
	processesJSON, ok := processingProcessOverrides[streamName]
	if processingOverrideRecords[streamName].ReplacementOnly {
		ok = false
	}
	processingProcessOverridesMu.Unlock()
	return processesJSON, ok
}

func setProcessingSourceOverride(streamName, sourceURL string) {
	if streamName == "" || sourceURL == "" {
		return
	}
	processingSourceOverridesMu.Lock()
	processingSourceOverrides[streamName] = sourceURL
	processingSourceOverridesMu.Unlock()
}

func getProcessingSourceOverride(streamName string) (string, bool) {
	processingSourceOverridesMu.Lock()
	sourceURL, ok := processingSourceOverrides[streamName]
	processingSourceOverridesMu.Unlock()
	return sourceURL, ok
}

// withLocalVODSource runs boot (a header-generation boot of a fresh output
// under its vod+ name) while STREAM_SOURCE resolves that name to outputPath.
// Mist keeps that input alive well after boot returns and the override is
// cleared, so the source lease on outputPath is installed up front; the
// poller's reconciliation releases it once Mist drops the stream.
func withLocalVODSource(vodStreamName, outputPath string, boot func() error) error {
	leaseLocalVODSource(vodStreamName, outputPath)
	setProcessingSourceOverride(vodStreamName, outputPath)
	defer clearProcessingSourceOverride(vodStreamName)
	return boot()
}

// leaseLocalVODSource pins a vod+ stream's local source file and the sidecars
// Mist writes next to it once the input opens. It reconciles rather than
// replaces, so an already resolved lease for the stream is kept as is.
// Returns false when the name or path is not a local VOD source.
func leaseLocalVODSource(vodStreamName, outputPath string) bool {
	internalName, ok := leases.ParseVODInternalName(vodStreamName)
	if !ok || !filepath.IsAbs(outputPath) {
		return false
	}
	leases.GlobalTracker().ReconcileResolvedSource(vodStreamName,
		[]string{outputPath, outputPath + ".dtsh", outputPath + ".gop"},
		leases.AssetKey{Type: "vod", Hash: internalName}, nil,
		leases.SourceEntry{StreamName: vodStreamName, LocalPath: outputPath, AssetType: "vod", InternalName: internalName})
	return true
}

func clearProcessingSourceOverride(streamName string) {
	if streamName == "" {
		return
	}
	processingSourceOverridesMu.Lock()
	delete(processingSourceOverrides, streamName)
	processingSourceOverridesMu.Unlock()
}

type processingRuntimeClient interface {
	PushList() ([]mist.PushInfo, error)
	PushKill(pushID int) error
	NukeStream(name string) error
	StopSessions(streamName string) error
	GetActiveStreams() (map[string]interface{}, error)
}

type processingPushLister interface {
	PushList() ([]mist.PushInfo, error)
}

// A retiring process may ask Mist to reconnect while NukeStream is stopping it.
// Refuse source resolution until the old writer drains, so it cannot boot the retry early.
func pauseProcessingSource(stream string) func() {
	processingSourceOverridesMu.Lock()
	processingRetiringSources[stream]++
	processingSourceOverridesMu.Unlock()
	return func() {
		processingSourceOverridesMu.Lock()
		if processingRetiringSources[stream] <= 1 {
			delete(processingRetiringSources, stream)
		} else {
			processingRetiringSources[stream]--
		}
		processingSourceOverridesMu.Unlock()
	}
}

func processingSourceRetiring(stream string) bool {
	processingSourceOverridesMu.Lock()
	defer processingSourceOverridesMu.Unlock()
	return processingRetiringSources[stream] != 0
}

// restartProcessingStreamForLocalFallback tears down the retired generation and
// clears its broken artifact, in order: kill the push, stop sessions, nuke the
// stream, confirm the generation has drained, and only THEN remove the output
// file. The retired push is still the writer until it is stopped and drained;
// drain or remove failures abort the fallback rather than racing a half-torn-down
// generation against the local retry.
func (h *ProcessingJobHandler) restartProcessingStreamForLocalFallback(log *logrus.Entry, mistClient processingRuntimeClient, streamName, outputPath string, pushID int) error {
	resumeSource := pauseProcessingSource(streamName)
	defer resumeSource()
	targetURI := processingMuxTargetURI(outputPath)
	h.killProcessingPush(log, mistClient, streamName, targetURI, pushID)
	h.stopProcessingSessions(log, mistClient, streamName)
	if nukeErr := mistClient.NukeStream(streamName); nukeErr != nil {
		// Nuke is best-effort: the stream may already be gone. The drain below is
		// the authoritative teardown confirmation.
		log.WithError(nukeErr).Warn("NukeStream during fallback returned an error; relying on drain to confirm teardown")
	}
	h.stopProcessingSessions(log, mistClient, streamName)
	if err := drainProcessingGeneration(log, mistClient, streamName); err != nil {
		return fmt.Errorf("drain retired generation: %w", err)
	}
	if err := os.Remove(outputPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove retired output %s: %w", outputPath, err)
	}
	return nil
}

const (
	processingGenerationDrainTimeout      = 30 * time.Second
	processingGenerationDrainPollInterval = 200 * time.Millisecond
	processingPushIDLookupTimeout         = 2 * time.Second
	processingPushIDLookupPollInterval    = 50 * time.Millisecond
)

type processingActiveStreamsFunc func() (map[string]interface{}, error)

// drainProcessingGeneration blocks until the stream is no longer active, so a
// restarted push cannot race the retired generation. A transient stream-status
// read is retried within the window; failing to confirm teardown by the deadline
// returns an error so the caller aborts rather than restarting over a live
// generation.
func drainProcessingGeneration(log *logrus.Entry, mistClient processingRuntimeClient, streamName string) error {
	return drainProcessingGenerationFromActiveStreams(log, streamName, mistClient.GetActiveStreams, processingGenerationDrainTimeout, processingGenerationDrainPollInterval)
}

func drainProcessingGenerationFromActiveStreams(log *logrus.Entry, streamName string, getActiveStreams processingActiveStreamsFunc, timeout, pollInterval time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := getActiveStreams()
		if err != nil {
			log.WithError(err).Warn("Failed to check processing stream shutdown; retrying")
			time.Sleep(pollInterval)
			continue
		}

		if known, active := processingStreamPresence(resp, streamName); known && !active {
			return nil
		}
		time.Sleep(pollInterval)
	}
	return fmt.Errorf("processing stream %s still active after drain deadline", streamName)
}

func NewProcessingJobHandler(logger logging.Logger, mistServerURL, storagePath, stateDir string) *ProcessingJobHandler {
	if err := config.LoadProcessingMemoryReservation(stateDir); err != nil {
		logger.WithError(err).Warn("Processing protection is awaiting an authoritative control snapshot")
	}

	if err := configureProcessingOverridePersistence(stateDir, logger); err != nil {
		logger.WithError(err).Error("Failed to restore durable processing overrides")
	}
	// Restored authority is safe to serve while Mist ownership is checked. Do
	// not make Helmsman startup depend on a Mist API round trip (which has a
	// bounded but comparatively long transport timeout).
	startProcessingOverridePersistenceReconciler(mistServerURL, logger)
	startOrphanProcessingStreamCleanup(mistServerURL, logger)
	stopping, stopWork := context.WithCancel(context.Background())
	return &ProcessingJobHandler{
		logger:         logger,
		mistServerURL:  mistServerURL,
		storagePath:    storagePath,
		stopBackground: make(chan struct{}),
		stopping:       stopping,
		stopWork:       stopWork,
	}
}

// Handle executes a processing job: activates the processing+ wildcard stream,
// starts a push to local disk as MKV, validates RECORDING_END, reports result.
func (h *ProcessingJobHandler) Handle(req *ipcpb.ProcessingJobRequest, send func(*ipcpb.ControlMessage)) {
	send, flushTerminal := deferProcessingTerminalResult(send)
	defer func() {
		result := flushTerminal()
		if result == nil {
			return
		}
		entry := h.logger.WithFields(logging.Fields{
			"job_id": req.GetJobId(), "artifact_hash": req.GetArtifactHash(), "status": result.GetStatus(),
		})
		if result.GetError() != "" {
			entry.WithField("error", result.GetError()).Warn("Processing job result published to Foghorn")
			return
		}
		entry.Info("Processing job result published to Foghorn")
	}()

	if send != nil && req.GetTenantId() != "" {
		forward := send
		send = func(message *ipcpb.ControlMessage) {
			if message.GetProcessingJobResult() != nil {
				message = proto.CloneOf(message)
				result := message.GetProcessingJobResult()
				if result.Outputs == nil {
					result.Outputs = make(map[string]string)
				}
				result.Outputs[mist.ProcessingResultTenantID] = req.GetTenantId()
				if result.Status == "cache_update" || result.Status == "retryable" || result.Status == "failed" || result.Status == "completed" {
					processingProcessOverridesMu.Lock()
					record := processingOverrideRecords["processing+"+req.GetArtifactHash()]
					if record.JobID == req.GetJobId() && record.SourceProbe != "" {
						result.Outputs[mist.ProcessingSourceProbeParam] = record.SourceProbe
					}
					processingProcessOverridesMu.Unlock()
				}

			}
			forward(message)
		}
	}

	log := h.logger.WithFields(logging.Fields{
		"job_id":        req.GetJobId(),
		"job_type":      req.GetJobType(),
		"artifact_hash": req.GetArtifactHash(),
	})

	if req.GetDeadlineUnixMs() > 0 && req.GetDeadlineUnixMs() <= time.Now().UnixMilli() {
		h.sendResult(send, req.GetJobId(), "failed", "processing timed out after 24 hours", nil, "", 0)
		return
	}

	if err := mist.CheckProcessesConfig(req.GetProcessesJson()); err != nil {
		log.WithError(err).Warn("Refusing a processing job whose process config is not allowed")
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("process config refused: %v", err), nil, "", 0)
		return
	}

	// The cut of expiring media cannot wait for a slot; its clip passes the
	// clip lanes instead.
	if mist.ClipSourceExpires(req.GetParams()) && req.GetJobType() == "process" {
		log.Info("Processing job received (clip of expiring media)")
		h.handleClip(req, send)
		return
	}

	releaseSlot, inUse, limit, admitted := acquireProcessingSlot(processingJobReplacesActive(req))
	if !admitted {
		log.WithFields(logging.Fields{"slots_in_use": inUse, "slots": limit}).Warn("Processing job refused: all processing slots are taken")
		h.sendResult(send, req.GetJobId(), "retryable", fmt.Sprintf("all %d processing slots of this node are taken", limit),
			map[string]string{mist.ProcessingResultRetryCause: mist.ProcessingRetryCauseSlotsFull}, "", 0)
		return
	}
	defer releaseSlot()

	if req.GetJobType() == "dvr_chapter_finalize" {
		log.Info("Processing job received (chapter finalize)")
		h.handleChapterFinalize(req, send)
		return
	}
	if req.GetJobType() == mist.ProcessingJobTypeThumbnail {
		h.handleThumbnail(req, send)
		return
	}
	if req.GetJobType() == mist.ProcessingJobTypeIndex {
		h.handleIndex(req, send)
		return
	}

	// Clips are live artifacts: complete renditions already present or source
	// passthrough, never a fresh transcode. Handled separately so the VOD path
	// below stays transcode-only.
	if isClipProcessingSource(req) {
		log.Info("Processing job received (clip)")
		h.handleClip(req, send)
		return
	}

	log.Info("Processing job received")
	streamName := "processing+" + req.GetArtifactHash()

	// Reserve before staging or booting anything. All processing job types use
	// this single atomic boundary, so concurrent deliveries cannot both write
	// the same output.
	doneCh, existingJobID, claimed := claimPendingJob(streamName, req.GetJobId())
	if !claimed {
		log.WithField("active_job_id", existingJobID).Warn("Previous processing attempt still active, ignoring duplicate dispatch")
		return
	}
	reporter := newProcessingReporter(send, req.GetJobId())
	send = reporter.Send
	stopLease := reporter.StartLease(time.Minute)
	defer stopLease()
	defer releasePendingJob(streamName, req.GetJobId())
	defer clearProcessingProcessOverride(streamName, req.GetJobId())
	defer relay.TakeProcessingInputSize(req.GetArtifactHash())
	// A source-read failure noted before this attempt says nothing about it.
	relay.TakeProcessingInputFailure(req.GetArtifactHash())
	defer relay.TakeProcessingInputFailure(req.GetArtifactHash())
	relay.TakeProcessingInputDefect(req.GetArtifactHash())
	defer relay.TakeProcessingInputDefect(req.GetArtifactHash())
	relay.TakeProcessingInputUnavailable(req.GetArtifactHash())
	defer relay.TakeProcessingInputUnavailable(req.GetArtifactHash())
	defer relay.ForgetProcessingInputHeader(req.GetArtifactHash())
	processesJSON := strings.TrimSpace(req.GetProcessesJson())
	if processesJSON == "" {
		h.sendResult(send, req.GetJobId(), "failed", "processing job is missing processes_json", nil, "", 0)
		return
	}
	if err := setProcessingProcessOverride(streamName, processingSourceProbePolicy, req.GetJobId(), processingOverrideExpiry(req)); err != nil {
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("persist processing policy: %v", err), nil, "", 0)
		return
	}

	// Stage unsafe-wrapper sources to local disk before Mist tries to open
	// them. Mist's FLV input is fopen-only and the AV input only auto-matches
	// local paths, so .avi/.flv/.m4v inputs cannot stream via HTTP/relay —
	// they must materialize locally first. Safe wrappers skip this branch:
	// Foghorn's resolveProcessSource returns a Helmsman relay URL and Mist
	// reads via HTTP::URIReader.
	sourceURL := strings.TrimSpace(req.GetSourceUrl())
	if sourceURL == "" {
		sourceURL = h.buildLocalProcessingSourceURL(req)
	}
	var stagedSourcePath string
	defer func() {
		cleanupProcessingStagePath(log, stagedSourcePath)
	}()
	if sourceURL != "" && req.GetSourceUrl() == "" {
		setProcessingSourceOverride(streamName, sourceURL)
		log.WithField("source_url", sourceURL).Info("Registered local processing source override")
	} else if sourceURL == "" {
		// A VOD import carries no job source: Mist's STREAM_SOURCE gets the relay
		// URL from Foghorn, and the relay fetches the import's source.
		log.Info("Processing job has no source URL; Mist resolves its source through STREAM_SOURCE")
	}

	if ext := unsafeWrapperExt(req.GetSourceUrl()); ext != "" && !hasCachedProcessingProbe(req) {
		path, err := h.stageUnsafeWrapper(log, req, ext)
		if err != nil {
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(err), fmt.Sprintf("unsafe-wrapper stage failed: %v", err), processingReadinessFailureOutputs(err), "", 0)
			return
		}
		stagedSourcePath = path
		log.WithField("staged_path", path).Info("Staged unsafe-wrapper source locally")
	}

	// For segmented (HLS) sources, rewrite manifest with presigned segment URLs
	var hlsManifestPath string
	if isHLSSource(req.GetSourceUrl(), req.GetParams()) {
		var err error
		hlsManifestPath, err = h.rewriteHLSManifest(log, req)
		if err != nil {
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(err), fmt.Sprintf("HLS manifest rewrite failed: %v", err), processingReadinessFailureOutputs(err), "", 0)
			return
		}
		log.WithField("local_manifest", hlsManifestPath).Info("Rewrote HLS manifest for processing")
		defer func() {
			cleanupProcessingStagePath(log, hlsManifestPath)
		}()
	}

	// Register terminal listeners before activating the stream. The PUSH_END
	// channel was installed atomically with the reservation above.
	recordingEndCh := registerProcessingRecordingEndListener(streamName)

	defer func() {
		unregisterProcessingRecordingEndListener(streamName)
	}()

	// Register PROCESS_EXIT routing before starting the push so an immediate boot
	// failure cannot race past the listener setup.
	processExitCh := RegisterProcessExitListener(streamName)
	defer UnregisterProcessExitListener(streamName)
	processAVCh := RegisterProcessAVSegmentCompleteListener(streamName)
	defer UnregisterProcessAVSegmentCompleteListener(streamName)
	livepeerSegmentCh := RegisterLivepeerSegmentCompleteListener(streamName)
	defer UnregisterLivepeerSegmentCompleteListener(streamName)
	processReplaceCh := RegisterProcessReplaceListener(streamName)
	defer UnregisterProcessReplaceListener(streamName)
	registerProcessingSourceFailureListener(streamName)
	defer unregisterProcessingSourceFailureListener(streamName)

	mistClient := mist.NewClient(h.logger, appconfig.MistClient())
	if h.mistServerURL != "" {
		mistClient.BaseURL = h.mistServerURL
	}

	// MKV is the processing output container MistServer can push and
	// re-ingest across the codec set we use. VOD and upload processing
	// land in vod/. outputPath is the attempt's staged recording: every
	// failure below removes only it, and a validated recording is renamed
	// over the served path (processingOutput).
	output, outputErr := h.prepareProcessingOutput(log, req, false)
	if outputErr != nil {
		log.WithError(outputErr).Error("Failed to prepare processing output")
		h.sendResult(send, req.GetJobId(), "failed", outputErr.Error(), nil, "", 0)
		return
	}
	outputDir, outputPath := output.servedDir, output.staged
	defer cleanupProcessingStagePath(log, output.staged)
	deletionCtx, releaseDeletionFence := nodeArtifactDeletions.trackWork(context.Background(), req.GetArtifactHash())
	defer releaseDeletionFence()

	stopMemoryObservation := observeProcessingMemory(streamName)
	defer stopMemoryObservation()
	defer h.finishProcessingMemory(log, mistClient, streamName, req.GetJobId())
	admittedProcesses, admissionSource, memoryErr := h.prepareProcessingMemory(log, mistClient, req, streamName, outputPath, processesJSON, processExitCh, send)
	if memoryErr != nil {
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), processingMemoryFailureStatus(memoryErr), fmt.Sprintf("processing memory admission: %v", memoryErr), processingMemoryFailureOutputs(memoryErr), "", 0)
		return
	}
	if ext := unsafeWrapperExt(req.GetSourceUrl()); ext != "" && stagedSourcePath == "" {
		stagedSourcePath, memoryErr = h.stageUnsafeWrapper(log, req, ext)
		if memoryErr != nil {
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(memoryErr), fmt.Sprintf("source staging: %v", memoryErr), processingReadinessFailureOutputs(memoryErr), "", 0)
			return
		}
	}

	processesJSON = admittedProcesses

	fallbackAttempted := false
	hasLivepeer := mist.HasLivepeerProcesses(processesJSON)
	ignoredProcessExitBootCounts := map[string]int{}
	activePushID := 0
	effectiveProcessesJSON := processesJSON

	// adoptLocalProcessingPolicy makes the local MistProcAV ladder the job's
	// process policy: the persisted STREAM_PROCESS override (so a buffer reboot
	// keeps it), Foghorn's cached config, and the readiness expectations.
	adoptLocalProcessingPolicy := func() bool {
		// Without an observed track list no rung counts as retained, which
		// over-reserves rather than under-reserves.
		var admissionTracks []mist.TrackInfo
		if data, err := h.getActiveProcessingStreamData(mistClient, streamName); err == nil {
			observedOutputs := inspectProcessingActiveStream(data).outputs
			observed, _ := sourceFromReadinessOutputs(observedOutputs)
			if observed.Width > 0 && observed.Height > 0 {
				admissionSource = observed
				admissionTracks = readinessVideoTracks(observedOutputs)
			}
		}
		localConfig, err := mist.EnsureRotatedSourceRendition(mist.ReplaceLivepeerWithLocal(effectiveProcessesJSON), admissionSource)
		if err != nil {
			h.sendResult(send, req.GetJobId(), "failed", err.Error(), nil, "", 0)
			return false
		}
		admitted, err := h.admitLocalProcessingFallback(log, mistClient, req, streamName, outputPath, activePushID, localConfig, admissionSource, admissionTracks, send)
		if err != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), processingMemoryFailureStatus(err), fmt.Sprintf("fallback memory admission: %v", err), processingMemoryFailureOutputs(err), "", 0)
			return false
		}
		effectiveProcessesJSON = admitted
		return true
	}

	outputs, sourceDurationMs, waitErr := h.waitForProcessingStreamReady(context.Background(), log, mistClient, req, streamName, effectiveProcessesJSON, processExitCh, processAVCh, livepeerSegmentCh, ignoredProcessExitBootCounts)
	if waitErr != nil {
		var livepeerBootErr *livepeerReadinessFallbackError
		if errors.As(waitErr, &livepeerBootErr) && !fallbackAttempted {
			ignoreProcessExitThrough(ignoredProcessExitBootCounts, livepeerBootErr.evt.ProcessType, livepeerBootErr.evt.BootCount)
			if !adoptLocalProcessingPolicy() {
				return
			}
			ignoreProcessExitThrough(ignoredProcessExitBootCounts, "Livepeer", 0)
			drainRetiredProcessEvents(processExitCh, processAVCh, processReplaceCh)
			clearProcessingResourceFailures(streamName)
			var replaced bool
			doneCh, replaced = replacePendingJobChannel(streamName, req.GetJobId())
			if !replaced {
				h.sendResult(send, req.GetJobId(), "failed", "processing reservation lost during fallback", nil, "", 0)
				return
			}
			recordingEndCh = registerProcessingRecordingEndListener(streamName)
			outputs, sourceDurationMs, waitErr = h.waitForProcessingStreamReady(context.Background(), log, mistClient, req, streamName, effectiveProcessesJSON, processExitCh, processAVCh, livepeerSegmentCh, ignoredProcessExitBootCounts)
			if waitErr != nil {
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(waitErr), fmt.Sprintf("livepeer fallback readiness: %v", waitErr), processingReadinessFailureOutputs(waitErr), "", 0)
				return
			}
			fallbackAttempted = true
			hasLivepeer = false
		} else {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(waitErr), waitErr.Error(), processingReadinessFailureOutputs(waitErr), "", 0)
			return
		}
	}
	// A rotated source below every rung needs one source-size render before
	// the recording starts; otherwise protocols without orientation stay sideways.
	source, _ := sourceFromReadinessOutputs(outputs)
	uprightConfig, uprightErr := mist.EnsureRotatedSourceRendition(effectiveProcessesJSON, source)
	if uprightErr != nil {
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", uprightErr.Error(), nil, "", 0)
		return
	}
	if uprightConfig != effectiveProcessesJSON {
		admitted, err := h.admitProcessingPolicy(log, req, streamName, uprightConfig, source, readinessVideoTracks(outputs), send)
		if err != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), processingMemoryFailureStatus(err), fmt.Sprintf("rotation memory admission: %v", err), processingMemoryFailureOutputs(err), "", 0)
			return
		}
		effectiveProcessesJSON = admitted
		if err := h.restartProcessingStreamForLocalFallback(log, mistClient, streamName, outputPath, 0); err != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("restart rotation render: %v", err), nil, "", 0)
			return
		}
		drainRetiredProcessEvents(processExitCh, processAVCh, processReplaceCh)
		clearProcessingResourceFailures(streamName)
		priorDuration := sourceDurationMs
		outputs, sourceDurationMs, waitErr = h.waitForProcessingStreamReady(context.Background(), log, mistClient, req, streamName, effectiveProcessesJSON, processExitCh, processAVCh, livepeerSegmentCh, ignoredProcessExitBootCounts)
		sourceDurationMs = max(priorDuration, sourceDurationMs)
		if waitErr != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(waitErr), fmt.Sprintf("rotation readiness: %v", waitErr), processingReadinessFailureOutputs(waitErr), "", 0)
			return
		}
	}
	sourceStartMs := float64(0)
	if first, err := strconv.ParseFloat(outputs["source_first_ms"], 64); err == nil {
		sourceStartMs = first
	}
	sourceEndMs := processingSourceEndMs(req.GetArtifactHash(), sourceStartMs, sourceStartMs+float64(sourceDurationMs))
	sourceDurationMs = processingSourceDurationMs(req.GetArtifactHash(), sourceDurationMs)
	sampleSourceEnd := func() {
		if data, err := h.getActiveProcessingStreamData(mistClient, streamName); err == nil {
			if first, ok := mapInt64(data, "firstms"); ok {
				sourceStartMs = float64(first)
			}
			if end, ok := mapInt64(data, "lastms"); ok {
				sourceEndMs = max(sourceEndMs, float64(end))
			}
		}
		sourceDurationMs = processingSourceDurationMs(req.GetArtifactHash(), sourceDurationMs)
		sourceEndMs = processingSourceEndMs(req.GetArtifactHash(), sourceStartMs, sourceEndMs)
	}
	h.sendSourceStaged(send, req.GetJobId(), sourceDurationMs, stagedProcessingSourceSize(req.GetArtifactHash(), stagedSourcePath))

	// Unix-seconds start of the current push attempt. RECORDING_END is keyed only
	// by stream name and carries no push/generation id, so after a fallback
	// restart a delayed event from the retired push can land in the new channel;
	// it is rejected by comparing its TimeStarted against this.
	currentPushStartedAt := time.Now().Unix()
	var pushErr error
	var pushTargetURI string
	activePushID, pushTargetURI, pushErr = h.startProcessingPush(log, mistClient, req, outputDir, streamName, outputPath, h.processingRecordingSelector(log, mistClient, streamName, effectiveProcessesJSON, outputs))
	if pushErr != nil {
		h.sendResult(send, req.GetJobId(), "failed", pushErr.Error(), nil, "", 0)
		return
	}

	// Single select loop: terminal triggers, process state, progress, and timeouts.
	// 5s cadence matches the recorder's push status refresh and feeds the
	// throughput sampler; push_list is controller-API-only (no stream wake, no
	// viewer count).
	progressTicker := time.NewTicker(5 * time.Second)
	defer progressTicker.Stop()
	absoluteRemaining := 4 * time.Hour
	if req.GetDeadlineUnixMs() > 0 {
		absoluteRemaining = max(time.Duration(0), time.Until(time.UnixMilli(req.GetDeadlineUnixMs())))
	}
	absoluteDeadline := time.Now().Add(absoluteRemaining)
	absoluteTimeout := time.After(absoluteRemaining)

	stallWatch := newRecorderStallWatch(time.Now())
	renditions := &renditionProgressWatch{}
	var recordingEnd *ProcessingRecordingEndEvent
	pushStartWallMs := time.Now().UnixMilli()
	speedSampler := &processingSpeedSampler{}
	var awaitRecordingEnd recordingEndWait
	defer awaitRecordingEnd.stop()

	// restartWithLocalFallback swaps Livepeer for local MistProcAV and restarts
	// the push, returning false only after it has already reported a terminal
	// failure (caller must return). Consolidates the Livepeer→local recovery
	// shared by the unrecoverable-exit, stall, and incomplete-rendition paths.
	// ignoreType/ignoreBoot retire stale PROCESS_EXIT events from the old push.
	restartWithLocalFallback := func(ignoreType string, ignoreBoot int) bool {
		ignoreProcessExitThrough(ignoredProcessExitBootCounts, ignoreType, ignoreBoot)
		// No Livepeer process runs after the restart; any later Livepeer exit
		// belongs to the retired generation.
		ignoreProcessExitThrough(ignoredProcessExitBootCounts, "Livepeer", 0)
		if !adoptLocalProcessingPolicy() {
			return false
		}

		drainRetiredProcessEvents(processExitCh, processAVCh, processReplaceCh)
		clearProcessingResourceFailures(streamName)
		// Fresh doneCh so a PUSH_END from the retired push can't satisfy the
		// restarted push's completion check.
		var replaced bool
		doneCh, replaced = replacePendingJobChannel(streamName, req.GetJobId())
		if !replaced {
			h.sendResult(send, req.GetJobId(), "failed", "processing reservation lost during fallback", nil, "", 0)
			return false
		}
		recordingEndCh = registerProcessingRecordingEndListener(streamName)
		// Discard any RECORDING_END captured from the retired push; the
		// restarted push produces a fresh one. Without this the post-loop
		// validation would run against the old push's bytes/duration/path.
		recordingEnd = nil
		awaitRecordingEnd.stop()
		var waitErr error
		priorDuration := sourceDurationMs
		outputs, sourceDurationMs, waitErr = h.waitForProcessingStreamReady(context.Background(), log, mistClient, req, streamName, effectiveProcessesJSON, processExitCh, processAVCh, livepeerSegmentCh, ignoredProcessExitBootCounts)
		if waitErr != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(waitErr), fmt.Sprintf("livepeer fallback readiness: %v", waitErr), processingReadinessFailureOutputs(waitErr), "", 0)
			return false
		}
		// The restarted stream lists only what it has played again; the
		// source is as long as the previous generation found it.
		sourceEndMs = processingSourceEndMs(req.GetArtifactHash(), sourceStartMs, max(sourceEndMs, sourceStartMs+float64(sourceDurationMs)))
		sourceDurationMs = processingSourceDurationMs(req.GetArtifactHash(), max(priorDuration, sourceDurationMs))
		currentPushStartedAt = time.Now().Unix()
		activePushID, pushTargetURI, pushErr = h.startProcessingPush(log, mistClient, req, outputDir, streamName, outputPath, h.processingRecordingSelector(log, mistClient, streamName, effectiveProcessesJSON, outputs))
		if pushErr != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("livepeer fallback restart: %v", pushErr), nil, "", 0)
			return false
		}
		stallWatch = newRecorderStallWatch(time.Now())
		renditions = &renditionProgressWatch{}
		fallbackAttempted = true
		hasLivepeer = false
		h.sendProgress(send, req.GetJobId(), 0, 0, sourceDurationMs)
		return true
	}

	recordingEndIsStale := func(evt ProcessingRecordingEndEvent) bool {
		return recordingEndPredatesPush(evt.TimeStarted, currentPushStartedAt)
	}
	terminalSignalsReady := func() (ready bool, terminalFailure bool) {
		if err := processingResourceFailure(streamName, ignoredProcessExitBootCounts); err != nil {
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), processingResultRetryable, err.Error(), processingReadinessFailureOutputs(err), "", 0)
			return false, true
		}
		if recordingEnd == nil {
			return false, false
		}
		sampleSourceEnd()
		srcInfo, _ := sourceFromReadinessOutputs(outputs)
		// A local transcode reads the same source, so it is no way out of a
		// source that stopped delivering; the checks after the loop report that.
		if hasLivepeer && !fallbackAttempted && !relay.ProcessingInputFailing(req.GetArtifactHash()) &&
			!renditionsComplete(log, effectiveProcessesJSON, recordingEnd.Tracks, srcInfo, sourceEndMs, sourceStartMs, recordingEnd.MediaDurationMs) {
			h.logProcessingTrackDivergence(log, mistClient, streamName, recordingEnd.Tracks)
			log.Warn("Livepeer produced an incomplete rendition set, falling back to local MistProcAV before publish")
			if !restartWithLocalFallback("Livepeer", 0) {
				return false, true
			}
			return false, false
		}
		return true, false
	}
	acceptRecordingEnd := func(recEnd ProcessingRecordingEndEvent) recordingEndOutcome {
		if recordingEndIsStale(recEnd) {
			log.WithFields(logging.Fields{
				"time_started":    recEnd.TimeStarted,
				"push_started_at": currentPushStartedAt,
				"file_path":       recEnd.FilePath,
			}).Warn("Ignoring stale RECORDING_END from a retired push")
			return recordingEndIgnored
		}
		recordingEnd = &recEnd
		log.WithFields(logging.Fields{
			"bytes":             recEnd.BytesWritten,
			"media_duration_ms": recEnd.MediaDurationMs,
			"file_path":         recEnd.FilePath,
			"exit_reason":       recEnd.ExitReason,
		}).Info("Processing RECORDING_END received")
		if pushEnd, failed := awaitRecordingEnd.failedPush(); failed {
			h.reportFailedPushWithRecording(log, mistClient, send, req.GetJobId(), streamName, outputPath, pushEnd, recEnd)
			return recordingEndReported
		}
		awaitRecordingEnd.stop()
		if ready, failed := terminalSignalsReady(); failed {
			return recordingEndReported
		} else if !ready {
			return recordingEndPending
		}
		return recordingEndComplete
	}

loop:
	for {
		select {
		case pushEnd := <-doneCh:
			if ignoreRetiredPushEnd(log, pushEnd, activePushID) {
				continue loop
			}
			if recordingEnd == nil {
				awaitRecordingEnd.start(log, pushEnd)
				continue loop
			}
			if !processingPushSucceeded(pushEnd) {
				h.reportFailedPushWithRecording(log, mistClient, send, req.GetJobId(), streamName, outputPath, pushEnd, *recordingEnd)
				return
			}
			log.Info("Processing PUSH_END received")
			if ready, failed := terminalSignalsReady(); failed {
				return
			} else if !ready {
				continue loop
			}
			break loop
		case <-awaitRecordingEnd.expired():
			// select picks at random among ready cases, so the window can close
			// with the recording's RECORDING_END already delivered; that report
			// is the recording's end, not a vanished output.
			for {
				select {
				case recEnd := <-recordingEndCh:
					switch acceptRecordingEnd(recEnd) {
					case recordingEndIgnored:
						continue
					case recordingEndPending:
						continue loop
					case recordingEndComplete:
						break loop
					default:
						return
					}
				default:
					h.reportRecordingOutputVanished(log, mistClient, send, req.GetJobId(), streamName, outputPath, *awaitRecordingEnd.pushEnd)
					return
				}
			}
		case recEnd := <-recordingEndCh:
			switch acceptRecordingEnd(recEnd) {
			case recordingEndIgnored, recordingEndPending:
				continue loop
			case recordingEndComplete:
				break loop
			default:
				return
			}

		case evt := <-processExitCh:
			evtFields := processExitFields(evt)
			if shouldIgnoreProcessExit(evt, ignoredProcessExitBootCounts) {
				log.WithFields(evtFields).Debug("Ignoring stale process exit from retired generation")
				continue
			}

			if evt.ProcessType == "Livepeer" {
				decision := livepeerExitFallbackDecision(evt)
				if fallbackAttempted {
					decision = livepeerFallbackNone
				}
				logLivepeerProcessingExit(log, evt, decision, "push")
				switch decision {
				case livepeerFallbackRestart:
					if !restartWithLocalFallback(evt.ProcessType, evt.BootCount) {
						return
					}
				}
				continue loop
			}

			switch {
			case retryableProcessingExit(evt):
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				h.sendResult(send, req.GetJobId(), processingResultRetryable, processingExitError(evt).Error(), processingReadinessFailureOutputs(processingExitError(evt)), "", 0)
				return
			case criticalProcessFailed(evt):
				log.WithFields(evtFields).Error("Critical process failed and will not be restarted")
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				processErr := fmt.Errorf("%s process failed: %s", evt.ProcessType, evt.Reason)
				if h.reportSourceStall(log, mistClient, send, req.GetJobId(), streamName, processErr) {
					return
				}
				h.sendResult(send, req.GetJobId(), "failed", processErr.Error(), nil, "", 0)
				return

			case evt.Status == "unrecoverable":
				// Non-critical: Thumbs, audio AV (codec=opus/aac with track_select=video=none)
				log.WithFields(evtFields).Warn("Non-critical process failed, continuing")

			case evt.Status == "retrying":
				log.WithFields(evtFields).Info("Process retrying (MistServer handling restart)")

			case evt.Status == "clean":
				log.WithField("process", evt.ProcessType).Info("Process exited cleanly")

			default:
				// Includes "stopped": the Mist supervisor deliberately retired the
				// process and the event reason names the guard that did it.
				log.WithFields(evtFields).Warn("Process exit event")
			}

		case evt := <-processReplaceCh:
			if hasLivepeer && !fallbackAttempted && evt.ProcessType == "Livepeer" {
				if !restartWithLocalFallback("Livepeer", 0) {
					return
				}
			}
		case evt := <-processAVCh:
			renditions.observe(time.Now(), evt)
		case <-progressTicker.C:
			sampleSourceEnd()
			recorder, stalledFor := stallWatch.observe(time.Now(), sampleProcessingRecorderProgress(mistClient, streamName, pushTargetURI, activePushID, outputPath))
			currentMs := recorder.mediaMs
			speedSampler.observe(time.Now().UnixMilli(), currentMs)

			var progressPct int32
			if sourceDurationMs > 0 && currentMs > 0 {
				progressPct = int32(currentMs * 100 / sourceDurationMs)
				if progressPct > 100 {
					progressPct = 100
				}
			}

			h.sendProgress(send, req.GetJobId(), progressPct, currentMs, sourceDurationMs)

			if awaitRecordingEnd.active() {
				continue loop
			}
			stalled, tooSlow := processingStallVerdict(time.Now(), stalledFor, renditions, sourceEndMs, absoluteDeadline)
			if tooSlow != nil {
				log.WithFields(recorderProgressFields(recorder)).WithError(tooSlow).Warn("Processing cannot finish before its deadline")
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				h.sendResult(send, req.GetJobId(), "failed", tooSlow.Error(), nil, "", 0)
				return
			}
			if stalled {
				stallFields := recorderProgressFields(recorder)
				stallFields["progress_pct"] = progressPct
				if hasLivepeer && !fallbackAttempted && !relay.ProcessingInputFailing(req.GetArtifactHash()) {
					log.WithFields(stallFields).Warn("Livepeer stalled, falling back to local MistProcAV")
					if !restartWithLocalFallback("Livepeer", 0) {
						return
					}
					continue loop
				}
				log.WithFields(stallFields).Warn("Processing stalled")
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				stallErr := processingStallFailure(req.GetArtifactHash(), progressPct, renditions.describe())
				h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(stallErr), stallErr.Error(), processingReadinessFailureOutputs(stallErr), "", 0)
				return
			}

		case <-absoluteTimeout:
			log.Warn("Processing absolute timeout exceeded")
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), "failed", "upload processing timed out at its absolute deadline", nil, "", 0)
			return
		}
	}

	// Source bytes storage never delivered mean Mist did not read the whole
	// source, however it ended the recording: its input and processes take a
	// silent source for its end and finish cleanly with the media they had.
	// The note is taken before cleanup: stopping the stream closes Mist's
	// reads, and a write they cut short could otherwise end the note first.
	if reason, failing := relay.TakeProcessingInputFailure(req.GetArtifactHash()); failing {
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		incomplete := errors.New("recording ended before storage delivered the whole source")
		h.sendSourceStall(log, mistClient, send, req.GetJobId(), streamName, &processingSourceStallError{boot: incomplete, sourceRead: reason})
		return
	}

	if recordingEnd != nil {
		if err := validateProcessingRecordingEnd(*recordingEnd, outputPath); err != nil {
			log.WithError(err).WithFields(logging.Fields{
				"bytes":             recordingEnd.BytesWritten,
				"media_duration_ms": recordingEnd.MediaDurationMs,
				"file_path":         recordingEnd.FilePath,
				"exit_reason":       recordingEnd.ExitReason,
				"human_reason":      recordingEnd.HumanExitReason,
			}).Error("Processing recording validation failed")
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			if h.reportSourceStall(log, mistClient, send, req.GetJobId(), streamName, fmt.Errorf("recording validation failed: %w", err)) {
				return
			}
			status := failedRecordingStatus(log, mistClient, streamName, *recordingEnd)
			h.sendResult(send, req.GetJobId(), status, fmt.Sprintf("recording validation failed: %v", err), nil, "", 0)
			return
		}
		// Every recorded rendition must cover the source it was made from,
		// whichever path (Livepeer, fallback, local AV) produced it, and the
		// recording must cover the source: the longer of what the processing
		// stream played and the length the source's header states.
		sourceDurationMs = processingSourceDurationMs(req.GetArtifactHash(), sourceDurationMs)
		if err := vodOutputError(*recordingEnd, outputs, sourceDurationMs); err != nil {
			h.logProcessingTrackDivergence(log, mistClient, streamName, recordingEnd.Tracks)
			log.WithError(err).Error("Processed output does not hold the source; refusing to publish")
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			if h.reportSourceStall(log, mistClient, send, req.GetJobId(), streamName, err) {
				return
			}
			if !waitProcessingStreamStopped(mistClient, streamName, processingStreamStopTimeout) {
				log.Warn("Processing stream still active after cleanup; the retry may attach to it")
			}
			h.sendResult(send, req.GetJobId(), processingResultRetryable, err.Error(), nil, "", 0)
			return
		}
	}

	if !recordedBrowserAudioComplete(effectiveProcessesJSON, outputs, recordingEnd.FullTracks) {
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", "output browser audio incomplete: required AAC missing", nil, "", 0)
		return
	}

	outputSizeBytes, err := waitForProcessingOutput(outputPath, 5*time.Second)
	if err != nil {
		log.WithError(err).Error("Processed output validation failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("output validation failed: %v", err), nil, "", 0)
		return
	}

	// One final gate covers local AV, Livepeer and replacement output. The
	// controller lists the masked source, while RECORDING_END lists only outputs.
	sampleSourceEnd()
	srcInfo, _ := sourceFromReadinessOutputs(outputs)
	if err := processingResourceFailure(streamName, ignoredProcessExitBootCounts); err != nil {
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), processingResultRetryable, err.Error(), processingReadinessFailureOutputs(err), "", 0)
		return
	}
	if !renditionsComplete(log, effectiveProcessesJSON, recordingEnd.Tracks, srcInfo, sourceEndMs, sourceStartMs, recordingEnd.MediaDurationMs) {
		h.logProcessingTrackDivergence(log, mistClient, streamName, recordingEnd.Tracks)
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		incomplete := errors.New("output renditions incomplete")
		if h.reportSourceStall(log, mistClient, send, req.GetJobId(), streamName, incomplete) {
			return
		}
		h.sendResult(send, req.GetJobId(), "failed", incomplete.Error(), nil, "", 0)
		return
	}

	vodStreamName := strings.TrimSpace(req.GetOutputRuntimeName())
	if err := publishProcessedOutput(deletionCtx, outputPath, output.served, stopServedVODInput(log, mistClient, vodStreamName)); err != nil {
		log.WithError(err).Error("Publishing the processed output failed; the served version is unchanged")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("publish processed output: %v", err), nil, "", 0)
		return
	}
	h.sendProgress(send, req.GetJobId(), 100, sourceDurationMs, sourceDurationMs)

	if vodStreamName == "" {
		log.Warn("ProcessingJobRequest missing output_runtime_name; skipping DTSH generation (will be generated on first playback)")
	} else {
		err := withLocalVODSource(vodStreamName, output.served, func() error {
			return GenerateDTSHForPath(h.mistServerURL, vodStreamName, output.served+".dtsh", log)
		})
		if err != nil {
			log.WithError(err).Warn("DTSH generation failed (will be generated on first playback)")
		}
	}

	// Send result with output path so Foghorn can register the artifact
	// in the warm cache immediately. DTSH generation above uses a temporary
	// local source override, so playback cannot win the publish-vs-sidecar
	// race for freshly-created clips.
	outputs, speedFields := processingSpeedTelemetry(outputs, recordingEnd, speedSampler, pushStartWallMs)
	log.WithFields(speedFields).Info("Processing completed")
	// The loop ends only with a validated RECORDING_END, so its tracks are
	// authoritative (present=true) and its measured duration is the catalog
	// duration.
	h.sendCompletedResult(send, req.GetJobId(), outputs, output.served, outputSizeBytes, recordingEnd.MediaDurationMs, recordingEnd.FullTracks, true)
	log.Info("Processing job result ready; it is published after cleanup")

	// Trigger storage check so the .mkv + .dtsh freeze to S3 promptly
	TriggerStorageCheck()
}

// startProcessingPush runs admission for the processing output and starts
// the Mist push. Called for the initial push and for every fallback
// restart (Livepeer→local-MistProcAV swap, stall recovery) so disk
// pressure that developed during the first attempt — DVR recordings
// rolling forward, parallel processing jobs — gets reconciled before
// each restart instead of failing late with ENOSPC.
//
// videoSelector picks the recorded video tracks ("all", or the selector of
// processingRecordingVideoSelector). Returns the push id and its target URI,
// and an error that is safe to surface to the caller's sendResult "failed"
// path; admission rejection and push failure are both fatal to the job.
func (h *ProcessingJobHandler) startProcessingPush(log *logrus.Entry, mistClient *mist.Client, req *ipcpb.ProcessingJobRequest, vodDir, streamName, outputPath, videoSelector string) (int, string, error) {
	targetURI := processingMuxTargetURIWithVideo(outputPath, videoSelector)
	if sm := GetStorageManager(); sm != nil {
		var estSize uint64
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if hint, ok := headContentLength(ctx, http.DefaultClient, req.GetSourceUrl()); ok {
			estSize = hint
		}
		cancel()
		decision, decErr := sm.Decide(context.Background(), vodDir, admission.IntentProcessingOutput, estSize)
		if decErr != nil || decision == admission.CacheReject {
			log.WithError(decErr).WithField("est_size", estSize).Error("Processing output admission rejected")
			return 0, targetURI, fmt.Errorf("admission rejected: %w", decErr)
		}
	}
	if err := mistClient.PushStart(streamName, targetURI); err != nil {
		log.WithError(err).Error("Failed to start push")
		return 0, targetURI, fmt.Errorf("push_start failed: %w", err)
	}
	pushID := findProcessingPushID(log, mistClient, streamName, targetURI)
	log.WithFields(logrus.Fields{
		"output_path": outputPath,
		"target_uri":  targetURI,
		"push_id":     pushID,
	}).Info("Started push for processing stream")
	return pushID, targetURI, nil
}

// processingRecordingSelector reads the processing stream's video tracks and
// returns the stored VOD's video selector. When the tracks cannot be read it
// records every track; the processes' own masks still apply then.
func (h *ProcessingJobHandler) processingRecordingSelector(log *logrus.Entry, mistClient *mist.Client, streamName, processesJSON string, outputs map[string]string) string {
	streamData, err := h.getActiveProcessingStreamData(mistClient, streamName)
	if err != nil {
		log.WithError(err).Warn("Recording selector: could not inspect tracks before push; recording every video track")
		return "all"
	}
	presence := inspectProcessingActiveStream(streamData)
	source, _ := sourceFromReadinessOutputs(outputs)
	return processingRecordingVideoSelector(log, processesJSON, presence.videoTracks, source)
}

func findProcessingPushID(log *logrus.Entry, mistClient processingPushLister, streamName, targetURI string) int {
	deadline := time.Now().Add(processingPushIDLookupTimeout)
	for {
		pushes, err := mistClient.PushList()
		if err != nil {
			log.WithError(err).Warn("Failed to list pushes after push_start")
		} else {
			for _, p := range pushes {
				if p.StreamName == streamName && (p.TargetURI == targetURI || p.ActualURI == targetURI) {
					return p.ID
				}
			}
		}
		if time.Now().After(deadline) {
			log.WithFields(logrus.Fields{
				"stream":     streamName,
				"target_uri": targetURI,
			}).Warn("Could not recover processing push id after push_start; fallback teardown will match by stream")
			return 0
		}
		time.Sleep(processingPushIDLookupPollInterval)
	}
}

type processingTrackRequirements struct {
	requiredAudioCodecs map[string]bool
	requiredVideoCodecs map[string]bool
	expectedAudioCodecs map[string]bool
	expectedVideoCodecs map[string]bool
	expectThumbs        bool
	requireThumbs       bool
}

type processingTrackPresence struct {
	audioCodecs map[string]bool
	videoCodecs map[string]bool
	metaCodecs  map[string]bool
	videoTracks []processingMetaVideoTrack
	outputs     map[string]string
	sourceMedia bool
}

// waitForProcessingStreamReady boots the processing+ wildcard stream and waits
// until Mist has exposed source media. The file-output path owns the
// process-output wait before writing the recording header; holding the push here
// lets short VOD inputs reach EOF and tear down before any file output exists.
func (h *ProcessingJobHandler) waitForProcessingStreamReady(ctx context.Context, log *logrus.Entry, mistClient *mist.Client, req *ipcpb.ProcessingJobRequest, streamName string, processesJSON string, processExitCh <-chan ProcessExitEvent, processAVCh <-chan ProcessAVSegmentCompleteEvent, livepeerSegmentCh <-chan LivepeerSegmentCompleteEvent, ignoredProcessExitBootCounts map[string]int) (map[string]string, int64, error) {
	requirements := expectedProcessingTracks(processesJSON)
	if req.GetDeadlineUnixMs() > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.UnixMilli(req.GetDeadlineUnixMs()))
		defer cancel()
	}
	deadline := time.Now().Add(processingReadinessWindow)
	var lastPresence processingTrackPresence
	var lastErr error
	bootTicker := time.NewTicker(500 * time.Millisecond)
	defer bootTicker.Stop()
	// Tracks whether the last active_streams check saw the stream. The boot
	// request (a /json_ fetch) counts as a Mist viewer and wakes idle
	// streams, so it must only fire while the stream is actually down;
	// readiness polling itself is controller-API-only.
	streamActive := false
	var lastBoot time.Time

	for {
		if err := processingResourceFailure(streamName, ignoredProcessExitBootCounts); err != nil {
			return nil, 0, err
		}
		if failure, ok := takeProcessingSourceFailure(streamName); ok {
			return nil, 0, &processingSourceUnavailableError{message: failure}
		}
		// The relay's shared size probe heard the source refuse after Mist's
		// reads had given up, so no STREAM_SOURCE probe saw the answer.
		if status, ok := relay.TakeProcessingInputUnavailable(req.GetArtifactHash()); ok {
			return nil, 0, &processingSourceUnavailableError{message: fmt.Sprintf("source unavailable: %s", status)}
		}
		if evt, ok := nextProcessExitEvent(processExitCh, ignoredProcessExitBootCounts); ok {
			evtFields := processExitFields(evt)
			if evt.ProcessType == "Livepeer" {
				decision := livepeerExitFallbackDecision(evt)
				logLivepeerProcessingExit(log, evt, decision, "readiness")
				if decision != livepeerFallbackNone {
					return nil, 0, &livepeerReadinessFallbackError{evt: evt}
				}
				continue
			}
			switch {
			case retryableProcessingExit(evt):
				return nil, 0, processingExitError(evt)
			case criticalProcessFailed(evt):
				log.WithFields(evtFields).Error("Critical process failed and will not be restarted while waiting for processing readiness")
				return nil, 0, fmt.Errorf("%s process failed during readiness: %s", evt.ProcessType, evt.Reason)
			case req.GetJobType() == mist.ProcessingJobTypeThumbnail && thumbsProcessGone(evt):
				log.WithFields(evtFields).Error("Thumbnail: Thumbs process exited for good while waiting for processing readiness")
				return nil, 0, thumbsProcessGoneError(evt)
			case evt.Status == "unrecoverable":
				log.WithFields(evtFields).Warn("Non-critical process failed while waiting for processing readiness")
			case evt.Status == "retrying":
				log.WithFields(evtFields).Info("Process retrying while waiting for processing readiness")
			case evt.Status == "clean":
				log.WithFields(evtFields).Info("Process exited cleanly while waiting for processing readiness")
			default:
				// Includes "stopped": deliberate Mist supervisor stop; the reason
				// names the guard that retired the process.
				log.WithFields(evtFields).Warn("Process exit event while waiting for processing readiness")
			}
		}
		for {
			evt, ok := nextProcessAVSegmentCompleteEvent(processAVCh)
			if !ok {
				break
			}
			if processAVVideoProgress(evt) {
				deadline = time.Now().Add(processingReadinessWindow)
			}
			if processAVFinalVideoReady(evt) {
				log.WithFields(logrus.Fields{
					"output_codec":  evt.OutputCodec,
					"output_width":  evt.OutputWidth,
					"output_height": evt.OutputHeight,
				}).Info("Local MistProcAV video output finalized during readiness")
			}
		}
		for {
			evt, ok := nextLivepeerSegmentCompleteEvent(livepeerSegmentCh)
			if !ok {
				break
			}
			if evt.RenditionCount > 0 {
				deadline = time.Now().Add(processingReadinessWindow)
				log.WithFields(logrus.Fields{
					"livepeer_session_id": evt.LivepeerSessionID,
					"segment_num":         evt.SegmentNumber,
					"rendition_count":     evt.RenditionCount,
					"turnaround_ms":       evt.TurnaroundMs,
					"speed_factor":        evt.SpeedFactor,
				}).Info("Livepeer segment output observed during readiness")
			}
		}

		// The stream is absent from active_streams while its input builds a
		// missing header, which can take minutes for a long chapter on a busy
		// node. Mist keeps one simulated-live source per stream: a boot
		// request during that build waits for the loading input instead of
		// starting a second one, so repeating the boot only re-asks.
		if !streamActive && (lastBoot.IsZero() || time.Since(lastBoot) >= processingBootRetryInterval) {
			lastBoot = time.Now()
			if err := h.bootMistStream(streamName); err != nil {
				lastErr = err
			}
		}

		streamData, err := h.getActiveProcessingStreamData(mistClient, streamName)
		if err != nil {
			lastErr = err
			streamActive = false
		} else {
			streamActive = true
			lastPresence = inspectProcessingActiveStream(streamData)
			if lastPresence.sourceMedia {
				log.WithFields(logrus.Fields{
					"audio_codecs": mapKeys(lastPresence.audioCodecs),
					"video_codecs": mapKeys(lastPresence.videoCodecs),
					"meta_codecs":  mapKeys(lastPresence.metaCodecs),
				}).Info("Processing source stream ready")
				return lastPresence.outputs, sourceDurationFromOutputs(lastPresence.outputs), nil
			}
		}

		if time.Now().After(deadline) {
			if lastErr != nil && len(lastPresence.outputs) == 0 {
				bootErr := fmt.Errorf("processing stream did not boot: %w", lastErr)
				// A source defect outranks a stall noted on an earlier read: no retry can get past it.
				if defect, ok := relay.TakeProcessingInputDefect(req.GetArtifactHash()); ok {
					return nil, 0, fmt.Errorf("%w (source unreadable: %s)", bootErr, defect)
				}
				return nil, 0, withSourceStall(req.GetArtifactHash(), bootErr)
			}
			if !processingRequiredTracksReady(lastPresence, requirements) {
				return nil, 0, withSourceStall(req.GetArtifactHash(), fmt.Errorf("processing stream missing required tracks: have audio=%v video=%v meta=%v want audio=%v video=%v thumbs=%t",
					mapKeys(lastPresence.audioCodecs), mapKeys(lastPresence.videoCodecs), mapKeys(lastPresence.metaCodecs),
					mapKeys(requirements.requiredAudioCodecs), mapKeys(requirements.requiredVideoCodecs), requirements.requireThumbs))
			}
			missing := missingProcessingTracks(lastPresence, requirements)
			outputs := cloneStringMap(lastPresence.outputs)
			if len(missing) > 0 {
				outputs["processing_degraded"] = "true"
				outputs["processing_missing_tracks"] = strings.Join(missing, ",")
			}
			log.WithFields(logrus.Fields{
				"audio_codecs":    mapKeys(lastPresence.audioCodecs),
				"video_codecs":    mapKeys(lastPresence.videoCodecs),
				"meta_codecs":     mapKeys(lastPresence.metaCodecs),
				"missing_tracks":  missing,
				"required_tracks": requiredTrackSummary(requirements),
			}).Warn("Processing stream proceeding with degraded enrichment")
			return outputs, sourceDurationFromOutputs(outputs), nil
		}

		select {
		case <-bootTicker.C:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
}

// processingSourceDurationMs is the source duration a processing attempt's
// output must cover: the longer of observedMs, what the realtime processing
// stream has played, and the span the source's header bounds every recording
// by (relay.ProcessingInputHeaderSpanMs), which the relay recorded when
// MistServer read or wrote the input's index. The stream
// lists only what it played, so a source that stopped delivering would
// otherwise look exactly as long as the media Mist got from it.
func processingSourceDurationMs(artifactHash string, observedMs int64) int64 {
	if span, ok := relay.ProcessingInputHeaderSpanMs(artifactHash); ok {
		return max(observedMs, span)
	}
	return observedMs
}

// processingSourceEndMs is the source end a processing attempt's video
// renditions must reach: the later of observedEndMs and sourceStartMs plus the
// video span of the source's header. Video renditions are held to the video
// span alone, since a source's audio may run past its video.
func processingSourceEndMs(artifactHash string, sourceStartMs, observedEndMs float64) float64 {
	if span, ok := relay.ProcessingInputHeaderVideoSpanMs(artifactHash); ok {
		return max(observedEndMs, sourceStartMs+float64(span))
	}
	return observedEndMs
}

func sourceDurationFromOutputs(outputs map[string]string) int64 {
	if durStr, ok := outputs["duration_ms"]; ok {
		if dur, err := strconv.ParseInt(durStr, 10, 64); err == nil && dur > 0 {
			return dur
		}
	}
	return 0
}

func (h *ProcessingJobHandler) bootMistStream(streamName string) error {
	if h.mistServerURL == "" {
		return fmt.Errorf("MISTSERVER_URL not configured")
	}
	url := mistJSONURL(h.mistServerURL, streamName, "metaeverywhere=1&inclzero=1")
	ctx, cancel := context.WithTimeout(context.Background(), processingBootRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return nil
}

// mistJSONURL is Helmsman's own stream info request of its Mist. It carries
// the read marker, so Foghorn admits it without a viewer's credential.
func mistJSONURL(mistServerURL, streamName, rawQuery string) string {
	return strings.TrimRight(deriveProcessingMistHTTPBase(mistServerURL), "/") + "/json_" + streamName + ".js?" + withSidecarReadMarker(rawQuery)
}

func processingMuxTargetURI(outputPath string) string {
	return processingMuxTargetURIWithVideo(outputPath, "all")
}

func processingMuxTargetURIWithVideo(outputPath, videoSelector string) string {
	return processingMuxTargetURIWithSelectors(outputPath, videoSelector, "all")
}

func processingMuxTargetURIWithSelectors(outputPath, videoSelector, metaSelector string) string {
	videoSelector = strings.TrimSpace(videoSelector)
	if videoSelector == "" {
		videoSelector = "all"
	}
	metaSelector = strings.TrimSpace(metaSelector)
	if metaSelector == "" {
		metaSelector = "all"
	}
	// Mist push targets carry their options after '?' (upstream Util::startPush
	// matches the push_urls pattern against the target up to its last '?', and
	// the output strips the options from the filename it opens).
	return outputPath + "?audio=all&video=" + videoSelector + "&meta=" + metaSelector + "&subtitle=all"
}

func expectedProcessingTracks(processesJSON string) processingTrackRequirements {
	req := processingTrackRequirements{
		requiredAudioCodecs: map[string]bool{},
		requiredVideoCodecs: map[string]bool{},
		expectedAudioCodecs: map[string]bool{},
		expectedVideoCodecs: map[string]bool{},
	}
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return req
	}
	for _, proc := range processes {
		processName, processOK := proc["process"].(string)
		if !processOK {
			continue
		}
		switch processName {
		case "Thumbs":
			req.expectThumbs = true
			req.requireThumbs = processRequired(proc)
		case "AV":
			codec, codecOK := proc["codec"].(string)
			if !codecOK {
				continue
			}
			codec = normalizeTrackCodec(codec)
			if codec == "" {
				continue
			}
			if isAudioCodec(codec) {
				req.expectedAudioCodecs[codec] = true
				if processRequired(proc) {
					req.requiredAudioCodecs[codec] = true
				}
			} else {
				req.expectedVideoCodecs[codec] = true
				if processRequired(proc) {
					req.requiredVideoCodecs[codec] = true
				}
			}
		}
	}
	return req
}

func expectedLocalAVVideoProcesses(processesJSON string) int {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return 0
	}
	count := 0
	for _, proc := range processes {
		processName, processOK := proc["process"].(string)
		if !processOK || processName != "AV" {
			continue
		}
		codec, codecOK := proc["codec"].(string)
		if !codecOK || isAudioCodec(normalizeTrackCodec(codec)) {
			continue
		}
		if trackSelect, ok := proc["track_select"].(string); ok && strings.Contains(strings.ToLower(trackSelect), "video=none") {
			continue
		}
		count++
	}
	return count
}

func processAVFinalVideoReady(evt ProcessAVSegmentCompleteEvent) bool {
	if !evt.IsFinal || strings.ToLower(evt.TrackType) != "video" {
		return false
	}
	return evt.OutputFrames > 0 && evt.OutputWidth > 0 && evt.OutputHeight > 0
}

func processAVVideoProgress(evt ProcessAVSegmentCompleteEvent) bool {
	return strings.ToLower(evt.TrackType) == "video" && evt.OutputFrames > 0
}

func visibleProcessingVideoTracksReady(p processingTrackPresence, want int) bool {
	if want <= 0 {
		return true
	}
	return visibleProcessingVideoTrackCount(p) >= want
}

func visibleProcessingVideoTrackCount(p processingTrackPresence) int {
	if len(p.videoTracks) > 0 {
		return len(p.videoTracks)
	}
	count := 0
	for codec := range p.videoCodecs {
		if codec != "JPEG" {
			count++
		}
	}
	return count
}

func processRequired(proc map[string]interface{}) bool {
	if required, ok := proc["required"].(bool); ok {
		return required
	}
	if consequential, ok := proc["consequential"].(bool); ok {
		return consequential
	}
	if inconsequential, ok := proc["inconsequential"].(bool); ok && inconsequential {
		return false
	}
	return false
}

func inspectProcessingActiveStream(streamData map[string]interface{}) processingTrackPresence {
	p := processingTrackPresence{
		audioCodecs: map[string]bool{},
		videoCodecs: map[string]bool{},
		metaCodecs:  map[string]bool{},
		outputs:     extractActiveStreamMetadata(streamData),
	}

	health, ok := streamData["health"].(map[string]interface{})
	if !ok {
		return p
	}
	for name, trackRaw := range health {
		track, ok := trackRaw.(map[string]interface{})
		if !ok {
			continue
		}
		codec := ""
		if v, ok := track["codec"].(string); ok {
			codec = normalizeTrackCodec(v)
		}
		switch {
		case isAudioCodec(codec) || strings.HasPrefix(name, "audio_"):
			if codec != "" {
				p.audioCodecs[codec] = true
				p.sourceMedia = true
			}
		case codec == "JPEG":
			p.videoCodecs[codec] = true
		case strings.HasPrefix(name, "meta_") || codec == "thumbvtt" || codec == "JSON":
			if codec != "" {
				p.metaCodecs[codec] = true
			}
		case strings.HasPrefix(name, "video_") || codec != "":
			if codec != "" {
				p.videoCodecs[codec] = true
				p.sourceMedia = true
				t := processingMetaVideoTrack{codec: codec, name: name}
				if bframes, ok := mist.ParseTrackBFrames(track["bframes"]); ok {
					t.hasBframes = bframes
				}
				if rotation, ok := mapInt64(track, "rotation"); ok {
					t.rotation = int(rotation)
				}
				if mirror, ok := track["mirror"].(bool); ok {
					t.mirror = mirror
				}
				if v, ok := track["width"].(float64); ok {
					t.width = int(v)
				}
				if v, ok := track["height"].(float64); ok {
					t.height = int(v)
				}
				t.bps = healthTrackBps(track)
				// Health carries no firstms/lastms, only the buffered span; a
				// declared track that never received media reports 0.
				if v, ok := track["buffer"].(float64); ok && v > 0 {
					t.lastms = v
				}
				if v, ok := track["source"].(string); ok {
					t.source = v
				}
				if id, ok := mapInt64(track, "id", "track_id"); ok {
					t.trackID = id
					t.hasTrackID = true
				}
				if idx, ok := mapInt64(track, "idx", "track_index"); ok {
					t.trackIndex = int(idx)
					t.hasTrackIndex = true
				}
				p.videoTracks = append(p.videoTracks, t)
			}
		}
	}
	sortProcessingVideoTracks(p.videoTracks)
	if metaTracks := parseProcessingMetaVideoTracks(streamData); len(metaTracks) > 0 {
		p.videoTracks = metaTracks
		for _, t := range metaTracks {
			if t.codec != "" {
				p.videoCodecs[t.codec] = true
				p.sourceMedia = true
			}
		}
	}
	return p
}

// maxRenditionSpanShortfallMs is the absolute amount (ms) a rendition track may
// fall short of the source span before it counts as truncated — sized to a
// segment/GOP boundary, not a fraction of duration (a ratio would let a long
// VOD lose many seconds).
const maxRenditionSpanShortfallMs = 2000

func videoTrackHeights(tracks []processingMetaVideoTrack) []int {
	heights := make([]int, 0, len(tracks))
	for _, t := range tracks {
		heights = append(heights, t.height)
	}
	return heights
}

// processingMetaVideoTrack is one video track from a Mist stream's JSON
// metadata, carrying the per-track span (firstms/lastms) MistServer emits in
// DTSC::Meta::toJSON.
type processingMetaVideoTrack struct {
	codec         string
	name          string
	source        string
	width         int
	height        int
	rotation      int
	mirror        bool
	hasBframes    bool
	bps           uint64 // Mist track bps: bytes per second
	firstms       float64
	lastms        float64
	trackID       int64
	hasTrackID    bool
	trackIndex    int
	hasTrackIndex bool
}

func (t processingMetaVideoTrack) spanMs() float64 { return t.lastms - t.firstms }

func (t processingMetaVideoTrack) selector() string {
	// Producer-local IDs may repeat across the original and generated tracks.
	if t.hasTrackIndex {
		return strconv.Itoa(t.trackIndex)
	}
	if t.hasTrackID {
		return "i" + strconv.FormatInt(t.trackID, 10)
	}
	return ""
}

func mapInt64(values map[string]interface{}, keys ...string) (int64, bool) {
	for _, key := range keys {
		raw, ok := values[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return int64(v), true
		case int:
			return int64(v), true
		case int64:
			return v, true
		case json.Number:
			if i, err := v.Int64(); err == nil {
				return i, true
			}
		case string:
			if i, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return i, true
			}
		}
	}
	return 0, false
}

// renditionsComplete requires every requested video rung to reach the observed
// source end. A rung an original track retains is satisfied by that original;
// every other rung needs a process output, and originals are excluded from
// that pool by lineage even when their dimensions match the rung.
func renditionsComplete(log *logrus.Entry, processesJSON string, tracks []processingMetaVideoTrack, source mist.SourceMediaInfo, sourceEndMs, sourceStartMs float64, recordedDurationMs int64) bool {
	infos, positions := retentionTracks(tracks, nil)
	expected, err := mist.ExpectedVideoRenditions(processesJSON, source, infos...)
	if err != nil {
		log.WithError(err).Warn("Cannot determine requested rendition ladder")
		return false
	}
	if len(expected) == 0 {
		if sourceEndMs <= 0 || recordedDurationMs <= 0 || (sourceEndMs-sourceStartMs)-float64(recordedDurationMs) > maxRenditionSpanShortfallMs {
			log.WithFields(logrus.Fields{"source_end_ms": sourceEndMs, "recorded_duration_ms": recordedDurationMs}).Warn("Whole recording does not cover the observed source")
			return false
		}
		return true
	}
	shortSides, retained := splitRetainedRenditions(expected, positions)
	return renditionsCompleteFromTracks(log, shortSides, tracks, sourceEndMs-sourceStartMs, retained...)
}

// renditionsCompleteFromTracks proves each expected short side by a distinct
// process output and each retained original (a videoTracks position) by its
// own span, all against the source span.
func renditionsCompleteFromTracks(log *logrus.Entry, expectedShortSides []int, videoTracks []processingMetaVideoTrack, sourceSpanMs float64, retained ...int) bool {
	for _, idx := range sourceVideoTrackIndexes(videoTracks, nil) {
		sourceSpanMs = max(sourceSpanMs, videoTracks[idx].spanMs())
	}
	if sourceSpanMs <= 0 {
		log.Warn("Source span unavailable; refusing to prove rendition completeness")
		return false
	}
	for _, pos := range retained {
		if track := videoTracks[pos]; sourceSpanMs-track.spanMs() > maxRenditionSpanShortfallMs {
			log.WithFields(logrus.Fields{"retained_short_side": min(track.width, track.height), "source_span_ms": sourceSpanMs, "track_span_ms": track.spanMs()}).Warn("Retained original rendition truncated")
			return false
		}
	}
	pool := nonSourceVideoTracks(videoTracks, nil)
	consumed := make([]bool, len(pool))
	for _, short := range expectedShortSides {
		idx := -1
		for i, track := range pool {
			if !consumed[i] && mist.RenditionShortSideMatches(track.width, track.height, short) && sourceSpanMs-track.spanMs() <= maxRenditionSpanShortfallMs {
				idx = i
				break
			}
		}
		if idx < 0 {
			log.WithFields(logrus.Fields{"expected_short_side": short, "source_span_ms": sourceSpanMs, "recorded_video_heights": videoTrackHeights(pool)}).Warn("Output rendition missing or truncated")
			return false
		}
		consumed[idx] = true
	}
	return true
}

// logProcessingTrackDivergence logs the recorded (RECORDING_END) video track
// heights next to the live stream-metadata heights at the moment a
// completeness check fails. Renditions present in the stream but absent from
// the recording point at a recording-side loss (push raced the transcode);
// renditions absent from both mean they were never produced.
func (h *ProcessingJobHandler) logProcessingTrackDivergence(log *logrus.Entry, mistClient *mist.Client, streamName string, recorded []processingMetaVideoTrack) {
	fields := logrus.Fields{"recorded_video_heights": videoTrackHeights(recorded)}
	if streamData, err := h.getActiveProcessingStreamData(mistClient, streamName); err != nil {
		fields["stream_meta_error"] = err.Error()
	} else {
		fields["stream_video_heights"] = videoTrackHeights(inspectProcessingActiveStream(streamData).videoTracks)
	}
	log.WithFields(fields).Warn("Rendition completeness failed: recorded vs live stream video tracks")
}

// sourceFromReadinessOutputs restores coded dimensions when rotation metadata
// supplies display dimensions, so DisplaySize applies the rotation exactly once.
func sourceFromReadinessOutputs(outputs map[string]string) (mist.SourceMediaInfo, float64) {
	var src mist.SourceMediaInfo
	src.VideoCodec = outputs["video_codec"]
	if w, err := strconv.Atoi(outputs["width"]); err == nil {
		src.Width = w
	}
	if ht, err := strconv.Atoi(outputs["height"]); err == nil {
		src.Height = ht
	}
	if f, err := strconv.ParseFloat(outputs["fps"], 64); err == nil {
		src.FPS = f
	}
	if rotation, rotationErr := strconv.Atoi(outputs["source_rotation"]); rotationErr == nil {
		src.Rotation = rotation
	}
	if mirror, mirrorErr := strconv.ParseBool(outputs["source_mirror"]); mirrorErr == nil {
		src.Mirror = mirror
	}
	src.Width, src.Height = src.DisplaySize()
	var span float64
	if d, err := strconv.Atoi(outputs["duration_ms"]); err == nil {
		span = float64(d)
	}
	return src, span
}

// sourceVideoTrackIndexes returns the indexes of the source video tracks,
// tallest first. sourceIDs, when set, is a clip's cut-time record by track id
// (its staged file has no lineage); otherwise Mist lineage decides: a track
// that names its source is a process output, every other track is source.
// When the recording left the source out (Livepeer masks it for VOD) every
// track names one and there is no source.
func sourceVideoTrackIndexes(videoTracks []processingMetaVideoTrack, sourceIDs map[int64]bool) []int {
	var out []int
	for i, t := range videoTracks {
		isSource := t.source == ""
		if sourceIDs != nil {
			isSource = t.hasTrackID && sourceIDs[t.trackID]
		}
		if isSource {
			out = append(out, i)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		ta, tb := videoTracks[out[a]], videoTracks[out[b]]
		if ta.height != tb.height {
			return ta.height > tb.height
		}
		return ta.trackID < tb.trackID
	})
	return out
}

// nonSourceVideoTracks returns the rendition candidates: every video track
// that is not a source track.
func nonSourceVideoTracks(videoTracks []processingMetaVideoTrack, sourceIDs map[int64]bool) []processingMetaVideoTrack {
	isSource := map[int]bool{}
	for _, idx := range sourceVideoTrackIndexes(videoTracks, sourceIDs) {
		isSource[idx] = true
	}
	pool := make([]processingMetaVideoTrack, 0, len(videoTracks))
	for i, t := range videoTracks {
		if !isSource[i] {
			pool = append(pool, t)
		}
	}
	return pool
}

// parseProcessingMetaVideoTracks extracts renderable video tracks (excluding
// thumbnail JPEG tracks) from Mist stream JSON metadata.
func parseProcessingMetaVideoTracks(meta map[string]interface{}) []processingMetaVideoTrack {
	tracksRaw := meta["tracks"]
	if inner, ok := meta["meta"].(map[string]interface{}); ok {
		if t, ok := inner["tracks"]; ok {
			tracksRaw = t
		}
	}
	tracks, ok := tracksRaw.(map[string]interface{})
	if !ok {
		return nil
	}
	var out []processingMetaVideoTrack
	for name, raw := range tracks {
		track, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		codec := ""
		if v, ok := track["codec"].(string); ok {
			codec = normalizeTrackCodec(v)
		}
		if codec == "" || codec == "JPEG" {
			continue
		}
		typ := ""
		if v, ok := track["type"].(string); ok {
			typ = v
		}
		if typ != "video" && !strings.HasPrefix(name, "video") {
			continue
		}
		t := processingMetaVideoTrack{codec: codec, name: name}
		if bframes, ok := mist.ParseTrackBFrames(track["bframes"]); ok {
			t.hasBframes = bframes
		}
		if v, ok := track["width"].(float64); ok {
			t.width = int(v)
		}
		if v, ok := track["height"].(float64); ok {
			t.height = int(v)
		}
		if v, ok := track["firstms"].(float64); ok {
			t.firstms = v
		}
		if v, ok := mapInt64(track, "bps"); ok && v > 0 {
			t.bps = uint64(v)
		}
		if rotation, ok := mapInt64(track, "rotation"); ok {
			t.rotation = int(rotation)
		}
		if mirror, ok := track["mirror"].(bool); ok {
			t.mirror = mirror
		}
		if v, ok := track["lastms"].(float64); ok {
			t.lastms = v
		}
		if v, ok := track["source"].(string); ok {
			t.source = v
		}
		if id, ok := mapInt64(track, "id", "track_id"); ok {
			t.trackID = id
			t.hasTrackID = true
		}
		if idx, ok := mapInt64(track, "idx", "track_index"); ok {
			t.trackIndex = int(idx)
			t.hasTrackIndex = true
		}
		out = append(out, t)
	}
	sortProcessingVideoTracks(out)
	return out
}

// sortProcessingVideoTracks orders tracks parsed from Mist's JSON maps by track
// index, then id, then name. Map iteration order is random, and the source and
// rendition selection keeps the first of equally good candidates, so the order
// must be stable. Lowest index first also favours the source: a live buffer
// registers the ingest's tracks before any process adds a rendition, and a cut
// of it keeps that order.
func sortProcessingVideoTracks(tracks []processingMetaVideoTrack) {
	sort.SliceStable(tracks, func(i, j int) bool { return processingVideoTrackBefore(tracks[i], tracks[j]) })
}

func processingVideoTrackBefore(a, b processingMetaVideoTrack) bool {
	if a.hasTrackIndex != b.hasTrackIndex {
		return a.hasTrackIndex
	}
	if a.hasTrackIndex && a.trackIndex != b.trackIndex {
		return a.trackIndex < b.trackIndex
	}
	if a.hasTrackID != b.hasTrackID {
		return a.hasTrackID
	}
	if a.hasTrackID && a.trackID != b.trackID {
		return a.trackID < b.trackID
	}
	return a.name < b.name
}

func processingTracksFromProto(tracks []*ipcpb.StreamTrack) []processingMetaVideoTrack {
	out := make([]processingMetaVideoTrack, 0, len(tracks))
	for _, track := range tracks {
		if track == nil {
			continue
		}
		codec := normalizeTrackCodec(track.GetCodec())
		if codec == "" || codec == "JPEG" {
			continue
		}
		if track.GetTrackType() != "video" && track.GetWidth() <= 0 && track.GetHeight() <= 0 {
			continue
		}
		// The written span is what the file holds; firstms/lastms describe
		// the buffer, which can run past what the recorder wrote.
		firstMs, lastMs := track.GetFirstMs(), track.GetLastMs()
		if track.WrittenFirstMs != nil && track.WrittenLastMs != nil {
			firstMs, lastMs = track.GetWrittenFirstMs(), track.GetWrittenLastMs()
		}
		// StreamTrack carries bits/s; processing compares Mist bytes/s.
		out = append(out, processingMetaVideoTrack{
			codec:         codec,
			name:          track.GetTrackName(),
			width:         int(track.GetWidth()),
			height:        int(track.GetHeight()),
			bps:           uint64(max(track.GetBitrateBps(), 0) / 8),
			hasBframes:    track.GetHasBframes(),
			firstms:       float64(firstMs),
			lastms:        float64(lastMs),
			source:        track.GetSourceTrack(),
			trackID:       track.GetTrackId(),
			hasTrackID:    track.TrackId != nil,
			trackIndex:    int(track.GetTrackIndex()),
			hasTrackIndex: track.TrackIndex != nil,
		})
	}
	return out
}

// A browser-incompatible source must have its configured AAC rendition before
// publication. Compatible source audio needs no additional AAC encode.
func sourceRequiresAAC(outputs map[string]string, req processingTrackRequirements) bool {
	codec := normalizeTrackCodec(outputs["audio_codec"])
	return codec != "" && codec != "AAC" && codec != "opus" && codec != "MP3" && codec != "FLAC" && codec != "vorbis" && req.expectedAudioCodecs["AAC"]
}

func recordedBrowserAudioComplete(processesJSON string, outputs map[string]string, tracks []*ipcpb.StreamTrack) bool {
	if !sourceRequiresAAC(outputs, expectedProcessingTracks(processesJSON)) {
		return true
	}
	for _, track := range tracks {
		if normalizeTrackCodec(track.GetCodec()) == "AAC" {
			return true
		}
	}
	return false
}

func processingRequiredTracksReady(p processingTrackPresence, req processingTrackRequirements) bool {
	if !p.sourceMedia {
		return false
	}
	if sourceRequiresAAC(p.outputs, req) && !p.audioCodecs["AAC"] {
		return false
	}

	for codec := range req.requiredAudioCodecs {
		if !p.audioCodecs[codec] {
			return false
		}
	}
	for codec := range req.requiredVideoCodecs {
		if !p.videoCodecs[codec] {
			return false
		}
	}
	if req.requireThumbs && (!p.videoCodecs["JPEG"] || !p.metaCodecs["thumbvtt"]) {
		return false
	}
	return true
}

func processingTracksComplete(p processingTrackPresence, req processingTrackRequirements) bool {
	return processingRequiredTracksReady(p, req) && len(missingProcessingTracks(p, req)) == 0
}

func missingProcessingTracks(p processingTrackPresence, req processingTrackRequirements) []string {
	var missing []string
	for codec := range req.expectedAudioCodecs {
		if !p.audioCodecs[codec] {
			missing = append(missing, "audio:"+codec)
		}
	}
	for codec := range req.expectedVideoCodecs {
		if !p.videoCodecs[codec] {
			missing = append(missing, "video:"+codec)
		}
	}
	if req.expectThumbs {
		if !p.videoCodecs["JPEG"] {
			missing = append(missing, "video:JPEG")
		}
		if !p.metaCodecs["thumbvtt"] {
			missing = append(missing, "meta:thumbvtt")
		}
	}
	sort.Strings(missing)
	return missing
}

func requiredTrackSummary(req processingTrackRequirements) map[string][]string {
	return map[string][]string{
		"audio":  mapKeys(req.requiredAudioCodecs),
		"video":  mapKeys(req.requiredVideoCodecs),
		"thumbs": boolKeys(req.requireThumbs),
	}
}

func boolKeys(enabled bool) []string {
	if !enabled {
		return nil
	}
	return []string{"required"}
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func normalizeTrackCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac":
		return "AAC"
	case "h264":
		return "H264"
	case "h265", "hevc":
		return "HEVC"
	case "opus":
		return "opus"
	case "vorbis":
		return "vorbis"
	case "flac":
		return "FLAC"
	case "eac3", "e-ac3", "eac-3":
		return "EAC3"
	case "jpeg", "mjpeg":
		return "JPEG"
	case "thumbvtt":
		return "thumbvtt"
	default:
		return strings.TrimSpace(codec)
	}
}

func isAudioCodec(codec string) bool {
	switch normalizeTrackCodec(codec) {
	case "AAC", "opus", "MP3", "MP2", "AC3", "EAC3", "FLAC", "vorbis", "PCM":
		return true
	default:
		return false
	}
}

func mapKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func waitForProcessingOutput(outputPath string, timeout time.Duration) (int64, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		fi, err := os.Stat(outputPath)
		switch {
		case err == nil && fi.Size() > 0:
			return fi.Size(), nil
		case err == nil:
			lastErr = fmt.Errorf("output file is empty: %s", outputPath)
		case os.IsNotExist(err):
			lastErr = fmt.Errorf("output file missing: %s", outputPath)
		default:
			lastErr = err
		}

		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = fmt.Errorf("output validation timed out: %s", outputPath)
			}
			return 0, lastErr
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func extractActiveStreamMetadata(streamData map[string]interface{}) map[string]string {
	outputs := map[string]string{}
	if last, ok := streamData["lastms"].(float64); ok && last > 0 {
		first := float64(0)
		if value, ok := streamData["firstms"].(float64); ok {
			first = value
		}
		outputs["source_first_ms"] = strconv.FormatFloat(first, 'f', -1, 64)
		outputs["duration_ms"] = strconv.Itoa(int(max(float64(0), last-first)))
	}

	health, ok := streamData["health"].(map[string]interface{})
	if !ok {
		return outputs
	}
	// Health is a JSON object, so names are sorted to make the primary-track tie-break
	// deterministic; the primary video and audio tracks follow the shared Mist rules.
	names := make([]string, 0, len(health))
	for name, trackRaw := range health {
		if _, ok := trackRaw.(map[string]interface{}); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	tracks := make([]map[string]interface{}, 0, len(names))
	for _, name := range names {
		if track, ok := health[name].(map[string]interface{}); ok {
			tracks = append(tracks, track)
		}
	}
	trackType := func(i int) string {
		switch {
		case strings.HasPrefix(names[i], "video_"):
			return "video"
		case strings.HasPrefix(names[i], "audio_"):
			return "audio"
		}
		return ""
	}
	trackIndex := func(i int) int32 {
		if idx, ok := mapInt64(tracks[i], "idx", "track_index"); ok {
			return int32(idx)
		}
		return -1
	}
	stringField := func(track map[string]interface{}, key string) string {
		if v, ok := track[key].(string); ok {
			return v
		}
		return ""
	}

	// The source is the track Mist transcodes from: the highest-bitrate
	// original (mist.TranscodeSourceIndex). The video track list is kept for
	// memory admission, which leaves rungs an original retains unreserved.
	var videoTracks []processingMetaVideoTrack
	var videoHealth []int
	for i, track := range tracks {
		codec := normalizeTrackCodec(stringField(track, "codec"))
		if trackType(i) != "video" || mist.IsImageVideoCodec(codec) {
			continue
		}
		t := processingMetaVideoTrack{codec: codec, name: names[i], source: stringField(track, "source"), bps: healthTrackBps(track)}
		if bframes, ok := mist.ParseTrackBFrames(track["bframes"]); ok {
			t.hasBframes = bframes
		}
		if rotation, ok := mapInt64(track, "rotation"); ok {
			t.rotation = int(rotation)
		}
		if mirror, ok := track["mirror"].(bool); ok {
			t.mirror = mirror
		}
		if v, ok := track["width"].(float64); ok {
			t.width = int(v)
		}
		if v, ok := track["height"].(float64); ok {
			t.height = int(v)
		}
		if idx, ok := mapInt64(track, "idx", "track_index"); ok {
			t.trackIndex, t.hasTrackIndex = int(idx), true
		}
		if id, ok := mapInt64(track, "id", "track_id"); ok {
			t.trackID, t.hasTrackID = id, true
		}
		videoTracks = append(videoTracks, t)
		videoHealth = append(videoHealth, i)
	}
	infos, positions := retentionTracks(videoTracks, nil)
	if encoded, err := json.Marshal(infos); err == nil && len(infos) > 0 {
		outputs[processingSourceVideoTracksOutput] = string(encoded)
	}
	var primary int
	if source := mist.TranscodeSourceIndex(infos); source >= 0 {
		primary = videoHealth[positions[source]]
	} else {
		primary = mist.PrimaryVideoIndex(len(tracks), func(i int) mist.VideoTrackFacts {
			height := int32(0)
			if v, ok := tracks[i]["height"].(float64); ok {
				height = int32(v)
			}
			return mist.VideoTrackFacts{
				TrackType:   trackType(i),
				Codec:       normalizeTrackCodec(stringField(tracks[i], "codec")),
				SourceTrack: stringField(tracks[i], "source"),
				Height:      height,
				TrackIndex:  trackIndex(i),
			}
		})
	}
	if i := primary; i >= 0 {
		track := tracks[i]
		if codec := normalizeTrackCodec(stringField(track, "codec")); codec != "" {
			outputs["video_codec"] = codec
		}
		if v, ok := track["width"].(float64); ok {
			outputs["width"] = strconv.Itoa(int(v))
		}
		if v, ok := track["height"].(float64); ok {
			outputs["height"] = strconv.Itoa(int(v))
		}
		if mirror, ok := track["mirror"].(bool); ok && mirror {
			outputs["source_mirror"] = "true"
		}
		if rotation, ok := mapInt64(track, "rotation"); ok && rotation != 0 {
			outputs["source_rotation"] = strconv.FormatInt(rotation, 10)
			if rotation%180 == 90 || rotation%180 == -90 {
				outputs["width"], outputs["height"] = outputs["height"], outputs["width"]
			}
		}
		if w, ok := outputs["width"]; ok {
			if ht, ok := outputs["height"]; ok {
				outputs["resolution"] = w + "x" + ht
			}
		}
		if v, ok := track["fpks"].(float64); ok && v > 0 {
			outputs["fps"] = fmt.Sprintf("%.2f", v/1000.0)
		}
		if v, ok := track["kbits"].(float64); ok && v > 0 {
			outputs["bitrate_kbps"] = strconv.Itoa(int(mist.TrackKbpsFromBitsPerSecond(mist.TrackBitsPerSecondFromMistKbits(v))))
		}
	}
	if i := mist.PrimaryAudioIndex(len(tracks), func(i int) mist.AudioTrackFacts {
		return mist.AudioTrackFacts{
			TrackType:   trackType(i),
			SourceTrack: stringField(tracks[i], "source"),
			TrackIndex:  trackIndex(i),
		}
	}); i >= 0 {
		track := tracks[i]
		if codec := normalizeTrackCodec(stringField(track, "codec")); codec != "" {
			outputs["audio_codec"] = codec
		}
		if v, ok := track["channels"].(float64); ok {
			outputs["audio_channels"] = strconv.Itoa(int(v))
		}
		if v, ok := track["rate"].(float64); ok {
			outputs["audio_sample_rate"] = strconv.Itoa(int(v))
		}
	}

	return outputs
}

// ProcessExitEvent represents a PROCESS_EXIT trigger from MistServer.
type ProcessExitEvent struct {
	StreamName  string
	ProcessType string // "AV", "Livepeer", "Thumbs"
	Config      string // process config JSON
	PID         int
	ExitCode    int
	BootCount   int
	Status      string // "clean", "retrying", "unrecoverable"
	ShortReason string // ER_* constant
	Reason      string // human-readable
}

type ProcessAVSegmentCompleteEvent struct {
	StreamName   string
	TrackType    string
	OutputCodec  string
	OutputWidth  int
	OutputHeight int
	OutputFrames int64
	// SinkMs is the media time of the latest packet the process wrote.
	SinkMs  int64
	IsFinal bool
}

type LivepeerSegmentCompleteEvent struct {
	StreamName        string
	LivepeerSessionID string
	SegmentNumber     int
	RenditionCount    int
	TurnaroundMs      int64
	SpeedFactor       float64
}

const ignoreAllProcessExitBootCounts = -1

type livepeerReadinessFallbackError struct {
	evt ProcessExitEvent
}

func (e *livepeerReadinessFallbackError) Error() string {
	if e.evt.Reason != "" {
		return fmt.Sprintf("livepeer process failed during readiness: %s", e.evt.Reason)
	}
	return "livepeer process failed during readiness"
}

// livepeerFallbackDecision names how a processing job leaves a Livepeer exit.
type livepeerFallbackDecision string

const (
	livepeerFallbackNone    livepeerFallbackDecision = "none"
	livepeerFallbackRestart livepeerFallbackDecision = "restart"
)

// processingReadinessWindow bounds how long a processing stream may go without
// new output before readiness gives up.
var processingReadinessWindow = 45 * time.Second

var (
	// processingBootRequestTimeout bounds one /json_ boot request. Mist holds
	// the request while the input boots, so a timeout does not mean the boot
	// failed.
	processingBootRequestTimeout = 5 * time.Second
	// processingBootRetryInterval is the minimum gap between boot requests for
	// a stream that is not yet listed as active.
	processingBootRetryInterval = 30 * time.Second
)

// livepeerExitFallbackDecision falls back to local MistProcAV on every
// non-success Livepeer exit (gateway 4xx/5xx, upload failures, no broadcasters).
// The processing job admits its local ladder and restarts the source for every
// failed Livepeer attempt. PROCESS_REPLACE returns [] for processing+ buffers.
// Clean exits and deliberate supervisor stops are not transcode failures.
func livepeerExitFallbackDecision(evt ProcessExitEvent) livepeerFallbackDecision {
	if evt.ProcessType != "Livepeer" {
		return livepeerFallbackNone
	}
	switch evt.Status {
	case "clean", "stopped":
		return livepeerFallbackNone
	case "unrecoverable":
		return livepeerFallbackRestart
	}
	if evt.ExitCode == 0 {
		return livepeerFallbackNone
	}
	return livepeerFallbackRestart
}

func logLivepeerProcessingExit(log *logrus.Entry, evt ProcessExitEvent, decision livepeerFallbackDecision, phase string) {
	fields := processExitFields(evt)
	fields["short_reason"] = evt.ShortReason
	fields["fallback_decision"] = string(decision)
	fields["phase"] = phase
	if evt.ShortReason == "SOURCE_ROTATED" && evt.ProcessType == "Livepeer" {
		fields["routing"] = "source_rotated"
		log.WithFields(fields).Info("Rotated source routed to local MistProcAV; the local ladder renders it upright")
		return
	}
	if expectedSourceCodecRoute(evt.ProcessType, evt.ShortReason, evt.Reason) {
		fields["routing"] = "source_codec_unsupported"
		log.WithFields(fields).Info("Source codec routed to local MistProcAV for decoding")
		return
	}
	if decision == livepeerFallbackNone {
		log.WithFields(fields).Info("Livepeer process exited")
		return
	}
	log.WithFields(fields).Warn("Livepeer process failed; falling back to local MistProcAV")
}

// drainRetiredProcessEvents discards trigger events a torn-down generation
// left queued, so they cannot be mistaken for the restarted generation's. It
// runs after the teardown drain and before the new generation boots.
func drainRetiredProcessEvents(processExitCh <-chan ProcessExitEvent, processAVCh <-chan ProcessAVSegmentCompleteEvent, processReplaceCh <-chan ProcessReplaceEvent) {
	for {
		select {
		case <-processExitCh:
		case <-processAVCh:
		case <-processReplaceCh:
		default:
			return
		}
	}
}

// processExitListeners routes PROCESS_EXIT triggers to processing handlers.
var (
	processExitListeners    = map[string]chan ProcessExitEvent{}
	processResourceFailures = map[string][]ProcessExitEvent{}
	processExitListenersMu  sync.Mutex
)

var (
	processAVSegmentCompleteListeners   = map[string]chan ProcessAVSegmentCompleteEvent{}
	processAVSegmentCompleteListenersMu sync.Mutex
)

var (
	livepeerSegmentCompleteListeners   = map[string]chan LivepeerSegmentCompleteEvent{}
	livepeerSegmentCompleteListenersMu sync.Mutex
)

func ignoreProcessExitThrough(ignored map[string]int, processType string, bootCount int) {
	if processType == "" {
		return
	}
	if bootCount <= 0 {
		ignored[processType] = ignoreAllProcessExitBootCounts
		return
	}
	if current, ok := ignored[processType]; ok {
		if current == ignoreAllProcessExitBootCounts || current >= bootCount {
			return
		}
	}
	ignored[processType] = bootCount
}

func shouldIgnoreProcessExit(evt ProcessExitEvent, ignored map[string]int) bool {
	cutoff, ok := ignored[evt.ProcessType]
	if !ok {
		return false
	}
	if cutoff == ignoreAllProcessExitBootCounts {
		return true
	}
	if evt.BootCount <= 0 {
		return true
	}
	return evt.BootCount <= cutoff
}

func processExitFields(evt ProcessExitEvent) logging.Fields {
	return logging.Fields{
		"process":    evt.ProcessType,
		"exit_code":  evt.ExitCode,
		"boot_count": evt.BootCount,
		"status":     evt.Status,
		"reason":     evt.Reason,
	}
}

func nextProcessExitEvent(processExitCh <-chan ProcessExitEvent, ignored map[string]int) (ProcessExitEvent, bool) {
	if processExitCh == nil {
		return ProcessExitEvent{}, false
	}
	for {
		select {
		case evt := <-processExitCh:
			if shouldIgnoreProcessExit(evt, ignored) {
				continue
			}
			return evt, true
		default:
			return ProcessExitEvent{}, false
		}
	}
}

func nextProcessAVSegmentCompleteEvent(processAVCh <-chan ProcessAVSegmentCompleteEvent) (ProcessAVSegmentCompleteEvent, bool) {
	if processAVCh == nil {
		return ProcessAVSegmentCompleteEvent{}, false
	}
	select {
	case evt := <-processAVCh:
		return evt, true
	default:
		return ProcessAVSegmentCompleteEvent{}, false
	}
}

func nextLivepeerSegmentCompleteEvent(livepeerCh <-chan LivepeerSegmentCompleteEvent) (LivepeerSegmentCompleteEvent, bool) {
	if livepeerCh == nil {
		return LivepeerSegmentCompleteEvent{}, false
	}
	select {
	case evt := <-livepeerCh:
		return evt, true
	default:
		return LivepeerSegmentCompleteEvent{}, false
	}
}

func RegisterProcessExitListener(streamName string) chan ProcessExitEvent {
	processExitListenersMu.Lock()
	defer processExitListenersMu.Unlock()
	ch := make(chan ProcessExitEvent, 4)
	processExitListeners[streamName] = ch
	delete(processResourceFailures, streamName)
	return ch
}

func UnregisterProcessExitListener(streamName string) {
	processExitListenersMu.Lock()
	defer processExitListenersMu.Unlock()
	delete(processExitListeners, streamName)
	delete(processResourceFailures, streamName)
}

// RouteProcessExit delivers a PROCESS_EXIT event to the processing handler listening on the stream.
func RouteProcessExit(evt ProcessExitEvent) {
	processExitListenersMu.Lock()
	ch, ok := processExitListeners[evt.StreamName]
	if ok && retryableProcessingExit(evt) {
		failures := processResourceFailures[evt.StreamName]
		if len(failures) < 16 {
			processResourceFailures[evt.StreamName] = append(failures, evt)
		}
	}
	processExitListenersMu.Unlock()
	if !ok {
		logUnroutedProcessExit(evt)
		return
	}
	select {
	case ch <- evt:
	default:
		incMistWebhook("PROCESS_EXIT", "listener_full")
		logger.WithField("stream_name", evt.StreamName).Error("PROCESS_EXIT listener queue full; event dropped")
	}
}

// logUnroutedProcessExit records a PROCESS_EXIT that no processing job owns.
// Live and pull buffers have no job listener, so their exits are telemetry: a
// Livepeer exit there is what PROCESS_REPLACE then answers. A processing+
// stream without a listener means the job already ended.
func logUnroutedProcessExit(evt ProcessExitEvent) {
	fields := processExitFields(evt)
	fields["stream_name"] = evt.StreamName
	fields["short_reason"] = evt.ShortReason
	if strings.HasPrefix(evt.StreamName, "processing+") {
		incMistWebhook("PROCESS_EXIT", "listener_missing")
		logger.WithFields(fields).Warn("PROCESS_EXIT for a processing stream with no active job")
		return
	}
	incMistWebhook("PROCESS_EXIT", "telemetry")
	if evt.ProcessType == "Livepeer" && evt.ShortReason == "SOURCE_ROTATED" {
		fields["routing"] = "source_rotated"
		logger.WithFields(fields).Info("Rotated source routed to local MistProcAV; the local ladder renders it upright")
		return
	}
	if expectedSourceCodecRoute(evt.ProcessType, evt.ShortReason, evt.Reason) {
		fields["routing"] = "source_codec_unsupported"
		logger.WithFields(fields).Info("Source codec routed to local MistProcAV for decoding")
		return
	}
	switch evt.Status {
	case "clean", "stopped":
		logger.WithFields(fields).Info("Stream process exited")
	case "unrecoverable":
		logger.WithFields(fields).Warn("Stream process failed unrecoverably")
	default:
		logger.WithFields(fields).Warn("Stream process exited; Mist is restarting it")
	}
}

func RegisterProcessAVSegmentCompleteListener(streamName string) chan ProcessAVSegmentCompleteEvent {
	processAVSegmentCompleteListenersMu.Lock()
	defer processAVSegmentCompleteListenersMu.Unlock()
	ch := make(chan ProcessAVSegmentCompleteEvent, 16)
	processAVSegmentCompleteListeners[streamName] = ch
	return ch
}

func UnregisterProcessAVSegmentCompleteListener(streamName string) {
	processAVSegmentCompleteListenersMu.Lock()
	defer processAVSegmentCompleteListenersMu.Unlock()
	delete(processAVSegmentCompleteListeners, streamName)
}

func RouteProcessAVSegmentComplete(evt ProcessAVSegmentCompleteEvent) {
	processAVSegmentCompleteListenersMu.Lock()
	ch, ok := processAVSegmentCompleteListeners[evt.StreamName]
	processAVSegmentCompleteListenersMu.Unlock()
	if ok {
		select {
		case ch <- evt:
		default:
		}
	}
}

func RegisterLivepeerSegmentCompleteListener(streamName string) chan LivepeerSegmentCompleteEvent {
	livepeerSegmentCompleteListenersMu.Lock()
	defer livepeerSegmentCompleteListenersMu.Unlock()
	ch := make(chan LivepeerSegmentCompleteEvent, 16)
	livepeerSegmentCompleteListeners[streamName] = ch
	return ch
}

func UnregisterLivepeerSegmentCompleteListener(streamName string) {
	livepeerSegmentCompleteListenersMu.Lock()
	defer livepeerSegmentCompleteListenersMu.Unlock()
	delete(livepeerSegmentCompleteListeners, streamName)
}

func RouteLivepeerSegmentComplete(evt LivepeerSegmentCompleteEvent) {
	livepeerSegmentCompleteListenersMu.Lock()
	ch, ok := livepeerSegmentCompleteListeners[evt.StreamName]
	livepeerSegmentCompleteListenersMu.Unlock()
	if ok {
		select {
		case ch <- evt:
		default:
		}
	}
}

// ParseProcessExitTrigger parses the newline-separated PROCESS_EXIT trigger payload.
// Format: stream_name\nprocess_type\nconfig_json\npid\nexit_code\nboot_count\nstatus\nshort_reason\nlong_reason
func ParseProcessExitTrigger(body []byte) (ProcessExitEvent, error) {
	lines := mist.TriggerFields(body)
	if len(lines) < 7 {
		return ProcessExitEvent{}, fmt.Errorf("PROCESS_EXIT payload too short: %d lines", len(lines))
	}
	evt := ProcessExitEvent{
		StreamName:  lines[0],
		ProcessType: lines[1],
		Config:      lines[2],
	}
	if v, err := strconv.Atoi(lines[3]); err == nil {
		evt.PID = v
	}
	if v, err := strconv.Atoi(lines[4]); err == nil {
		evt.ExitCode = v
	}
	if v, err := strconv.Atoi(lines[5]); err == nil {
		evt.BootCount = v
	}
	evt.Status = lines[6]
	if len(lines) > 7 {
		evt.ShortReason = lines[7]
	}
	if len(lines) > 8 {
		evt.Reason = lines[8]
	}
	return evt, nil
}

type processingReporter struct {
	mu               sync.Mutex
	send             func(*ipcpb.ControlMessage)
	jobID            string
	terminal         bool
	progressPct      int32
	lastMs           int64
	sourceDurationMs int64
	sourceSizeBytes  int64
	lastProgressAt   time.Time
	waiting          bool
}

// waitForClipLane takes a place in the lane. While the clip waits, its lease
// reports the wait, which Foghorn does not count as a stall.
func (r *processingReporter) waitForClipLane(ctx context.Context, lane *clipLane, account string, expires time.Time) (func(), error) {
	leave, err := lane.enter(ctx, account, expires, func() { r.setWaiting(true) })
	r.setWaiting(false)
	return leave, err
}

func (r *processingReporter) setWaiting(waiting bool) {
	r.mu.Lock()
	changed := r.waiting != waiting
	r.waiting = waiting
	r.mu.Unlock()
	if changed {
		r.renewLease(0, true)
	}
}

func newProcessingReporter(send func(*ipcpb.ControlMessage), jobID string) *processingReporter {
	return &processingReporter{send: send, jobID: jobID}
}

// Send serializes job reports, remembers the newest progress, and closes the
// lease when a terminal result is emitted. The background lease sender and the
// normal processing loop therefore cannot reorder a heartbeat after a result.
func (r *processingReporter) Send(msg *ipcpb.ControlMessage) {
	if msg == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if progress := msg.GetProcessingJobProgress(); progress != nil {
		if r.terminal {
			return
		}
		if progress.GetProgressPct() < r.progressPct {
			progress.ProgressPct = r.progressPct
		}
		if progress.GetLastMs() < r.lastMs {
			progress.LastMs = r.lastMs
		}
		if progress.GetSourceDurationMs() == 0 && r.sourceDurationMs > 0 {
			progress.SourceDurationMs = r.sourceDurationMs
		}
		if progress.GetSourceSizeBytes() == 0 && r.sourceSizeBytes > 0 {
			progress.SourceSizeBytes = r.sourceSizeBytes
		}
		r.progressPct = progress.GetProgressPct()
		r.lastMs = progress.GetLastMs()
		r.sourceDurationMs = progress.GetSourceDurationMs()
		r.sourceSizeBytes = progress.GetSourceSizeBytes()
		r.lastProgressAt = time.Now()
	}
	if result := msg.GetProcessingJobResult(); result != nil && result.GetStatus() != "cache_update" {
		r.terminal = true
	}
	if r.send != nil {
		r.send(msg)
	}
}

func (r *processingReporter) renewLease(interval time.Duration, force bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.terminal || r.send == nil {
		return
	}
	now := time.Now()
	if !force && !r.lastProgressAt.IsZero() && now.Sub(r.lastProgressAt) < interval {
		return
	}
	msg := processingProgressMessage(r.jobID, r.progressPct, r.lastMs, r.sourceDurationMs)
	msg.GetProcessingJobProgress().SourceSizeBytes = r.sourceSizeBytes
	msg.GetProcessingJobProgress().Waiting = r.waiting
	r.send(msg)
	r.lastProgressAt = now
}

// StartLease keeps Foghorn's durable ownership clock current during blocking
// phases such as source staging and readiness. It resends the latest observed
// progress only when the normal loop has been quiet for a full interval.
func (r *processingReporter) StartLease(interval time.Duration) func() {
	if interval <= 0 {
		interval = time.Minute
	}
	r.renewLease(interval, true)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				r.renewLease(interval, false)
			case <-stop:
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

func processingProgressMessage(jobID string, progressPct int32, lastMs, sourceDurationMs int64) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ProcessingJobProgress{
			ProcessingJobProgress: &ipcpb.ProcessingJobProgress{
				JobId:            jobID,
				ProgressPct:      progressPct,
				LastMs:           lastMs,
				SourceDurationMs: sourceDurationMs,
			},
		},
		SentAt: timestamppb.Now(),
	}
}

func (h *ProcessingJobHandler) sendProgress(send func(*ipcpb.ControlMessage), jobID string, progressPct int32, lastMs, sourceDurationMs int64) {
	if send != nil {
		send(processingProgressMessage(jobID, progressPct, lastMs, sourceDurationMs))
	}
}

// sendSourceStaged reports the first progress of a job whose source Mist has
// opened, with the byte size of that source when the node staged it.
func (h *ProcessingJobHandler) sendSourceStaged(send func(*ipcpb.ControlMessage), jobID string, sourceDurationMs, sourceSizeBytes int64) {
	if send == nil {
		return
	}
	msg := processingProgressMessage(jobID, 0, 0, sourceDurationMs)
	msg.GetProcessingJobProgress().SourceSizeBytes = sourceSizeBytes
	send(msg)
}

// stagedProcessingSourceSize is the byte size of the source this node staged
// for artifactHash: the relay's block-cached processing input (a URL import or
// an uploaded object), else a locally staged file. 0 when neither exists.
func stagedProcessingSourceSize(artifactHash, stagedSourcePath string) int64 {
	if size, ok := relay.TakeProcessingInputSize(artifactHash); ok {
		return size
	}
	if stagedSourcePath != "" {
		if info, err := os.Stat(stagedSourcePath); err == nil && info.Mode().IsRegular() {
			return info.Size()
		}
	}
	return 0
}

// updateProcessConfigCache tells Foghorn to update the STREAM_PROCESS cache
// for this artifact with the given processes_json (used for Livepeer fallback).
// Foghorn applies it only to the exact dispatched job owned by this node, so
// jobID must be the job's own id.
func (h *ProcessingJobHandler) updateProcessConfigCache(send func(*ipcpb.ControlMessage), jobID, artifactHash, processesJSON string, requiredMemory, reservedMemory uint64) {
	if send == nil {
		return
	}
	outputs := map[string]string{"artifact_hash": artifactHash, "processes_json": processesJSON}
	outputs[mist.ProcessingRequiredMemoryBytes] = strconv.FormatUint(requiredMemory, 10)
	outputs[mist.ProcessingReservedMemoryBytes] = strconv.FormatUint(reservedMemory, 10)
	processingProcessOverridesMu.Lock()
	record := processingOverrideRecords["processing+"+artifactHash]
	if record.JobID == jobID && record.SourceProbe != "" {
		outputs[mist.ProcessingSourceProbeParam] = record.SourceProbe
	}
	processingProcessOverridesMu.Unlock()
	send(&ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ProcessingJobResult{
			ProcessingJobResult: &ipcpb.ProcessingJobResult{
				JobId:   jobID,
				Status:  "cache_update",
				Outputs: outputs,
			},
		},
		SentAt: timestamppb.Now(),
	})
}

func (h *ProcessingJobHandler) getActiveProcessingStreamData(mistClient *mist.Client, streamName string) (map[string]interface{}, error) {
	resp, err := mistClient.GetActiveStreams()
	if err != nil {
		return nil, err
	}
	activeStreams, ok := resp["active_streams"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("active_streams missing from Mist response")
	}
	streamData, ok := activeStreams[streamName].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("stream %s not active", streamName)
	}
	return streamData, nil
}

// isCriticalProcess returns true if the dying process is essential for output.
// Video transcode AV processes are critical. Thumbs and audio AV are not.
// Distinguishes by codec in the process config: video codecs (H264, VP9, AV1,
// H265, VP8) vs audio codecs (opus, AAC).
func isCriticalProcess(evt ProcessExitEvent) bool {
	if evt.ProcessType == "Thumbs" {
		return false
	}
	if evt.ProcessType == "AV" {
		cfg := strings.ToLower(evt.Config)
		for _, vc := range []string{`"h264"`, `"vp9"`, `"av1"`, `"h265"`, `"hevc"`, `"vp8"`} {
			if strings.Contains(cfg, vc) {
				return true
			}
		}
		return false
	}
	return true
}

// criticalProcessFailed reports whether a PROCESS_EXIT leaves a job without the output of a
// process it needs, so the job cannot complete. Mist reports a process that ended with its source
// as "clean" (exit 0) and one it stopped as "stopped"; an error exit is "unrecoverable" (exit 2),
// "retrying" while Mist starts the process again, and otherwise "disabled": any other nonzero exit
// code or a signal (a negative code) of a process whose restarts are disabled, as a job's are.
func criticalProcessFailed(evt ProcessExitEvent) bool {
	if !isCriticalProcess(evt) {
		return false
	}
	switch evt.Status {
	case "unrecoverable":
		return true
	case "disabled":
		return evt.ProcessType == "AV" && evt.ExitCode != 0
	}
	return false
}

// cleanupFailedProcessing nukes the stream (kills input buffer + all processes)
// and removes the partial output file. Used on terminal failure with no fallback.
func (h *ProcessingJobHandler) cleanupFailedProcessing(log *logrus.Entry, mistClient *mist.Client, streamName, outputPath string) {
	if err := mistClient.NukeStream(streamName); err != nil {
		log.WithError(err).Warn("Failed to nuke stream during cleanup")
	}
	if outputPath != "" {
		if err := os.Remove(outputPath); err != nil && !os.IsNotExist(err) {
			log.WithError(err).Warn("Failed to remove partial output file")
		}
	}
}

func (h *ProcessingJobHandler) killProcessingPush(log *logrus.Entry, mistClient processingRuntimeClient, streamName, targetURI string, pushID int) {
	if pushID > 0 {
		if killErr := mistClient.PushKill(pushID); killErr == nil {
			return
		} else {
			log.WithError(killErr).WithField("push_id", pushID).Warn("Failed to kill tracked processing push; falling back to stream lookup")
		}
	}
	pushes, err := mistClient.PushList()
	if err != nil {
		log.WithError(err).Warn("Failed to list pushes for cleanup")
		return
	}
	for _, p := range pushes {
		if p.StreamName == streamName && (p.TargetURI == targetURI || p.ActualURI == targetURI) {
			if killErr := mistClient.PushKill(p.ID); killErr != nil {
				log.WithError(killErr).WithField("push_id", p.ID).Warn("Failed to kill processing push")
			}
			return
		}
	}
	for _, p := range pushes {
		if p.StreamName == streamName {
			if killErr := mistClient.PushKill(p.ID); killErr != nil {
				log.WithError(killErr).WithField("push_id", p.ID).Warn("Failed to kill processing push by stream fallback")
			} else {
				log.WithField("push_id", p.ID).Warn("Killed processing push by stream fallback after target URI lookup missed")
			}
			return
		}
	}
}

func (h *ProcessingJobHandler) stopProcessingSessions(log *logrus.Entry, mistClient processingRuntimeClient, streamName string) {
	if err := mistClient.StopSessions(streamName); err != nil {
		log.WithError(err).Warn("Failed to stop processing stream sessions during fallback")
	}
}

var (
	// dtshHeaderWindow bounds one DTSH generation: the time Mist may take to
	// build a missing header plus the sidecar's trip through the relay.
	dtshHeaderWindow = 40 * time.Second
	// dtshPollInterval is how often the sidecar file is checked.
	dtshPollInterval = 200 * time.Millisecond
	// dtshGenerations collapses concurrent generations for one stream into a
	// single boot, since each boot of an offline stream starts an input.
	dtshGenerations singleflight.Group
)

// GenerateDTSH boots a stream via the /json_{streamName}.js endpoint to trigger
// DTSH generation. MistServer's input module reads headers and writes the .dtsh
// file as a side effect. Works for any stream type (vod+, processing+, etc.)
// because our fork boots offline streams on HTTP GET.
//
// The input keeps building the header after the boot request returns, and a
// second boot inside that time starts another input for the same stream. So
// the stream is booted once, the sidecar at dtshPath is polled, and a boot is
// repeated only after processingBootRetryInterval. With an empty dtshPath the
// boot request's own answer is the result.
func GenerateDTSH(mistServerURL, streamName, dtshPath string, log *logrus.Entry) error {
	if mistServerURL == "" {
		return fmt.Errorf("MISTSERVER_URL not configured")
	}
	url := mistJSONURL(mistServerURL, streamName, "")
	if dtshPath == "" {
		return bootDTSHStream(url)
	}

	deadline := time.Now().Add(dtshHeaderWindow)
	var lastBoot time.Time
	var bootErr, fileErr error
	for {
		if lastBoot.IsZero() || time.Since(lastBoot) >= processingBootRetryInterval {
			lastBoot = time.Now()
			if bootErr = bootDTSHStream(url); bootErr != nil {
				log.WithError(bootErr).Debug("DTSH generation: boot request did not answer; waiting for the input")
			}
		}
		if fileErr = validDTSHFile(dtshPath); fileErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			if bootErr != nil {
				return fmt.Errorf("dtsh file not ready at %s: %w (last boot: %w)", dtshPath, fileErr, bootErr)
			}
			return fmt.Errorf("dtsh file not ready at %s: %w", dtshPath, fileErr)
		}
		time.Sleep(dtshPollInterval)
	}
}

// bootDTSHStream issues one boot request. Mist holds it while the input
// starts, so a timeout does not mean the boot failed.
func bootDTSHStream(url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), processingBootRequestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	if readErr != nil {
		return fmt.Errorf("read %s: %w", url, readErr)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return fmt.Errorf("decode %s: %w", url, err)
	}
	if msg, hasError := data["error"]; hasError {
		return fmt.Errorf("stream not ready: %v", msg)
	}
	return nil
}

// GenerateDTSHForPath boots the stream and reports success only once a valid
// sidecar exists at dtshPath. Mist uploads the sidecar through the relay,
// which refuses a malformed one; that refusal is logged by the relay.
// Concurrent callers for the same stream share one generation.
func GenerateDTSHForPath(mistServerURL, streamName, dtshPath string, log *logrus.Entry) error {
	_, err, shared := dtshGenerations.Do(streamName, func() (interface{}, error) {
		return nil, GenerateDTSH(mistServerURL, streamName, dtshPath, log)
	})
	if dtshPath == "" {
		return err
	}
	if err != nil {
		log.WithError(err).WithField("dtsh_path", dtshPath).Warn("DTSH generation: no valid sidecar landed; see the relay sidecar PUT log for a rejection")
		return err
	}
	log.WithFields(logrus.Fields{"dtsh_path": dtshPath, "shared": shared}).Info("DTSH generation completed and sidecar validated")
	return nil
}

func validDTSHFile(dtshPath string) error {
	info, err := os.Stat(dtshPath)
	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular() || info.Size() == 0:
		return fmt.Errorf("dtsh file is empty: %s", dtshPath)
	}
	if err := dtsh.ValidateFile(dtshPath); err != nil {
		return fmt.Errorf("dtsh file invalid: %s: %w", dtshPath, err)
	}
	return nil
}

// isHLSSource detects if the source is an HLS manifest (segmented).
func isHLSSource(sourceURL string, params map[string]string) bool {
	if strings.HasSuffix(strings.ToLower(sourceURL), ".m3u8") {
		return true
	}
	_, ok := params["segment_urls"]
	return ok
}

// rewriteHLSManifest downloads the HLS manifest, rewrites segment paths
// to presigned HTTPS URLs, and saves to local disk for MistServer to read.
// parseSegmentURLs decodes the segment_urls param: newline-separated
// "relative_path=presigned_url" pairs. Malformed lines (no "=") are skipped.
func parseSegmentURLs(raw string) map[string]string {
	segmentURLs := map[string]string{}
	if raw == "" {
		return segmentURLs
	}
	for _, pair := range strings.Split(raw, "\n") {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) == 2 {
			segmentURLs[parts[0]] = parts[1]
		}
	}
	return segmentURLs
}

// rewriteHLSManifestBody remaps every segment and tag-URI reference in an HLS
// manifest to its presigned URL. A reference with no mapping is left verbatim;
// any reference that should be remapped but isn't would break playback, so this
// is the load-bearing correctness core, kept pure for exhaustive testing.
func rewriteHLSManifestBody(body string, segmentURLs map[string]string) string {
	var rewritten strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			// Rewrite URIs inside HLS tags (#EXT-X-KEY, #EXT-X-MAP, etc.)
			if uri := extractHLSTagURI(line); uri != "" {
				if presigned, ok := segmentURLs[strings.TrimSpace(uri)]; ok {
					line = strings.Replace(line, `URI="`+uri+`"`, `URI="`+presigned+`"`, 1)
				}
			}
			rewritten.WriteString(line)
		} else if strings.TrimSpace(line) != "" {
			segName := strings.TrimSpace(line)
			if presigned, ok := segmentURLs[segName]; ok {
				rewritten.WriteString(presigned)
			} else {
				rewritten.WriteString(line)
			}
		} else {
			rewritten.WriteString(line)
		}
		rewritten.WriteString("\n")
	}
	return rewritten.String()
}

// hlsManifestTimeout bounds the manifest read of a job. A job waiting on a
// store that never answers would keep its processing slot.
var hlsManifestTimeout = 30 * time.Second

func (h *ProcessingJobHandler) rewriteHLSManifest(log *logrus.Entry, req *ipcpb.ProcessingJobRequest) (string, error) {
	params := req.GetParams()
	manifestURL := req.GetSourceUrl()

	ctx, cancel := context.WithTimeout(context.Background(), hlsManifestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return "", fmt.Errorf("build manifest request: %w", err)
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return "", sourceDownloadError("download manifest", 0, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", sourceDownloadError("download manifest", resp.StatusCode, nil)
	}

	segmentURLs := parseSegmentURLs(params["segment_urls"])

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", sourceDownloadError("read manifest", 0, err)
	}
	rewrittenBody := rewriteHLSManifestBody(string(body), segmentURLs)

	procDir := filepath.Join(h.storagePath, "processing")
	if err := os.MkdirAll(procDir, 0755); err != nil {
		return "", fmt.Errorf("create processing dir: %w", err)
	}
	localPath := filepath.Join(procDir, req.GetArtifactHash()+".m3u8")
	if err := os.WriteFile(localPath, []byte(rewrittenBody), 0644); err != nil {
		return "", fmt.Errorf("write rewritten manifest: %w", err)
	}

	log.WithFields(logging.Fields{
		"segments_mapped": len(segmentURLs),
		"local_path":      localPath,
	}).Info("Rewrote HLS manifest with presigned segment URLs")

	return localPath, nil
}

// extractHLSTagURI extracts the URI value from HLS tags like
// #EXT-X-KEY:METHOD=AES-128,URI="key.bin" or #EXT-X-MAP:URI="init.mp4".
func extractHLSTagURI(line string) string {
	idx := strings.Index(line, `URI="`)
	if idx < 0 {
		return ""
	}
	start := idx + 5
	end := strings.Index(line[start:], `"`)
	if end < 0 {
		return ""
	}
	return line[start : start+end]
}

func (h *ProcessingJobHandler) sendResult(send func(*ipcpb.ControlMessage), jobID, status, errMsg string, outputs map[string]string, outputPath string, outputSizeBytes int64) {
	if send == nil {
		return
	}
	send(&ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ProcessingJobResult{ProcessingJobResult: &ipcpb.ProcessingJobResult{
			JobId:           jobID,
			Status:          status,
			Error:           errMsg,
			Outputs:         outputs,
			OutputPath:      outputPath,
			OutputSizeBytes: outputSizeBytes,
		}},
		SentAt: timestamppb.Now(),
	})
}

// sendCompletedResult reports a VALIDATED, completed processing job. It carries the accepted
// full A/V track set (from the completion-gated RECORDING_END) and, when known, the output
// media duration. This is the sole authoritative track-capture point — behind Helmsman's
// stale/failed/retired-generation rejection — so Foghorn persists tracks by the already-resolved
// artifact_hash alongside size/duration/readiness, rather than trusting a raw RECORDING_END.
func (h *ProcessingJobHandler) sendCompletedResult(send func(*ipcpb.ControlMessage), jobID string, outputs map[string]string, outputPath string, outputSizeBytes, mediaDurationMs int64, tracks []*ipcpb.StreamTrack, tracksPresent bool) {
	if send == nil {
		return
	}
	res := &ipcpb.ProcessingJobResult{
		JobId:           jobID,
		Status:          "completed",
		Outputs:         completedResultOutputs(outputs),
		OutputPath:      outputPath,
		OutputSizeBytes: outputSizeBytes,
		Tracks:          tracks,
		TracksPresent:   tracksPresent,
	}
	if mediaDurationMs > 0 {
		res.MediaDurationMs = &mediaDurationMs
	}
	send(&ipcpb.ControlMessage{
		Payload: &ipcpb.ControlMessage_ProcessingJobResult{ProcessingJobResult: res},
		SentAt:  timestamppb.Now(),
	})
}
