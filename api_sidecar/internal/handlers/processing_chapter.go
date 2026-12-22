package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"

	"frameworks/api_sidecar/internal/admission"
	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// DVR chapter finalization. Given a range of TS segments on disk
// (with optional S3 recovery URLs for lost-local rows), build a temp
// HLS playlist that Mist's input_hls can ingest, push it to a
// canonical .mkv VOD, and let PUSH_END trip the regular result path.
//
// MistServer's input_hls reads #EXT-X-PROGRAM-DATE-TIME and sets the
// stream's UTCOffset, which the processing stream's simulated-live feed
// keeps; output_ebml writes that timestamp as DateUTC into the .mkv.
// The chain preserves wall-clock end-to-end so chapter playback shows the
// original recording time without any extra metadata hop. Clips of a
// chapter do not rely on that DateUTC: they are cut by media position from
// the chapter_media_start_ms reported below, because chapters whose MKV
// carries its finalize time as DateUTC are still served.
// PROGRAM-DATE-TIME is rendered from segment.media_start_ms (absolute
// Unix epoch ms) directly — no offset addition.

// handleChapterFinalize runs one chapter finalization job. Mirrors the
// shape of the normal processing job: build a local input, register the
// STREAM_SOURCE override, push the new MKV, wait for PUSH_END. Returns
// nil to indicate the job result has already been sent.
func (h *ProcessingJobHandler) handleChapterFinalize(req *ipcpb.ProcessingJobRequest, send func(*ipcpb.ControlMessage)) {
	log := h.logger.WithFields(logging.Fields{
		"job_id":            req.GetJobId(),
		"chapter_id":        req.GetSourceChapterId(),
		"dvr_hash":          req.GetSourceDvrHash(),
		"playback_artifact": req.GetArtifactHash(),
		"segments":          len(req.GetSourceSegments()),
	})

	if req.GetSourceChapterId() == "" || len(req.GetSourceSegments()) == 0 {
		h.sendResult(send, req.GetJobId(), "failed",
			"invalid chapter finalize request: missing chapter_id or segments",
			map[string]string{"chapter_failure": "source_missing", "chapter_failure_detail": "invalid input"},
			"", 0)
		return
	}

	// The deadline covers EVERY phase of the job — recovery fetches,
	// admission, push, and the result wait. Without this, a chapter
	// with many S3-recovered segments could spend the entire
	// deadline_unix_ms budget in buildChapterHLS before the push timer
	// even started.
	deadline, deadlineValid := chapterFinalizeDeadline(req)
	if !deadlineValid {
		h.sendResult(send, req.GetJobId(), "failed", "dispatch expired before delivery", nil, "", 0)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	ctx, release := nodeArtifactDeletions.trackWork(ctx, req.GetArtifactHash())
	defer release()
	if err := context.Cause(ctx); err != nil {
		h.sendResult(send, req.GetJobId(), "failed", err.Error(), nil, "", 0)
		return
	}

	streamName := "processing+" + req.GetArtifactHash()
	var doneCh chan ProcessingPushEndEvent
	for {
		duplicate, supersedeErr := supersedePendingChapterJob(ctx, streamName, req.GetJobId())
		if duplicate {
			log.Warn("Chapter finalize: duplicate delivery for active attempt; original remains authoritative")
			return
		}
		if supersedeErr != nil {
			log.WithError(supersedeErr).Warn("Chapter finalize: active job could not be superseded")
			h.sendResult(send, req.GetJobId(), "failed", supersedeErr.Error(), nil, "", 0)
			return
		}
		var existingJobID string
		var claimed bool
		doneCh, existingJobID, claimed = claimPendingJob(streamName, req.GetJobId(), cancel)
		if claimed {
			break
		}
		if existingJobID == req.GetJobId() {
			log.Warn("Chapter finalize: duplicate delivery won the reservation race; original remains authoritative")
			return
		}
	}
	reporter := newProcessingReporter(send, req.GetJobId())
	send = reporter.Send
	stopLease := reporter.StartLease(time.Minute)
	defer stopLease()
	defer releasePendingJob(streamName, req.GetJobId())
	defer clearProcessingProcessOverride(streamName, req.GetJobId())

	// Stage the temp HLS playlist + recovery-fetched segments under
	// {storage}/processing/<hash>.m3u8 so HandleStreamSource picks up
	// the local file path without round-tripping to Foghorn.
	procDir := filepath.Join(h.storagePath, "processing")
	if err := os.MkdirAll(procDir, 0755); err != nil {
		h.sendResult(send, req.GetJobId(), "failed",
			fmt.Sprintf("mkdir processing dir: %v", err), nil, "", 0)
		return
	}
	manifestPath := filepath.Join(procDir, req.GetArtifactHash()+".m3u8")
	recoveryDir := filepath.Join(procDir, "chapter-"+req.GetArtifactHash())
	if err := os.MkdirAll(recoveryDir, 0755); err != nil {
		h.sendResult(send, req.GetJobId(), "failed",
			fmt.Sprintf("mkdir recovery dir: %v", err), nil, "", 0)
		return
	}
	defer func() {
		cleanupProcessingStagePath(log, manifestPath)
		if err := os.RemoveAll(recoveryDir); err != nil && !os.IsNotExist(err) {
			log.WithError(err).Warn("Chapter finalize: cleanup recovery dir failed")
		}
	}()

	segmentCount, gaps, mediaStartMs, mediaEndMs, terminalDetail, buildErr := h.buildChapterHLS(ctx, log, req, manifestPath, recoveryDir)
	if buildErr != nil {
		outputs := map[string]string{}
		if terminalDetail != "" {
			outputs["chapter_failure"] = "source_missing"
			outputs["chapter_failure_detail"] = terminalDetail
			var ledgerErr *dvrpolicy.LedgerInconsistentError
			if errors.As(buildErr, &ledgerErr) {
				outputs["chapter_failure"] = dvrpolicy.ChapterFailureLedgerInconsistent
			}
		}
		h.sendResult(send, req.GetJobId(), "failed", buildErr.Error(), outputs, "", 0)
		return
	}
	if len(gaps) > 0 {
		log.WithFields(logging.Fields{
			"gap_ranges":   chapterGapsOutput(gaps),
			"gap_total_ms": chapterGapsTotalMs(gaps),
		}).Info("Chapter finalize: recording gaps written as discontinuities")
	}

	recordingEndCh := registerProcessingRecordingEndListener(streamName)
	defer func() {
		unregisterProcessingRecordingEndListener(streamName)
	}()

	stopMemoryObservation := observeProcessingMemory(streamName)
	defer stopMemoryObservation()
	processExitCh := RegisterProcessExitListener(streamName)
	defer UnregisterProcessExitListener(streamName)

	mistClient := mist.NewClient(h.logger, appconfig.MistClient())
	if h.mistServerURL != "" {
		mistClient.BaseURL = h.mistServerURL
	}

	vodDir := filepath.Join(h.storagePath, "vod")
	if err := os.MkdirAll(vodDir, 0755); err != nil {
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("mkdir vod dir: %v", err), nil, "", 0)
		return
	}
	// The push writes the new version to stagedPath; only a validated output
	// replaces outputPath (publishChapterOutput). A chapter finalized again
	// keeps serving its previous version from outputPath until then, and a
	// failed or interrupted attempt never leaves a partial file there.
	outputPath := filepath.Join(vodDir, req.GetArtifactHash()+".mkv")
	stagedPath := chapterStagingOutputPath(procDir, req.GetArtifactHash(), req.GetJobId())
	removeStaleChapterStagingOutputs(log, procDir, req.GetArtifactHash())
	defer cleanupProcessingStagePath(log, stagedPath)

	if sm := GetStorageManager(); sm != nil {
		// Estimate the canonical .mkv size from summed source segment
		// durations. Remux carries through the same codecs, so total
		// bytes ≈ sum(segment_size). Without size estimates the
		// admission preflight is a no-op and a near-full disk can
		// admit a multi-GB chapter that ENOSPCs mid-push.
		var estBytes uint64
		for _, s := range req.GetSourceSegments() {
			if sz := s.GetSizeBytes(); sz > 0 {
				estBytes += uint64(sz)
			}
		}
		decision, decErr := sm.Decide(ctx, vodDir, admission.IntentDVRChapterFinalization, estBytes)
		if decErr != nil || decision == admission.CacheReject {
			log.WithError(decErr).Warn("Chapter finalize: admission rejected; chapter will retry")
			h.sendResult(send, req.GetJobId(), "failed", "admission rejected (disk pressure)", nil, "", 0)
			return
		}
	}
	originalProcessesJSON := req.GetProcessesJson()
	effectiveProcessesJSON := mist.StripLivepeerProcesses(originalProcessesJSON)
	if mist.HasLivepeerProcesses(effectiveProcessesJSON) {
		log.Warn("Chapter finalize: ignoring Livepeer process config for DVR finalization")
		effectiveProcessesJSON = "[]"
	}
	// Register the tenant's MistServer process config so the
	// STREAM_PROCESS trigger that fires when the processing+<hash>
	// stream boots picks up side work such as thumbnails. DVR
	// finalization does not start a fresh Livepeer transcode here; the
	// push below selects either already-complete rendition tracks from
	// the recorded input or the source passthrough.
	if effectiveProcessesJSON != "" {
		if err := setProcessingProcessOverride(streamName, effectiveProcessesJSON, req.GetJobId(), processingOverrideExpiry(req)); err != nil {
			h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("persist chapter processing policy: %v", err), nil, "", 0)
			return
		}
	}

	ignoredProcessExitBootCounts := map[string]int{}

	streamOutputs, _, readinessErr := h.waitForProcessingStreamReady(ctx, log, mistClient, req, streamName, effectiveProcessesJSON, processExitCh, nil, nil, ignoredProcessExitBootCounts)
	if readinessErr != nil {
		h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
		h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(readinessErr),
			fmt.Sprintf("chapter finalize readiness failed: %v", readinessErr), processingReadinessFailureOutputs(readinessErr), "", 0)
		return
	}

	// Unix-seconds start of the current push attempt. RECORDING_END is keyed only
	// by stream name and carries no push/generation id; re-registering the channel
	// on restart narrows but does not close the window where a late event from the
	// retired push lands in the fresh channel, so it is rejected by comparing its
	// TimeStarted against this.
	chapterSpanMs := float64(0)
	if mediaEndMs > mediaStartMs {
		chapterSpanMs = float64(mediaEndMs - mediaStartMs)
	}
	if chapterSpanMs <= 0 {
		_, chapterSpanMs = sourceFromReadinessOutputs(streamOutputs)
	}
	// DVR segments hold only source tracks (the DVR push selects
	// video=source) and no transcode runs here, so Mist lineage names the
	// source tracks of this processing stream.
	chapterVideoSelector, selErr := h.processingVideoSelector(log, mistClient, streamName, originalProcessesJSON, streamOutputs, chapterSpanMs, nil)
	if selErr != nil {
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("track selection failed: %v", selErr), nil, "", 0)
		return
	}

	currentPushStartedAt := time.Now().Unix()
	pushID, pushTargetURI, pushErr := h.startProcessingSelectorPush(log, mistClient, streamName, stagedPath, chapterVideoSelector, originalProcessesJSON)
	if pushErr != nil {
		log.WithError(pushErr).Error("Chapter finalize: push_start failed")
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("push_start failed: %v", pushErr), nil, "", 0)
		return
	}

	// 5s cadence matches the recorder's push status refresh and feeds the
	// throughput sampler; push_list is controller-API-only (no stream wake, no
	// viewer count).
	progressTicker := time.NewTicker(5 * time.Second)
	defer progressTicker.Stop()
	stallWatch := newRecorderStallWatch(time.Now())
	var recordingEnd *ProcessingRecordingEndEvent
	pushStartWallMs := time.Now().UnixMilli()
	speedSampler := &processingSpeedSampler{}

	var awaitRecordingEnd recordingEndWait
	defer awaitRecordingEnd.stop()

	recordingEndIsStale := func(evt ProcessingRecordingEndEvent) bool {
		return recordingEndPredatesPush(evt.TimeStarted, currentPushStartedAt)
	}

