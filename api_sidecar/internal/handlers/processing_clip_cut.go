package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// clipCutRecord describes the cut of a clip of expiring media. The cut stays
// in the processing dir until Foghorn says its job ended: a later attempt of
// the job publishes it again, because the source may no longer hold the range.
// The record is written before the cut starts, so a cut interrupted by a
// restart is cleaned up too; Bytes is 0 until the cut is complete.
type clipCutRecord struct {
	JobID          string   `json:"job_id"`
	TenantID       string   `json:"tenant_id"`
	ArtifactHash   string   `json:"artifact_hash"`
	File           string   `json:"file"`
	Bytes          int64    `json:"bytes"`
	SourceTracks   []uint64 `json:"source_tracks"`
	DeadlineUnixMs int64    `json:"deadline_unix_ms"`
}

const (
	clipCutRecordSuffix = ".cut.json"
	// clipCutLifetime bounds a cut whose job came without a deadline.
	clipCutLifetime      = 24 * time.Hour
	clipCutSweepInterval = time.Minute
	// clipCutSweepBatch is the most jobs asked about in one request.
	clipCutSweepBatch = 500
)

func newClipCutRecord(req *ipcpb.ProcessingJobRequest) clipCutRecord {
	deadline := req.GetDeadlineUnixMs()
	if deadline <= 0 {
		deadline = time.Now().Add(clipCutLifetime).UnixMilli()
	}
	return clipCutRecord{
		JobID: req.GetJobId(), TenantID: req.GetTenantId(), ArtifactHash: req.GetArtifactHash(),
		File: req.GetArtifactHash() + processingSourceExt(req), DeadlineUnixMs: deadline,
	}
}

func clipCutRecordPath(procDir, artifactHash string) string {
	return filepath.Join(procDir, artifactHash+clipCutRecordSuffix)
}

func (r clipCutRecord) write(procDir string) error {
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := clipCutRecordPath(procDir, r.ArtifactHash)
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		_ = os.Remove(path + ".tmp")
	}
	return err
}

func readClipCutRecord(path string) (clipCutRecord, error) {
	var r clipCutRecord
	raw, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, err
	}
	if r.ArtifactHash == "" || filepath.Base(path) != r.ArtifactHash+clipCutRecordSuffix || filepath.Base(r.File) != r.File || !strings.HasPrefix(r.File, r.ArtifactHash+".") {
		return r, errors.New("clip cut record names another file")
	}
	return r, nil
}

// keptClipCut returns the complete cut an earlier attempt of the job left.
func keptClipCut(procDir string, req *ipcpb.ProcessingJobRequest) (clipCutRecord, string, bool) {
	r, err := readClipCutRecord(clipCutRecordPath(procDir, req.GetArtifactHash()))
	if err != nil || r.JobID != req.GetJobId() || r.Bytes <= 0 {
		return clipCutRecord{}, "", false
	}
	path := filepath.Join(procDir, r.File)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != r.Bytes {
		return clipCutRecord{}, "", false
	}
	return r, path, true
}

// removeClipCut removes the cut before its record, so a removal that stops
// halfway is finished by the next sweep.
func removeClipCut(log *logrus.Entry, procDir string, r clipCutRecord) {
	path := filepath.Join(procDir, r.File)
	cleanupProcessingStagePath(log, path+".partial")
	cleanupProcessingStagePath(log, path)
	if _, err := os.Stat(path); err == nil {
		return
	}
	if err := os.Remove(clipCutRecordPath(procDir, r.ArtifactHash)); err != nil && !os.IsNotExist(err) {
		log.WithError(err).WithField("artifact_hash", r.ArtifactHash).Warn("Failed to remove a clip cut record")
	}
}

// removeClipCutSidecars removes what Mist wrote beside the cut in an earlier
// attempt; an index of a stream that was stopped can be incomplete.
func removeClipCutSidecars(path string) {
	_ = os.Remove(path + ".dtsh")
	_ = os.Remove(path + ".gop")
	_ = os.RemoveAll(path + ".blocks")
}

