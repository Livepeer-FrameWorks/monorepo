package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// handleClip finalizes a clip — a live artifact cut from a stream's time range.
// Like DVR chapter finalize, a clip never runs a fresh transcode: it publishes
// the complete transcoded rendition set already present in the cut source
// material, otherwise the source passthrough, never a partial rendition set.
// The job's Livepeer/transcode config is stripped; the push selects tracks
// instead of muxing everything (video=all), and the whole-output duration gate
// fails the clip when neither a complete ladder nor a complete source exists.
func (h *ProcessingJobHandler) handleClip(req *ipcpb.ProcessingJobRequest, send func(*ipcpb.ControlMessage)) {
	log := h.logger.WithFields(logging.Fields{
		"job_id":        req.GetJobId(),
		"job_type":      req.GetJobType(),
		"artifact_hash": req.GetArtifactHash(),
	})
	log.Info("Clip processing job received")

	streamName := "processing+" + req.GetArtifactHash()

	doneCh, existingJobID, claimed := claimPendingJob(streamName, req.GetJobId())
	if !claimed {
		log.WithField("active_job_id", existingJobID).Warn("Clip: previous attempt still active, ignoring duplicate dispatch")
		return
	}
	reporter := newProcessingReporter(send, req.GetJobId())
	send = reporter.Send
	stopLease := reporter.StartLease(time.Minute)
	defer stopLease()
	defer releasePendingJob(streamName, req.GetJobId())
	defer clearProcessingProcessOverride(streamName, req.GetJobId())

	// Resolve + stage the clip source (a Mist /view cut) to local disk; Mist
	// reads the staged file through the STREAM_SOURCE override.
	sourceURL := strings.TrimSpace(req.GetSourceUrl())
	if sourceURL == "" {
		sourceURL = h.buildLocalProcessingSourceURL(req)
	}
	if sourceURL == "" {
		h.sendResult(send, req.GetJobId(), "failed", "clip processing source URL unavailable", nil, "", 0)
		return
	}
	// The staged cut carries no Mist lineage: record which of its tracks are
	// source tracks now, while the Mist that serves the cut still knows.
	var sourceNumbers map[uint64]bool
	var stagedSourcePath string
	expires, expiring := mist.ClipSourceExpiresAt(req.GetParams())
	if expiring {
		workCtx, endWork := h.clipWaitContext(req)
		defer endWork()
		leaveHold, holdErr := reporter.waitForClipLane(workCtx, clipHoldLane, req.GetTenantId(), expires)
		if holdErr != nil {
			h.reportEndedClipWait(log, send, req, holdErr)
			return
		}
		defer leaveHold()
		var cutErr error
		stagedSourcePath, sourceNumbers, cutErr = h.cutClip(workCtx, log, req, sourceURL, reporter, expires)
		if cutErr != nil {
			var failed *clipCutError
			if !errors.As(cutErr, &failed) {
				h.reportEndedClipWait(log, send, req, cutErr)
				return
			}
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(cutErr), cutErr.Error(), processingReadinessFailureOutputs(cutErr), "", 0)
			return
		}
		leavePublish, publishErr := reporter.waitForClipLane(workCtx, clipPublishLane, req.GetTenantId(), expires)
		if publishErr != nil {
			h.reportEndedClipWait(log, send, req, publishErr)
			return
		}
		defer leavePublish()
	} else {
		var probeErr, stageErr error
		sourceNumbers, probeErr = probeClipSourceTrackNumbers(context.Background(), processingSourceClient(req), sourceURL)
		if probeErr != nil {
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(probeErr), fmt.Sprintf("clip source track probe failed: %v", probeErr), processingReadinessFailureOutputs(probeErr), "", 0)
			return
		}
		stagedSourcePath, stageErr = h.stageProcessingSource(log, req, sourceURL)
		if stageErr != nil {
			h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(stageErr), fmt.Sprintf("clip source stage failed: %v", stageErr), processingReadinessFailureOutputs(stageErr), "", 0)
			return
		}
		defer cleanupProcessingStagePath(log, stagedSourcePath)
	}
	stagedTracks, headerErr := readStagedMKVTracks(stagedSourcePath)
	if headerErr != nil {
		if expiring {
			removeClipCut(log, filepath.Dir(stagedSourcePath), newClipCutRecord(req))
		}
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("clip staged source header: %v", headerErr), nil, "", 0)
		return
	}
	for _, t := range stagedTracks {
		if t.realtimeSkip != "" {
			log.WithFields(logging.Fields{"track_number": t.number, "reason": t.realtimeSkip}).Info("Clip: staged track is not part of the processing stream")
		}
	}
	if expiring {
		// The cut stays for the job's next attempt, so a failed publish is
		// retried instead of ending the clip.
		send = retryClipPublish(send, req.GetArtifactHash())
	}
	sourceIdentity := newClipSourceIdentity(stagedTracks, sourceNumbers)
	setProcessingSourceOverride(streamName, stagedSourcePath)
	log.WithField("staged_path", stagedSourcePath).Info("Staged clip source for processing")

	// Clips are live artifacts: strip the transcode so no fresh transcode runs.
	// Side processes (thumbnails) are kept; the push below selects either the
	// complete renditions already present in the cut or the source passthrough.
	effectiveProcessesJSON := mist.StripLivepeerProcesses(req.GetProcessesJson())
	if mist.HasLivepeerProcesses(effectiveProcessesJSON) {
		log.Warn("Clip: ignoring Livepeer process config")
		effectiveProcessesJSON = "[]"
	}
	if effectiveProcessesJSON != "" {
		if err := setProcessingProcessOverride(streamName, effectiveProcessesJSON, req.GetJobId(), processingOverrideExpiry(req)); err != nil {
			h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("persist clip processing policy: %v", err), nil, "", 0)
			return
		}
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

	// Clips land in the stream-scoped clips/ namespace Foghorn registered for
	// playback. outputPath is the attempt's staged recording: every failure
	// before the publish removes only it (processingOutput).
	output, outErr := h.prepareProcessingOutput(log, req, true)
	if outErr != nil {
		log.WithError(outErr).Error("Clip: failed to prepare output")
		h.sendResult(send, req.GetJobId(), "failed", outErr.Error(), nil, "", 0)
		return
	}
	outputPath := output.staged
	defer cleanupProcessingStagePath(log, output.staged)
	deletionCtx, releaseDeletionFence := nodeArtifactDeletions.trackWork(context.Background(), req.GetArtifactHash())
	defer releaseDeletionFence()

	ignoredProcessExitBootCounts := map[string]int{}
	streamOutputs, sourceDurationMs, readinessErr := h.waitForProcessingStreamReady(context.Background(), log, mistClient, req, streamName, effectiveProcessesJSON, processExitCh, nil, nil, ignoredProcessExitBootCounts)
	if readinessErr != nil {
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), processingReadinessFailureStatus(readinessErr), fmt.Sprintf("clip readiness failed: %v", readinessErr), processingReadinessFailureOutputs(readinessErr), "", 0)
		return
	}
	h.sendProgress(send, req.GetJobId(), 0, 0, sourceDurationMs)

	// Clip span: the staged cut is the ground truth of available material —
	// the requested range can exceed what the live buffer actually held (a
	// best-effort partial clip), so rendition completeness and the final
	// whole-output gate measure against the cut itself, not the request.
	clipSpanMs := float64(sourceDurationMs)
	if clipSpanMs <= 0 {
		clipSpanMs = clipRequestedSpanMs(req)
	}
	videoSelector, selErr := h.processingVideoSelector(log, mistClient, streamName, req.GetProcessesJson(), streamOutputs, clipSpanMs, sourceIdentity)
	if selErr != nil {
		log.WithError(selErr).Error("Clip: track selection failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("clip track selection failed: %v", selErr), nil, "", 0)
		return
	}

	// Unix-seconds start of the current push; RECORDING_END carries no
	// generation id, so a delayed event from a retired push is rejected by
	// comparing its TimeStarted against this.
	currentPushStartedAt := time.Now().Unix()
	pushID, pushTargetURI, pushErr := h.startProcessingSelectorPush(log, mistClient, streamName, outputPath, videoSelector, req.GetProcessesJson())
	if pushErr != nil {
		log.WithError(pushErr).Error("Clip: push_start failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("push_start failed: %v", pushErr), nil, "", 0)
		return
	}

	// 5s cadence matches the recorder's push status refresh and is
	// fine-grained enough to derive throughput for the completion telemetry;
	// push_list is controller-API-only, so it neither wakes the stream nor
	// counts as a viewer.
	progressTicker := time.NewTicker(5 * time.Second)
	defer progressTicker.Stop()
	absoluteTimeout := time.After(4 * time.Hour)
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
			h.reportRecordingOutputVanished(log, mistClient, send, req.GetJobId(), streamName, outputPath, *awaitRecordingEnd.pushEnd)
			return
		case recEnd := <-recordingEndCh:
			if recordingEndIsStale(recEnd) {
				log.WithFields(logging.Fields{
					"time_started":    recEnd.TimeStarted,
					"push_started_at": currentPushStartedAt,
					"file_path":       recEnd.FilePath,
				}).Warn("Clip: ignoring stale RECORDING_END from a retired push")
				continue loop
			}
			recordingEnd = &recEnd
			log.WithFields(logging.Fields{
				"bytes":             recEnd.BytesWritten,
				"media_duration_ms": recEnd.MediaDurationMs,
				"file_path":         recEnd.FilePath,
				"exit_reason":       recEnd.ExitReason,
			}).Info("Clip: RECORDING_END received")
			if pushEnd, failed := awaitRecordingEnd.failedPush(); failed {
				h.reportFailedPushWithRecording(log, mistClient, send, req.GetJobId(), streamName, outputPath, pushEnd, recEnd)
				return
			}
			break loop
		case evt := <-processExitCh:
			evtFields := processExitFields(evt)
			if shouldIgnoreProcessExit(evt, ignoredProcessExitBootCounts) {
				log.WithFields(evtFields).Debug("Clip: ignoring stale process exit from retired generation")
				continue
			}
			if failure := processingExitError(evt); processingOOMOutputs(failure) != nil {
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				h.sendResult(send, req.GetJobId(), processingResultRetryable, failure.Error(), processingOOMOutputs(failure), "", 0)
				return
			}

			switch {
			case criticalProcessFailed(evt):
				log.WithFields(evtFields).Error("Clip: critical process failed and will not be restarted")
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				h.sendResult(send, req.GetJobId(), "failed",
					fmt.Sprintf("%s process failed: %s", evt.ProcessType, evt.Reason), nil, "", 0)
				return
			case evt.Status == "unrecoverable":
				log.WithFields(evtFields).Warn("Clip: non-critical process failed, continuing")
			case evt.Status == "retrying":
				log.WithFields(evtFields).Info("Clip: process retrying")
			case evt.Status == "clean":
				log.WithFields(evtFields).Info("Clip: process exited cleanly")
			}
		case <-progressTicker.C:
			recorder, stalledFor := stallWatch.observe(time.Now(), sampleProcessingRecorderProgress(mistClient, streamName, pushTargetURI, pushID, outputPath))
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
			if !awaitRecordingEnd.active() && stalledFor >= processingRecorderStallWindow {
				log.WithFields(recorderProgressFields(recorder)).WithField("progress_pct", progressPct).Warn("Clip: recording stalled")
				h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
				h.sendResult(send, req.GetJobId(), "failed",
					fmt.Sprintf("clip stalled at %d%%", progressPct), nil, "", 0)
				return
			}
		case <-absoluteTimeout:
			log.Warn("Clip: absolute timeout exceeded")
			h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
			h.sendResult(send, req.GetJobId(), "failed", "absolute timeout exceeded (4h)", nil, "", 0)
			return
		}
	}

	// recordingEnd is guaranteed set here: the loop only breaks from the
	// recordingEndCh case; every other terminal path returns.
	if err := validateProcessingRecordingEnd(*recordingEnd, outputPath); err != nil {
		log.WithError(err).WithFields(logging.Fields{
			"bytes":             recordingEnd.BytesWritten,
			"media_duration_ms": recordingEnd.MediaDurationMs,
			"file_path":         recordingEnd.FilePath,
			"exit_reason":       recordingEnd.ExitReason,
		}).Error("Clip: recording validation failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		status := failedRecordingStatus(log, mistClient, streamName, *recordingEnd)
		h.sendResult(send, req.GetJobId(), status, fmt.Sprintf("recording validation failed: %v", err), nil, "", 0)
		return
	}

	outputSizeBytes, err := waitForProcessingOutput(outputPath, 5*time.Second)
	if err != nil {
		log.WithError(err).Error("Clip: output validation failed")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("output validation failed: %v", err), nil, "", 0)
		return
	}

	// Whole-output coverage gate. Track selection already chose complete
	// renditions or the source passthrough before push_start; this verifies the
	// push consumed the whole staged cut. Partial *coverage* (cut shorter than
	// the requested range because the live buffer didn't reach back that far)
	// is legitimate and publishes as a partial clip; a push that truncated the
	// cut material itself fails here.
	if err := clipOutputError(*recordingEnd, streamOutputs, clipSpanMs); err != nil {
		log.WithError(err).WithFields(logging.Fields{
			"media_duration_ms":  recordingEnd.MediaDurationMs,
			"source_duration_ms": int64(clipSpanMs),
		}).Error("Clip: output does not hold the cut source; refusing to publish")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", err.Error(), nil, "", 0)
		return
	}
	if requestedSpanMs := clipRequestedSpanMs(req); requestedSpanMs > 0 &&
		requestedSpanMs-float64(recordingEnd.MediaDurationMs) > maxRenditionSpanShortfallMs {
		log.WithFields(logging.Fields{
			"media_duration_ms": recordingEnd.MediaDurationMs,
			"requested_span_ms": int64(requestedSpanMs),
		}).Warn("Clip: source covered less than the requested range; publishing partial clip")
	}
	h.sendProgress(send, req.GetJobId(), 100, sourceDurationMs, sourceDurationMs)

	// DTSH generation is fatal for clips: a freshly-created clip must publish
	// with its sidecar so playback never wins the publish-vs-sidecar race. A
	// missing output_runtime_name leaves no runtime name to boot for sidecar
	// generation, so fail closed rather than publish a clip without one.
	vodStreamName := strings.TrimSpace(req.GetOutputRuntimeName())
	if vodStreamName == "" {
		send = reporter.Send // no attempt of this job can succeed
		log.Error("Clip: missing output_runtime_name; cannot generate DTSH before publication")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", "clip missing output_runtime_name for DTSH generation", nil, "", 0)
		return
	}
	_, servedErr := os.Stat(output.served)
	servedBefore := servedErr == nil
	if err := publishProcessedOutput(deletionCtx, outputPath, output.served, stopServedVODInput(log, mistClient, vodStreamName)); err != nil {
		log.WithError(err).Error("Clip: publishing the output failed; the served version is unchanged")
		h.cleanupFailedProcessing(log, mistClient, streamName, outputPath)
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("publish clip output: %v", err), nil, "", 0)
		return
	}
	dtshErr := withLocalVODSource(vodStreamName, output.served, func() error {
		return GenerateDTSHForPath(h.mistServerURL, vodStreamName, output.served+".dtsh", log)
	})
	if dtshErr != nil {
		log.WithError(dtshErr).Error("Clip DTSH generation failed; not reporting the clip")
		h.cleanupFailedProcessing(log, mistClient, streamName, "")
		// A clip this node served before the attempt keeps the validated new
		// bytes; Mist writes their header on first playback. A clip the attempt
		// placed first is removed, since nothing has reported it.
		if !servedBefore {
			cleanupProcessingStagePath(log, output.served)
		}
		h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("clip dtsh generation failed: %v", dtshErr), nil, "", 0)
		return
	}

	streamOutputs, speedFields := processingSpeedTelemetry(streamOutputs, recordingEnd, speedSampler, pushStartWallMs)
	log.WithFields(speedFields).Info("Clip processing completed")
	// recordingEnd is guaranteed set on this path, so tracks are authoritative (present=true).
	h.sendCompletedResult(send, req.GetJobId(), streamOutputs, output.served, outputSizeBytes, recordingEnd.MediaDurationMs, recordingEnd.FullTracks, true)
	log.Info("Clip processing result ready; it is published after cleanup")

	// Foghorn requests the first freeze once the completed result records this node's
	// copy; the storage check only reclaims space when the disk is under pressure.
	TriggerStorageCheck()
}