loop:
	for {
		select {
		case pushEnd := <-doneCh:
			if ignoreRetiredPushEnd(log, pushEnd, pushID) {
				continue loop
			}
			// RECORDING_END is the authoritative completion signal and breaks
			// the loop, so a PUSH_END here always precedes it.
			awaitRecordingEnd.start(log, pushEnd)
			continue loop
		case <-awaitRecordingEnd.expired():
			h.reportRecordingOutputVanished(log, mistClient, send, req.GetJobId(), streamName, stagedPath, *awaitRecordingEnd.pushEnd)
			return
		case recEnd := <-recordingEndCh:
			if recordingEndIsStale(recEnd) {
				log.WithFields(logging.Fields{
					"time_started":    recEnd.TimeStarted,
					"push_started_at": currentPushStartedAt,
					"file_path":       recEnd.FilePath,
				}).Warn("Chapter finalize: ignoring stale RECORDING_END from a retired push")
				continue loop
			}
			recordingEnd = &recEnd
			log.WithFields(logging.Fields{
				"bytes":             recEnd.BytesWritten,
				"media_duration_ms": recEnd.MediaDurationMs,
				"file_path":         recEnd.FilePath,
				"exit_reason":       recEnd.ExitReason,
			}).Info("Chapter finalize: RECORDING_END received")
			if pushEnd, failed := awaitRecordingEnd.failedPush(); failed {
				h.reportFailedPushWithRecording(log, mistClient, send, req.GetJobId(), streamName, stagedPath, pushEnd, recEnd)
				return
			}
			break loop
		case evt := <-processExitCh:
			evtFields := processExitFields(evt)
			if shouldIgnoreProcessExit(evt, ignoredProcessExitBootCounts) {
				log.WithFields(evtFields).Debug("Chapter finalize: ignoring stale process exit from retired generation")
				continue
			}
			if failure := processingExitError(evt); processingOOMOutputs(failure) != nil {
				h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
				h.sendResult(send, req.GetJobId(), processingResultRetryable, failure.Error(), processingOOMOutputs(failure), "", 0)
				return
			}

			switch {
			case evt.Status == "unrecoverable" && isCriticalProcess(evt):
				log.WithFields(evtFields).Error("Chapter finalize: critical process unrecoverable")
				h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
				h.sendResult(send, req.GetJobId(), "failed",
					fmt.Sprintf("%s process failed: %s", evt.ProcessType, evt.Reason), nil, "", 0)
				return
			case evt.Status == "unrecoverable":
				log.WithFields(evtFields).Warn("Chapter finalize: non-critical process failed, continuing")
			case evt.Status == "retrying":
				log.WithFields(evtFields).Info("Chapter finalize: process retrying")
			case evt.Status == "clean":
				log.WithFields(evtFields).Info("Chapter finalize: process exited cleanly")
			}
		case <-progressTicker.C:
			recorder, stalledFor := stallWatch.observe(time.Now(), sampleProcessingRecorderProgress(mistClient, streamName, pushTargetURI, pushID, stagedPath))
			currentMs := recorder.mediaMs
			speedSampler.observe(time.Now().UnixMilli(), currentMs)
			spanMs := int64(chapterSpanMs)
			var progressPct int32
			if spanMs > 0 && currentMs > 0 {
				progressPct = int32(currentMs * 100 / spanMs)
				if progressPct > 100 {
					progressPct = 100
				}
			}
			h.sendProgress(send, req.GetJobId(), progressPct, currentMs, spanMs)
			if !awaitRecordingEnd.active() && stalledFor >= processingRecorderStallWindow {
				log.WithFields(recorderProgressFields(recorder)).Warn("Chapter finalize: recording stalled")
				h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
				h.sendResult(send, req.GetJobId(), "failed",
					fmt.Sprintf("chapter finalize recording stalled at %dms", recorder.mediaMs), nil, "", 0)
				return
			}
		case <-ctx.Done():
			h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
			if cause := context.Cause(ctx); !errors.Is(cause, context.DeadlineExceeded) {
				log.WithError(cause).Info("Chapter finalize canceled")
				h.sendResult(send, req.GetJobId(), "failed", cause.Error(), nil, "", 0)
				return
			}
			log.Warn("Chapter finalize: deadline exceeded")
			h.sendResult(send, req.GetJobId(), "failed",
				fmt.Sprintf("chapter finalize timeout (%s)", deadline), nil, "", 0)
			return
		}
	}

	// recordingEnd is set here: the loop only breaks from the recordingEndCh
	// case; every other terminal path returns.
	if err := validateProcessingRecordingEnd(*recordingEnd, stagedPath); err != nil {
		log.WithError(err).WithFields(logging.Fields{
			"bytes":             recordingEnd.BytesWritten,
			"media_duration_ms": recordingEnd.MediaDurationMs,
			"file_path":         recordingEnd.FilePath,
			"exit_reason":       recordingEnd.ExitReason,
			"human_reason":      recordingEnd.HumanExitReason,
		}).Error("Chapter finalize: recording validation failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
		status := failedRecordingStatus(log, mistClient, streamName, *recordingEnd)
		h.sendResult(send, req.GetJobId(), status,
			fmt.Sprintf("recording validation failed: %v", err), nil, "", 0)
		return
	}

	outputSizeBytes, err := waitForProcessingOutput(stagedPath, 5*time.Second)
	if err != nil {
		log.WithError(err).Error("Chapter finalize: output validation failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
		h.sendResult(send, req.GetJobId(), "failed",
			fmt.Sprintf("output validation failed: %v", err), nil, "", 0)
		return
	}

	if err := chapterOutputError(*recordingEnd, streamOutputs, chapterSpanMs, gaps); err != nil {
		log.WithError(err).WithFields(logging.Fields{
			"media_duration_ms":  recordingEnd.MediaDurationMs,
			"source_duration_ms": int64(chapterSpanMs),
		}).Error("Chapter finalize: output does not hold the chapter's media; refusing to publish")
		h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
		h.sendResult(send, req.GetJobId(), "failed", err.Error(), nil, "", 0)
		return
	}
	stopPreviousIndexers := func() {
		vodStream := "vod+" + req.GetArtifactHash()
		if err := mistClient.NukeStream(vodStream); err != nil {
			log.WithError(err).Debug("Chapter finalize: stopping the previous version's vod input returned an error; confirming it stopped")
		}
		if err := drainProcessingGeneration(log, mistClient, vodStream); err != nil {
			log.WithError(err).Error("Chapter finalize: the previous version's vod input did not stop; an index it writes later would describe the previous bytes")
		}
	}
	if err := publishChapterOutput(ctx, stagedPath, outputPath, stopPreviousIndexers); err != nil {
		if ctx.Err() != nil {
			h.sendResult(send, req.GetJobId(), "failed", context.Cause(ctx).Error(), nil, "", 0)
			return
		}
		log.WithError(err).Error("Chapter finalize: publishing the new version failed; the served version is unchanged")
		h.cleanupFailedProcessing(log, mistClient, streamName, stagedPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("publish chapter output: %v", err), nil, "", 0)
		return
	}
	// Merge stream-info outputs (duration_ms, resolution, video_codec,
	// audio_codec, bitrate_kbps, width, height, fps, audio_channels,
	// audio_sample_rate — see VodPipeline.updateVodMetadata) with the
	// chapter-specific keys. Foghorn's dvr_chapter_finalize_hook
	// upserts foghorn.vod_metadata from these.
	outputs := make(map[string]string, len(streamOutputs)+2)
	for k, v := range streamOutputs {
		outputs[k] = v
	}
	outputs["chapter_segment_count"] = strconv.Itoa(int(segmentCount))
	outputs["chapter_has_gaps"] = strconv.FormatBool(len(gaps) > 0)
	if len(gaps) > 0 {
		outputs["chapter_gap_ranges"] = chapterGapsOutput(gaps)
	}
	// MKV span = [first owned segment's media_start, last owned segment's
	// media_end). May differ from the scheduled chapter bounds when
	// chapter boundaries don't align with segment boundaries. Foghorn
	// persists these on the chapter row so the player anchors
	// video.currentTime to wall-clock without drift.
	if mediaStartMs > 0 && mediaEndMs > mediaStartMs {
		outputs["chapter_media_start_ms"] = strconv.FormatInt(mediaStartMs, 10)
		outputs["chapter_media_end_ms"] = strconv.FormatInt(mediaEndMs, 10)
	}
	outputs, speedFields := processingSpeedTelemetry(outputs, recordingEnd, speedSampler, pushStartWallMs)
	if errors.Is(context.Cause(ctx), errArtifactDeletedOnNode) {
		h.sendResult(send, req.GetJobId(), "failed", errArtifactDeletedOnNode.Error(), nil, "", 0)
		return
	}
	log.WithFields(speedFields).Info("Chapter finalize completed")
	// The validated RECORDING_END's tracks are authoritative (present=true), and
	// its measured muxed duration is the catalog duration.
	h.sendCompletedResult(send, req.GetJobId(), outputs, outputPath, outputSizeBytes, recordingEnd.MediaDurationMs, recordingEnd.FullTracks, true)
	log.Info("Chapter finalize result ready; it is published after cleanup")

	// Proactive DTSH generation, mirrored from the VOD processing path
	// (api_sidecar/internal/handlers/processing.go). Boot vod+<hash> in
	// Mist; the input writes a .dtsh sidecar that the freeze pipeline
	// uploads alongside the .mkv. Without this, dtsh_synced=true never
	// flips on the chapter artifact and the chapter row stays at
	// state='finalized' forever — reclaim never runs.
	//
	// GenerateDTSH waits up to its header window. If it still fails (Mist
	// busy, transient hiccup), background retries with backoff follow, so
	// finalized chapters reach frozen without waiting for a viewer to happen
	// to boot the asset first. It runs apart from the job: the result is
	// delivered when the handler returns, and the sidecar is vod+<hash> work
	// that does not need the processing stream.
	h.background.Add(1)
	go func() {
		defer h.background.Done()
		h.generateChapterDTSH(req.GetArtifactHash(), outputPath+".dtsh", log)
	}()
}

// generateChapterDTSH writes a finalized chapter's DTSH sidecar, then triggers
// a storage check so the .mkv and .dtsh freeze to S3 promptly. A failed first
// attempt is retried in the background, in this same goroutine.
func (h *ProcessingJobHandler) generateChapterDTSH(hash, dtshPath string, log *logrus.Entry) {
	ctx, release := nodeArtifactDeletions.trackWork(context.Background(), hash)
	defer release()
	if ctx.Err() != nil {
		return
	}
	vodStreamName := "vod+" + hash
	err := GenerateDTSHForPath(h.mistServerURL, vodStreamName, dtshPath, log)
	if ctx.Err() != nil {
		return
	}
	TriggerStorageCheck()
	if err != nil {
		log.WithError(err).Warn("Chapter finalize: DTSH generation failed, scheduling background retries")
		h.retryChapterDTSH(ctx, vodStreamName, dtshPath, log)
	}
}

// retryChapterDTSH retries DTSH generation for a finalized chapter
// artifact whose inline attempt failed. Bounded retries with backoff
// (1m → 5m → 15m → 30m → 60m) cover the realistic transient cases in
// this process. After they run out, Foghorn's chapter reclaim sweep keeps
// re-requesting the sidecar for finalized chapters without one
// (ListFinalizedChaptersMissingDTSH → TriggerDtshSync), and the vod
// incremental .dtsh sync regenerates it on demand.
func (h *ProcessingJobHandler) retryChapterDTSH(ctx context.Context, vodStreamName, dtshPath string, log *logrus.Entry) {
	backoffs := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 60 * time.Minute}
	for i, wait := range backoffs {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		case <-h.stopBackground:
			return
		}
		if err := GenerateDTSHForPath(h.mistServerURL, vodStreamName, dtshPath, log); err == nil {
			log.WithField("attempt", i+2).Info("Chapter finalize: DTSH generation succeeded on retry")
			TriggerStorageCheck()
			return
		}
	}
	log.Warn("Chapter finalize: local DTSH generation retries exhausted; Foghorn's reclaim sweep will re-request the sidecar")
}

