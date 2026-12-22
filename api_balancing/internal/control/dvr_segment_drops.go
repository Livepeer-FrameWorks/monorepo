package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// A chapter reclaim makes Helmsman report hundreds of dropped segments at
// once, and Helmsman resends every report Foghorn refuses. Reports are applied
// by a fixed number of workers on the background pool, so a flood of them
// occupies neither the foreground pool nor more than dvrSegmentDropWorkers
// connections. A report's deadline starts when a worker takes it: time spent
// queued never fails a report, which would only make Helmsman send it again.
//
// Reports of uploaded segments for one recording, node and reason are applied
// together, with one owner check and one UPDATE per batch. A report of a
// segment lost before upload may have to insert its own ledger row, so it is
// applied alone.

const (
	dvrSegmentDropWorkers   = 2
	dvrSegmentDropBatchMax  = 500
	dvrSegmentDropQueueMax  = 16384
	dvrSegmentDropWriteTime = 15 * time.Second
)

var errDVRSegmentDropQueueFull = errors.New("dvr segment drop queue is full")

type dvrSegmentDropKey struct {
	dvrHash, nodeID, reason string
	uploaded                bool
}

type dvrSegmentDropReport struct {
	req    *ipcpb.DVRSegmentDropped
	logger logging.Logger
	done   chan error
}

// dvrSegmentDropWriter queues reports per key and serves the keys in turn, so
// a recording with many reports cannot hold back the others.
type dvrSegmentDropWriter struct {
	mu      sync.Mutex
	queued  int
	pending map[dvrSegmentDropKey][]dvrSegmentDropReport
	ready   []dvrSegmentDropKey
	workers int
	apply   func(key dvrSegmentDropKey, batch []dvrSegmentDropReport) error
}

var dvrSegmentDrops = newDVRSegmentDropWriter(applyDVRSegmentDrops)

func newDVRSegmentDropWriter(apply func(dvrSegmentDropKey, []dvrSegmentDropReport) error) *dvrSegmentDropWriter {
	return &dvrSegmentDropWriter{pending: make(map[dvrSegmentDropKey][]dvrSegmentDropReport), apply: apply}
}

// submit queues one report and returns once its outcome is known.
func (w *dvrSegmentDropWriter) submit(key dvrSegmentDropKey, req *ipcpb.DVRSegmentDropped, logger logging.Logger) error {
	report := dvrSegmentDropReport{req: req, logger: logger, done: make(chan error, 1)}
	w.mu.Lock()
	if w.queued >= dvrSegmentDropQueueMax {
		w.mu.Unlock()
		return errDVRSegmentDropQueueFull
	}
	w.queued++
	if _, scheduled := w.pending[key]; !scheduled {
		w.ready = append(w.ready, key)
	}
	w.pending[key] = append(w.pending[key], report)
	if w.workers < dvrSegmentDropWorkers {
		w.workers++
		go w.work()
	}
	w.mu.Unlock()
	return <-report.done
}

// work applies batches until no key is ready.
func (w *dvrSegmentDropWriter) work() {
	for {
		key, batch, ok := w.next()
		if !ok {
			return
		}
		err := w.apply(key, batch)
		for _, report := range batch {
			report.done <- err
		}
	}
}

func (w *dvrSegmentDropWriter) next() (dvrSegmentDropKey, []dvrSegmentDropReport, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.ready) == 0 {
		w.workers--
		return dvrSegmentDropKey{}, nil, false
	}
	key := w.ready[0]
	w.ready = w.ready[1:]
	reports := w.pending[key]
	size := 1
	if key.uploaded {
		size = min(len(reports), dvrSegmentDropBatchMax)
	}
	batch := reports[:size:size]
	if len(reports) > size {
		w.pending[key] = reports[size:]
		w.ready = append(w.ready, key)
	} else {
		delete(w.pending, key)
	}
	w.queued -= size
	return key, batch, true
}

