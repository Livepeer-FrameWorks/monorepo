package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// DVR PER-SEGMENT LEDGER — control-stream handlers (Foghorn side)
// The sidecar reports each Mist RECORDING_SEGMENT to Foghorn before
// uploading to S3. Foghorn assigns a monotonic sequence, mints a presigned
// PUT URL, and persists a 'pending' row in foghorn.dvr_segments. After the
// upload completes the sidecar reports MarkDVRSegmentUploaded, transitioning
// the row to 'uploaded'. Forced evictions report DVRSegmentDropped — those
// transition the row to deleted_local (was_uploaded=true) or lost_local
// (was_uploaded=false). Chapters that overlap a lost row fail
// finalization with state=failed_source_missing.

// presignTTL is how long an issued presigned PUT URL is valid. The sidecar
// uploads immediately on receipt; allowing a generous TTL covers transient
// retries without re-asking Foghorn for a fresh URL.
const presignTTL = 15 * time.Minute

// recordDVRSegmentTimeout bounds one RecordDVRSegment exchange. The sidecar waits
// 30 s for the reply, so the ledger write gets enough room to ride out a
// multi-second database write stall (a WAL fsync stall on every replica or a
// tablet leader move) and still answer before the sidecar gives up.
const recordDVRSegmentTimeout = 20 * time.Second

// dvrRecordingNodeTouchTimeout bounds the best-effort artifact_nodes refresh that
// follows a new ledger row, so a stalled refresh cannot hold the reply the
// sidecar is waiting for.
const dvrRecordingNodeTouchTimeout = 5 * time.Second

