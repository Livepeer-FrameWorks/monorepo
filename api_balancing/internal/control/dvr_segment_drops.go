package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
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
func applyDVRSegmentDrops(key dvrSegmentDropKey, batch []dvrSegmentDropReport) error {
	ctx, cancel := context.WithTimeout(context.Background(), dvrSegmentDropWriteTime)
	defer cancel()
	first := batch[0]
	conn := backgroundDB()
	// Same tenant-scoped owner gate as the uploaded path: the mutation keys on (artifact_hash,
	// segment_name), so a non-owner reporting a drop for another node's recording is rejected with no
	// mutation, and a hash with no local DVR row is refused. Fail closed on the owner-lookup query error.
	tenantID, ok, err := dvrSegmentReportOwner(ctx, conn, key.dvrHash, first.req.GetSegmentName(), key.nodeID, "dropped", first.logger)
	if !ok {
		return err
	}
	if !key.uploaded {
		return applyLostDVRSegment(ctx, conn, tenantID, key, first)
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
	changed, err := markDVRSegmentsDropped(ctx, conn, tenantID, key.dvrHash, names, key.reason, true)
	if err != nil {
		first.logger.WithError(err).WithFields(logging.Fields{
			"dvr_hash": key.dvrHash,
			"segments": len(names),
			"reason":   key.reason,
			"node_id":  key.nodeID,
		}).Error("Failed to mark DVR segments dropped")
		return fmt.Errorf("mark dvr segments dropped: %w", err)
	}
	first.logger.WithFields(logging.Fields{
		"dvr_hash": key.dvrHash,
		"segments": len(names),
		"changed":  changed,
		"reason":   key.reason,
		"node_id":  key.nodeID,
	}).Debug("Recorded local DVR segment deletions")
	return nil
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