// buildChapterHLS writes a VOD HLS manifest covering the chapter's
// source segments. Local files are referenced by absolute path; missing
// local files with a recovery URL are fetched into recoveryDir and
// referenced from there.
//
// Returns (count, gaps, mediaStartMs, mediaEndMs, terminalDetail, err).
// gaps lists the recording gaps inside the chapter. terminalDetail is
// non-empty only when the failure is deterministic and not worth
// retrying — no recovery URL for a missing segment, or the request
// has no source segments at all. A ledger validation failure carries a typed
// LedgerInconsistentError so it cannot be reported as physical source loss.
// Transient failures (S3 5xx,
// timeouts, network errors during recovery fetch) leave terminalDetail
// empty so the caller surfaces them as a retryable error rather than
// marking the chapter failed_source_missing.
func (h *ProcessingJobHandler) buildChapterHLS(
	ctx context.Context,
	log *logrus.Entry,
	req *ipcpb.ProcessingJobRequest,
	manifestPath, recoveryDir string,
) (int32, []chapterGap, int64, int64, string, error) {
	segs := req.GetSourceSegments()
	if len(segs) == 0 {
		return 0, nil, 0, 0, "no source segments", fmt.Errorf("chapter has no source segments")
	}

	// Source segments are owned by exactly one chapter (the one whose
	// range contains the segment's media_start_ms), so the chapter's
	// MKV spans [first_seg.start, last_seg.end). Chapter-range endpoints
	// (start_ms / end_ms) may differ from that span when the recording
	// begins/ends mid-bucket; that's expected, not a fault.
	ordered := make([]*ipcpb.DVRChapterSegmentRef, len(segs))
	copy(ordered, segs)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].GetMediaStartMs() < ordered[j].GetMediaStartMs()
	})
	gaps, ledgerDetail := chapterLedgerGaps(ordered)
	if ledgerDetail != "" {
		return 0, nil, 0, 0, ledgerDetail, &dvrpolicy.LedgerInconsistentError{Detail: ledgerDetail}
	}
	covered := ordered[0].GetMediaEndMs()
	for _, seg := range ordered[1:] {
		covered = max(covered, seg.GetMediaEndMs())
	}
	segs = ordered
	// The remux re-times every segment to its manifest start, so an overlap
	// between ledger rows drops the overlapped media. Segments of one
	// recording are continuous: a row that starts before the previous one
	// ended (Mist re-stamped it after a clock-offset shift) starts at that end.
	pdtStarts := make([]int64, len(ordered))
	var contiguousEnd int64
	for i, seg := range ordered {
		start := seg.GetMediaStartMs()
		if i > 0 && start < contiguousEnd {
			start = contiguousEnd
		}
		pdtStarts[i] = start
		contiguousEnd = start + seg.GetDurationMs()
	}
	actualMediaStartMs := ordered[0].GetMediaStartMs()
	actualMediaEndMs := max(covered, contiguousEnd)

	var maxDuration int64
	for _, s := range segs {
		if s.GetDurationMs() > maxDuration {
			maxDuration = s.GetDurationMs()
		}
	}
	targetDuration := (maxDuration + 999) / 1000 // ceil seconds
	if targetDuration < 1 {
		targetDuration = 6
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:6\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDuration)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")

	// Helmsman owns the DVR on-disk layout
	// (storage/dvr/<streamID>/<dvrHash>/segments/<name>). For active
	// DVRs the job's OutputDir is authoritative; for stopped DVRs
	// (chapter finalized after the recording ended) the active map is
	// empty and we fall back to a one-shot scan of storage/dvr/*/ for
	// a directory matching the dvr_hash. The scan is bounded — one
	// entry per stream — and only runs when the active lookup misses.
	storageRoot := config.GetStoragePath()
	resolveDVRDir := func() string {
		if job, ok := control.LookupActiveDVR(req.GetSourceDvrHash()); ok && job != nil {
			return job.OutputDir
		}
		dvrRoot := filepath.Join(storageRoot, "dvr")
		entries, err := os.ReadDir(dvrRoot)
		if err != nil {
			return ""
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			candidate := filepath.Join(dvrRoot, e.Name(), req.GetSourceDvrHash())
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				return candidate
			}
		}
		return ""
	}
	dvrDir := resolveDVRDir()
	localResolver := func(segmentName string) string {
		if dvrDir == "" {
			return ""
		}
		return filepath.Join(dvrDir, "segments", segmentName)
	}

	gapBefore := make(map[int]bool, len(gaps))
	for _, g := range gaps {
		gapBefore[g.beforeIndex] = true
	}
	var count int32
	for i, s := range segs {
		path := localResolver(s.GetSegmentName())
		if path != "" {
			if _, err := os.Stat(path); err != nil {
				path = ""
			}
		}
		if path == "" {
			if s.GetPresignedRecoveryUrl() == "" {
				return count, nil, 0, 0,
					fmt.Sprintf("segment %s missing locally and no recovery URL", s.GetSegmentName()),
					fmt.Errorf("source segment %q unavailable", s.GetSegmentName())
			}
			local := filepath.Join(recoveryDir, s.GetSegmentName())
			if err := fetchToFile(ctx, s.GetPresignedRecoveryUrl(), local); err != nil {
				// Recovery fetch failures (S3 5xx, timeout, network) are
				// transient — return an error with an empty
				// terminalDetail so the chapter retries on the next
				// queue tick.
				return count, nil, 0, 0, "",
					fmt.Errorf("recovery fetch for %q: %w", s.GetSegmentName(), err)
			}
			path = local
			// Recovery from S3 returns the bytes the recording wrote, so a
			// recovered segment leaves no gap in the chapter.
			log.WithField("segment_name", s.GetSegmentName()).Info("Chapter finalize: recovered segment from S3")
		}

		// A recording gap restarts the media timestamps (the encoder
		// reconnected), so the segment after it opens a new HLS
		// discontinuity sequence. Its PROGRAM-DATE-TIME keeps the gap's
		// wall-clock length in the remuxed timeline.
		if gapBefore[i] {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		// PROGRAM-DATE-TIME emits ISO-8601 of the segment's absolute
		// wall-clock start. Mist's input_hls forwards this to
		// UTCOffset → output_ebml writes DateUTC into the .mkv,
		// preserving the wall-clock through the remux.
		pdt := time.UnixMilli(pdtStarts[i]).UTC().Format(time.RFC3339Nano)
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", pdt)
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n", float64(s.GetDurationMs())/1000.0)
		fmt.Fprintf(&b, "%s\n", path)
		count++
	}
	b.WriteString("#EXT-X-ENDLIST\n")

	if err := os.WriteFile(manifestPath, []byte(b.String()), 0644); err != nil {
		return count, nil, 0, 0, "", fmt.Errorf("write chapter HLS manifest: %w", err)
	}
	return count, gaps, actualMediaStartMs, actualMediaEndMs, "", nil
}