// processRecordDVRSegment handles RecordDVRSegmentRequest from the sidecar.
// Resolves the parent DVR's tenant + stream so the S3 prefix can be built,
// inserts a 'pending' ledger row (Foghorn-assigned sequence), mints a
// presigned PUT URL, and replies with the URL + s3_key + sequence.
func processRecordDVRSegment(
	req *ipcpb.RecordDVRSegmentRequest,
	nodeID string,
	stream ipcpb.HelmsmanControl_ConnectServer,
	logger logging.Logger,
) {
	requestID := req.GetRequestId()
	dvrHash := req.GetDvrHash()
	segmentName := req.GetSegmentName()

	if dvrHash == "" || segmentName == "" {
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    false,
			Reason:      "missing_dvr_hash_or_segment_name",
		}, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), recordDVRSegmentTimeout)
	defer cancel()

	tenantID, streamName, ok := resolveDVRTenantAndStream(ctx, dvrHash, logger)
	if !ok {
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    false,
			Reason:      "dvr_artifact_not_found",
		}, logger)
		return
	}

	// Bind the segment op to the dispatched recording owner BEFORE any mutation, strictly and scoped to
	// the owning tenant: only the node this DVR was dispatched to may revive artifact_nodes, insert a
	// ledger row, or mint a presigned PUT URL. A non-owner (stale/reassigned/foreign) node — or a
	// terminal row whose owner mismatches — is rejected with no side effect; fail closed on the
	// owner-lookup query error.
	if authorized, chkErr := dvrReportNodeAuthorized(ctx, dvrHash, tenantID, nodeID, dvrAuthStrict); chkErr != nil || !authorized {
		logger.WithError(chkErr).WithFields(logging.Fields{
			"dvr_hash":     dvrHash,
			"segment_name": segmentName,
			"node_id":      nodeID,
		}).Warn("Rejecting DVR segment record: reporting node is not the dispatched recording owner (or lookup failed)")
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    false,
			Reason:      "not_recording_owner",
		}, logger)
		return
	}

	if s3Client == nil {
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    false,
			Reason:      "s3_client_unavailable",
		}, logger)
		return
	}
	s3Prefix := s3Client.BuildDVRS3Key(tenantID, streamName, dvrHash)
	s3Key := s3Prefix + "/segments/" + segmentName

	// Insert ledger row first so eviction-decision queries see the segment
	// even if the upload itself stalls or fails. Live trigger writes reject
	// terminal DVRs; startup reconciliation can opt in only after recovering
	// timing from a local DVR manifest.
	sequence, uploaded, repeat, err := InsertDVRSegment(
		ctx,
		tenantID,
		dvrHash, segmentName, s3Key,
		req.GetMediaStartMs(), req.GetMediaEndMs(), req.GetDurationMs(),
		req.GetRecoveryInsert(),
	)
	if err != nil {
		reason := "insert_failed"
		switch {
		case errors.Is(err, ErrDVRSegmentTerminal):
			reason = "dvr_terminal"
		case errors.Is(err, ErrDVRSegmentTimingMismatch):
			// Wrong file with the same name. Refuse to corrupt chapter
			// placement. Sidecar logs unreconciliable and leaves the ledger
			// alone.
			reason = "timing_mismatch"
			logger.WithFields(logging.Fields{
				"dvr_hash":       dvrHash,
				"segment_name":   segmentName,
				"node_id":        nodeID,
				"media_start_ms": req.GetMediaStartMs(),
				"media_end_ms":   req.GetMediaEndMs(),
				"duration_ms":    req.GetDurationMs(),
			}).Warn("Refused DVR segment record: timing does not match ledger row")
		default:
			logger.WithError(err).WithFields(logging.Fields{
				"dvr_hash":     dvrHash,
				"segment_name": segmentName,
				"node_id":      nodeID,
			}).Error("Failed to insert DVR segment ledger row")
		}
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    false,
			Reason:      reason,
		}, logger)
		return
	}

	// A new or healed row means the recording node holds a segment the ledger did not count as present, so
	// its copy is refreshed. A repeated record of a segment the ledger already held refreshes nothing: the
	// record that created the row refreshed the copy, on whichever replica answered it.
	if !repeat && db != nil && nodeID != "" {
		touchCtx, touchCancel := context.WithTimeout(ctx, dvrRecordingNodeTouchTimeout)
		if touchErr := foghorndb.New(db).TouchDVRRecordingNode(touchCtx, foghorndb.TouchDVRRecordingNodeParams{
			ArtifactHash: dvrHash, NodeID: nodeID,
		}); touchErr != nil {
			logger.WithError(touchErr).WithFields(logging.Fields{
				"dvr_hash": dvrHash,
				"node_id":  nodeID,
			}).Warn("Failed to refresh active DVR recording node from segment trigger")
		} else if rerr := RefreshNodeCopy(touchCtx, dvrHash, nodeID); rerr != nil {
			logger.WithError(rerr).WithField("dvr_hash", dvrHash).Warn("Failed to emit node-copy GAINED after DVR segment refresh")
		}
		touchCancel()
	}
	publishDVRSegmentProgress(ctx, dvrHash, "recording", sequence+1, 0, nodeID, logger)

	// The object is already in S3 under this key. Accepted without a URL tells the sidecar
	// there is nothing to upload; a fresh PUT would re-send the bytes on every re-report.
	if uploaded {
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    true,
			Sequence:    sequence,
			S3Key:       s3Key,
		}, logger)
		return
	}

	presignedURL, err := s3Client.GeneratePresignedPUT(s3Key, presignTTL)
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash":     dvrHash,
			"segment_name": segmentName,
		}).Error("Failed to generate presigned PUT URL for DVR segment")
		sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
			RequestId:   requestID,
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			Accepted:    false,
			Reason:      "presign_failed",
		}, logger)
		return
	}

	sendRecordDVRSegmentResponse(stream, &ipcpb.RecordDVRSegmentResponse{
		RequestId:        requestID,
		DvrHash:          dvrHash,
		SegmentName:      segmentName,
		Accepted:         true,
		Sequence:         sequence,
		S3Key:            s3Key,
		PresignedPutUrl:  presignedURL,
		UrlExpirySeconds: int64(presignTTL.Seconds()),
	}, logger)
}

