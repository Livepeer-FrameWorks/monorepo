package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
)

// DVR PER-SEGMENT LEDGER
// foghorn.dvr_segments is the durable record of every recorded segment for
// a DVR artifact. Foghorn is the source of truth; the sidecar reports
// segments via the helmsman control stream and never queries this table.
//
// Chapter finalization reads bounded ranges from this table to remux
// the canonical .mkv. A 'lost_local' row inside a chapter range moves
// that chapter to state='failed_source_missing'; trailing lost_local rows
// at the terminal tail may be trimmed so the playable prefix still becomes
// a chapter artifact.

// DVRSegmentRow is a row from foghorn.dvr_segments.
type DVRSegmentRow struct {
	ArtifactHash   string
	SegmentName    string
	Sequence       int64
	MediaStartMs   int64
	MediaEndMs     int64
	DurationMs     int64
	SizeBytes      sql.NullInt64
	S3Key          string
	Status         string
	DropReason     sql.NullString
	CreatedAt      time.Time
	UploadedAt     sql.NullTime
	DeletedLocalAt sql.NullTime
	DroppedAt      sql.NullTime
	// NodeID is the node whose disk holds the segment; "" on rows recorded
	// before segments carried their node.
	NodeID string
}

// ErrDVRSegmentTerminal is returned when the parent DVR artifact rejects
// new segment rows. Callers should not retry; the sidecar drops the segment.
var ErrDVRSegmentTerminal = errors.New("dvr artifact in terminal state; segment rejected")

// ErrDVRSegmentTimingMismatch is returned when a RecordDVRSegment retry (or
// heal-from-lost_local attempt) supplies timing that does not match the
// ledger row's recorded (media_start_ms, media_end_ms, duration_ms). A wrong
// file with the same name must never claim an existing sequence — accepting
// it would corrupt chapter placement.
var ErrDVRSegmentTimingMismatch = errors.New("dvr segment timing mismatch; refusing to reuse sequence")

// ErrDVRSegmentNotHolder is returned when the reporting node does not hold
// the segment: another node holds its row, or the ledger has no row for it and
// the node never recorded the recording.
var ErrDVRSegmentNotHolder = errors.New("dvr segment held by another node; record refused")

// errTxRollbackNoop is returned from a database.WithRetryablePostgresTx
// callback that decided to change nothing, so the helper rolls the
// transaction back instead of committing. It is not retryable; callers
// translate it to their no-op result.
var errTxRollbackNoop = errors.New("transaction rolled back without changes")

// rollbackQuiet rolls back a transaction, ignoring sql.ErrTxDone (which
// fires when Commit already succeeded). Real rollback errors are silently
// dropped; in this package the only callers commit-or-die so a failed
// rollback after a failed commit means the work is gone either way.
func rollbackQuiet(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		// best-effort; nothing actionable for the caller
		_ = err //nolint:errcheck
	}
}

// dvrSegmentTerminalStatuses are statuses where new ledger inserts are
// refused. Matches the manifest-permission rejection set so the two sides
// stay aligned.
var dvrSegmentTerminalStatuses = map[string]struct{}{
	"finalizing":        {},
	"completed":         {},
	"completed_partial": {},
	"failed":            {},
	"deleted":           {},
}

var dvrSegmentRecoveryInsertStatuses = map[string]struct{}{
	"completed":         {},
	"completed_partial": {},
	"failed":            {},
}

// DVRSegmentRecord is one segment a recording node reports for the ledger.
type DVRSegmentRecord struct {
	SegmentName                          string
	S3Key                                string
	MediaStartMs, MediaEndMs, DurationMs int64
	// RecoveryInsert lets startup recovery insert a missing row for a
	// finalized artifact after it recovered the timing from a local manifest.
	RecoveryInsert bool
}

// DVRSegmentRecordResult is the ledger's answer to one DVRSegmentRecord.
// Uploaded is true when the row already exists settled in S3 (uploaded or
// deleted_local), so the segment needs no upload. Repeat is true when the row
// already existed and the record changed nothing (every existing status except
// a healed lost_local row). Err is ErrDVRSegmentTerminal or
// ErrDVRSegmentTimingMismatch for a refused record.
type DVRSegmentRecordResult struct {
	Sequence         int64
	Uploaded, Repeat bool
	Err              error
}