// chapterGap is a recording gap inside a chapter: no segment covers
// [startMs, endMs), and the segment at beforeIndex (in media-start order)
// is the first one after it.
type chapterGap struct {
	startMs, endMs int64
	beforeIndex    int
}

// chapterLedgerGaps checks segments sorted by media start and returns the
// recording gaps between them. A space up to dvrpolicy.SegmentGapToleranceMs
// is timing drift. An overlap is a segment Mist re-stamped after a
// clock-offset shift; the manifest starts it where the previous one ended.
// A non-empty detail rejects a ledger that lists one segment twice, whose
// media would be remuxed twice, or that names a segment by anything but a
// plain file name, which would address a file outside the recording.
func chapterLedgerGaps(ordered []*ipcpb.DVRChapterSegmentRef) ([]chapterGap, string) {
	var gaps []chapterGap
	seen := make(map[string]bool, len(ordered))
	var covered int64
	for i, seg := range ordered {
		name := seg.GetSegmentName()
		if !dvrpolicy.ValidSegmentName(name) {
			return nil, fmt.Sprintf("segment name %.200q is not a plain file name", name)
		}
		if seen[name] {
			return nil, fmt.Sprintf("segment %s listed twice", name)
		}
		seen[name] = true
		if i > 0 && seg.GetMediaStartMs() > covered+dvrpolicy.SegmentGapToleranceMs {
			gaps = append(gaps, chapterGap{startMs: covered, endMs: seg.GetMediaStartMs(), beforeIndex: i})
		}
		covered = max(covered, seg.GetMediaEndMs())
	}
	return gaps, ""
}