// dvrSegmentReportOwner resolves the tenant owning dvrHash and checks that nodeID is its dispatched
// recording node. ok=false with a nil error is a final rejection; an error is a lookup that did not
// complete, so the report must be delivered again.
func dvrSegmentReportOwner(ctx context.Context, conn *sql.DB, dvrHash, segmentName, nodeID, report string, logger logging.Logger) (tenantID string, ok bool, err error) {
	fields := logging.Fields{"dvr_hash": dvrHash, "segment_name": segmentName, "node_id": nodeID}
	tenantID, found, ownErr := dvrOwnerTenantOn(ctx, conn, dvrHash)
	if ownErr != nil || !found {
		logger.WithError(ownErr).WithFields(fields).Warn("Ignoring DVR segment " + report + ": no tenant-owned DVR row for hash (or lookup failed)")
		if ownErr != nil {
			return "", false, fmt.Errorf("resolve dvr owner tenant: %w", ownErr)
		}
		return "", false, nil
	}
	authorized, chkErr := dvrReportNodeAuthorizedOn(ctx, conn, dvrHash, tenantID, nodeID, dvrAuthStrict)
	if chkErr != nil || !authorized {
		logger.WithError(chkErr).WithFields(fields).Warn("Ignoring DVR segment " + report + ": reporting node is not the dispatched recording owner (or lookup failed)")
		if chkErr != nil {
			return "", false, fmt.Errorf("verify dvr segment reporting node: %w", chkErr)
		}
		return "", false, nil
	}
	return tenantID, true, nil
}

// An edge sends its whole backlog of uploaded reports at once after a
// reconnect. The lane bounds how many batches run, so a backlog leaves
// foreground connections for playback and publishing. Dropped reports do not
// use it, so a reclaim does not delay the uploads of a live recording. A
// batch's deadline starts once it enters the lane; while its reports wait, the
// delivery tracker collapses their resends and Helmsman keeps their rows.
var dvrSegmentUploadedLane = make(chan struct{}, 3)

// Uploaded reports of one recording from one node that arrive within
// dvrUploadedBatchWindow of the first share one owner check, one marking
// statement and one progress read, up to dvrUploadedBatchMax reports. A
// recording that runs for days has an edge report thousands of segments at
// once; one statement per report, each with its own round trips to the
// database, would not keep up with a recording over a slow database path.
const (
	dvrUploadedBatchWindow = 50 * time.Millisecond
	dvrUploadedBatchMax    = 256
	dvrUploadedBatchTimout = 10 * time.Second
)

type dvrUploadedReport struct {
	segmentName string
	sizeBytes   int64
	done        chan error
}

type dvrUploadedBatch struct {
	dvrHash, nodeID string
	reports         []dvrUploadedReport
	full            chan struct{}
}

var dvrUploadedBatches = struct {
	mu   sync.Mutex
	open map[string]*dvrUploadedBatch
}{open: make(map[string]*dvrUploadedBatch)}

// processMarkDVRSegmentUploaded transitions a ledger row to 'uploaded' after
// the sidecar's S3 PUT confirmed, together with the other reports of the same
// recording that arrive with it (see dvrUploadedBatchWindow). It returns once
// the batch holding the report was applied; an error means the ledger was not
// updated and the report must be delivered again. Marking an already uploaded
// row is a no-op, since the sidecar may resend a mark.
func processMarkDVRSegmentUploaded(req *ipcpb.MarkDVRSegmentUploaded, nodeID string, logger logging.Logger) error {
	dvrHash := req.GetDvrHash()
	segmentName := req.GetSegmentName()
	if dvrHash == "" || segmentName == "" {
		return nil
	}
	done := make(chan error, 1)
	key := nodeID + "\x00" + dvrHash
	dvrUploadedBatches.mu.Lock()
	batch := dvrUploadedBatches.open[key]
	if batch == nil {
		batch = &dvrUploadedBatch{dvrHash: dvrHash, nodeID: nodeID, full: make(chan struct{})}
		dvrUploadedBatches.open[key] = batch
		go runDVRUploadedBatch(key, batch, logger)
	}
	batch.reports = append(batch.reports, dvrUploadedReport{segmentName: segmentName, sizeBytes: int64(req.GetSizeBytes()), done: done})
	if len(batch.reports) >= dvrUploadedBatchMax {
		delete(dvrUploadedBatches.open, key)
		close(batch.full)
	}
	dvrUploadedBatches.mu.Unlock()
	return <-done
}