// InsertDVRSegment records one segment; see InsertDVRSegments.
func InsertDVRSegment(
	ctx context.Context,
	tenantID string,
	artifactHash, segmentName, s3Key string,
	mediaStartMs, mediaEndMs, durationMs int64,
	allowRecoveryInsert bool,
) (seq int64, uploaded, repeat bool, err error) {
	results, err := InsertDVRSegments(ctx, tenantID, artifactHash, "", false, []DVRSegmentRecord{{
		SegmentName: segmentName, S3Key: s3Key,
		MediaStartMs: mediaStartMs, MediaEndMs: mediaEndMs, DurationMs: durationMs,
		RecoveryInsert: allowRecoveryInsert,
	}})
	if err != nil {
		return 0, false, false, err
	}
	r := results[0]
	if r.Err != nil {
		return 0, false, false, r.Err
	}
	return r.Sequence, r.Uploaded, r.Repeat, nil
}

// InsertDVRSegments records a node's segments of one recording in one
// transaction under one lock of the parent row, with one statement per kind of
// change, so a batch costs the same round trips whatever its size. A segment
// not yet in the ledger gets a 'pending' row with the next sequence, in record
// order. A record of an existing segment reuses its sequence, and a lost_local
// row with matching timing returns to 'pending'. The results follow the
// records' order; a segment named twice gets the same row, the second time as
// a repeat. nodeID, the reporting recording node, becomes the holder of every
// inserted or healed row.
//
// A node may record only segments it holds: a row it holds, a row recorded
// before segments carried their node when recordingNode says it held the
// recording, and a segment the ledger has no row for when recordingNode is
// true. Any other record is refused with ErrDVRSegmentNotHolder. An empty
// nodeID records for no node and skips this check.
//
// A record is refused with ErrDVRSegmentTerminal when the parent artifact is
// in a terminal state, so the caller can emit DVRSegmentDropped
// (was_uploaded=false) instead of looping a doomed retry. Startup recovery can
// opt in to inserting missing rows for finalized artifacts after it has
// recovered timing from a local DVR manifest. A record whose timing does not
// match its existing row is refused with ErrDVRSegmentTimingMismatch. Refused
// records change nothing; the batch's other records are still applied.
//
// Sequences continue from max(sequence)+1, read under the parent lock, so
// concurrent batches of the same artifact stay monotonic. The unique index
// idx_foghorn_dvr_segments_sequence enforces the invariant.
func InsertDVRSegments(ctx context.Context, tenantID, artifactHash, nodeID string, recordingNode bool, records []DVRSegmentRecord) ([]DVRSegmentRecordResult, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if len(records) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(records))
	named := make(map[string]struct{}, len(records))
	for _, r := range records {
		if _, dup := named[r.SegmentName]; !dup {
			named[r.SegmentName] = struct{}{}
			names = append(names, r.SegmentName)
		}
	}
	var results []DVRSegmentRecordResult
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		results = make([]DVRSegmentRecordResult, len(records))
		// Lock the tenant-owned parent under (hash, tenant_id): confirming and holding the tenant-owned
		// artifact row scopes every segment read/write in this transaction to that tenant. A hash not owned
		// by tenantID resolves to no row and is rejected as not-found.
		qtx := foghorndb.New(tx)
		lockedStatus, scanErr := qtx.LockDVRSegmentParent(ctx, foghorndb.LockDVRSegmentParentParams{ArtifactHash: artifactHash, TenantID: tenantID})
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return fmt.Errorf("dvr artifact %s not found", artifactHash)
			}
			return fmt.Errorf("lookup artifact: %w", scanErr)
		}
		artifactStatus := lockedStatus.String
		rows, lookupErr := qtx.ListExistingDVRSegments(ctx, foghorndb.ListExistingDVRSegmentsParams{ArtifactHash: artifactHash, SegmentNames: names})
		if lookupErr != nil {
			return fmt.Errorf("lookup existing segments: %w", lookupErr)
		}
		existing := make(map[string]foghorndb.ListExistingDVRSegmentsRow, len(rows))
		for _, row := range rows {
			existing[row.SegmentName] = row
		}

		var heal []string
		var inserts []int            // indexes of the records that insert a row, in sequence order
		inserted := map[string]int{} // segment name -> index of the record inserting it
		repeatOf := map[int]int{}    // index of a repeated record -> index of the record inserting its row
		for i, rec := range records {
			if at, ok := inserted[rec.SegmentName]; ok {
				first := records[at]
				if first.MediaStartMs != rec.MediaStartMs || first.MediaEndMs != rec.MediaEndMs || first.DurationMs != rec.DurationMs {
					results[i].Err = ErrDVRSegmentTimingMismatch
					continue
				}
				results[i].Repeat = true
				repeatOf[i] = at
				continue
			}
			if row, ok := existing[rec.SegmentName]; ok {
				if nodeID != "" && row.NodeID != nodeID && (row.NodeID != "" || !recordingNode) {
					results[i].Err = ErrDVRSegmentNotHolder
					continue
				}
				results[i] = existingDVRSegmentResult(row, rec, artifactStatus)
				if results[i].Err == nil && row.Status == "lost_local" {
					heal = append(heal, rec.SegmentName)
					row.Status = "pending"
					existing[rec.SegmentName] = row
				}
				continue
			}
			if nodeID != "" && !recordingNode {
				results[i].Err = ErrDVRSegmentNotHolder
				continue
			}
			if _, terminal := dvrSegmentTerminalStatuses[artifactStatus]; terminal {
				if _, recoverable := dvrSegmentRecoveryInsertStatuses[artifactStatus]; !rec.RecoveryInsert || !recoverable {
					results[i].Err = ErrDVRSegmentTerminal
					continue
				}
			}
			if rec.RecoveryInsert && rec.S3Key == "" {
				results[i].Err = ErrDVRSegmentTerminal
				continue
			}
			inserted[rec.SegmentName] = i
			inserts = append(inserts, i)
		}

		if len(heal) > 0 {
			if healErr := qtx.HealLostDVRSegments(ctx, foghorndb.HealLostDVRSegmentsParams{ArtifactHash: artifactHash, SegmentNames: heal, NodeID: nodeID}); healErr != nil {
				return fmt.Errorf("heal lost_local: %w", healErr)
			}
		}
		if len(inserts) > 0 {
			nextSeq, seqErr := qtx.GetNextDVRSegmentSequence(ctx, artifactHash)
			if seqErr != nil {
				return fmt.Errorf("assign sequence: %w", seqErr)
			}
			params := foghorndb.InsertPendingDVRSegmentsParams{ArtifactHash: artifactHash, NodeID: nodeID}
			anchorMs := int64(-1)
			for n, i := range inserts {
				rec := records[i]
				results[i].Sequence = nextSeq + int64(n)
				params.SegmentNames = append(params.SegmentNames, rec.SegmentName)
				params.Sequences = append(params.Sequences, results[i].Sequence)
				params.MediaStartMs = append(params.MediaStartMs, rec.MediaStartMs)
				params.MediaEndMs = append(params.MediaEndMs, rec.MediaEndMs)
				params.DurationMs = append(params.DurationMs, rec.DurationMs)
				params.S3Keys = append(params.S3Keys, rec.S3Key)
				if anchorMs < 0 && rec.MediaStartMs >= unixEpochMsFloor {
					anchorMs = rec.MediaStartMs
				}
			}
			if insertErr := qtx.InsertPendingDVRSegments(ctx, params); insertErr != nil {
				return fmt.Errorf("insert segments: %w", insertErr)
			}
			// Chapters are laid out from the first recorded media, not from the
			// moment the recorder reported that it started.
			if anchorMs >= 0 {
				if anchorErr := qtx.AnchorDVRStartAtFirstMedia(ctx, foghorndb.AnchorDVRStartAtFirstMediaParams{
					ArtifactHash: artifactHash, TenantID: tenantID, MediaStartMs: anchorMs,
				}); anchorErr != nil {
					return fmt.Errorf("anchor recording start: %w", anchorErr)
				}
			}
		}
		for i, at := range repeatOf {
			results[i].Sequence = results[at].Sequence
		}
		for _, r := range results {
			if r.Err == nil {
				return nil
			}
		}
		return errTxRollbackNoop
	})
	if err != nil && !errors.Is(err, errTxRollbackNoop) {
		return nil, err
	}
	return results, nil
}