// chapterGapsOutput renders gaps as comma-separated "startMs-endMs" Unix
// millisecond ranges for the chapter_gap_ranges output.
func chapterGapsOutput(gaps []chapterGap) string {
	ranges := make([]string, len(gaps))
	for i, g := range gaps {
		ranges[i] = fmt.Sprintf("%d-%d", g.startMs, g.endMs)
	}
	return strings.Join(ranges, ",")
}

// chapterOutputError is the last gate before a chapter remux is published.
// The chapter's authoritative span is its media bounds; the recording gaps
// inside it are not counted as missing output. Foghorn reclaims the chapter's
// source segments by the media range this job reports, so the output must
// hold every media kind the processing stream read from the segments (its
// readiness outputs), each over that media: a remux that kept only the audio,
// or video that stopped early, still has the full duration.
func chapterOutputError(recordingEnd ProcessingRecordingEndEvent, inputOutputs map[string]string, chapterSpanMs float64, gaps []chapterGap) error {
	contentMs := int64(chapterSpanMs) - chapterGapsTotalMs(gaps)
	if chapterSpanMs > 0 && contentMs-recordingEnd.MediaDurationMs > maxRenditionSpanShortfallMs {
		return fmt.Errorf("output duration %dms short of source %dms", recordingEnd.MediaDurationMs, int64(chapterSpanMs))
	}
	if chapterSpanMs <= 0 {
		contentMs = 0
	}
	if err := dvrpolicy.ChapterOutputCoverageError(recordingEnd.FullTracks,
		inputOutputs["video_codec"] != "", inputOutputs["audio_codec"] != "", contentMs); err != nil {
		return fmt.Errorf("output validation failed: %w", err)
	}
	return nil
}