// clipWaitContext ends when the clip is deleted on this node, when Helmsman
// stops, or at the job's deadline.
func (h *ProcessingJobHandler) clipWaitContext(req *ipcpb.ProcessingJobRequest) (context.Context, func()) {
	parent := h.stopping
	if parent == nil {
		parent = context.Background()
	}
	cancel := func() {}
	if deadline := req.GetDeadlineUnixMs(); deadline > 0 {
		parent, cancel = context.WithDeadline(parent, time.UnixMilli(deadline))
	}
	ctx, release := nodeArtifactDeletions.trackWork(parent, req.GetArtifactHash())
	return ctx, func() {
		release()
		cancel()
	}
}

// reportEndedClipWait reports a clip whose wait for a place ended without one.
// When Helmsman stops nothing is reported: Foghorn sends the job again after
// the restart, and a cut already made is used then.
func (h *ProcessingJobHandler) reportEndedClipWait(log *logrus.Entry, send func(*ipcpb.ControlMessage), req *ipcpb.ProcessingJobRequest, cause error) {
	if errors.Is(cause, context.Canceled) {
		log.Info("Clip: Helmsman stops while the clip waits for its turn")
		return
	}
	log.WithError(cause).Warn("Clip: the wait for a place ended")
	removeClipCut(log, filepath.Join(h.storagePath, "processing"), newClipCutRecord(req))
	h.sendResult(send, req.GetJobId(), "failed", fmt.Sprintf("clip ended while it waited for its turn: %v", cause), nil, "", 0)
}

// retryClipPublish reports a failure as retryable, unless the clip was deleted.
func retryClipPublish(send func(*ipcpb.ControlMessage), artifactHash string) func(*ipcpb.ControlMessage) {
	return func(msg *ipcpb.ControlMessage) {
		if result := msg.GetProcessingJobResult(); result.GetStatus() == "failed" && !nodeArtifactDeletions.deletedRecently(artifactHash) {
			result.Status = processingResultRetryable
		}
		send(msg)
	}
}

// clipRequestedSpanMs returns the clip's requested duration in ms from the
// source range params, or 0 when unavailable.
func clipRequestedSpanMs(req *ipcpb.ProcessingJobRequest) float64 {
	params := req.GetParams()
	startUnix, startErr := strconv.ParseInt(params["source_start_unix"], 10, 64)
	stopUnix, stopErr := strconv.ParseInt(params["source_stop_unix"], 10, 64)
	if startErr == nil && stopErr == nil && stopUnix > startUnix {
		return float64((stopUnix - startUnix) * 1000)
	}
	return 0
}