// runDVRUploadedBatch closes the batch to new reports after its window or once
// it is full, applies it in the lane and answers every report in it.
func runDVRUploadedBatch(key string, batch *dvrUploadedBatch, logger logging.Logger) {
	timer := time.NewTimer(dvrUploadedBatchWindow)
	select {
	case <-timer.C:
		dvrUploadedBatches.mu.Lock()
		if dvrUploadedBatches.open[key] == batch {
			delete(dvrUploadedBatches.open, key)
		}
		dvrUploadedBatches.mu.Unlock()
	case <-batch.full:
		timer.Stop()
	}
	dvrSegmentUploadedLane <- struct{}{}
	err := applyDVRUploadedBatch(batch, logger)
	<-dvrSegmentUploadedLane
	for _, report := range batch.reports {
		report.done <- err
	}
}

// applyDVRUploadedBatch gates the (tenant-scoped) ledger mutation on the
// dispatched recording owner, then marks every segment of the batch and
// publishes the recording's progress. A non-owner reporting uploads for
// another node's recording is rejected with no mutation; a hash with no local
// DVR row is refused.
func applyDVRUploadedBatch(batch *dvrUploadedBatch, logger logging.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), dvrUploadedBatchTimout)
	defer cancel()
	tenantID, ok, err := dvrSegmentReportOwner(ctx, db, batch.dvrHash, batch.reports[0].segmentName, batch.nodeID, "uploaded", logger)
	if !ok {
		return err
	}
	sizes := make(map[string]int64, len(batch.reports))
	names := make([]string, 0, len(batch.reports))
	for _, report := range batch.reports {
		if _, seen := sizes[report.segmentName]; !seen {
			names = append(names, report.segmentName)
		}
		sizes[report.segmentName] = report.sizeBytes
	}
	sizeList := make([]int64, len(names))
	for i, name := range names {
		sizeList[i] = sizes[name]
	}
	marked, parentStatus, markErr := MarkDVRSegmentsUploaded(ctx, tenantID, batch.dvrHash, names, sizeList)
	if markErr != nil {
		logger.WithError(markErr).WithFields(logging.Fields{
			"dvr_hash": batch.dvrHash,
			"segments": len(names),
			"node_id":  batch.nodeID,
		}).Error("Failed to mark DVR segments uploaded")
		return fmt.Errorf("mark dvr segments uploaded: %w", markErr)
	}
	if marked > 0 && parentStatus == "failed" {
		go repairDVRAfterUpload(batch.dvrHash, tenantID, batch.nodeID, logger)
	}
	count, size, err := DVRSegmentProgress(ctx, tenantID, batch.dvrHash)
	if err != nil {
		logger.WithError(err).WithField("dvr_hash", batch.dvrHash).Warn("Failed to aggregate DVR segment progress")
		return nil
	}
	publishDVRSegmentProgress(ctx, batch.dvrHash, "recording", count, size, batch.nodeID, logger)
	return nil
}

// repairDVRAfterUpload finalizes again a failed recording whose segments the
// node uploaded after it failed. It runs off the report path: the repair waits
// for the node's remaining uploads, which arrive as further reports.
func repairDVRAfterUpload(dvrHash, tenantID, nodeID string, logger logging.Logger) {
	// The upload retry window plus the classification, chapter and completion writes.
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(FinalizeRetrySeconds)*time.Second+2*time.Minute)
	defer cancel()
	result, err := RepairFailedDVR(ctx, dvrHash, tenantID, nodeID)
	fields := logging.Fields{"dvr_hash": dvrHash, "node_id": nodeID, "status": result.ArtifactStatus}
	if err != nil {
		logger.WithError(err).WithFields(fields).Warn("Repair of a failed DVR after its segments uploaded did not finish")
		return
	}
	if !result.NoOp {
		logger.WithFields(fields).Info("Repaired a failed DVR after its segments uploaded")
	}
}