// existingDVRSegmentResult answers a record of a segment the ledger already
// holds. The strict (media_start_ms, media_end_ms, duration_ms) equality is
// the safety check: a wrong file with the same name must not heal a gap or
// claim a sequence belonging to a different segment.
//
// A lost_local row with matching timing returns to 'pending' (heal) and keeps
// its sequence, so the sidecar can upload it and MarkDVRSegmentUploaded can
// succeed. Rows in pending, failed_upload or lost_local are not settled even
// when the parent reached completed/failed: the recording finished but this
// segment never reached S3, so the retry is allowed ('finalizing' asks the
// sidecar for exactly these retries). An uploaded or deleted_local row needs
// no upload, and a terminal parent other than 'finalizing' refuses it. A
// deleted recording keeps no segment: its bytes are being removed, so a retry
// is refused and the sidecar's drop report settles the row instead of
// reopening it as pending.
func existingDVRSegmentResult(row foghorndb.ListExistingDVRSegmentsRow, rec DVRSegmentRecord, artifactStatus string) DVRSegmentRecordResult {
	if row.MediaStartMs != rec.MediaStartMs || row.MediaEndMs != rec.MediaEndMs || row.DurationMs != rec.DurationMs {
		if !sameSegmentDifferentClockDomain(row.MediaStartMs, row.MediaEndMs, rec.MediaStartMs, rec.MediaEndMs, rec.DurationMs) {
			return DVRSegmentRecordResult{Err: ErrDVRSegmentTimingMismatch}
		}
	}
	if artifactStatus == "deleted" {
		return DVRSegmentRecordResult{Err: ErrDVRSegmentTerminal}
	}
	result := DVRSegmentRecordResult{Sequence: row.Sequence, Repeat: row.Status != "lost_local"}
	if row.Status == "uploaded" || row.Status == "deleted_local" {
		if _, terminal := dvrSegmentTerminalStatuses[artifactStatus]; terminal && artifactStatus != "finalizing" {
			return DVRSegmentRecordResult{Err: ErrDVRSegmentTerminal}
		}
		result.Uploaded = true
	}
	return result
}

