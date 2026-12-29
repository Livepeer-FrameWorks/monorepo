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

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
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

// An edge sends the segment records of all its recordings at once after a
// reconnect. Records of one recording from one node that arrive within
// dvrRecordBatchWindow of the first share one owner check, one ledger
// transaction (one lock of the recording's row) and one progress write, up to
// dvrRecordBatchMax records. One transaction per record queued each record
// behind the previous one's lock of the recording's row, a few round trips each,
// so over a slow database path a backlog ran past the reply deadline and held
// the row from the recording's stop. dvrSegmentRecordLane bounds how many
// batches run at once, so a reconnect leaves foreground connections for
// playback and publishing.
const (
	dvrRecordBatchWindow = 50 * time.Millisecond
	dvrRecordBatchMax    = 256
)

var dvrSegmentRecordLane = make(chan struct{}, 4)

type dvrRecordReport struct {
	req    *ipcpb.RecordDVRSegmentRequest
	stream ipcpb.HelmsmanControl_ConnectServer
	done   chan struct{}
}

type dvrRecordBatch struct {
	dvrHash, nodeID string
	reports         []dvrRecordReport
	full            chan struct{}
}

var dvrRecordBatches = struct {
	mu   sync.Mutex
	open map[string]*dvrRecordBatch
}{open: make(map[string]*dvrRecordBatch)}

// processRecordDVRSegment handles RecordDVRSegmentRequest from the sidecar.
// Resolves the parent DVR's tenant + stream so the S3 prefix can be built,
// inserts a 'pending' ledger row (Foghorn-assigned sequence), mints a
// presigned PUT URL, and replies with the URL + s3_key + sequence. The record
// is applied together with the other records of the same recording that
// arrive with it (see dvrRecordBatchWindow); it returns once its reply was
// sent.
func processRecordDVRSegment(
	req *ipcpb.RecordDVRSegmentRequest,
	nodeID string,
	stream ipcpb.HelmsmanControl_ConnectServer,
	logger logging.Logger,
) {
	dvrHash := req.GetDvrHash()
	if dvrHash == "" || req.GetSegmentName() == "" {
		refuseRecordDVRSegment(dvrRecordReport{req: req, stream: stream}, "missing_dvr_hash_or_segment_name", logger)
		return
	}
	if !dvrpolicy.ValidSegmentName(req.GetSegmentName()) {
		logRefusedSegmentName("record", dvrHash, req.GetSegmentName(), nodeID, logger)
		refuseRecordDVRSegment(dvrRecordReport{req: req, stream: stream}, "invalid_segment_name", logger)
		return
	}
	done := make(chan struct{})
	key := nodeID + "\x00" + dvrHash
	dvrRecordBatches.mu.Lock()
	batch := dvrRecordBatches.open[key]
	if batch == nil {
		batch = &dvrRecordBatch{dvrHash: dvrHash, nodeID: nodeID, full: make(chan struct{})}
		dvrRecordBatches.open[key] = batch
		go runDVRRecordBatch(key, batch, logger)
	}
	batch.reports = append(batch.reports, dvrRecordReport{req: req, stream: stream, done: done})
	if len(batch.reports) >= dvrRecordBatchMax {
		delete(dvrRecordBatches.open, key)
		close(batch.full)
	}
	dvrRecordBatches.mu.Unlock()
	<-done
}

// runDVRRecordBatch closes the batch to new records after its window or once
// it is full, applies it in the lane and answers every record in it. The
// batch's deadline starts with its first record, since the sidecar's wait for
// each reply does.
func runDVRRecordBatch(key string, batch *dvrRecordBatch, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), recordDVRSegmentTimeout)
	defer cancel()
	timer := time.NewTimer(dvrRecordBatchWindow)
	select {
	case <-timer.C:
		dvrRecordBatches.mu.Lock()
		if dvrRecordBatches.open[key] == batch {
			delete(dvrRecordBatches.open, key)
		}
		dvrRecordBatches.mu.Unlock()
	case <-batch.full:
		timer.Stop()
	}
	defer func() {
		for _, r := range batch.reports {
			close(r.done)
		}
	}()
	select {
	case dvrSegmentRecordLane <- struct{}{}:
	case <-ctx.Done():
		logger.WithFields(logging.Fields{
			"dvr_hash": batch.dvrHash,
			"node_id":  batch.nodeID,
			"segments": len(batch.reports),
		}).Warn("DVR segment records waited past their deadline for the record lane")
		for _, r := range batch.reports {
			refuseRecordDVRSegment(r, "insert_failed", logger)
		}
		return
	}
	defer func() { <-dvrSegmentRecordLane }()
	applyDVRRecordBatch(ctx, batch, logger)
}