// chapterGapsTotalMs is the summed length of the chapter's recording gaps.
func chapterGapsTotalMs(gaps []chapterGap) int64 {
	var total int64
	for _, g := range gaps {
		total += g.endMs - g.startMs
	}
	return total
}

// fetchToFile downloads url to dest atomically (write-and-rename) so
// a failed/partial fetch never leaves a half-written segment that
// later attempts would mistake for a complete file. Bounded by the
// passed-in ctx — chapter finalize's outer ctx has the job-deadline
// timeout, so a stalled S3 GET can't outlive the whole-job budget
// and recovery fetches share the same deadline as the push phase.
func fetchToFile(ctx context.Context, url, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	tmp := dest + ".partial"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

// chapterFinalizeDeadline is the dispatch deadline Foghorn sized to the
// chapter (twice its length, 30 min to 24 h); the same value drives Foghorn's
// stuck-finalizing recovery, so the node runs the job for all of it. A
// request without one gets an hour.
func chapterFinalizeDeadline(req *ipcpb.ProcessingJobRequest) (time.Duration, bool) {
	if dl := req.GetDeadlineUnixMs(); dl > 0 {
		remaining := time.Until(time.UnixMilli(dl))
		if remaining > 0 {
			return remaining, true
		}
		return 0, false
	}
	return time.Hour, true
}

// chapterStagingOutputPath is where one finalize attempt writes its .mkv: in
// the processing dir, named per attempt, so neither the served file nor a
// concurrent attempt's output is written to. The job id is reduced to
// filename-safe characters.
func chapterStagingOutputPath(procDir, artifactHash, jobID string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, jobID)
	return filepath.Join(procDir, artifactHash+".finalize-"+safe+".mkv")
}