// unixEpochMsFloor separates wall-clock segment times (Unix ms) from
// recording-relative ones.
const unixEpochMsFloor = int64(1_000_000_000_000)

func sameSegmentDifferentClockDomain(existingStartMs, existingEndMs, incomingStartMs, incomingEndMs, durationMs int64) bool {
	if durationMs <= 0 || existingEndMs-existingStartMs != durationMs || incomingEndMs-incomingStartMs != durationMs {
		return false
	}
	existingAbsolute := existingStartMs >= unixEpochMsFloor
	incomingAbsolute := incomingStartMs >= unixEpochMsFloor
	return existingAbsolute != incomingAbsolute
}

// MarkDVRSegmentUploaded transitions a segment row to 'uploaded' and stamps
// the confirmed S3 size; the first upload also moves the recording's parent
// row to 's3'/'in_progress' on this cell's backend. No-op (no error) if the
// row is already uploaded —
// the sidecar may resend the mark on retry. A proven lost_local row is NOT a
// permitted source state for this transition: a wrong file with the same name
// must not heal a gap. Startup recovery uses RecordDVRSegment's strict timing
// match to take the row back to 'pending' before this can succeed. A presumed
// loss (upload_unfinished) and a reclaimed row are stored: the node holding the
// segment wrote its object.
func MarkDVRSegmentUploaded(ctx context.Context, tenantID, artifactHash, segmentName string, sizeBytes int64) error {
	if db == nil {
		return sql.ErrConnDone
	}
	err := foghorndb.New(db).MarkDVRSegmentUploaded(ctx, foghorndb.MarkDVRSegmentUploadedParams{
		ArtifactHash: artifactHash, SegmentName: segmentName, SizeBytes: sql.NullInt64{Int64: sizeBytes, Valid: true}, TenantID: tenantID,
		StorageClusterID: localClusterID, BackendID: localBackendFingerprint(),
	})
	if err != nil {
		return fmt.Errorf("mark uploaded: %w", err)
	}
	return nil
}