// applyDVRRecordBatch records every segment of the batch in one ledger
// transaction, scoped to the owning tenant, and answers each record. A node
// records only segments it holds (see InsertDVRSegments): after a recording
// moved, the node it moved from still records and uploads the segments on its
// disk, while only nodes that recorded the recording add new ones. A node that
// neither recorded the recording nor holds a segment of the batch is refused
// before the transaction, with no artifact_nodes revive, ledger row or
// presigned PUT URL; a lookup error fails closed.
func applyDVRRecordBatch(ctx context.Context, batch *dvrRecordBatch, logger logging.Logger) {
	dvrHash, nodeID := batch.dvrHash, batch.nodeID
	refuseAll := func(reason string) {
		for _, r := range batch.reports {
			refuseRecordDVRSegment(r, reason, logger)
		}
	}
	tenantID, streamName, ok := resolveDVRTenantAndStream(ctx, dvrHash, logger)
	if !ok {
		refuseAll("dvr_artifact_not_found")
		return
	}
	log := logger.WithFields(logging.Fields{
		"dvr_hash": dvrHash,
		"segments": len(batch.reports),
		"node_id":  nodeID,
	})
	recordingNode, chkErr := dvrRecordingNode(ctx, db, tenantID, dvrHash, nodeID)
	if chkErr == nil && !recordingNode {
		names := make([]string, len(batch.reports))
		for i, r := range batch.reports {
			names[i] = r.req.GetSegmentName()
		}
		var held []string
		held, _, chkErr = dvrSegmentsHeldBy(ctx, db, tenantID, dvrHash, nodeID, names, "records", nil, log)
		if chkErr == nil && len(held) == 0 {
			log.Warn("Rejecting DVR segment records: the reporting node neither recorded the recording nor holds these segments")
			refuseAll("not_recording_owner")
			return
		}
	}
	if chkErr != nil {
		log.WithError(chkErr).Warn("Rejecting DVR segment records: the reporting node's hold on the recording could not be checked")
		refuseAll("not_recording_owner")
		return
	}
	if s3Client == nil {
		refuseAll("s3_client_unavailable")
		return
	}
	s3Prefix := s3Client.BuildDVRS3Key(tenantID, streamName, dvrHash)

	// Insert ledger rows first so eviction-decision queries see the segments
	// even if an upload itself stalls or fails. Live trigger writes reject
	// terminal DVRs; startup reconciliation can opt in only after recovering
	// timing from a local DVR manifest.
	records := make([]DVRSegmentRecord, len(batch.reports))
	for i, r := range batch.reports {
		records[i] = DVRSegmentRecord{
			SegmentName: r.req.GetSegmentName(), S3Key: s3Prefix + "/segments/" + r.req.GetSegmentName(),
			MediaStartMs: r.req.GetMediaStartMs(), MediaEndMs: r.req.GetMediaEndMs(), DurationMs: r.req.GetDurationMs(),
			RecoveryInsert: r.req.GetRecoveryInsert(),
		}
	}
	results, err := InsertDVRSegments(ctx, tenantID, dvrHash, nodeID, recordingNode, records)
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"segments": len(records),
			"node_id":  nodeID,
		}).Error("Failed to insert DVR segment ledger rows")
		refuseAll("insert_failed")
		return
	}

	changed := false
	progress := int64(-1)
	for i, res := range results {
		switch {
		case errors.Is(res.Err, ErrDVRSegmentTerminal):
			refuseRecordDVRSegment(batch.reports[i], "dvr_terminal", logger)
		case errors.Is(res.Err, ErrDVRSegmentNotHolder):
			log.WithField("segment_name", batch.reports[i].req.GetSegmentName()).
				Warn("Refused DVR segment record: the reporting node does not hold the segment")
			refuseRecordDVRSegment(batch.reports[i], "not_segment_holder", logger)
		case errors.Is(res.Err, ErrDVRSegmentTimingMismatch):
			// Wrong file with the same name. Refuse to corrupt chapter
			// placement. Sidecar logs unreconciliable and leaves the ledger
			// alone.
			req := batch.reports[i].req
			logger.WithFields(logging.Fields{
				"dvr_hash":       dvrHash,
				"segment_name":   req.GetSegmentName(),
				"node_id":        nodeID,
				"media_start_ms": req.GetMediaStartMs(),
				"media_end_ms":   req.GetMediaEndMs(),
				"duration_ms":    req.GetDurationMs(),
			}).Warn("Refused DVR segment record: timing does not match ledger row")
			refuseRecordDVRSegment(batch.reports[i], "timing_mismatch", logger)
		case res.Err != nil:
			refuseRecordDVRSegment(batch.reports[i], "insert_failed", logger)
		default:
			changed = changed || !res.Repeat
			progress = max(progress, res.Sequence+1)
		}
	}

	// A new or healed row means the recording node holds a segment the ledger did not count as present, so
	// its copy is refreshed. A repeated record of a segment the ledger already held refreshes nothing: the
	// record that created the row refreshed the copy, on whichever replica answered it.
	if changed && db != nil && nodeID != "" {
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
	if progress > 0 {
		publishDVRSegmentProgress(ctx, dvrHash, "recording", progress, 0, nodeID, logger)
	}

	for i, res := range results {
		if res.Err != nil {
			continue
		}
		r := batch.reports[i]
		resp := &ipcpb.RecordDVRSegmentResponse{
			RequestId:   r.req.GetRequestId(),
			DvrHash:     dvrHash,
			SegmentName: r.req.GetSegmentName(),
			Accepted:    true,
			Sequence:    res.Sequence,
			S3Key:       records[i].S3Key,
		}
		// The object is already in S3 under this key. Accepted without a URL tells the sidecar
		// there is nothing to upload; a fresh PUT would re-send the bytes on every re-report.
		if !res.Uploaded {
			presignedURL, presignErr := s3Client.GeneratePresignedPUT(records[i].S3Key, presignTTL)
			if presignErr != nil {
				logger.WithError(presignErr).WithFields(logging.Fields{
					"dvr_hash":     dvrHash,
					"segment_name": r.req.GetSegmentName(),
				}).Error("Failed to generate presigned PUT URL for DVR segment")
				refuseRecordDVRSegment(r, "presign_failed", logger)
				continue
			}
			resp.PresignedPutUrl = presignedURL
			resp.UrlExpirySeconds = int64(presignTTL.Seconds())
		}
		sendRecordDVRSegmentResponse(r.stream, resp, logger)
	}
}