// applyDVRSegmentDrops applies one batch. Its error applies to every report
// in the batch: the single UPDATE either committed for all of them or none.
//
// A report says the reporting node's copy of a segment is gone, and it feeds
// proof of loss, so only the node holding the segment may make it: the row's
// node_id, or for a row recorded before segments carried their node, any node
// that held the recording. Reports for segments of other nodes are refused and
// logged; refusing them is final, so Helmsman does not send them again. The
// reporting node is the control stream's authenticated identity, never a
// field of the report.
func applyDVRSegmentDrops(key dvrSegmentDropKey, batch []dvrSegmentDropReport) error {
	ctx, cancel := context.WithTimeout(context.Background(), dvrSegmentDropWriteTime)
	defer cancel()
	first := batch[0]
	conn := backgroundDB()
	log := first.logger.WithFields(logging.Fields{
		"dvr_hash": key.dvrHash,
		"reason":   key.reason,
		"node_id":  key.nodeID,
	})
	tenantID, found, err := dvrOwnerTenantOn(ctx, conn, key.dvrHash)
	if err != nil || !found {
		log.WithError(err).Warn("Ignoring DVR segment dropped: no tenant-owned DVR row for hash (or lookup failed)")
		if err != nil {
			return fmt.Errorf("resolve dvr owner tenant: %w", err)
		}
		return nil
	}

	names := make([]string, 0, len(batch))
	seen := make(map[string]struct{}, len(batch))
	for _, report := range batch {
		name := report.req.GetSegmentName()
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	keys := make(map[string]string, len(names))
	accepted, unrecorded, err := dvrSegmentsHeldBy(ctx, conn, tenantID, key.dvrHash, key.nodeID, names, "dropped", keys, log)
	if err != nil {
		return err
	}

	if !key.uploaded {
		switch {
		case len(accepted) == 1:
			stored, size, headErr := storedDVRSegmentObject(ctx, keys[accepted[0]])
			if headErr != nil {
				return fmt.Errorf("look up dropped dvr segment %s: %w", accepted[0], headErr)
			}
			if stored {
				// The node's copy is gone, but its upload reached storage
				// before the node's report of it did: the segment is stored,
				// not lost.
				log.WithField("segment_name", accepted[0]).Info("DVR segment reported lost before upload is in storage; recording it uploaded")
				return applyDVRUploadedBatch(&dvrUploadedBatch{dvrHash: key.dvrHash, nodeID: key.nodeID, reports: []dvrUploadedReport{
					{segmentName: accepted[0], sizeBytes: size},
				}}, first.logger)
			}
		case len(unrecorded) == 1:
			// A segment the ledger has no row for has no holder yet: the
			// recording's dispatched node reports it, as it does for the
			// segments it records.
			authorized, authErr := dvrReportNodeAuthorizedOn(ctx, conn, key.dvrHash, tenantID, key.nodeID, dvrAuthStrict)
			if authErr != nil || !authorized {
				log.WithError(authErr).WithField("segment_name", first.req.GetSegmentName()).
					Warn("Ignoring DVR segment dropped: unrecorded segment reported by a node that is not the dispatched recording owner (or lookup failed)")
				if authErr != nil {
					return fmt.Errorf("verify dvr segment reporting node: %w", authErr)
				}
				return nil
			}
		default:
			return nil
		}
		return applyLostDVRSegment(ctx, conn, tenantID, key, first)
	}
	if len(accepted) == 0 {
		return nil
	}

	changed, err := markDVRSegmentsDropped(ctx, conn, tenantID, key.dvrHash, accepted, key.reason, key.nodeID, true)
	if err != nil {
		log.WithError(err).WithField("segments", len(accepted)).Error("Failed to mark DVR segments dropped")
		return fmt.Errorf("mark dvr segments dropped: %w", err)
	}
	log.WithFields(logging.Fields{
		"segments": len(accepted),
		"changed":  changed,
	}).Debug("Recorded local DVR segment deletions")
	return nil
}

// storedDVRSegmentObject reports whether storage holds a non-empty object
// under key, and its size. Without an object store or a key nothing is stored.
func storedDVRSegmentObject(ctx context.Context, key string) (bool, int64, error) {
	if s3Client == nil || key == "" {
		return false, 0, nil
	}
	headCtx, cancel := context.WithTimeout(ctx, dvrUploadHeadTimeout)
	defer cancel()
	exists, size, _, err := s3Client.HeadObjectInfo(headCtx, key)
	if err != nil {
		return false, 0, err
	}
	return exists && size > 0, size, nil
}

// dvrRecordingNode reports whether nodeID held the recording: it has an
// artifact_nodes row for it, or it is the recording's dispatched node.
func dvrRecordingNode(ctx context.Context, conn *sql.DB, tenantID, dvrHash, nodeID string) (bool, error) {
	if nodeID == "" {
		return false, nil
	}
	nodes, err := foghorndb.New(conn).ListDVRRecordingNodeIDs(ctx, dvrHash)
	if err != nil {
		return false, fmt.Errorf("list dvr recording nodes: %w", err)
	}
	if slices.Contains(nodes, nodeID) {
		return true, nil
	}
	dispatched, err := dvrReportNodeAuthorizedOn(ctx, conn, dvrHash, tenantID, nodeID, dvrAuthStrict)
	if err != nil {
		return false, fmt.Errorf("verify dvr segment reporting node: %w", err)
	}
	return dispatched, nil
}

// dvrSegmentsHeldBy splits names into the segments nodeID holds and those the
// ledger has no row for, and logs the rest, segments another node holds, as
// refused reports of the given kind.
func dvrSegmentsHeldBy(ctx context.Context, conn *sql.DB, tenantID, dvrHash, nodeID string, names []string, report string, keys map[string]string, log *logrus.Entry) (accepted, unrecorded []string, err error) {
	holders := make(map[string]string, len(names))
	for chunk := range slices.Chunk(names, dvrSegmentLookupChunk) {
		rows, lookupErr := foghorndb.New(conn).ListDVRSegmentHolders(ctx, foghorndb.ListDVRSegmentHoldersParams{
			ArtifactHash: dvrHash, SegmentNames: chunk, TenantID: tenantID,
		})
		if lookupErr != nil {
			return nil, nil, fmt.Errorf("lookup dvr segment holders: %w", lookupErr)
		}
		for _, row := range rows {
			holders[row.SegmentName] = row.NodeID
			if keys != nil {
				keys[row.SegmentName] = row.S3Key
			}
		}
	}
	recordingNode, recordingNodesRead := false, false
	var refused []string
	refusedHolders := map[string]struct{}{}
	for _, name := range names {
		holder, recorded := holders[name]
		switch {
		case !recorded:
			unrecorded = append(unrecorded, name)
			continue
		case holder == nodeID:
			accepted = append(accepted, name)
			continue
		case holder == "":
			if !recordingNodesRead {
				var listErr error
				if recordingNode, listErr = dvrRecordingNode(ctx, conn, tenantID, dvrHash, nodeID); listErr != nil {
					return nil, nil, listErr
				}
				recordingNodesRead = true
			}
			if recordingNode {
				accepted = append(accepted, name)
				continue
			}
		}
		refused = append(refused, name)
		refusedHolders[holder] = struct{}{}
	}
	if len(refused) > 0 {
		log.WithFields(logging.Fields{
			"refused":         len(refused),
			"first_refused":   refused[0],
			"segment_holders": slices.Sorted(maps.Keys(refusedHolders)),
		}).Warn("Refusing DVR segment " + report + ": the reporting node does not hold these segments")
	}
	return accepted, unrecorded, nil
}

func applyLostDVRSegment(ctx context.Context, conn *sql.DB, tenantID string, key dvrSegmentDropKey, report dvrSegmentDropReport) error {
	req := report.req
	log := report.logger.WithFields(logging.Fields{
		"dvr_hash":     key.dvrHash,
		"segment_name": req.GetSegmentName(),
		"reason":       key.reason,
		"duration_ms":  req.GetDurationMs(),
		"node_id":      key.nodeID,
	})
	changed, err := recordLostDVRSegment(
		ctx, conn, tenantID, key.dvrHash, req.GetSegmentName(), key.reason, key.nodeID,
		req.GetMediaStartMs(), req.GetMediaEndMs(), req.GetDurationMs(), int64(req.GetSizeBytes()),
	)
	if err != nil {
		log.WithError(err).Error("Failed to mark DVR segment dropped")
		return fmt.Errorf("mark dvr segment dropped: %w", err)
	}
	if !changed {
		// The segment is already uploaded, reclaimed or recorded as dropped;
		// a repeated report is not a new loss.
		log.Debug("DVR segment drop changed nothing: segment already uploaded or terminal")
		return nil
	}
	// This is the data-loss case. Chapter finalization for any overlapping
	// chapter falls through to failed_source_missing if both local and S3
	// recovery are exhausted for this segment.
	log.Warn("DVR segment lost before S3 upload; chapter finalization may degrade")
	return nil
}