// MarkDVRSegmentsUploaded is MarkDVRSegmentUploaded for several segments of one recording in one
// statement; sizes[i] is the size of names[i]. It returns how many segment rows changed and the
// recording's status. A row whose holder is another node than reportingNode does not change: only
// the node holding a segment uploads it.
func MarkDVRSegmentsUploaded(ctx context.Context, tenantID, artifactHash, reportingNode string, names []string, sizes []int64) (marked int64, parentStatus string, err error) {
	if db == nil {
		return 0, "", sql.ErrConnDone
	}
	row, err := foghorndb.New(db).MarkDVRSegmentsUploaded(ctx, foghorndb.MarkDVRSegmentsUploadedParams{
		ArtifactHash: artifactHash, SegmentNames: names, SegmentSizes: sizes, TenantID: tenantID, ReportingNode: reportingNode,
		StorageClusterID: localClusterID, BackendID: localBackendFingerprint(),
	})
	if err != nil {
		return 0, "", fmt.Errorf("mark uploaded: %w", err)
	}
	return row.MarkedSegments, row.ParentStatus, nil
}

func DVRSegmentProgress(ctx context.Context, tenantID, artifactHash string) (segmentCount int64, sizeBytes int64, err error) {
	if db == nil {
		return 0, 0, sql.ErrConnDone
	}
	row, err := foghorndb.New(db).GetDVRSegmentProgress(ctx, foghorndb.GetDVRSegmentProgressParams{ArtifactHash: artifactHash, TenantID: tenantID})
	return row.SegmentCount, row.SizeBytes, err
}

// markDVRSegmentsDropped transitions one recording's segment rows to
// deleted_local (uploaded before eviction; chapter finalization can recover
// from S3) or lost_local (lost before upload) in one statement and returns
// how many rows changed. drop_reason is recorded for ops triage.
//
// Only live source states transition. Excluding the terminal states
// (deleted_local, lost_local, reclaimed) keeps a delayed or duplicate
// Helmsman report from regressing a fully reclaimed row back to
// deleted_local, so repeated reports are no-ops. The one lost_local row a
// report still changes is a presumed loss (upload_unfinished): a
// was_uploaded=false report turns it into a proven one, and a was_uploaded=true
// report (the node deleted the file, as a reclaim order asks) records the
// local delete, so reclaim may then delete the storage object. An
// uploaded segment is never lost: S3 holds it. The query's EXISTS predicate scopes the mutation
// to the tenant-owned parent DVR. A retryable database error replays the
// statement, since one failure refuses every report in the batch. A row whose
// holder is another node than reportingNode does not change: only the node
// holding a segment can report it gone.
func markDVRSegmentsDropped(
	ctx context.Context,
	conn *sql.DB,
	tenantID, artifactHash string,
	segmentNames []string,
	reason, reportingNode string,
	wasUploaded bool,
) (int64, error) {
	if conn == nil {
		return 0, sql.ErrConnDone
	}
	target := "lost_local"
	if wasUploaded {
		target = "deleted_local"
	}
	var affected int64
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var markErr error
		affected, markErr = foghorndb.New(conn).MarkDVRSegmentsDropped(ctx, foghorndb.MarkDVRSegmentsDroppedParams{
			TargetStatus: target, DropReason: reason, WasUploaded: wasUploaded,
			ArtifactHash: artifactHash, SegmentNames: segmentNames, ReportingNode: reportingNode, TenantID: tenantID,
		})
		return markErr
	})
	if err != nil {
		return 0, fmt.Errorf("mark dropped: %w", err)
	}
	return affected, nil
}