// logRefusedSegmentName records a segment report whose name could address
// something other than a file in the recording's segments directory. Refusing
// it is final: the same report can never become valid.
func logRefusedSegmentName(report, dvrHash, segmentName, nodeID string, logger logging.Logger) {
	logger.WithFields(logging.Fields{
		"report": report, "dvr_hash": dvrHash, "node_id": nodeID, "segment_name": fmt.Sprintf("%.200q", segmentName),
	}).Warn("Refusing DVR segment report: segment name is not a plain file name")
}

// refuseRecordDVRSegment answers one record with accepted=false and reason.
func refuseRecordDVRSegment(r dvrRecordReport, reason string, logger logging.Logger) {
	sendRecordDVRSegmentResponse(r.stream, &ipcpb.RecordDVRSegmentResponse{
		RequestId:   r.req.GetRequestId(),
		DvrHash:     r.req.GetDvrHash(),
		SegmentName: r.req.GetSegmentName(),
		Accepted:    false,
		Reason:      reason,
	}, logger)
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
	if !dvrpolicy.ValidSegmentName(segmentName) {
		logRefusedSegmentName("uploaded", dvrHash, segmentName, nodeID, logger)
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

// applyDVRUploadedBatch marks the batch's segments that the reporting node
// holds as uploaded, scoped to the owning tenant, and publishes the
// recording's progress. The holder is the segment row's node_id, or for a row
// recorded before segments carried their node, any node that held the
// recording, so the node a recording moved from still settles the uploads of
// the segments on its disk. Reports for segments another node holds are
// refused and logged; refusing them is final. A hash with no local DVR row is
// refused; a lookup error asks for the report again.
func applyDVRUploadedBatch(batch *dvrUploadedBatch, logger logging.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), dvrUploadedBatchTimout)
	defer cancel()
	log := logger.WithFields(logging.Fields{"dvr_hash": batch.dvrHash, "node_id": batch.nodeID})
	tenantID, found, err := dvrOwnerTenantOn(ctx, db, batch.dvrHash)
	if err != nil || !found {
		log.WithError(err).WithField("segment_name", batch.reports[0].segmentName).
			Warn("Ignoring DVR segment uploaded: no tenant-owned DVR row for hash (or lookup failed)")
		if err != nil {
			return fmt.Errorf("resolve dvr owner tenant: %w", err)
		}
		return nil
	}
	sizes := make(map[string]int64, len(batch.reports))
	reported := make([]string, 0, len(batch.reports))
	for _, report := range batch.reports {
		if _, seen := sizes[report.segmentName]; !seen {
			reported = append(reported, report.segmentName)
		}
		sizes[report.segmentName] = report.sizeBytes
	}
	keys := make(map[string]string, len(reported))
	names, _, err := dvrSegmentsHeldBy(ctx, db, tenantID, batch.dvrHash, batch.nodeID, reported, "uploaded", keys, log)
	if err != nil {
		return err
	}
	if names, err = confirmUploadedDVRObjects(ctx, names, sizes, keys, log); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	sizeList := make([]int64, len(names))
	for i, name := range names {
		sizeList[i] = sizes[name]
	}
	marked, parentStatus, markErr := MarkDVRSegmentsUploaded(ctx, tenantID, batch.dvrHash, batch.nodeID, names, sizeList)
	if markErr != nil {
		logger.WithError(markErr).WithFields(logging.Fields{
			"dvr_hash": batch.dvrHash,
			"segments": len(names),
			"node_id":  batch.nodeID,
		}).Error("Failed to mark DVR segments uploaded")
		return fmt.Errorf("mark dvr segments uploaded: %w", markErr)
	}
	if marked > 0 && parentStatus == "failed" {
		dvrUploadFollowups.Go(func() { repairDVRAfterUpload(batch.dvrHash, tenantID, batch.nodeID, logger) })
	}
	if marked > 0 && parentStatus == "completed_partial" {
		dvrUploadFollowups.Go(func() { repairPartialDVRAfterUpload(batch.dvrHash, tenantID, batch.nodeID, logger) })
	}
	if marked > 0 {
		dvrUploadFollowups.Go(func() { refinalizeChaptersAfterUpload(batch.dvrHash, tenantID, names, logger) })
	}
	count, size, err := DVRSegmentProgress(ctx, tenantID, batch.dvrHash)
	if err != nil {
		logger.WithError(err).WithField("dvr_hash", batch.dvrHash).Warn("Failed to aggregate DVR segment progress")
		return nil
	}
	publishDVRSegmentProgress(ctx, batch.dvrHash, "recording", count, size, batch.nodeID, logger)
	return nil
}