// cutClip returns the clip's cut and the numbers of its source tracks: the cut
// an earlier attempt of the job kept, or a new one read from the source.
func (h *ProcessingJobHandler) cutClip(ctx context.Context, log *logrus.Entry, req *ipcpb.ProcessingJobRequest, sourceURL string, reporter *processingReporter, expires time.Time) (string, map[uint64]bool, error) {
	procDir := filepath.Join(h.storagePath, "processing")
	if kept, path, ok := keptClipCut(procDir, req); ok {
		log.WithField("staged_path", path).Info("Clip: publishing the cut an earlier attempt kept")
		removeClipCutSidecars(path)
		numbers := make(map[uint64]bool, len(kept.SourceTracks))
		for _, n := range kept.SourceTracks {
			numbers[n] = true
		}
		return path, numbers, nil
	}
	leave, err := reporter.waitForClipLane(ctx, clipCutLane, req.GetTenantId(), expires)
	if err != nil {
		return "", nil, err
	}
	defer leave()
	record := newClipCutRecord(req)
	if old, readErr := readClipCutRecord(clipCutRecordPath(procDir, req.GetArtifactHash())); readErr == nil {
		removeClipCut(log, procDir, old)
	}
	if err = record.write(procDir); err != nil {
		return "", nil, &clipCutError{stage: "clip cut record failed", err: err}
	}
	numbers, err := probeClipSourceTrackNumbers(context.Background(), processingSourceClient(req), sourceURL)
	if err != nil {
		removeClipCut(log, procDir, record)
		return "", nil, &clipCutError{stage: "clip source track probe failed", err: err}
	}
	path, err := h.stageProcessingSource(log, req, sourceURL)
	if err != nil {
		removeClipCut(log, procDir, record)
		return "", nil, &clipCutError{stage: "clip source stage failed", err: err}
	}
	info, err := os.Stat(path)
	if err == nil {
		record.Bytes = info.Size()
		for n, source := range numbers {
			if source {
				record.SourceTracks = append(record.SourceTracks, n)
			}
		}
		err = record.write(procDir)
	}
	if err != nil {
		removeClipCut(log, procDir, record)
		return "", nil, &clipCutError{stage: "clip cut record failed", err: err}
	}
	return path, numbers, nil
}

// clipCutError is a failed read of the clip's source, as opposed to the end of
// the wait for a place.
type clipCutError struct {
	stage string
	err   error
}

func (e *clipCutError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *clipCutError) Unwrap() error { return e.err }

// runClipCutSweep removes the cuts of ended jobs until stop is closed. ended
// asks Foghorn which of the jobs have ended.
func runClipCutSweep(stop <-chan struct{}, storagePath string, logger logging.Logger, ended func(context.Context, []*ipcpb.HeldClipCut) ([]string, error)) {
	ticker := time.NewTicker(clipCutSweepInterval)
	defer ticker.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			sweepClipCuts(ctx, storagePath, logger, ended)
		}
	}
}

func sweepClipCuts(ctx context.Context, storagePath string, logger logging.Logger, ended func(context.Context, []*ipcpb.HeldClipCut) ([]string, error)) {
	procDir := filepath.Join(storagePath, "processing")
	entries, err := os.ReadDir(procDir)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.WithError(err).Warn("Clip cuts could not be listed")
		}
		return
	}
	log := logger.WithField("dir", procDir)
	idle := func(r clipCutRecord) bool { return !HasPendingJob("processing+" + r.ArtifactHash) }
	held := make(map[string]clipCutRecord)
	var ask []*ipcpb.HeldClipCut
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), clipCutRecordSuffix) {
			continue
		}
		r, err := readClipCutRecord(filepath.Join(procDir, e.Name()))
		if err != nil {
			log.WithError(err).WithField("file", e.Name()).Warn("Unreadable clip cut record")
			continue
		}
		if !idle(r) {
			continue
		}
		if nodeArtifactDeletions.deletedRecently(r.ArtifactHash) || time.Now().UnixMilli() > r.DeadlineUnixMs {
			removeClipCut(log, procDir, r)
			continue
		}
		held[r.JobID] = r
		ask = append(ask, &ipcpb.HeldClipCut{JobId: r.JobID, TenantId: r.TenantID})
	}
	for len(ask) > 0 {
		n := min(len(ask), clipCutSweepBatch)
		jobIDs, err := ended(ctx, ask[:n])
		if err != nil {
			log.WithError(err).Debug("Foghorn did not say which clip cuts can go")
			return
		}
		ask = ask[n:]
		for _, id := range jobIDs {
			if r, ok := held[id]; ok && idle(r) {
				removeClipCut(log, procDir, r)
			}
		}
	}
}