// recordLostDVRSegment records a segment lost before upload; internal
// chapter loss moves the chapter to state='failed_source_missing'. It
// reports whether the ledger changed; a loss of an already terminal or
// uploaded segment changes nothing.
//
// The mediaStart/mediaEnd/durationMs/sizeBytes args carry timing from the
// sidecar's DVRSegmentDropped event. They are only used when the row does
// not already exist: the terminal-rejection path reports a segment
// RecordDVRSegment refused, so there is no row to UPDATE. The inserted row
// lets the chapter finalization queue locate the missing segment on the
// chapter timeline and classify the overlapping chapter as
// failed_source_missing.
func recordLostDVRSegment(
	ctx context.Context,
	conn *sql.DB,
	tenantID, artifactHash, segmentName, reason, nodeID string,
	mediaStartMs, mediaEndMs, durationMs int64,
	sizeBytes int64,
) (bool, error) {
	affected, err := markDVRSegmentsDropped(ctx, conn, tenantID, artifactHash, []string{segmentName}, reason, nodeID, false)
	if err != nil {
		return false, err
	}
	if affected > 0 {
		return true, nil
	}
	if mediaStartMs <= 0 || mediaEndMs <= mediaStartMs {
		// No usable timing — log via caller; without timing we can't place
		// the gap on the timeline, so we'd render a no-op row.
		return false, fmt.Errorf("lost_local insert refused: missing media timing for %s/%s", artifactHash, segmentName)
	}
	var recorded bool
	// Insert under a tx so sequence assignment is monotonic against other
	// writers (RecordDVRSegment can race here even though the artifact is
	// terminal — Foghorn's terminal-state guard fires first, but in-flight
	// writes may still arrive).
	err = database.WithRetryablePostgresTx(ctx, conn, nil, func(tx *sql.Tx) error {
		// Confirm the tenant-owned parent under lock before writing a placeholder segment row, so a
		// lost_local tombstone is only ever created under the tenant that owns the DVR.
		qtx := foghorndb.New(tx)
		if _, scanErr := qtx.LockDVRSegmentParent(ctx, foghorndb.LockDVRSegmentParentParams{ArtifactHash: artifactHash, TenantID: tenantID}); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return fmt.Errorf("lost_local insert refused: dvr %s not owned by tenant", artifactHash)
			}
			return fmt.Errorf("lock parent for lost_local: %w", scanErr)
		}
		nextSeq, scanErr := qtx.GetNextDVRSegmentSequence(ctx, artifactHash)
		if scanErr != nil {
			return fmt.Errorf("assign sequence for lost_local: %w", scanErr)
		}
		sizeArg := sql.NullInt64{Int64: sizeBytes, Valid: sizeBytes > 0}
		// The ON CONFLICT clause exists to handle the race where the row
		// gets inserted between the UPDATE above and this INSERT — we want
		// to win the race only against live source states. A delayed
		// was_uploaded=false drop must NOT regress a terminal row
		// (deleted_local / reclaimed / already lost_local) back to lost_local.
		written, insertErr := qtx.UpsertLostDVRSegment(ctx, foghorndb.UpsertLostDVRSegmentParams{
			ArtifactHash: artifactHash, SegmentName: segmentName, Sequence: nextSeq,
			MediaStartMs: mediaStartMs, MediaEndMs: mediaEndMs, DurationMs: durationMs,
			SizeBytes: sizeArg, DropReason: sql.NullString{String: reason, Valid: true}, NodeID: nodeID,
		})
		if insertErr != nil {
			return fmt.Errorf("insert lost_local row: %w", insertErr)
		}
		recorded = written > 0
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("record lost_local row: %w", err)
	}
	return recorded, nil
}