// trackedWork runs goroutines that outlive the call that started them and
// lets a caller wait until every one of them has returned.
type trackedWork struct {
	mu      sync.Mutex
	running int
	idle    chan struct{}
}

// Go runs fn on its own goroutine, counted until it returns.
func (w *trackedWork) Go(fn func()) {
	w.mu.Lock()
	if w.running == 0 {
		w.idle = make(chan struct{})
	}
	w.running++
	w.mu.Unlock()
	go func() {
		defer func() {
			w.mu.Lock()
			w.running--
			if w.running == 0 {
				close(w.idle)
			}
			w.mu.Unlock()
		}()
		fn()
	}()
}

// Wait returns once no goroutine started by Go is running, or with ctx's
// error when ctx ends first.
func (w *trackedWork) Wait(ctx context.Context) error {
	w.mu.Lock()
	if w.running == 0 {
		w.mu.Unlock()
		return nil
	}
	idle := w.idle
	w.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// dvrUploadFollowups holds the repairs and chapter requeues a stored segment
// starts after its report is answered. They use the process's database pools
// and state, so shutdown waits for them before those are closed.
var dvrUploadFollowups trackedWork

// WaitDVRUploadFollowups returns once the work stored segments started after
// their reports were answered has finished, or with ctx's error when ctx ends
// first.
func WaitDVRUploadFollowups(ctx context.Context) error {
	return dvrUploadFollowups.Wait(ctx)
}

// dvrUploadHeadTimeout bounds the storage lookup of one reported upload, and
// dvrUploadHeadWorkers the lookups of one batch that run at once.
const (
	dvrUploadHeadTimeout = 5 * time.Second
	dvrUploadHeadWorkers = 16
)

// confirmUploadedDVRObjects returns the reported segments whose object is in
// storage with the size the node reported. An 'uploaded' row is what eviction
// and reclaim delete the node's copy on, so a node's report alone does not make
// it: a missing object or one of another size is refused, and the row stays
// awaited for the node's retry. A failed lookup is returned so the report is
// delivered again. Without an object store there is nothing to look up.
func confirmUploadedDVRObjects(ctx context.Context, names []string, sizes map[string]int64, keys map[string]string, log *logrus.Entry) ([]string, error) {
	if s3Client == nil || len(names) == 0 {
		return names, nil
	}
	held := make([]bool, len(names))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(dvrUploadHeadWorkers)
	for i, name := range names {
		key := keys[name]
		if key == "" {
			log.WithField("segment_name", name).Warn("Refusing DVR segment uploaded: its ledger row names no storage key")
			continue
		}
		group.Go(func() error {
			headCtx, cancel := context.WithTimeout(groupCtx, dvrUploadHeadTimeout)
			defer cancel()
			exists, size, _, err := s3Client.HeadObjectInfo(headCtx, key)
			if err != nil {
				return fmt.Errorf("confirm uploaded dvr segment %s: %w", name, err)
			}
			if want := sizes[name]; !exists || (want > 0 && size != want) {
				log.WithFields(logging.Fields{
					"segment_name":   name,
					"s3_key":         key,
					"object_exists":  exists,
					"object_bytes":   size,
					"reported_bytes": want,
				}).Warn("Refusing DVR segment uploaded: storage does not hold the object the node reported")
				return nil
			}
			held[i] = true
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	confirmed := make([]string, 0, len(names))
	for i, name := range names {
		if held[i] {
			confirmed = append(confirmed, name)
		}
	}
	return confirmed, nil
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

// refinalizeChaptersAfterUpload finalizes again the chapters that lack one of
// the segments just stored: a finalized chapter whose artifact lacks it, or a
// chapter that failed for missing source before it was stored. It runs off the
// report path because a requeue waits for the recording's chapter mutation
// lock. A chapter missed here, for example one still finalizing when the
// segment arrived, is requeued by RebuildChaptersLackingStoredSegments, by the
// reclaim sweep before any of its segments is reclaimed, or by
// RepairSettledDVRs when its attempt failed.
func refinalizeChaptersAfterUpload(dvrHash, tenantID string, segmentNames []string, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), dvrUploadedBatchTimout)
	defer cancel()
	requeued, err := RefinalizeChaptersForStoredSegments(ctx, tenantID, dvrHash, "", segmentNames)
	if err != nil {
		logger.WithError(err).WithField("dvr_hash", dvrHash).Warn("Requeue of chapters lacking a stored segment did not finish")
		return
	}
	for _, c := range requeued {
		logger.WithFields(logging.Fields{"dvr_hash": dvrHash, "chapter_id": c.ChapterID}).
			Info("Chapter lacks a segment that reached storage; finalizing it again")
	}
}

// repairPartialDVRAfterUpload completes a completed_partial recording when the
// segments just stored were the last ones it missed. It runs off the report
// path because it waits for the recording's chapter mutation lock. A failed
// attempt leaves the recording partial; the next stored segment or an
// operator RefinalizeDVR tries again.
func repairPartialDVRAfterUpload(dvrHash, tenantID, nodeID string, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), dvrUploadedBatchTimout)
	defer cancel()
	result, err := RepairPartialDVR(ctx, dvrHash, tenantID, nodeID)
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{"dvr_hash": dvrHash, "node_id": nodeID}).
			Warn("Repair of a partial DVR after its segments uploaded did not finish")
		return
	}
	if !result.NoOp {
		logger.WithFields(logging.Fields{"dvr_hash": dvrHash, "node_id": nodeID}).Info("Repaired a partial DVR after its segments uploaded")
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
	if !dvrpolicy.ValidSegmentName(req.GetSegmentName()) {
		logRefusedSegmentName("dropped", req.GetDvrHash(), req.GetSegmentName(), nodeID, logger)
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

// restoreLookupTimeout bounds one restart reconciliation lookup, including its
// wait for a lookup slot. The sidecar waits 30 s for the reply.
var restoreLookupTimeout = 25 * time.Second

// restoreLookupsPerNode bounds how many reconciliation lookups of one node run
// at once. A reconnecting edge asks for every recording's local segments
// together; the lookups run on the background pool, and the bound keeps one
// edge from taking all of it.
const restoreLookupsPerNode = 2

var restoreLookupSlots = struct {
	mu    sync.Mutex
	nodes map[string]chan struct{}
	users map[string]int
}{nodes: make(map[string]chan struct{}), users: make(map[string]int)}

// acquireRestoreLookupSlot waits for one of nodeID's lookup slots. The
// returned release frees it; ok is false when ctx ended first.
func acquireRestoreLookupSlot(ctx context.Context, nodeID string) (release func(), ok bool) {
	restoreLookupSlots.mu.Lock()
	slots := restoreLookupSlots.nodes[nodeID]
	if slots == nil {
		slots = make(chan struct{}, restoreLookupsPerNode)
		restoreLookupSlots.nodes[nodeID] = slots
	}
	restoreLookupSlots.users[nodeID]++
	restoreLookupSlots.mu.Unlock()
	leave := func() {
		restoreLookupSlots.mu.Lock()
		restoreLookupSlots.users[nodeID]--
		if restoreLookupSlots.users[nodeID] == 0 {
			delete(restoreLookupSlots.users, nodeID)
			delete(restoreLookupSlots.nodes, nodeID)
		}
		restoreLookupSlots.mu.Unlock()
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots; leave() }, true
	case <-ctx.Done():
		leave()
		return nil, false
	}
}

// processRestoreLocalSegmentIndexRequest answers a sidecar restart
// reconciliation request. Bounded by the request size — the sidecar batches
// discovered (artifact_hash, segment_name) pairs from local disk and asks
// for ledger state per batch. Foghorn reads the ledger rows of those names
// on the background pool, at most restoreLookupsPerNode requests of one node
// at a time, and returns one DVRSegmentRef per matching ledger row. Names not
// in the ledger are omitted from the response (the sidecar interprets the
// absence as "this local file isn't tracked; treat as orphan and consider for
// cleanup"). A lookup that cannot read the ledger answers unavailable, which
// the sidecar treats as a failed call.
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

	if dvrHash == "" {
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), restoreLookupTimeout)
	defer cancel()
	release, ok := acquireRestoreLookupSlot(ctx, nodeID)
	if !ok {
		logger.WithFields(logging.Fields{
			"dvr_hash":   dvrHash,
			"node_id":    nodeID,
			"name_count": len(names),
		}).Warn("Restart reconciliation waited past its deadline for a lookup slot")
		resp.Unavailable = true
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}
	defer release()
	conn := backgroundDB()

	// Restart reconciliation reads this DVR's ledger; only the dispatched recording owner may, scoped to
	// the owning tenant. A non-owner (or a hash with no local DVR row) gets an empty response (no tracked
	// segments disclosed). Fail closed on the owner-lookup query error.
	tenantID, found, ownErr := dvrOwnerTenantOn(ctx, conn, dvrHash)
	if ownErr != nil || !found {
		resp.Unavailable = ownErr != nil
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}
	if authorized, chkErr := dvrReportNodeAuthorizedOn(ctx, conn, dvrHash, tenantID, nodeID, dvrAuthStrict); chkErr != nil || !authorized {
		logger.WithError(chkErr).WithFields(logging.Fields{
			"dvr_hash":   dvrHash,
			"node_id":    nodeID,
			"name_count": len(names),
		}).Warn("Refusing restart reconciliation: reporting node is not the dispatched recording owner (or lookup failed)")
		resp.Unavailable = chkErr != nil
		sendRestoreLocalSegmentIndexResponse(stream, resp, logger)
		return
	}

	// A request without names asks for the recording's state alone: a restarted Helmsman whose
	// recording directory holds no segment yet.
	var rows []DVRSegmentRow
	var err error
	if len(names) > 0 {
		rows, err = LookupDVRSegmentsByName(ctx, tenantID, dvrHash, names)
	}
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash":   dvrHash,
			"node_id":    nodeID,
			"name_count": len(names),
		}).Error("Failed to look up DVR segments by name for restart reconciliation")
		resp.Unavailable = true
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
			LossUnconfirmed: r.Status == "lost_local" &&
				r.DropReason.String == DVRSegmentDropUploadUnfinished,
			// presigned_get_url intentionally empty — restart reconciliation
			// is a metadata refresh, not a download request. The sidecar
			// only needs to know what's tracked vs. orphan and what state
			// each tracked segment is in.
		})
		_ = size
	}
	// A restarted Helmsman adopts a recording whose writer is gone only on this
	// answer; a read error leaves both fields empty, which it treats as no.
	if owner, ownerErr := foghorndb.New(conn).GetDVRReportAuthorization(ctx, foghorndb.GetDVRReportAuthorizationParams{ArtifactHash: dvrHash, TenantID: tenantID}); ownerErr == nil {
		resp.RecordingStatus = owner.Status.String
		resp.RecordingNodeId = owner.DispatchNode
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