// processDVRSegmentDropped records a sidecar-reported eviction. was_uploaded
// distinguishes safe local cleanup (deleted_local; chapter finalization
// recovers from S3) from data loss (lost_local; chapters overlapping the
// row transition to failed_source_missing). It returns once dvrSegmentDrops
// has applied the report. An error means the ledger was not updated and the
// report must be delivered again.
func processDVRSegmentDropped(req *ipcpb.DVRSegmentDropped, nodeID string, logger logging.Logger) error {
	if req.GetDvrHash() == "" || req.GetSegmentName() == "" {
		return nil
	}
	reason := req.GetReason()
	if reason == "" {
		reason = "unspecified"
	}
	return dvrSegmentDrops.submit(dvrSegmentDropKey{
		dvrHash: req.GetDvrHash(), nodeID: nodeID, reason: reason, uploaded: req.GetWasUploaded(),
	}, req, logger)
}

// processEvictableSegmentsRequest answers an authoritative "which segments
// are safe to evict" query during sidecar storage-pressure passes.
func processEvictableSegmentsRequest(
	req *ipcpb.EvictableSegmentsRequest,
	nodeID string,
	stream ipcpb.HelmsmanControl_ConnectServer,
	logger logging.Logger,
) {
	requestID := req.GetRequestId()
	dvrHash := req.GetDvrHash()
	if dvrHash == "" {
		sendEvictableSegmentsResponse(stream, &ipcpb.EvictableSegmentsResponse{
			RequestId: requestID,
			DvrHash:   dvrHash,
		}, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Only the dispatched recording owner may drive local eviction for this DVR; a non-owner (or a hash
	// with no local DVR row) gets an empty (evict-nothing) answer. The owner check and the evictable
	// query are scoped to the owning tenant. Fail closed on the owner-lookup query error.
	tenantID, found, ownErr := dvrOwnerTenant(ctx, dvrHash)
	if ownErr != nil || !found {
		sendEvictableSegmentsResponse(stream, &ipcpb.EvictableSegmentsResponse{
			RequestId: requestID,
			DvrHash:   dvrHash,
		}, logger)
		return
	}
	if authorized, chkErr := dvrReportNodeAuthorized(ctx, dvrHash, tenantID, nodeID, dvrAuthStrict); chkErr != nil || !authorized {
		logger.WithError(chkErr).WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"node_id":  nodeID,
		}).Warn("Refusing evictable-segments answer: reporting node is not the dispatched recording owner (or lookup failed)")
		sendEvictableSegmentsResponse(stream, &ipcpb.EvictableSegmentsResponse{
			RequestId: requestID,
			DvrHash:   dvrHash,
		}, logger)
		return
	}

	// Effective window comes from dvr_window_seconds stamped on the artifact
	// at DVR start. Retention is post-end only and must not influence local
	// active-recording eviction. The final answer is clamped to uploaded rows
	// older than now-window, so the worst case is "evicts nothing".
	windowSeconds := int(4 * time.Hour / time.Second)
	if w := dvrEffectiveWindowSeconds(ctx, dvrHash); w > 0 {
		windowSeconds = w
	}

	names, err := ListEvictableDVRSegments(ctx, tenantID, dvrHash, windowSeconds, int(req.GetMaxCount()))
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"node_id":  nodeID,
		}).Error("Failed to list evictable DVR segments")
		sendEvictableSegmentsResponse(stream, &ipcpb.EvictableSegmentsResponse{
			RequestId: requestID,
			DvrHash:   dvrHash,
		}, logger)
		return
	}
	sendEvictableSegmentsResponse(stream, &ipcpb.EvictableSegmentsResponse{
		RequestId:    requestID,
		DvrHash:      dvrHash,
		SegmentNames: names,
	}, logger)
}