// ListEvictableDVRSegments returns segment names that are safe to delete
// locally for the given DVR. A segment is evictable iff:
//   - status='uploaded' (durable on S3 as recovery source), AND
//   - media_end_ms is past the rolling DVR window, AND
//   - every overlapping chapter is frozen or reclaimed (or none exists,
//     i.e. chapters mode is off).
//
// The chapter-state predicate is the load-bearing one: source segments
// stay pinned until every overlapping chapter is durable so chapter
// finalization always has a complete ledger to remux from. Used by the
// sidecar's storage-pressure path; routine eviction is owned by the
// chapter reclaim sweep, not the sidecar.
func ListEvictableDVRSegments(
	ctx context.Context,
	tenantID string,
	artifactHash string,
	windowSeconds int,
	maxCount int,
) ([]string, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if windowSeconds <= 0 {
		return nil, nil
	}
	cutoffMs := time.Now().UnixMilli() - int64(windowSeconds)*1000
	if maxCount <= 0 {
		maxCount = 500
	}
	if maxCount > 1000 {
		maxCount = 1000
	}
	rows, err := foghorndb.New(db).ListEvictableDVRSegments(ctx, foghorndb.ListEvictableDVRSegmentsParams{
		ArtifactHash: artifactHash, MediaEndMs: cutoffMs, Limit: int32(maxCount), TenantID: tenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("list evictable: %w", err)
	}
	return rows, nil
}

// ListPendingDVRSegments returns segments that are still pending or have
// failed_upload, optionally older than a cutoff. Used during finalization
// to drive RetryDVRSegmentUpload in bounded batches.
func ListPendingDVRSegments(
	ctx context.Context,
	artifactHash string,
	olderThan time.Duration,
	limit int,
) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if limit <= 0 {
		limit = 500
	}
	if limit > 1000 {
		limit = 1000
	}
	cutoff := time.Now().Add(-olderThan)
	rows, err := foghorndb.New(db).ListPendingDVRSegments(ctx, foghorndb.ListPendingDVRSegmentsParams{
		ArtifactHash: artifactHash, Cutoff: cutoff, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// ListDVRSegmentsOwnedByChapter returns segment rows whose
// media_start_ms falls inside [startMs, endMs). The start-of-segment
// ownership rule ensures every segment belongs to exactly one chapter
// even when chapter boundaries don't align to segment boundaries, so
// finalized chapter MKVs don't overlap and a boundary-straddling
// segment isn't duplicated in two adjacent chapters.
//
// Index-backed via idx_foghorn_dvr_segments_media_order.
func ListDVRSegmentsOwnedByChapter(ctx context.Context, artifactHash string, startMs, endMs int64) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListDVRSegmentsOwnedByChapter(ctx, foghorndb.ListDVRSegmentsOwnedByChapterParams{
		ArtifactHash: artifactHash, MediaStartMs: startMs, MediaStartMs_2: endMs,
	})
	if err != nil {
		return nil, fmt.Errorf("list segments owned by chapter: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// ListDVRSegmentsForRange returns segment rows whose media-time range
// overlaps [startMs, endMs), ordered by (media_start_ms, sequence). When
// both startMs and endMs are 0, returns all rows for the artifact (admin
// only — chapter-aware callers always pass a bounded range, in keeping
// with the bounded-operations invariant for unbounded artifact lifetime).
//
// Index-backed via idx_foghorn_dvr_segments_media_order.
func ListDVRSegmentsForRange(ctx context.Context, artifactHash string, startMs, endMs int64) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	var rows []foghorndb.FoghornDvrSegment
	var err error
	if startMs == 0 && endMs == 0 {
		rows, err = foghorndb.New(db).ListAllDVRSegmentsForArtifact(ctx, artifactHash)
	} else {
		rows, err = foghorndb.New(db).ListDVRSegmentsForRange(ctx, foghorndb.ListDVRSegmentsForRangeParams{
			ArtifactHash: artifactHash, MediaEndMs: startMs, MediaStartMs: endMs,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("list segments for range: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// DVRSegmentRecordedFrom reports whether the ledger holds media of the
// recording that starts at or after fromMs.
func DVRSegmentRecordedFrom(ctx context.Context, artifactHash string, fromMs int64) (bool, error) {
	if db == nil {
		return false, sql.ErrConnDone
	}
	recorded, err := foghorndb.New(db).HasDVRSegmentStartingFrom(ctx, foghorndb.HasDVRSegmentStartingFromParams{
		ArtifactHash: artifactHash, FromMs: fromMs,
	})
	if err != nil {
		return false, fmt.Errorf("check media recorded from %d: %w", fromMs, err)
	}
	return recorded, nil
}

// DVRSegmentsCoverRange reports whether ledger rows ordered by media start
// (ListDVRSegmentsForRange) cover [startMs, endMs) without a hole: every
// segment whose media starts in the range is recorded, including the one
// that runs past endMs. A space up to dvrpolicy.SegmentGapToleranceMs is
// timing drift, not a hole.
func DVRSegmentsCoverRange(rows []DVRSegmentRow, startMs, endMs int64) bool {
	covered := startMs
	for _, r := range rows {
		if r.MediaStartMs > covered+dvrpolicy.SegmentGapToleranceMs {
			return false
		}
		covered = max(covered, r.MediaEndMs)
		if covered >= endMs {
			return true
		}
	}
	return false
}

// dvrSegmentLookupChunk is how many names one ledger lookup statement reads.
const dvrSegmentLookupChunk = 100

// LookupDVRSegmentsByName returns ledger rows matching (artifact_hash,
// segment_name) IN (...), read on the background pool. Bounded by the
// caller-supplied name list (caller must page; current callers cap at ~500
// names per call), which is read dvrSegmentLookupChunk names per statement.
// Used by sidecar restart reconciliation to repopulate its in-memory local
// cache from what's actually on disk, without ever asking for "all segments
// for this DVR" — preserves the bounded-operations invariant for unbounded
// artifact lifetime.
func LookupDVRSegmentsByName(ctx context.Context, tenantID, artifactHash string, segmentNames []string) ([]DVRSegmentRow, error) {
	conn := backgroundDB()
	if conn == nil {
		return nil, sql.ErrConnDone
	}
	if len(segmentNames) == 0 {
		return nil, nil
	}
	// segment_name = ANY($2::text[]) keeps each statement a bounded index scan
	// over (artifact_hash, segment_name). The EXISTS predicate scopes the read
	// to the tenant-owned parent DVR.
	out := make([]DVRSegmentRow, 0, len(segmentNames))
	for chunk := range slices.Chunk(segmentNames, dvrSegmentLookupChunk) {
		rows, err := foghorndb.New(conn).LookupDVRSegmentsByName(ctx, foghorndb.LookupDVRSegmentsByNameParams{
			ArtifactHash: artifactHash, SegmentNames: chunk, TenantID: tenantID,
		})
		if err != nil {
			return nil, fmt.Errorf("lookup segments by name: %w", err)
		}
		out = append(out, mapDVRSegmentRows(rows)...)
	}
	return out, nil
}

// MarkRemainingDVRSegmentsLost reclassifies every pending/failed_upload row
// for the artifact as lost_local with the given drop_reason. Used at the
// end of finalization to draw a hard line under the bounded retry window.
// Returns the number of rows reclassified.
func MarkRemainingDVRSegmentsLost(ctx context.Context, artifactHash, reason string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	n, err := foghorndb.New(db).MarkRemainingDVRSegmentsLost(ctx, foghorndb.MarkRemainingDVRSegmentsLostParams{ArtifactHash: artifactHash, DropReason: sql.NullString{String: reason, Valid: true}})
	if err != nil {
		return 0, fmt.Errorf("mark remaining lost: %w", err)
	}
	return n, nil
}

func mapDVRSegmentRows(rows []foghorndb.FoghornDvrSegment) []DVRSegmentRow {
	out := make([]DVRSegmentRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, DVRSegmentRow{
			ArtifactHash: row.ArtifactHash, SegmentName: row.SegmentName, Sequence: row.Sequence,
			MediaStartMs: row.MediaStartMs, MediaEndMs: row.MediaEndMs, DurationMs: row.DurationMs,
			SizeBytes: row.SizeBytes, S3Key: row.S3Key, Status: row.Status, DropReason: row.DropReason,
			CreatedAt: row.CreatedAt, UploadedAt: row.UploadedAt, DeletedLocalAt: row.DeletedLocalAt, DroppedAt: row.DroppedAt,
			NodeID: row.NodeID.String,
		})
	}
	return out
}

// dvrParentS3URL returns the S3 URL of a recording's segment prefix in this cell's store, or "" when no S3 client is
// configured. The parent row records it at finalization as the location of the recording's durable bytes.
func dvrParentS3URL(ctx context.Context, q *foghorndb.Queries, dvrHash, tenantID string) (string, error) {
	if s3Client == nil {
		return "", nil
	}
	row, err := q.GetDVRLifecycleContext(ctx, dvrHash)
	if err != nil {
		return "", err
	}
	return s3Client.BuildS3URL(s3Client.BuildDVRS3Key(tenantID, strings.TrimSpace(row.StreamInternalName.String), dvrHash)), nil
}