// removeStaleChapterStagingOutputs removes the staged outputs an earlier
// attempt for the artifact left behind when Helmsman stopped mid-write. The
// caller holds the artifact's processing claim, so no attempt on this node is
// writing one.
func removeStaleChapterStagingOutputs(log *logrus.Entry, procDir, artifactHash string) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return
	}
	prefix := artifactHash + ".finalize-"
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || !strings.HasSuffix(e.Name(), ".mkv") {
			continue
		}
		cleanupProcessingStagePath(log, filepath.Join(procDir, e.Name()))
	}
}

// publishChapterOutput makes a validated staged output the served file. The
// rename replaces the served path in one step: a reader that opened the
// previous version keeps its bytes, the next open gets the new one. When the
// processing dir is on another filesystem the output is first copied next to
// the served path under a name no scanner treats as media. The .dtsh and .gop
// of the previous version describe its bytes, so they are removed; the DTSH
// boot that follows writes the new header. A vod+ input that opened the
// previous version can still write its index after the rename, so
// stopIndexers stops it before the sidecars are removed: anything it wrote
// before it stopped goes with them, and no input of the previous version is
// left to write one later.
func publishChapterOutput(ctx context.Context, stagedPath, servedPath string, stopIndexers func()) error {
	if err := nodeArtifactDeletions.publishFile(ctx, stagedPath, servedPath); err != nil {
		if !errors.Is(err, syscall.EXDEV) {
			return err
		}
		if err := copyChapterOutputBeside(ctx, stagedPath, servedPath); err != nil {
			return err
		}
		if err := os.Remove(stagedPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if stopIndexers != nil {
		stopIndexers()
	}
	for _, sidecar := range []string{servedPath + ".dtsh", servedPath + ".gop"} {
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove previous %s: %w", filepath.Base(sidecar), err)
		}
	}
	return nil
}

func copyChapterOutputBeside(ctx context.Context, stagedPath, servedPath string) error {
	tmp := filepath.Join(filepath.Dir(servedPath), "."+filepath.Base(servedPath)+".publishing")
	src, err := os.Open(stagedPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	if copyErr == nil {
		copyErr = dst.Sync()
	}
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil {
		copyErr = nodeArtifactDeletions.publishFile(ctx, tmp, servedPath)
	}
	if copyErr != nil {
		_ = os.Remove(tmp)
	}
	return copyErr
}