// resolveDVRTenantAndStream looks up tenant + stream from the artifacts row,
// falling back to Commodore.ResolveDVRHash if the local row is missing.
// Both are needed to construct the S3 prefix for the segment.
func resolveDVRTenantAndStream(ctx context.Context, dvrHash string, logger logging.Logger) (tenantID, streamName string, ok bool) {
	if db != nil {
		row, err := foghorndb.New(db).GetDVRTenantAndStream(ctx, dvrHash)
		if err == nil {
			tenantID = strings.TrimSpace(row.TenantID)
			streamName = strings.TrimSpace(row.StreamInternalName.String)
			if tenantID != "" && streamName != "" {
				return tenantID, streamName, true
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			logger.WithError(err).WithField("dvr_hash", dvrHash).Warn("artifact lookup failed")
		}
	}
	if CommodoreClient != nil {
		resp, resolveErr := CommodoreClient.ResolveDVRHash(ctx, dvrHash)
		if resolveErr == nil && resp.Found {
			return resp.TenantId, resp.StreamInternalName, resp.TenantId != "" && resp.StreamInternalName != ""
		}
	}
	return "", "", false
}

func publishDVRSegmentProgress(ctx context.Context, dvrHash, status string, segmentCount, sizeBytes int64, nodeID string, logger logging.Logger) {
	if dvrHash == "" || segmentCount < 0 || sizeBytes < 0 {
		return
	}
	if _, err := state.DefaultManager().ApplyDVRProgress(ctx, dvrHash, status, uint64(sizeBytes), uint32(segmentCount), nodeID); err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash":      dvrHash,
			"status":        status,
			"segment_count": segmentCount,
			"size_bytes":    sizeBytes,
		}).Warn("Failed to publish DVR segment progress")
	}
}

// dvrEffectiveWindowSeconds returns the resolved live seek window stamped
// onto the artifact at start time. Retention is independent and applies only
// after the DVR session ends.
func dvrEffectiveWindowSeconds(ctx context.Context, dvrHash string) int {
	if db == nil {
		return 0
	}
	window, err := foghorndb.New(db).GetDVREffectiveWindowSeconds(ctx, dvrHash)
	if err != nil {
		return 0
	}
	if !window.Valid || window.Int32 <= 0 {
		return 0
	}
	return int(window.Int32)
}

func sendRecordDVRSegmentResponse(stream ipcpb.HelmsmanControl_ConnectServer, resp *ipcpb.RecordDVRSegmentResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_RecordDvrSegmentResponse{RecordDvrSegmentResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash":     resp.GetDvrHash(),
			"segment_name": resp.GetSegmentName(),
		}).Error("Failed to send RecordDVRSegmentResponse")
	}
}

// processRestoreLocalSegmentIndexRequest answers a sidecar restart
// reconciliation request. Bounded by the request size — the sidecar batches
// discovered (artifact_hash, segment_name) pairs from local disk and asks
// for ledger state per batch. Foghorn does a single bounded query and
// returns one DVRSegmentRef per matching ledger row. Names not in the
// ledger are omitted from the response (the sidecar interprets the absence
// as "this local file isn't tracked; treat as orphan and consider for
// cleanup").
func processRestoreLocalSegmentIndexRequest(
	req *ipcpb.RestoreLocalSegmentIndexRequest,
	nodeID string,
	stream ipcpb.HelmsmanControl_ConnectServer,
	logger logging.Logger,
) {
	requestID := req.GetRequestId()
	dvrHash := req.GetDvrHash()
	names := req.GetSegmentNames()

	resp := &ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: requestID,
		DvrHash:   dvrHash,
	}

	if dvrHash == "" || len(names) == 0 {
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Restart reconciliation reads this DVR's ledger; only the dispatched recording owner may, scoped to
	// the owning tenant. A non-owner (or a hash with no local DVR row) gets an empty response (no tracked
	// segments disclosed). Fail closed on the owner-lookup query error.
	tenantID, found, ownErr := dvrOwnerTenant(ctx, dvrHash)
	if ownErr != nil || !found {
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}
	if authorized, chkErr := dvrReportNodeAuthorized(ctx, dvrHash, tenantID, nodeID, dvrAuthStrict); chkErr != nil || !authorized {
		logger.WithError(chkErr).WithFields(logging.Fields{
			"dvr_hash":   dvrHash,
			"node_id":    nodeID,
			"name_count": len(names),
		}).Warn("Refusing restart reconciliation: reporting node is not the dispatched recording owner (or lookup failed)")
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}

	rows, err := LookupDVRSegmentsByName(ctx, tenantID, dvrHash, names)
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash":   dvrHash,
			"node_id":    nodeID,
			"name_count": len(names),
		}).Error("Failed to look up DVR segments by name for restart reconciliation")
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}

	resp.Segments = make([]*ipcpb.DVRSegmentRef, 0, len(rows))
	for _, r := range rows {
		var size int64
		if r.SizeBytes.Valid {
			size = r.SizeBytes.Int64
		}
		resp.Segments = append(resp.Segments, &ipcpb.DVRSegmentRef{
			SegmentName:  r.SegmentName,
			S3Key:        r.S3Key,
			MediaStartMs: r.MediaStartMs,
			MediaEndMs:   r.MediaEndMs,
			DurationMs:   r.DurationMs,
			Status:       r.Status,
			Sequence:     r.Sequence,
			// presigned_get_url intentionally empty — restart reconciliation
			// is a metadata refresh, not a download request. The sidecar
			// only needs to know what's tracked vs. orphan and what state
			// each tracked segment is in.
		})
		_ = size
	}

	sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
}

func sendRestoreLocalSegmentIndexResponse(stream ipcpb.HelmsmanControl_ConnectServer, resp *ipcpb.RestoreLocalSegmentIndexResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_RestoreLocalSegmentIndexResponse{RestoreLocalSegmentIndexResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).WithField("dvr_hash", resp.GetDvrHash()).Error("Failed to send RestoreLocalSegmentIndexResponse")
	}
}

// SendRetryDVRSegmentUpload pushes a RetryDVRSegmentUpload to a sidecar by
// node_id. Best-effort: if the node isn't connected the call returns
// ErrNotConnected and the caller should treat the segment as still pending
// (FinalizeDVR will time it out into lost_local).
func SendRetryDVRSegmentUpload(nodeID string, req *ipcpb.RetryDVRSegmentUpload) error {
	if nodeID == "" {
		return ErrNotConnected
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_RetryDvrSegmentUpload{RetryDvrSegmentUpload: req},
	}
	return c.stream.Send(msg)
}

// SendReclaimDVRSegment asks the recording-origin Helmsman to delete
// local TS segment files after every overlapping chapter has reached
// state='frozen', relaying to the replica that holds the node's stream
// when this one does not. Idempotent on the sidecar side.
func SendReclaimDVRSegment(nodeID string, req *ipcpb.ReclaimDVRSegment) error {
	err := SendLocalReclaimDVRSegment(nodeID, req)
	if nodeID == "" || !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_ReclaimDvrSegment{ReclaimDvrSegment: req},
	}))
}

// SendLocalReclaimDVRSegment delivers a ReclaimDVRSegment on this replica's
// stream for nodeID, or returns ErrNotConnected.
func SendLocalReclaimDVRSegment(nodeID string, req *ipcpb.ReclaimDVRSegment) error {
	if nodeID == "" {
		return ErrNotConnected
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_ReclaimDvrSegment{ReclaimDvrSegment: req},
	}
	return c.stream.Send(msg)
}

func sendEvictableSegmentsResponse(stream ipcpb.HelmsmanControl_ConnectServer, resp *ipcpb.EvictableSegmentsResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_EvictableSegmentsResponse{EvictableSegmentsResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).WithField("dvr_hash", resp.GetDvrHash()).Error("Failed to send EvictableSegmentsResponse")
	}
}
